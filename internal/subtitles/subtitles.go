// Package subtitles searches providers, normalizes subtitle files and serves
// cached external tracks. Preparation only reads the cache. The opt-in
// playback worker and explicit viewer search handle provider lookups.
package subtitles

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/atomicfile"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

// URLPrefix prefixes the ExternalURL of sidecar streams from this package.
const URLPrefix = "ether-subtitle:"

// ErrQuota is returned when OpenSubtitles refuses a download because the
// account's (or anonymous IP's) daily download quota is used up.
var ErrQuota = errors.New("opensubtitles: download quota exhausted")

const defaultBaseURL = "https://api.opensubtitles.com/api/v1"

// Options construct a Service. Config is a snapshot; call UpdateConfig on
// config changes if desired.
type Options struct {
	Config           config.OpenSubtitles
	SubDL            config.SubDL
	SubSource        config.SubSource
	Napisy24         config.Napisy24
	NapiProjekt      config.NapiProjekt
	Providers        []config.SubtitleProvider
	CacheDir         string // data dir subfolder for downloaded subtitles
	BaseURL          string // override for tests
	SubDLURL         string // override for tests
	SubDLDownloadURL string // override for tests
	SubSourceURL     string // override for tests
	Napisy24URL      string // override for tests
	NapiProjektURL   string // override for tests
	HTTPClient       *http.Client
	Logger           *slog.Logger
	UserAgent        string // OpenSubtitles requires an app User-Agent
	// NegativeTTL is how long "no subtitle found" for a title+language is
	// remembered before searching again (default 6h).
	NegativeTTL time.Duration
	// MaxRetryAfter caps a 429 Retry-After wait (default 3s).
	MaxRetryAfter time.Duration
	Now           func() time.Time
	// AlignLanguages are tried in order for dialogue timeline alignment
	// (default ["en"]: the most widely subtitled language).
	AlignLanguages []string
	// FFmpeg is the owner-configured ffmpeg used for speech-energy
	// measurement. Empty skips that path.
	FFmpeg string

	AddonSubtitleSealer config.FieldSealer
}

// Service is the subtitle client (OpenSubtitles and add-on providers) and
// disk cache.
type Service struct {
	cfg             config.OpenSubtitles
	subdl           config.SubDL
	subsource       config.SubSource
	napisy24        config.Napisy24
	napiprojekt     config.NapiProjekt
	providers       []config.SubtitleProvider
	pluginProviders map[string]PluginProvider
	dir             string
	base            string
	subdlBase       string
	subdlDownload   string
	subsourceBase   string
	napisy24Base    string
	napiprojektBase string
	http            *http.Client
	log             *slog.Logger
	agent           string
	negTTL          time.Duration
	maxWait         time.Duration
	now             func() time.Time

	mu                    sync.Mutex
	configGeneration      uint64
	token                 string // login token, cached
	flights               flight.Group[string, string]
	negative              map[string]time.Time // title+lang -> when nothing was found
	fileMatches           int                  // running FileMatchTrack calls
	subsourceMovies       map[string]subsourceMovieCacheEntry
	subsourceBlockedUntil time.Time
	quotaTill             time.Time // downloads refused until then
	videoHashes           map[videoHashKey]videoHashEntry
	napiHashes            map[videoHashKey]string
	providerKept          map[string]keptSubtitle

	// pickMu serialises writes of a title's picked subtitle: concurrent
	// picks of one file rename onto the same path, which Windows refuses
	// while another rename of it is in progress.
	pickMu sync.Mutex

	// indexMu guards the lazy in-memory map of <dir>/index filenames by
	// RatingKey so listing cached sidecars is O(1) instead of scanning the
	// entire index directory via filepath.Glob on every request.
	indexMu      sync.RWMutex
	indexLoaded  bool
	indexDirMod  time.Time
	indexDirSize int64
	indexByKey   map[core.RatingKey][]string

	alignLanguages []string
	aligner        *Aligner
	alignOnce      sync.Once

	// Viewer-driven search results awaiting a pick (see ondemand.go).
	offersMu sync.Mutex
	offers   map[offerKey]offer
	prepared preparedTracks

	correctionMu   sync.Mutex
	correctFlights flightGroup
	speechSem      chan struct{}
	ffmpegMu       sync.RWMutex
	ffmpeg         string

	addonSubtitleSealer config.FieldSealer
	// pluginURLs authorizes a plugin's subtitle file URLs against its
	// network grants at fetch time; nil refuses them.
	pluginURLs atomic.Pointer[PluginURLAuthorizer]
	// addonClient overrides addonSubtitleClient in tests.
	addonClient *http.Client
}

// New builds the subtitle service and cache.
func New(opts Options) *Service {
	if opts.BaseURL == "" {
		opts.BaseURL = defaultBaseURL
	}
	if opts.SubDLURL == "" {
		opts.SubDLURL = subdlBaseURL
	}
	if opts.SubDLDownloadURL == "" {
		opts.SubDLDownloadURL = subdlDownloadURL
	}
	if opts.SubSourceURL == "" {
		opts.SubSourceURL = subsourceBaseURL
	}
	if opts.Napisy24URL == "" {
		opts.Napisy24URL = napisy24BaseURL
	}
	if opts.NapiProjektURL == "" {
		opts.NapiProjektURL = napiprojektBaseURL
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = egress.Client(egress.CapMetadata, 30*time.Second)
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "Ether v1"
	}
	if opts.NegativeTTL <= 0 {
		opts.NegativeTTL = 6 * time.Hour
	}
	if opts.MaxRetryAfter <= 0 {
		opts.MaxRetryAfter = 3 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	alignLangs := []string{"en"}
	if len(opts.AlignLanguages) > 0 {
		alignLangs = alignLangs[:0]
		seenLang := map[string]bool{}
		for _, l := range opts.AlignLanguages {
			if n := langtag.Normalize(l); n != "" && !seenLang[n] && len(alignLangs) < 3 {
				seenLang[n] = true
				alignLangs = append(alignLangs, n)
			}
		}
		if len(alignLangs) == 0 {
			alignLangs = []string{"en"}
		}
	}
	return &Service{
		cfg:             opts.Config,
		subdl:           opts.SubDL,
		subsource:       opts.SubSource,
		napisy24:        opts.Napisy24,
		napiprojekt:     opts.NapiProjekt,
		providers:       append([]config.SubtitleProvider(nil), opts.Providers...),
		dir:             opts.CacheDir,
		base:            strings.TrimSuffix(opts.BaseURL, "/"),
		subdlBase:       strings.TrimSuffix(opts.SubDLURL, "/"),
		subdlDownload:   strings.TrimSuffix(opts.SubDLDownloadURL, "/"),
		subsourceBase:   strings.TrimSuffix(opts.SubSourceURL, "/"),
		napisy24Base:    strings.TrimSuffix(opts.Napisy24URL, "/"),
		napiprojektBase: strings.TrimSuffix(opts.NapiProjektURL, "/"),
		http:            opts.HTTPClient, log: opts.Logger, agent: opts.UserAgent,
		negative:        map[string]time.Time{},
		subsourceMovies: map[string]subsourceMovieCacheEntry{},
		negTTL:          opts.NegativeTTL,
		maxWait:         opts.MaxRetryAfter,
		now:             opts.Now,
		videoHashes:     map[videoHashKey]videoHashEntry{},
		alignLanguages:  alignLangs,
		speechSem:       make(chan struct{}, 2),
		ffmpeg:          opts.FFmpeg,

		addonSubtitleSealer: opts.AddonSubtitleSealer,
	}
}

// send performs a request built by mk, retrying once after a 429 (honouring
// Retry-After up to MaxRetryAfter). mk is called per attempt so bodies can
// be re-read.
func (s *Service) send(ctx context.Context, mk func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := mk()
		if err != nil {
			return nil, err
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return nil, err
		}
		if automaticBudget(ctx) != nil {
			if err := s.automaticPause(ctx, resp); err != nil {
				resp.Body.Close()
				return nil, err
			}
			return resp, nil // automatic requests never replay after an uncertain outcome
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt > 0 {
			return resp, nil
		}
		wait, ok := retryafter.Parse(resp.Header.Get("Retry-After"), time.Now(), s.maxWait)
		if !ok {
			wait = min(time.Second, s.maxWait)
		}
		resp.Body.Close()
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
	}
}

// UpdateConfig swaps the OpenSubtitles settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateConfig(cfg config.OpenSubtitles) {
	s.mu.Lock()
	s.cfg = cfg
	s.configGeneration++
	s.token = ""
	s.mu.Unlock()
}

// UpdateSubDL swaps the SubDL settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateSubDL(cfg config.SubDL) {
	s.mu.Lock()
	s.subdl = cfg
	s.mu.Unlock()
}

// UpdateSubSource swaps the SubSource settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateSubSource(cfg config.SubSource) {
	s.mu.Lock()
	if strings.TrimSpace(cfg.APIKey) != strings.TrimSpace(s.subsource.APIKey) {
		s.subsourceBlockedUntil = time.Time{}
	}
	s.subsource = cfg
	s.mu.Unlock()
}

func (s *Service) openSubtitlesEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Without a cache dir there is nowhere to serve sidecars from.
	return s.cfg.Enabled && s.cfg.APIKey != "" && s.dir != ""
}

// Enabled reports whether sidecar fetching is configured.
func (s *Service) Enabled() bool {
	return s.searchEnabled()
}

// Candidate is one OpenSubtitles search result.
type Candidate struct {
	archiveEpisode subtitleEpisode
	languageMatch  providerLanguageMatch
	FileID         int64
	FileName       string
	Language       string
	Releases       []string // provider-declared compatible releases
	Release        string
	FPS            float64
	DownloadCount  int
	Ratings        float64
	Uploader       string
	UploaderRank   string
	HearingImp     bool
	// AITranslated is the provider's AI-translation flag (OpenSubtitles and
	// SubDL ai_translated, SubSource, a plugin's aiTranslated).
	// MachineTranslated is OpenSubtitles' separate machine_translated flag.
	// Either one means no person translated the file; see Machine.
	AITranslated      bool
	MachineTranslated bool
	HashMatch         bool
	// Forced marks a real forced track: OpenSubtitles'
	// foreign_parts_only and NOT hearing_impaired (a HI
	// foreign-parts track is SDH, not forced; HearingImp
	// carries that signal separately).
	Forced bool
	Score  float64 // filled by Rank
	// Provider names the source shown to viewers ("OpenSubtitles" or an
	// add-on name); ProviderID is its configured id. DownloadURL, when
	// set, is the add-on file URL fetched only on a viewer pick.
	Provider         string
	ProviderID       string
	DownloadURL      string
	PluginID         string
	PluginSubtitleID string
	PluginFormat     string
	addonOrigin      string
	addonPlugin      string
	providerOrder    int
	// providerKey is the Napisy24 or NapiProjekt lookup a pick downloads by.
	providerKey string
}

// Machine reports a file the provider marks as AI or machine translated.
func (c Candidate) Machine() bool { return c.AITranslated || c.MachineTranslated }

type searchResponse struct {
	Data []struct {
		Attributes struct {
			HashMatch     bool    `json:"moviehash_match"`
			Language      string  `json:"language"`
			DownloadCount int     `json:"download_count"`
			Ratings       float64 `json:"ratings"`
			FPS           float64 `json:"fps"`
			Release       string  `json:"release"`
			HearingImp    bool    `json:"hearing_impaired"`
			AITranslated  bool    `json:"ai_translated"`
			Machine       bool    `json:"machine_translated"`
			ForeignOnly   bool    `json:"foreign_parts_only"`
			Uploader      struct {
				Name string `json:"name"`
				Rank string `json:"rank"`
			} `json:"uploader"`
			Files []struct {
				FileID   int64  `json:"file_id"`
				FileName string `json:"file_name"`
			} `json:"files"`
		} `json:"attributes"`
	} `json:"data"`
}

func imdbNumeric(id string) string {
	s := strings.TrimPrefix(strings.TrimSpace(id), "tt")
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(n, 10)
	}
	return s
}

// searchQuery builds OpenSubtitles search params for a title + language.
func searchQuery(title *core.Title, lang string) url.Values {
	q := url.Values{}
	q.Set("languages", providerLanguages(lang, queryLang))
	q.Set("order_by", "download_count")
	q.Set("order_direction", "desc")
	switch title.Type {
	case core.TypeEpisode:
		showTMDB := title.ShowIDs.TMDB
		if showTMDB == 0 && title.Key.Kind() == core.KindEpisode {
			showTMDB = title.Key.TMDB() // episode keys encode the show's TMDB id
		}
		if title.ShowIDs.IMDB != "" {
			q.Set("parent_imdb_id", imdbNumeric(title.ShowIDs.IMDB))
		}
		if showTMDB != 0 {
			q.Set("parent_tmdb_id", strconv.FormatInt(showTMDB, 10))
		} else if title.IDs.TMDB != 0 {
			q.Set("tmdb_id", strconv.FormatInt(title.IDs.TMDB, 10))
		}
		season, episode := title.Season, title.Episode
		if season == 0 && title.Key.Kind() == core.KindEpisode {
			season, episode = title.Key.Season(), title.Key.Episode()
		}
		if season > 0 {
			q.Set("season_number", strconv.Itoa(season))
		}
		if episode > 0 {
			q.Set("episode_number", strconv.Itoa(episode))
		}
		q.Set("type", "episode")
	default:
		tmdb := title.IDs.TMDB
		if tmdb == 0 && title.Key.Kind() == core.KindMovie {
			tmdb = title.Key.TMDB()
		}
		if title.IDs.IMDB != "" {
			q.Set("imdb_id", imdbNumeric(title.IDs.IMDB))
		}
		if tmdb != 0 {
			q.Set("tmdb_id", strconv.FormatInt(tmdb, 10))
		}
		q.Set("type", "movie")
	}
	return q
}

// Search returns ranked candidates for a title and language.
func (s *Service) Search(ctx context.Context, title *core.Title, lang, releaseName string) ([]Candidate, error) {
	return s.SearchWithHash(ctx, title, lang, releaseName, "")
}

// SearchWithHash prefers exact cached-source matches; empty hash uses release ranking.
func (s *Service) SearchWithHash(ctx context.Context, title *core.Title, lang, releaseName, movieHash string) ([]Candidate, error) {
	cached, size := s.lookupVideoHash(title, releaseName)
	if cached != movieHash {
		size = 0
	}
	return s.searchWithHashAndSize(ctx, title, lang, releaseName, movieHash, size)
}

func (s *Service) searchWithHashAndSize(ctx context.Context, title *core.Title, lang, releaseName, movieHash string, videoSize int64) ([]Candidate, error) {
	if title == nil {
		return nil, fmt.Errorf("nil title")
	}
	// OpenSubtitles redirects unless parameters are sorted and lower-case;
	// url.Values.Encode sorts keys.
	q := searchQuery(title, lang)
	if movieHash != "" {
		if len(movieHash) != 16 {
			return nil, fmt.Errorf("invalid moviehash")
		}
		for _, c := range movieHash {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return nil, fmt.Errorf("invalid moviehash")
			}
		}
		q.Set("moviehash", movieHash)
		if videoSize > 0 {
			q.Set("moviebytesize", strconv.FormatInt(videoSize, 10))
		}
	}
	cacheKey := "opensubtitles:" + q.Encode() + "|" + providerLanguages(lang, func(l string) string { return l })
	s.mu.Lock()
	until, missed := s.negative[cacheKey]
	if missed && !s.now().Before(until) {
		delete(s.negative, cacheKey)
		missed = false
	}
	s.mu.Unlock()
	if missed {
		return nil, nil
	}
	u := s.base + "/subtitles?" + q.Encode()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		s.setHeaders(req, false)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opensubtitles search: %s: %s", resp.Status, truncate(string(body), 200))
	}
	var sr searchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, fmt.Errorf("opensubtitles search decode: %w", err)
	}
	var out []Candidate
	for _, d := range sr.Data {
		a := d.Attributes
		if len(a.Files) == 0 {
			continue
		}
		if lang != "" && !matchesSearchLanguages(lang, a.Language) {
			continue // the API matched a different language variant
		}
		out = append(out, Candidate{
			HashMatch: a.HashMatch, FileID: a.Files[0].FileID, FileName: a.Files[0].FileName, Language: a.Language,
			Release: a.Release, FPS: a.FPS, DownloadCount: a.DownloadCount, Ratings: a.Ratings,
			Uploader: a.Uploader.Name, UploaderRank: a.Uploader.Rank,
			HearingImp: a.HearingImp, AITranslated: a.AITranslated, MachineTranslated: a.Machine, Forced: a.ForeignOnly && !a.HearingImp,
		})
	}
	if len(out) == 0 {
		s.recordNegative(ctx, cacheKey)
	}
	Rank(out, releaseName)
	return out, nil
}

func (s *Service) negativeHit(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.negative[key]
	if ok && !s.now().Before(until) {
		delete(s.negative, key)
		return false
	}
	return ok
}

func (s *Service) recordNegative(ctx context.Context, cacheKey string) {
	s.recordNegativeFor(ctx, cacheKey, s.negTTL)
}

// recordNegativeFor is recordNegative with its own time to the next try.
func (s *Service) recordNegativeFor(ctx context.Context, cacheKey string, ttl time.Duration) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	now := s.now()
	for k, until := range s.negative {
		if !now.Before(until) {
			delete(s.negative, k)
		}
	}
	for len(s.negative) >= 4096 {
		var oldest string
		var expiry time.Time
		for k, until := range s.negative {
			if expiry.IsZero() || until.Before(expiry) {
				oldest, expiry = k, until
			}
		}
		delete(s.negative, oldest)
	}
	s.negative[cacheKey] = now.Add(ttl)
	s.mu.Unlock()
}

var tokenSplit = regexp.MustCompile(`[^a-z0-9]+`)

func tokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, p := range tokenSplit.Split(strings.ToLower(s), -1) {
		if len(p) > 1 {
			out[p] = true
		}
	}
	return out
}

// Rank scores candidates in place, best first. There is no file yet, so no
// moviehash: download count (log-scaled), trusted uploaders, ratings and
// release-name token overlap carry the signal; AI-translated and
// hearing-impaired tracks are penalised (HI only slightly — sometimes it is
// the only option).
func Rank(cands []Candidate, releaseName string) {
	want := tokens(releaseName)
	for i := range cands {
		c := &cands[i]
		score := math.Log10(float64(c.DownloadCount)+1) * 10
		score += c.Ratings // 0-10
		rank := strings.ToLower(c.UploaderRank)
		switch {
		case strings.Contains(rank, "trusted") || strings.Contains(rank, "platinum") || strings.Contains(rank, "administrator"):
			score += 15
		case strings.Contains(rank, "gold"):
			score += 10
		case strings.Contains(rank, "silver") || strings.Contains(rank, "vip"):
			score += 6
		case strings.Contains(rank, "bronze"):
			score += 3
		}
		if len(want) > 0 {
			have := tokens(c.Release + " " + c.FileName)
			hit := 0
			for w := range want {
				if have[w] {
					hit++
				}
			}
			score += 30 * float64(hit) / float64(len(want))
		}
		if c.Machine() {
			score -= 20
		}
		if c.HearingImp {
			score -= 2
		}
		if HasMojibake(c.FileName) || HasMojibake(c.Release) {
			score -= 8
		}
		if c.HashMatch {
			score += 1000
		}
		c.Score = score
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].Score != cands[j].Score {
			return cands[i].Score > cands[j].Score
		}
		return cands[i].FileID < cands[j].FileID
	})
}

func (s *Service) setHeaders(req *http.Request, withToken bool) {
	s.mu.Lock()
	key, tok := s.cfg.APIKey, s.token
	s.mu.Unlock()
	req.Header.Set("Api-Key", key)
	req.Header.Set("User-Agent", s.agent)
	req.Header.Set("Accept", "application/json")
	if withToken && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// login exchanges the optional account credentials for a download token
// (logged-in users get a larger daily download quota).
func (s *Service) login(ctx context.Context) error {
	s.mu.Lock()
	cfg, tok, generation := s.cfg, s.token, s.configGeneration
	s.mu.Unlock()
	if tok != "" || cfg.Username == "" {
		return nil
	}
	body, _ := json.Marshal(map[string]string{"username": cfg.Username, "password": cfg.Password})
	resp, err := s.send(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/login", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		s.setHeaders(req, false)
		req.Header.Set("Api-Key", cfg.APIKey)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("opensubtitles login: %s", resp.Status)
	}
	var lr struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &lr); err != nil || lr.Token == "" {
		return fmt.Errorf("opensubtitles login: no token")
	}
	s.mu.Lock()
	if s.configGeneration == generation {
		s.token = lr.Token
	}
	s.mu.Unlock()
	return nil
}

// requestLink asks /download for a temporary file link. A 401 with a cached
// login token drops the token and retries once (tokens expire).
func (s *Service) requestLink(ctx context.Context, c Candidate) (string, error) {
	s.mu.Lock()
	quota := s.quotaTill
	s.mu.Unlock()
	if s.now().Before(quota) {
		return "", &refusedError{err: ErrQuota, until: quota, unasked: true}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := s.login(ctx); err != nil {
			// Anonymous downloads may still work within the IP quota.
			s.log.Debug("opensubtitles login failed", "err", err)
		}
		body, _ := json.Marshal(map[string]any{"file_id": c.FileID, "sub_format": "srt"})
		resp, err := s.send(ctx, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/download", bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			s.setHeaders(req, true)
			req.Header.Set("Content-Type", "application/json")
			return req, nil
		})
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			s.mu.Lock()
			had := s.token != ""
			s.token = ""
			s.mu.Unlock()
			if had && automaticBudget(ctx) == nil {
				continue
			}
			return "", fmt.Errorf("opensubtitles download: %s", resp.Status)
		case resp.StatusCode == http.StatusNotAcceptable:
			// Quota exhausted; the body says when it resets.
			var qr struct {
				ResetTimeUTC time.Time `json:"reset_time_utc"`
			}
			_ = json.Unmarshal(b, &qr)
			till := qr.ResetTimeUTC
			if till.IsZero() || till.Before(s.now()) {
				till = s.now().Add(time.Hour)
			}
			s.mu.Lock()
			s.quotaTill = till
			s.mu.Unlock()
			if budget := automaticBudget(ctx); budget != nil {
				pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automaticStatusTimeout)
				pauseErr := budget.Pause(pauseCtx, till)
				cancel()
				if pauseErr != nil {
					return "", pauseErr
				}
			}
			s.log.Warn("opensubtitles download quota exhausted", "resets", till.UTC().Format(time.RFC3339))
			return "", &refusedError{err: ErrQuota, until: till}
		case resp.StatusCode != http.StatusOK:
			return "", refusedResponse(fmt.Errorf("opensubtitles download: %s: %s", resp.Status, truncate(string(b), 200)), resp, s.now())
		}
		var dr struct {
			Link      string `json:"link"`
			Remaining int    `json:"remaining"`
		}
		if err := json.Unmarshal(b, &dr); err != nil || dr.Link == "" {
			return "", fmt.Errorf("opensubtitles download: no link")
		}
		s.log.Debug("opensubtitles download link", "file", c.FileID, "remaining", dr.Remaining)
		return dr.Link, nil
	}
	return "", fmt.Errorf("opensubtitles download: unauthorized")
}

// download fetches the raw subtitle file bytes for a candidate.
// downloadSlot serializes provider downloads until their bodies have been read.
// Entries are released when the final waiter leaves, keeping host state bounded.
type downloadHostGate struct {
	slot chan struct{}
	refs int
}

var providerDownloadGates = struct {
	sync.Mutex
	hosts map[string]*downloadHostGate
}{hosts: make(map[string]*downloadHostGate)}

func acquireDownloadHost(ctx context.Context, host string) (func(), error) {
	providerDownloadGates.Lock()
	gate := providerDownloadGates.hosts[host]
	if gate == nil {
		gate = &downloadHostGate{slot: make(chan struct{}, 1)}
		providerDownloadGates.hosts[host] = gate
	}
	gate.refs++
	providerDownloadGates.Unlock()
	releaseRef := func() {
		providerDownloadGates.Lock()
		defer providerDownloadGates.Unlock()
		gate.refs--
		if gate.refs == 0 {
			delete(providerDownloadGates.hosts, host)
		}
	}
	select {
	case gate.slot <- struct{}{}:
		return func() { <-gate.slot; releaseRef() }, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func (s *Service) download(ctx context.Context, c Candidate) ([]byte, error) {
	if c.addonPlugin != "" {
		raw, err := s.fetchPluginSubtitle(ctx, c.addonPlugin, c.DownloadURL)
		if err != nil {
			return nil, err
		}
		return unzipSubtitleCandidate(raw, c)
	}
	if c.addonOrigin != "" {
		client := s.addonClient
		if client == nil {
			client = addonSubtitleClient
		}
		raw, err := fetchAddonSubtitle(ctx, client, c.addonOrigin, c.DownloadURL)
		if err != nil {
			return nil, err
		}
		return unzipSubtitleCandidate(raw, c)
	}
	if c.PluginID != "" {
		if parsed, err := url.Parse(c.DownloadURL); err == nil && parsed.Host != "" {
			release, err := acquireDownloadHost(ctx, strings.ToLower(parsed.Host))
			if err != nil {
				return nil, err
			}
			defer release()
		}
		s.mu.Lock()
		p := s.pluginProviders[c.PluginID]
		s.mu.Unlock()
		if p == nil {
			return nil, core.ErrNotFound
		}
		raw, err := p.Download(ctx, c)
		if err != nil {
			return nil, err
		}
		return unzipSubtitleCandidate(raw, c)
	}
	if c.ProviderID == config.SubtitleProviderSubDL {
		if parsed, err := url.Parse(c.DownloadURL); err == nil && parsed.Host != "" {
			release, err := acquireDownloadHost(ctx, strings.ToLower(parsed.Host))
			if err != nil {
				return nil, err
			}
			defer release()
		}
		return s.downloadSubDL(ctx, c)
	}
	if c.ProviderID == config.SubtitleProviderSubSource {
		if parsed, err := url.Parse(c.DownloadURL); err == nil && parsed.Host != "" {
			release, err := acquireDownloadHost(ctx, strings.ToLower(parsed.Host))
			if err != nil {
				return nil, err
			}
			defer release()
		}
		return s.downloadSubSource(ctx, c)
	}
	if c.ProviderID == config.SubtitleProviderNapisy24 || c.ProviderID == config.SubtitleProviderNapiProjekt {
		base, download := s.napisy24Base, s.downloadNapisy24
		if c.ProviderID == config.SubtitleProviderNapiProjekt {
			base, download = s.napiprojektBase, s.downloadNapiProjekt
		}
		if parsed, err := url.Parse(base); err == nil && parsed.Host != "" {
			release, err := acquireDownloadHost(ctx, strings.ToLower(parsed.Host))
			if err != nil {
				return nil, err
			}
			defer release()
		}
		return download(ctx, c)
	}
	link, err := s.requestLink(ctx, c)
	if err != nil {
		return nil, err
	}
	downloadURL, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	releaseHost, err := acquireDownloadHost(ctx, strings.ToLower(downloadURL.Host))
	if err != nil {
		return nil, err
	}
	defer releaseHost()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", s.agent)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subtitle file fetch: %s", resp.Status)
	}
	if len(raw) > maxSubtitleBytes {
		return nil, fmt.Errorf("subtitle download too large")
	}
	return unzipSubtitleCandidate(raw, c)
}

// maxSubtitleBytes bounds one subtitle entry/file; anything larger is an
// explicit error, never a silently truncated subtitle.
const maxSubtitleBytes = 16 << 20

// zipJunk reports macOS archive noise that must never be picked as the
// subtitle: __MACOSX/ resource forks, ._* AppleDouble files, .DS_Store
// and directory entries.
func zipJunk(f *zip.File) bool {
	if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
		return true
	}
	for _, seg := range strings.Split(f.Name, "/") {
		if seg == "__MACOSX" {
			return true
		}
	}
	base := path.Base(f.Name)
	return base == ".DS_Store" || strings.HasPrefix(base, "._")
}

// Aggregate budget for trying zip entries: a zip bomb must not cost
// dozens of seconds of decompression/parsing, so trying stops after
// maxZipTriedEntries entries or maxZipExpandedBytes expanded in total,
// whichever comes first.
const (
	maxZipExpandedBytes = 32 << 20
	maxZipTriedEntries  = 16
)

// zipEntryHints recognises only suffix labels, avoiding language codes in titles.
// Unlabelled entries inherit the provider's candidate metadata. Explicit labels
// conflicting with it are never returned under that metadata.
func zipEntryHints(name string, c Candidate) (languageRank, styleRank int, compatible bool) {
	base := strings.TrimSuffix(strings.ToLower(path.Base(name)), strings.ToLower(path.Ext(name)))
	parts := strings.FieldsFunc(base, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == ' ' || r == '[' || r == ']' || r == '(' || r == ')'
	})
	forced, sdh, normal := false, false, false
	// Recognise a bounded vocabulary at the end, in either language/style order.
	// "it" is intentionally omitted: it is a common title word.
	codes := map[string]string{"en": "en", "eng": "en", "fr": "fr", "fra": "fr", "fre": "fr", "es": "es", "spa": "es", "de": "de", "deu": "de", "ger": "de", "pt": "pt", "por": "pt", "pob": "pt-br", "ptbr": "pt-br", "ptpt": "pt-pt", "zh": "zh", "zho": "zh", "chi": "zh", "ja": "ja", "jpn": "ja", "ita": "it", "nl": "nl", "nld": "nl", "ru": "ru", "rus": "ru", "ko": "ko", "kor": "ko"}
	foundLanguage := false
	for len(parts) > 1 {
		last := parts[len(parts)-1]
		switch last {
		case "forced":
			forced = true
		case "sdh", "hi", "cc":
			sdh = true
		case "normal", "full":
			normal = true
		default:
			if foundLanguage {
				goto done
			}
			code, ok := codes[last]
			if len(parts) > 2 && (last == "br" || last == "pt" || last == "cn" || last == "tw") {
				prev := parts[len(parts)-2]
				if prev == "pt" || prev == "zh" {
					code, ok = prev+"-"+last, true
					parts = parts[:len(parts)-1]
				}
			}
			if !ok {
				goto done
			}
			tier := langtag.MatchTier(c.Language, code)
			if tier == 0 {
				return 0, 0, false
			}
			languageRank = tier
			foundLanguage = true
		}
		parts = parts[:len(parts)-1]
	}
done:
	if forced && !c.Forced || sdh && !c.HearingImp || normal && (c.Forced || c.HearingImp) || normal && (forced || sdh) {
		return 0, 0, false
	}
	if forced == c.Forced && sdh == c.HearingImp && (forced || sdh || normal) {
		styleRank = 1
	}

	return languageRank, styleRank, true
}

type subtitleEpisode struct {
	season, episode int
}

func subtitleEpisodeForTitle(title *core.Title) subtitleEpisode {
	if title.Episode > 0 && (title.Type == core.TypeEpisode || title.Key.Kind() == core.KindEpisode) {
		return subtitleEpisode{title.Season, title.Episode}
	}
	return subtitleEpisode{title.Key.Season(), title.Key.Episode()}
}

// zipEpisodeRank prefers a single matching episode over an explicit range
// that includes it. A conflicting marker rules out the entry.
func zipEpisodeRank(name string, target subtitleEpisode) int {
	if target.episode <= 0 {
		return 0
	}
	rank := 0
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.TrimSuffix(name, path.Ext(name))
	for _, part := range strings.Split(name, "/") {
		parsed := releaseparse.Parse(part)
		if len(parsed.Seasons) > 0 && !slices.Contains(parsed.Seasons, target.season) {
			return -1
		}
		if len(parsed.Episodes) == 0 || parsed.CourRelative {
			continue
		}
		if !slices.Contains(parsed.Episodes, target.episode) {
			return -1
		}
		if len(parsed.Episodes) == 1 {
			rank = 2
		} else {
			rank = max(rank, 1)
		}
	}
	return rank
}

type zipSubtitleRank struct {
	episode, language, style int
}

func (r zipSubtitleRank) compare(other zipSubtitleRank) int {
	return cmp.Or(cmp.Compare(r.episode, other.episode), cmp.Compare(r.language, other.language), cmp.Compare(r.style, other.style))
}

// unzipSubtitleCandidate chooses only entries compatible with known filename
// labels, preferring explicit episode, language and style matches before cue count.
// Expansion and parsing are bounded even when an entry is corrupt.
func unzipSubtitleCandidate(raw []byte, candidate Candidate) ([]byte, error) {
	lang := candidate.Language
	if len(raw) < 4 || raw[0] != 'P' || raw[1] != 'K' {
		return raw, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, err
	}
	type entry struct {
		f    *zip.File
		prio int // 0: srt/vtt, 1: ass/ssa
		rank zipSubtitleRank
	}
	var entries []entry
	for _, f := range zr.File {
		if zipJunk(f) {
			continue
		}
		prio := -1
		switch strings.ToLower(filepath.Ext(f.Name)) {
		case ".srt", ".vtt":
			prio = 0
		case ".ass", ".ssa":
			prio = 1
		}
		if prio >= 0 {
			lr, sr, ok := zipEntryHints(f.Name, candidate)
			if er := zipEpisodeRank(f.Name, candidate.archiveEpisode); ok && er >= 0 {
				entries = append(entries, entry{f: f, prio: prio, rank: zipSubtitleRank{er, lr, sr}})
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if order := entries[i].rank.compare(entries[j].rank); order != 0 {
			return order > 0
		}
		return entries[i].prio < entries[j].prio
	})
	type usable struct {
		data []byte
		cues int
		rank zipSubtitleRank
	}
	var best *usable
	var tooLarge, lastErr error
	expanded, tried := 0, 0
	budgetExhausted := false
	for _, e := range entries {
		if tried >= maxZipTriedEntries || expanded >= maxZipExpandedBytes {
			budgetExhausted = true
			break
		}
		tried++
		if e.f.UncompressedSize64 > maxSubtitleBytes {
			tooLarge = fmt.Errorf("zip subtitle %q too large: %d bytes exceeds %d byte limit", e.f.Name, e.f.UncompressedSize64, maxSubtitleBytes)
			continue
		}
		rc, err := e.f.Open()
		if err != nil {
			lastErr = err
			continue
		}
		remaining := maxZipExpandedBytes - expanded
		limit := min(maxSubtitleBytes+1, remaining)
		data, err := io.ReadAll(io.LimitReader(rc, int64(limit)))
		rc.Close()
		expanded += len(data)
		if len(data) == remaining {
			budgetExhausted = true
			break
		}
		if err != nil {
			lastErr = err
			continue
		}
		if len(data) > maxSubtitleBytes {
			tooLarge = fmt.Errorf("zip subtitle %q too large: exceeds %d byte limit", e.f.Name, maxSubtitleBytes)
			continue
		}
		srt, _, err := NormalizeLang(data, lang)
		if err != nil {
			lastErr = err
		} else if parsed, perr := ParseCues(srt); perr != nil {
			// Count parsed cues from the SRT NormalizeLang rendered
			// (it already dispatches ParseCues/ParseASS), never raw
			// "-->" occurrences: arrows inside dialogue text would
			// inflate the count and crown a stub over a full track.
			lastErr = perr
		} else if len(parsed) == 0 {
			lastErr = fmt.Errorf("zip subtitle %q has no cues", e.f.Name)
		} else if best == nil || e.rank.compare(best.rank) > 0 ||
			(e.rank == best.rank && len(parsed) > best.cues) {
			best = &usable{data, len(parsed), e.rank}
		}
		if expanded >= maxZipExpandedBytes {
			budgetExhausted = true
			break
		}
	}
	if best != nil {
		return best.data, nil
	}
	if budgetExhausted {
		err := fmt.Errorf("zip subtitle budget exhausted after %d entries tried, %d bytes expanded (limits %d entries, %d bytes)", tried, expanded, maxZipTriedEntries, maxZipExpandedBytes)
		if lastErr != nil {
			return nil, fmt.Errorf("%w: %w", err, lastErr)
		}
		return nil, err
	}
	if tooLarge != nil {
		return nil, tooLarge
	}
	return nil, fmt.Errorf("zip contains no usable .srt/.vtt/.ass/.ssa subtitle")
}

func cacheID(title *core.Title, lang string, fileID int64) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%d|%s|%d", int64(title.Key), lang, fileID)))
	return hex.EncodeToString(h[:10])
}

func (s *Service) cached(id, format string) bool {
	if s.dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.dir, id+"."+format))
	return err == nil
}

var rawHeaderFPSRe = regexp.MustCompile(`(?i)^(?:fps\s*[:=]?\s*)?(23[.,]976|23[.,]98|24[.,]0{1,3}|25[.,]0{1,3})$`)

func detectCueHeaderFPS(srt string) float64 {
	cues, err := ParseCues(srt)
	if err != nil || len(cues) == 0 || cues[0].Start > 2*time.Second {
		return 0
	}
	m := rawHeaderFPSRe.FindStringSubmatch(strings.TrimSpace(cues[0].Text))
	if len(m) != 2 {
		return 0
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
	if err != nil {
		return 0
	}
	return canonicalFPS(v)
}

// fetchAndCache downloads + normalises a candidate, single-flighted per id.
// Downloads count against the account's quota, so the work stays with the
// caller that started it.
func (s *Service) fetchAndCache(ctx context.Context, id string, c Candidate, key core.RatingKey) (string, error) {
	if s.dir != "" && s.cached(id, "srt") && s.cached(id, "vtt") {
		return id, nil
	}
	return s.flights.Do(ctx, id, func(ctx context.Context) (string, error) {
		raw, err := s.download(ctx, c)
		if err != nil {
			return "", err
		}
		srt, vtt, err := NormalizeLang(raw, c.Language)
		if err != nil {
			return "", err
		}
		if s.dir != "" {
			if err := os.MkdirAll(s.dir, 0o755); err != nil {
				return "", err
			}
			fps := c.FPS
			if fps == 0 {
				fps = detectCueHeaderFPS(srt)
			}
			metaMap := map[string]any{
				"titleKey":  key.String(),
				"fileId":    c.FileID,
				"language":  c.Language,
				"release":   c.Release,
				"fetchedAt": s.now().UTC(),
			}
			if c.FileName != "" {
				metaMap["fileName"] = c.FileName
			}
			if len(c.Releases) > 0 {
				metaMap["releases"] = c.Releases
			}
			if fps > 0 {
				metaMap["fps"] = fps
			}
			if c.HashMatch {
				metaMap["hashMatch"] = true
			}
			meta, _ := json.Marshal(metaMap)
			// .json first and .srt last: cached() checks srt+vtt, so a crash
			// mid-write never leaves a half-visible entry.
			for _, w := range []struct{ name, data string }{{id + ".json", string(meta)}, {id + ".vtt", vtt}, {id + ".srt", srt}} {
				if err := writeFileAtomic(filepath.Join(s.dir, w.name), []byte(w.data)); err != nil {
					return "", err
				}
			}
		}
		return id, nil
	})
}

// queryLang maps a normalised language to the code OpenSubtitles expects in
// the languages parameter (it splits Portuguese and Chinese by region).
func queryLang(l string) string {
	switch n := langtag.Normalize(l); n {
	case "nb":
		return "no"
	case "pt":
		return "pt-pt"
	case "zh":
		return "zh-cn"
	default:
		return n
	}
}

// MissingLanguages returns the user's preferred languages (in preference
// order) that no embedded subtitle track provides.
func MissingLanguages(user *core.User, embedded []core.StreamInfo) []string {
	return missingForPreferences(user, embedded, Preferences{})
}

// Embedded tracks cover a language only when their purpose matches the preference.
func missingForPreferences(user *core.User, embedded []core.StreamInfo, p Preferences) []string {
	if user == nil {
		return nil
	}
	var have []string
	for _, st := range embedded {
		if st.Type != "subtitle" {
			continue
		}
		effective := trackmatch.Describe(st)
		if selectionSatisfies(selection{Forced: effective.Partial, SDH: effective.SDH}, p) {
			for _, language := range effective.Languages {
				have = append(have, langtag.Normalize(language))
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, l := range user.SubtitleLanguages {
		n := langtag.Normalize(l)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		// Directional coverage (langtag.MatchTier): a regional embedded
		// track satisfies a generic want (tier 2), but a generic embedded
		// track does not satisfy a regional want (tier 1) — download it.
		covered := false
		for _, h := range have {
			if langtag.MatchTier(n, h) >= 2 {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, n)
		}
	}
	return out
}

// Preferences is the viewer's subtitle mode/style (trackprefs vocabulary)
// for automatic fetching. Empty means no preference: best-ranked wins.
type Preferences struct {
	Mode  string // off, forced-only, foreign-only, always
	Style string // normal, sdh, forced
}

func firstPrefs(prefs []Preferences) Preferences {
	if len(prefs) > 0 {
		return prefs[0]
	}
	return Preferences{}
}

// prefSig identifies the selection preferences stored for a subtitle.
func prefSig(p Preferences) string { return p.Mode + "/" + p.Style }

// selectionSatisfies reports whether a persisted selection may serve as
// the fast path for p: forced-only and style forced need a real forced
// track, style sdh needs an SDH track. Unconstrained prefs accept any.
func selectionSatisfies(sel selection, p Preferences) bool {
	if p.Mode == "forced-only" {
		return sel.Forced
	}
	switch p.Style {
	case "sdh":
		return sel.SDH
	case "forced":
		return sel.Forced
	case "normal":
		return !sel.Forced && !sel.SDH
	}
	return true
}

// Sidecars returns external subtitle streams already cached for the
// user's preferred languages missing from the embedded tracks. It never
// searches or downloads; a file is fetched only when the viewer picks
// one (DownloadOnDemand). It returns (nil, nil) when the service is
// disabled or nothing cached is missing.
func (s *Service) Sidecars(ctx context.Context, title *core.Title, user *core.User, embedded []core.StreamInfo, prefs ...Preferences) ([]core.StreamInfo, error) {
	return s.SidecarsForRelease(ctx, title, user, embedded, "", prefs...)
}

// selection is the persisted choice for one title+language+release+preference, so
// later playbacks skip the search and download entirely.
type selection struct {
	ProviderTitle  string    `json:"providerTitle,omitempty"`
	ID             string    `json:"id"`
	FileID         int64     `json:"fileId"`
	Language       string    `json:"language"`
	Release        string    `json:"release"`
	At             time.Time `json:"at"`
	LookupLanguage string    `json:"lookupLanguage,omitempty"`
	// Forced is set for a real forced track (foreign-parts-only, not HI).
	Forced bool `json:"forced,omitempty"`
	// SDH marks a hearing-impaired track; it is surfaced in the sidecar
	// title so trackprefs' sdh() detection can match it. Selections
	// persisted before this field existed load with SDH=false and keep
	// serving as non-SDH until re-downloaded — SDH is never invented
	// from a release name.
	SDH        bool   `json:"sdh,omitempty"`
	Preference string `json:"preference,omitempty"`
}

func (sel selection) languageOr(lookup string) string {
	if sel.Language != "" {
		return sel.Language
	}
	return lookup
}

// Older automatic indexes wrote the requested Portuguese or Chinese tag
// into Language. The downloaded file's metadata still has the provider tag.
func (s *Service) restoreProviderLanguage(sel selection, lookup string) selection {
	base, _, _ := strings.Cut(lookup, "-")
	if sel.LookupLanguage == "" && (base == "pt" || base == "zh") {
		actual := searchLanguage(s.loadSidecarMeta(sel.ID).Language)
		if langtag.MatchTier(lookup, actual) > 0 {
			sel.Language = actual
		}
	}
	return sel
}

func releaseSig(release string) string {
	toks := tokens(release)
	if len(toks) == 0 {
		return "any"
	}
	words := make([]string, 0, len(toks))
	for w := range toks {
		words = append(words, w)
	}
	sort.Strings(words)
	h := sha1.Sum([]byte(strings.Join(words, " ")))
	return hex.EncodeToString(h[:6])
}

func (s *Service) indexPath(title *core.Title, lang, release string, prefs ...Preferences) string {
	sig := releaseSig(release)
	if p := firstPrefs(prefs); p != (Preferences{}) {
		h := sha1.Sum([]byte(prefSig(p)))
		sig += "-" + hex.EncodeToString(h[:8])
	}
	return filepath.Join(s.dir, "index", fmt.Sprintf("%d.%s.%s.json", int64(title.Key), lang, sig))
}

func (s *Service) loadSelection(title *core.Title, lang, release string, prefs ...Preferences) (selection, bool) {
	if s.dir == "" {
		return selection{}, false
	}
	b, err := os.ReadFile(s.indexPath(title, lang, release, prefs...))
	if err != nil {
		return selection{}, false
	}
	var sel selection
	if json.Unmarshal(b, &sel) != nil || sel.ID == "" || !s.cached(sel.ID, "srt") || !s.cached(sel.ID, "vtt") {
		return selection{}, false
	}
	return s.restoreProviderLanguage(sel, lang), true
}

func writeFileAtomic(path string, data []byte) error {
	return atomicfile.Write(path, data, 0600)
}

func sidecarTitle(lang, release, provider string) string {
	if provider == "" {
		provider = "OpenSubtitles"
	}
	if release != "" {
		return fmt.Sprintf("%s (%s: %s)", strings.ToUpper(lang), provider, release)
	}
	return fmt.Sprintf("%s (%s)", strings.ToUpper(lang), provider)
}

func subtitleCacheRelease(release, hash string) string {
	if hash != "" {
		return release + " hash-" + hash
	}
	return release
}

// SidecarsForRelease is Sidecars with the chosen release's name, so a
// selection remembered for that release is the one listed. It does not
// contact OpenSubtitles.
func (s *Service) SidecarsForRelease(ctx context.Context, title *core.Title, user *core.User, embedded []core.StreamInfo, releaseName string, prefs ...Preferences) ([]core.StreamInfo, error) {
	if title == nil {
		return nil, fmt.Errorf("nil title")
	}
	if s == nil || !s.Enabled() {
		return nil, nil
	}
	return s.SidecarsWithHash(ctx, title, user, embedded, releaseName, "", prefs...)
}

// SidecarsWithHash uses an already-computed cached-source hash for exact release matching.
func (s *Service) SidecarsWithHash(ctx context.Context, title *core.Title, user *core.User, embedded []core.StreamInfo, releaseName, movieHash string, prefs ...Preferences) ([]core.StreamInfo, error) {
	if title == nil {
		return nil, fmt.Errorf("nil title")
	}
	return s.MergeReleaseSidecars(ctx, title, user, embedded, nil, releaseName, movieHash, firstPrefs(prefs))
}

// Open resolves a sidecar id (or a full ExternalURL) to its SRT content.
// It returns the reader and the format ("srt").
func (s *Service) Open(id string) (io.ReadCloser, string, error) {
	return s.OpenFormat(id, "srt")
}

// OpenFormat resolves a sidecar id in the requested format ("srt" or "vtt").
func (s *Service) OpenFormat(id, format string) (io.ReadCloser, string, error) {
	id = strings.TrimPrefix(id, URLPrefix)
	format = strings.ToLower(strings.TrimPrefix(format, "."))
	if format != "srt" && format != "vtt" {
		return nil, "", fmt.Errorf("unsupported subtitle format %q", format)
	}
	if id == "" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return nil, "", core.ErrNotFound
	}
	return s.OpenFormatFrom(id, format, "")
}

// OpenFormatFrom is OpenFormat applying a cached fit for this release/source
// (or the default cached fit when source is empty). A different explicit
// release without its own fit serves the original sidecar.
func (s *Service) OpenFormatFrom(id, format, source string) (io.ReadCloser, string, error) {
	return s.openFormatFrom(id, format, source, correctServeWait)
}

// OpenFormatAtStart applies any cached fit without waiting for an active
// correction. A player can request the selected sidecar before showing video.
func (s *Service) OpenFormatAtStart(id, format, source string) (io.ReadCloser, string, error) {
	return s.openFormatFrom(id, format, source, 0)
}

func (s *Service) openFormatFrom(id, format, source string, wait time.Duration) (io.ReadCloser, string, error) {
	id = strings.TrimPrefix(id, URLPrefix)
	format = strings.ToLower(strings.TrimPrefix(format, "."))
	if format != "srt" && format != "vtt" {
		return nil, "", fmt.Errorf("unsupported subtitle format %q", format)
	}
	if id == "" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return nil, "", core.ErrNotFound
	}
	if IsLocalSidecarID(id) {
		return openLocalSidecar(id, format)
	}
	if s.dir == "" {
		return nil, "", core.ErrNotFound
	}
	if strings.HasPrefix(id, addonSubtitlePrefix) {
		var err error
		id, err = s.cacheAddonSubtitle(id)
		if err != nil {
			return nil, "", err
		}
	}
	if !s.generatedSourceCurrent(id) {
		return nil, "", core.ErrNotFound
	}
	return s.openStoredFormat(id, format, source, wait)
}

func (s *Service) openStoredFormat(id, format, source string, wait time.Duration) (io.ReadCloser, string, error) {
	f, err := os.Open(filepath.Join(s.dir, id+"."+format))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", core.ErrNotFound
		}
		return nil, "", err
	}
	source = SourceKey(source)
	serveApplied := func(corr correction, appliedKey string) (io.ReadCloser, string, error) {
		if p := s.derivedCorrectionPath(id, appliedKey, format, corr); p != "" {
			if cf, cerr := os.Open(p); cerr == nil {
				if cached, actual, err := serveStoredSubtitle(cf, format); err == nil {
					f.Close()
					return cached, actual, nil
				}
			}
		}
		raw, err := io.ReadAll(io.LimitReader(f, 32<<20))
		f.Close()
		if err != nil {
			return nil, "", err
		}
		cues, err := ParseCues(string(raw))
		if err != nil {
			return io.NopCloser(strings.NewReader(string(raw))), format, nil
		}
		cues = applyCorrection(cues, corr)
		text := RenderSRT(cues)
		if format == "vtt" {
			text = RenderVTT(cues)
		}
		return io.NopCloser(strings.NewReader(text)), format, nil
	}
	if corr, appliedKey, ok := s.loadApplied(id, source); ok {
		return serveApplied(corr, appliedKey)
	}
	if wait == 0 {
		return serveStoredSubtitle(f, format)
	}
	waited := false
	if source != "" {
		waited = s.correctFlights.wait(id+"\x00"+source, wait)
	} else {
		waited = s.correctFlights.waitPrefix(id+"\x00", wait)
	}
	if waited {
		if corr, appliedKey, ok := s.loadApplied(id, source); ok {
			return serveApplied(corr, appliedKey)
		}
	}
	return serveStoredSubtitle(f, format)
}

// serveStoredSubtitle serves a cached normalised file as stored, unless
// it still carries markup its format must not be served with — WebVTT
// <c.…>/<v …>/<lang …> spans from files normalised before cue text was
// cleaned at parse time (#616). Those are parsed and re-rendered on
// read; the stored file is left untouched, so no migration is needed
// and a clean file is served byte for byte as written.
func serveStoredSubtitle(f *os.File, format string) (io.ReadCloser, string, error) {
	raw, err := io.ReadAll(io.LimitReader(f, 32<<20))
	if err != nil {
		f.Close()
		return nil, "", err
	}
	rewound := func() (io.ReadCloser, string, error) {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			return f, format, nil
		}
		f.Close()
		return io.NopCloser(strings.NewReader(string(raw))), format, nil
	}
	if len(raw) >= 32<<20 || !storedHasForeignTags(string(raw), format) {
		return rewound()
	}
	cues, err := ParseCues(string(raw))
	if err != nil {
		return rewound()
	}
	f.Close()
	text := RenderSRT(cues)
	if format == "vtt" {
		text = RenderVTT(cues)
	}
	return io.NopCloser(strings.NewReader(text)), format, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return textclip.Bytes(s, n) + "…"
	}
	return s
}
