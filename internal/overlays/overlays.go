// Package overlays creates truthful, versioned poster variants in pure Go.
// Quality badges require observed release facts; metadata estimates are never
// treated as evidence of 4K/HDR/Dolby Vision/Atmos availability.
package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	legacyPosterRendererVersion = "compositor-v7"
	studioPosterRendererVersion = "compositor-studio-v11"
	statusFrameRendererVersion  = "status-frame-v2"
)

func init() {
	store.Register("overlays", 3, "")
	store.RegisterDialect("overlays", 3, store.Postgres, store.PostgresCacheInvalidationSQL("overlays_settings", "invalidate:overlays-settings"))
	store.Register("overlays", 2, `CREATE TABLE IF NOT EXISTS plugin_poster_badges(plugin_id TEXT NOT NULL,set_key TEXT NOT NULL,title_key TEXT NOT NULL,labels_json TEXT NOT NULL,updated_at INTEGER NOT NULL,PRIMARY KEY(plugin_id,set_key,title_key));CREATE INDEX IF NOT EXISTS plugin_poster_badges_title_key ON plugin_poster_badges(title_key);`)
	store.Register("overlays", 1, `CREATE TABLE overlays_settings(id INTEGER PRIMARY KEY CHECK(id=1),value TEXT NOT NULL);CREATE TABLE overlays_artwork(item_key INTEGER PRIMARY KEY,value TEXT NOT NULL);`)
}

type Settings struct {
	landscapeTarget   bool
	containArtwork    bool          // verified owner artwork, resolved before composition
	CreditsLocal      bool          `json:"creditsLocal,omitempty"`
	StatusFrame       *StatusFrame  `json:"statusFrame,omitempty"`
	Enabled           bool          `json:"enabled"`
	EpisodeBadges     *bool         `json:"episodeBadges"`
	Status            bool          `json:"status"`
	Quality           bool          `json:"quality"`
	Ratings           bool          `json:"ratings"`
	RatingSources     []string      `json:"ratingSources"`
	RatingStyle       string        `json:"ratingStyle"`
	Details           bool          `json:"details"`
	Personalize       bool          `json:"personalize"`
	Localize          bool          `json:"localize"`
	Style             string        `json:"style"`
	Position          string        `json:"position"`
	Accent            string        `json:"accent"`
	Size              string        `json:"size"`
	HideDenominator   bool          `json:"hideDenominator"`
	HideDot           bool          `json:"hideDot"`
	DisabledBadgeSets []string      `json:"disabledBadgeSets,omitempty"`
	ArtworkMode       string        `json:"artworkMode,omitempty"`
	LogoSize          string        `json:"logoSize,omitempty"`
	Vignette          string        `json:"vignette,omitempty"`
	RatingLayout      string        `json:"ratingLayout,omitempty"`
	RatingPalette     string        `json:"ratingPalette,omitempty"`
	RibbonShape       string        `json:"ribbonShape,omitempty"`
	RibbonFinish      string        `json:"ribbonFinish,omitempty"`
	RibbonTrigger     string        `json:"ribbonTrigger,omitempty"`
	RibbonContent     string        `json:"ribbonContent,omitempty"`
	RibbonText        string        `json:"ribbonText,omitempty"`
	RibbonColor       string        `json:"ribbonColor,omitempty"`
	QualityStyle      string        `json:"qualityStyle,omitempty"`
	AgeRatingFormat   string        `json:"ageRatingFormat,omitempty"`
	AgeStyle          string        `json:"ageStyle,omitempty"`
	Landscape         bool          `json:"landscape,omitempty"`
	AgeRating         *bool         `json:"ageRating,omitempty"`
	Canvas            *CanvasDesign `json:"canvas,omitempty"`
	Layers            *DesignLayers `json:"layers,omitempty"`
	Rules             []StyleRule   `json:"rules,omitempty"`
	CustomPresets     []Preset      `json:"customPresets,omitempty"`

	RatingSourceFormat string `json:"ratingSourceFormat,omitempty"`
}

func (v Settings) BadgesOnEpisodes() bool { return v.EpisodeBadges == nil || *v.EpisodeBadges }

type Variant struct {
	Path     string   `json:"path"`
	Language string   `json:"language,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}
type Artwork struct {
	Posters        []Variant `json:"posters"`
	Stills         []Variant `json:"stills,omitempty"`
	PinnedStill    string    `json:"pinnedStill,omitempty"`
	Backdrops      []Variant `json:"backdrops"`
	PinnedPoster   string    `json:"pinnedPoster,omitempty"`
	PinnedBackdrop string    `json:"pinnedBackdrop,omitempty"`
}
type Facts struct {
	credits     *core.CreditsEvidence
	NewEpisode  bool
	NewSeason   bool
	Returning   bool
	LastChance  time.Time
	Width       int
	Height      int
	HDR         bool
	DolbyVision bool
	Atmos       bool
}
type ImageSource interface {
	Get(context.Context, string, int) ([]byte, string, error)
}
type posterSource interface {
	GetPoster(context.Context, *core.Title, string, int) ([]byte, string, error)
	PosterVersion() string
}

func (s *Service) CustomPostersEnabled() bool { return s.posterVersion() != "" }
func (s *Service) posterVersion() string {
	if p, ok := s.o.Images.(posterSource); ok {
		return p.PosterVersion()
	}
	return ""
}
func (s *Service) PosterGeneration() uint64 {
	if p, ok := s.o.Images.(interface{ PosterGeneration() uint64 }); ok {
		return p.PosterGeneration()
	}
	return 0
}

type Options struct {
	CreditsPage func(context.Context, []core.RatingKey) (map[core.RatingKey]core.CreditsEvidence, error)
	// CacheDir contains disposable generated variants only. Empty disables disk caching.
	CacheDir string
	// Zero selects automatic sizing; negative disables a tier.
	MemoryCacheBytes int64
	DiskCacheBytes   int64
	// BackgroundDisk indexes and writes on a worker owned by Service.Close.
	BackgroundDisk bool
	// RenderConcurrency bounds cold work (default half the usable CPUs, 2–16).
	RenderConcurrency         int
	PlaybackBusy              func() bool
	Images                    ImageSource
	Allowed                   func(context.Context, *core.User, *core.Title) bool
	Facts                     func(context.Context, *core.User, *core.Title) Facts
	FactsFor                  func(context.Context, *core.User, *core.Title, bool, bool) Facts
	ReleaseEvidence           func(context.Context, []core.Title) (map[core.RatingKey]bool, map[core.RatingKey]bool)
	PreparePage               func(context.Context, *core.User, []core.Title, bool, bool) context.Context
	PosterSources             func(context.Context) PosterSources
	OwnerPosterVersion        func(*core.Title) string
	OwnerPosterVersionContext func(context.Context, *core.Title) string
	OwnerArtworkVersion       func(context.Context, *core.Title, string) string
	OwnerArtwork              func(context.Context, *core.Title, string) ([]byte, string, error)
	MediuxAttribution         func(context.Context, *core.Title, string, []byte) *artwork.MediuxAttribution
	SkipTitleLayers           func(context.Context, *core.Title, string) bool
	CollectionSubject         func(context.Context, *core.User, core.RatingKey) (*core.Title, error)
	CatalogueRatings          func() bool
	CatalogRegion             func() string
	Ratings                   *ratings.Service
	Taste                     func(context.Context, *core.User) []string
	Now                       func() time.Time
	Variants                  func(context.Context, *core.Title, string) (Artwork, error)
	PickerVariants            func(context.Context, *core.Title, string) (Artwork, error)
	PluginBadges              func(context.Context) []PluginBadgeSet
}
type Service struct {
	settingsCache *clusterbus.Snapshot[*string]
	db            *sql.DB
	o             Options
	generated     *posterCache
	parsedFont    *opentype.Font
	fontErr       error
	sampleOnce    sync.Once
	sampleData    []byte
	sampleErr     error
}

func New(db *sql.DB, o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	f, err := opentype.Parse(gobold.TTF)
	return &Service{db: db, o: o, generated: newPosterCache(o), parsedFont: f, fontErr: err}
}

type previewSettingsKey struct{}

// CacheSettings enables process-wide settings reads for the running service.
func (s *Service) CacheSettings(bus clusterbus.Bus) func() {
	var ttl time.Duration
	if store.DialectOf(s.db) == store.Postgres {
		ttl = 5 * time.Second
	}
	s.settingsCache = clusterbus.NewSnapshot[*string](bus, "overlays-settings", ttl)
	return s.settingsCache.Close
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	if v, ok := ctx.Value(previewSettingsKey{}).(Settings); ok {
		return normalizeSettings(v), nil
	}
	if snap, ok := ctx.Value(settingsSnapshotKey{s}).(settingsSnapshot); ok {
		return snap.value, snap.err
	}
	var v Settings
	// Artwork for each listed item asks: read the row once per request.
	row, e := s.settingsCache.Read(ctx, func() (*string, error) {
		var raw string
		err := s.db.QueryRowContext(ctx, `SELECT value FROM overlays_settings WHERE id=1`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return &raw, err
	})
	if e != nil {
		return v, e
	}
	if row == nil {
		s.generated.observeStyle("")
		v.RatingSourceFormat = RatingSourceIcon
		v.AgeRatingFormat = AgeRatingBadge
		return normalizeSettings(v), nil
	}
	raw := *row
	e = json.Unmarshal([]byte(raw), &v)
	if e == nil {
		s.generated.observeStyle(creditsVisualStyle(v, raw))
	}
	return normalizeSettings(v), e
}

func (s *Service) resolvedSettings(ctx context.Context) (Settings, error) {
	cfg, err := s.Settings(ctx)
	if err != nil {
		return cfg, err
	}
	sc := ScopeFromContext(ctx)
	if sc.Library != "" || sc.Client != "" {
		cfg = ResolveSettings(cfg, sc.Library, sc.Client)
	}
	return cfg, nil
}

func (s *Service) SaveSettings(ctx context.Context, v Settings) error {
	v = normalizeSettings(v)
	if err := validateSettings(v); err != nil {
		return err
	}
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	_, e = s.db.ExecContext(ctx, `INSERT INTO overlays_settings(id,value) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET value=excluded.value`, string(raw))
	if e == nil {
		s.generated.observeStyle(creditsVisualStyle(v, string(raw)))
		if s.settingsCache != nil {
			s.settingsCache.Changed()
		}
	}
	return e
}

type artworkPageKey struct{}

func (s *Service) withArtworkOnly(ctx context.Context, keys []core.RatingKey) (context.Context, error) {
	if s == nil {
		return ctx, nil
	}
	if prev, ok := ctx.Value(artworkPageKey{}).(map[core.RatingKey]Artwork); ok {
		var missing []core.RatingKey
		seen := make(map[core.RatingKey]bool, len(keys))
		for _, k := range keys {
			if k == 0 || seen[k] {
				continue
			}
			seen[k] = true
			if _, have := prev[k]; !have {
				missing = append(missing, k)
			}
		}
		if len(missing) == 0 {
			return s.WithSettingsSnapshot(ctx), nil
		}
		ctx, batch, err := s.readArtworkPage(ctx, missing)
		if err != nil {
			return ctx, err
		}
		merged := make(map[core.RatingKey]Artwork, len(prev)+len(batch))
		for k, v := range prev {
			merged[k] = v
		}
		for k, v := range batch {
			merged[k] = v
		}
		return context.WithValue(ctx, artworkPageKey{}, merged), nil
	}
	ctx, batch, err := s.readArtworkPage(ctx, keys)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, artworkPageKey{}, batch), nil
}

func (s *Service) readArtworkPage(ctx context.Context, keys []core.RatingKey) (context.Context, map[core.RatingKey]Artwork, error) {
	ctx = s.WithSettingsSnapshot(ctx)
	batch, err := s.ArtworkMany(ctx, keys)
	return ctx, batch, err
}

// WithArtworkPage reads saved variants and active plugin badges for a grid once
// and keeps settings on the context so each tile does not query them again.
func (s *Service) WithArtworkPage(ctx context.Context, keys []core.RatingKey) (context.Context, error) {
	if s == nil {
		return ctx, nil
	}
	var err error
	ctx, err = s.withArtworkOnly(ctx, keys)
	if err != nil {
		return ctx, err
	}
	ctx = s.withPluginBadgesForKeys(ctx, keys)
	return ctx, nil
}

// WithTitlePage prepares settings, saved variants, cached ratings, viewer
// overlay facts, and active plugin badges once for a page of titles so per-tile
// versioning and selection perform no per-item database queries.
func (s *Service) WithTitlePage(ctx context.Context, viewer *core.User, titles []core.Title) (context.Context, error) {
	if s == nil {
		return ctx, nil
	}
	keys := make([]core.RatingKey, len(titles))
	for i := range titles {
		keys[i] = titles[i].Key
	}
	var err error
	ctx, err = s.withArtworkOnly(ctx, keys)
	if err != nil {
		return ctx, err
	}
	cfg, err := s.resolvedSettings(ctx)
	if err != nil || len(titles) == 0 {
		return ctx, nil
	}
	ctx = s.withCreditsPage(ctx, cfg, titles)
	if !cfg.Enabled {
		return ctx, nil
	}
	ctx = s.withFrameEvidence(ctx, titles)
	ctx = s.withPluginBadgesForTitles(ctx, cfg, titles)
	needRatings := cfg.Ratings || (cfg.Status && cfg.RibbonTrigger == RibbonTriggerTopRated)
	if needRatings && s.o.Ratings != nil {
		ctx = s.o.Ratings.WithPage(ctx, titles)
	}
	needQuality := cfg.Quality || (cfg.Status && cfg.RibbonTrigger == RibbonTriggerQuality)
	if (cfg.Status || needQuality) && s.o.PreparePage != nil {
		ctx = s.o.PreparePage(ctx, viewer, titles, cfg.Status, needQuality)
	}
	return ctx, nil
}

func (s *Service) ArtworkMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]Artwork, error) {
	out := make(map[core.RatingKey]Artwork, len(keys))
	// A title can appear on several shelves. Send each key to SQL once.
	numeric := make([]int64, 0, len(keys))
	for _, key := range keys {
		if _, seen := out[key]; seen {
			continue
		}
		out[key] = Artwork{}
		numeric = append(numeric, int64(key))
	}
	if s == nil || s.db == nil || len(keys) == 0 {
		return out, nil
	}
	data, err := json.Marshal(numeric)
	if err != nil {
		return nil, err
	}
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		source = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	query := `SELECT item_key, value FROM overlays_artwork WHERE item_key IN (` + source + `)`
	rows, err := s.db.QueryContext(ctx, query, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		var art Artwork
		if err := json.Unmarshal([]byte(raw), &art); err != nil {
			return nil, err
		}
		out[core.RatingKey(key)] = art
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) Artwork(ctx context.Context, key core.RatingKey) (Artwork, error) {
	if batch, ok := ctx.Value(artworkPageKey{}).(map[core.RatingKey]Artwork); ok {
		return batch[key], nil
	}
	var v Artwork
	if s == nil || s.db == nil {
		return v, nil
	}
	var raw string
	e := s.db.QueryRowContext(ctx, `SELECT value FROM overlays_artwork WHERE item_key=?`, key).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return v, nil
	}
	if e != nil {
		return v, e
	}
	e = json.Unmarshal([]byte(raw), &v)
	return v, e
}
func validVariantPath(path string) bool {
	if artwork.ValidPath(path) {
		return true
	}
	u, err := url.Parse(path)
	return err == nil && u.Scheme == "https" && (u.Host == "artworks.thetvdb.com" || u.Host == "assets.fanart.tv") &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && u.Path != ""
}

func fanartArtworkPath(path string) bool {
	return strings.HasPrefix(path, "https://assets.fanart.tv/")
}

// Fanart entries saved by the picker carry tags and language information
// for an explicit pin. They are separate from the ordered Fanart source.
func automaticSavedVariants(variants []Variant) []Variant {
	isFanart := func(v Variant) bool { return fanartArtworkPath(v.Path) }
	if !slices.ContainsFunc(variants, isFanart) {
		return variants
	}
	return slices.DeleteFunc(slices.Clone(variants), isFanart)
}

func (s *Service) SaveArtwork(ctx context.Context, key core.RatingKey, v Artwork) error {
	if len(v.Posters) > 50 || len(v.Backdrops) > 50 || len(v.Stills) > 50 {
		return errors.New("maximum 50 artwork variants")
	}
	for _, list := range [][]Variant{v.Posters, v.Backdrops, v.Stills} {
		for _, a := range list {
			if !validVariantPath(a.Path) || len(a.Tags) > 20 {
				return errors.New("invalid artwork variant")
			}
		}
	}
	for _, p := range []string{v.PinnedPoster, v.PinnedBackdrop, v.PinnedStill} {
		if p != "" && !validVariantPath(p) {
			return errors.New("invalid pinned artwork")
		}
	}
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	_, e = s.db.ExecContext(ctx, `INSERT INTO overlays_artwork(item_key,value) VALUES(?,?) ON CONFLICT(item_key) DO UPDATE SET value=excluded.value`, key, string(raw))
	return e
}
func choose(variants []Variant, pinned, fallback string, pref selection.Preference, taste []string) string {
	path, _ := selection.Pick(pref, variants, pinned, fallback, func(v Variant) (string, string, int) {
		score := 0
		for _, tag := range v.Tags {
			for _, want := range taste {
				if strings.EqualFold(tag, want) {
					score++
				}
			}
		}
		return v.Path, v.Language, score
	})
	return path
}

func isTextlessVariant(v Variant) bool {
	return v.Path != "" && strings.TrimSpace(v.Language) == ""
}

func hasVariantPath(variants []Variant, path string) bool {
	if path == "" {
		return false
	}
	for _, v := range variants {
		if v.Path == path {
			return true
		}
	}
	return false
}

// variantIsTextless reports whether path is explicitly confirmed textless
// (Language == "") in variants. An absent path or one with any non-empty
// language tag returns false so untagged/titled fallbacks never receive a
// duplicate clearlogo.
func variantIsTextless(variants []Variant, path string) bool {
	if path == "" {
		return false
	}
	foundTextless := false
	for _, v := range variants {
		if v.Path != path {
			continue
		}
		if strings.TrimSpace(v.Language) != "" {
			return false
		}
		foundTextless = true
	}
	return foundTextless
}

func chooseTextless(variants []Variant, taste []string) string {
	best := ""
	bestScore := -1
	for _, v := range variants {
		if !isTextlessVariant(v) {
			continue
		}
		score := 0
		for _, tag := range v.Tags {
			for _, want := range taste {
				if strings.EqualFold(tag, want) {
					score++
				}
			}
		}
		if score > bestScore {
			bestScore = score
			best = v.Path
		}
	}
	return best
}

type artworkTarget uint8

const (
	artworkTargetBoth artworkTarget = iota
	artworkTargetPoster
	artworkTargetLandscape
)

type resolvedArtwork struct {
	Poster           string
	FallbackPoster   string
	PosterPinned     bool
	Backdrop         string
	FallbackBackdrop string
	BackdropPinned   bool
	PosterTextless   bool
	BackdropTextless bool
}

func (s *Service) providerVariants(ctx context.Context, t *core.Title, lang string) (Artwork, error) {
	if s.o.Variants == nil || t == nil || artwork.IsCachedArtworkOnly(ctx) {
		return Artwork{}, core.ErrNotAvailable
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.o.Variants(bounded, t, lang)
}

func (s *Service) resolveArtwork(ctx context.Context, u *core.User, t *core.Title, cfg Settings, lang string, allowProviderVariants bool, target artworkTarget) resolvedArtwork {
	res := resolvedArtwork{
		Poster:           t.PosterPath,
		FallbackPoster:   t.PosterPath,
		Backdrop:         t.BackdropPath,
		FallbackBackdrop: t.BackdropPath,
	}
	v, e := s.Artwork(ctx, t.Key)
	if e != nil {
		return res
	}
	var taste []string
	if cfg.Personalize && s.o.Taste != nil {
		taste = s.o.Taste(ctx, u)
	}
	var pref selection.Preference
	if cfg.Localize {
		pref = selection.New(lang, t.Language)
	}
	posters, backdrops := automaticSavedVariants(v.Posters), automaticSavedVariants(v.Backdrops)
	chosenPoster := choose(posters, v.PinnedPoster, t.PosterPath, pref, taste)
	chosenBackdrop := choose(backdrops, v.PinnedBackdrop, t.BackdropPath, pref, taste)
	res.Poster = chosenPoster
	res.FallbackPoster = chosenPoster
	res.PosterPinned = v.PinnedPoster != ""
	res.Backdrop = chosenBackdrop
	res.FallbackBackdrop = chosenBackdrop
	res.BackdropPinned = v.PinnedBackdrop != ""

	wantsTextless := cfg.ArtworkMode == ArtworkModeTextlessOnly ||
		(cfg.ArtworkMode == ArtworkModeTextless && (t.LogoPath != "" || cfg.wantsStudioTitle(t)))
	if !wantsTextless || t.Type == core.TypeEpisode {
		return res
	}

	var (
		provLoaded bool
		provArt    Artwork
		provErr    error
	)
	loadProvider := func() (Artwork, error) {
		if !provLoaded {
			provLoaded = true
			provArt, provErr = s.providerVariants(ctx, t, lang)
			if provErr != nil && !errors.Is(provErr, core.ErrNotAvailable) && !errors.Is(provErr, core.ErrNotFound) && !errors.Is(provErr, core.ErrUnsupported) {
				kitimages.MarkNoStore(ctx)
			}
		}
		return provArt, provErr
	}

	resolvePoster := func() {
		if v.PinnedPoster != "" {
			if hasVariantPath(v.Posters, v.PinnedPoster) {
				res.PosterTextless = variantIsTextless(v.Posters, v.PinnedPoster)
				return
			}
			if allowProviderVariants {
				if pv, err := loadProvider(); err == nil {
					res.PosterTextless = variantIsTextless(pv.Posters, v.PinnedPoster)
				}
			}
			return
		}
		if textless := chooseTextless(posters, taste); textless != "" {
			res.Poster = textless
			res.PosterTextless = true
			return
		}
		if allowProviderVariants {
			if pv, err := loadProvider(); err == nil {
				if textless := chooseTextless(pv.Posters, taste); textless != "" {
					res.Poster = textless
					res.PosterTextless = true
				}
			}
		}
	}

	resolveBackdrop := func() {
		if v.PinnedBackdrop != "" {
			if hasVariantPath(v.Backdrops, v.PinnedBackdrop) {
				res.BackdropTextless = variantIsTextless(v.Backdrops, v.PinnedBackdrop)
				return
			}
			if allowProviderVariants {
				if pv, err := loadProvider(); err == nil {
					res.BackdropTextless = variantIsTextless(pv.Backdrops, v.PinnedBackdrop)
				}
			}
			return
		}
		if textless := chooseTextless(backdrops, taste); textless != "" {
			res.Backdrop = textless
			res.BackdropTextless = true
			return
		}
		if allowProviderVariants {
			if pv, err := loadProvider(); err == nil {
				if textless := chooseTextless(pv.Backdrops, taste); textless != "" {
					res.Backdrop = textless
					res.BackdropTextless = true
				}
			}
		}
	}

	switch target {
	case artworkTargetPoster:
		resolvePoster()
	case artworkTargetLandscape:
		resolveBackdrop()
		if res.Backdrop == "" {
			resolvePoster()
		}
	default:
		resolvePoster()
		resolveBackdrop()
	}
	return res
}

func (s *Service) OwnerArtworkVersion(ctx context.Context, title *core.Title, kind string) string {
	if title == nil {
		return ""
	}
	if s.o.OwnerArtworkVersion != nil {
		return s.o.OwnerArtworkVersion(ctx, title, kind)
	}
	if kind != "poster" {
		return ""
	}
	if s.o.OwnerPosterVersionContext != nil {
		return s.o.OwnerPosterVersionContext(ctx, title)
	}
	if s.o.OwnerPosterVersion != nil {
		return s.o.OwnerPosterVersion(title)
	}
	return ""
}

// usesExternalPosterOverride reports whether poster fetching will prefer an
// owner-uploaded poster or configured third-party poster source over TMDB, in
// which case the returned artwork is not guaranteed to be textless.
func (s *Service) usesExternalPosterOverride(ctx context.Context, t *core.Title) bool {
	if t == nil || (t.Type != core.TypeMovie && t.Type != core.TypeShow) {
		return false
	}
	owner := s.OwnerArtworkVersion(ctx, t, "poster") != ""
	if !s.CustomPostersEnabled() {
		return owner
	}
	if s.o.PosterSources == nil {
		return true
	}
	ps := s.o.PosterSources(ctx)
	if len(ps.Order) == 0 {
		return owner
	}

	configured := make(map[string]bool, len(ps.Sources))
	for _, src := range ps.Sources {
		if src.Configured {
			configured[src.ID] = true
		}
	}
	for _, id := range ps.Order {
		if id == "tmdb" {
			return false
		}
		if id == "owner" {
			if owner {
				return true
			}
			continue
		}
		if configured[id] {
			return true
		}
	}
	return false
}

func validClearlogo(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 20_000_000
}

// clearlogoPath names the picture of a title's logo. TMDB keeps some logos as
// SVG, which a poster can't be made from, and serves each one as PNG too.
func clearlogoPath(t *core.Title) string {
	if svg, ok := strings.CutSuffix(t.LogoPath, ".svg"); ok && strings.HasPrefix(svg, "/") {
		return svg + ".png"
	}
	return t.LogoPath
}

func (s *Service) loadClearlogo(ctx context.Context, t *core.Title) []byte {
	if t != nil && t.ManualArtwork&core.ManualLogo != 0 {
		if data, _, err := s.ownerArtwork(ctx, t, "logo"); err == nil && validClearlogo(data) {
			return data
		}
	}
	if t == nil || t.LogoPath == "" || t.Type == core.TypeEpisode {
		return nil
	}
	raw, _, err := s.metadataImage(ctx, t, clearlogoPath(t), 500)
	if err != nil || !validClearlogo(raw) {
		return nil
	}
	return raw
}

// Paths returns owner-approved variants, selected by language and actual tags.
func (s *Service) Paths(ctx context.Context, u *core.User, t *core.Title, lang string) (string, string) {
	poster, backdrop, _ := s.PathsWithBackdropPin(ctx, u, t, lang)
	return poster, backdrop
}

// PathsWithBackdropPin also tells landscape selectors whether the owner
// explicitly picked the backdrop.
func (s *Service) PathsWithBackdropPin(ctx context.Context, u *core.User, t *core.Title, lang string) (string, string, bool) {
	cfg, e := s.resolvedSettings(ctx)
	if e != nil || !cfg.Enabled {
		return t.PosterPath, t.BackdropPath, false
	}
	art := s.resolveArtwork(ctx, u, t, cfg, lang, false, artworkTargetBoth)
	return art.Poster, art.Backdrop, art.BackdropPinned
}
func (s *Service) Labels(ctx context.Context, u *core.User, t *core.Title) []string {
	report, err := s.Inspect(ctx, u, t)
	if err != nil {
		return nil
	}
	return report.Labels
}
func (s *Service) Version(ctx context.Context, u *core.User, t *core.Title, lang string) string {
	version, _ := s.VersionWithReleaseLabel(ctx, u, t, lang)
	return version
}

// VersionWithReleaseLabel shares the evaluated frame with row metadata.
func (s *Service) VersionWithReleaseLabel(ctx context.Context, u *core.User, t *core.Title, lang string) (string, string) {
	cfg, _ := s.resolvedSettings(ctx)
	ctx = context.WithValue(ctx, previewSettingsKey{}, cfg)
	p, b := s.Paths(ctx, u, t, lang)
	ownerStamp := s.OwnerArtworkVersion(ctx, t, studioArtworkKind(t, false))
	if t.Type == core.TypeEpisode && !cfg.BadgesOnEpisodes() {
		raw, _ := json.Marshal([]string{s.stillPath(ctx, t), b, clearlogoPath(t), ownerStamp})
		hash := sha256.Sum256(raw)
		return hex.EncodeToString(hash[:8]), ""
	}
	if t.Type == core.TypeEpisode {
		p = s.stillPath(ctx, t)
	} else if t.Type == core.TypeSeason && !cfg.Enabled {
		if pinned := s.PinnedChildArtworkPath(ctx, t); pinned != "" {
			p = pinned
		}
	}
	// Artwork grants identify the title before the image request negotiates
	// its viewer region. Keep the descriptor stable across those requests.
	versionCtx := ctx
	if cfg.usesRegionalAgeRating() {
		versionCtx = contentrating.WithViewerRegions(ctx, nil)
	}
	plan := s.presentation(versionCtx, u, t, cfg, lang)
	labels := plan.Labels
	// Viewer identity and unrelated catalogue updates do not change pixels.
	parts := []any{s.posterVersion(), p, b, clearlogoPath(t), labels, pixelStyle(cfg, len(labels) > 0), legacyPosterRendererVersion, studioPosterRendererVersion}
	if cfg.UsesStudioCompositor() {
		parts = append(parts, studioPixelStyle(cfg), plan.Elements)
		if cfg.StatusFrame.active() {
			parts = append(parts, cfg.StatusFrame, statusFrameRendererVersion)
		}
		if cfg.wantsNetworkArtwork(t, false) {
			parts = append(parts, t.PosterBrand)
		}
		if len(plan.Elements.ratingIcons) > 0 {
			parts = append(parts, plan.Elements.ratingIcons)
		}
	} else if len(plan.Elements.ratingIcons) > 0 {
		parts = append(parts, plan.legacyMarks())
	}
	if cfg.AgeRatingFormat == AgeRatingBadge && cfg.ShowAgeRating() {
		parts = append(parts, cfg.AgeRatingFormat, plan.Elements.certificationBadge, certificationArtworkVersion)
	}
	if cfg.usesRegionalAgeRating() && cfg.ShowAgeRating() {
		parts = append(parts, t.ContentRatings)
	}
	if gen := s.PosterGeneration(); gen > 0 {
		parts = append(parts, gen)
	}
	if ownerStamp != "" {
		parts = append(parts, ownerStamp)
	}
	raw, _ := json.Marshal(parts)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:8]), plan.releaseLabel
}

func (s *Service) metadataImage(ctx context.Context, t *core.Title, path string, width int) ([]byte, string, error) {
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		if t.Key.IsPluginKey() {
			if images, ok := s.o.Images.(interface {
				ReadPluginItemArtwork(context.Context, string, string) ([]byte, string, error)
			}); ok && t.ItemRef.Plugin() != "" {
				return images.ReadPluginItemArtwork(ctx, t.ItemRef.Plugin(), path)
			}
		}
		if images, ok := s.o.Images.(interface {
			GetUntrustedURL(context.Context, string) ([]byte, string, error)
		}); ok {
			return images.GetUntrustedURL(ctx, path)
		}
		return nil, "", core.ErrNotAvailable
	}
	return s.o.Images.Get(ctx, path, width)
}

func (s *Service) posterInput(ctx context.Context, t *core.Title, path string, width int) ([]byte, string, error) {
	// The catalog reader recognizes absolute TMDB URLs as well as bare
	// image paths while keeping projected plugin artwork on its own reader.
	if images, ok := s.o.Images.(interface {
		GetCatalogPoster(context.Context, *core.Title, string, string, int) ([]byte, string, error)
	}); ok && kitimages.HasPosterRenderSource(ctx) && !t.Key.IsPluginKey() {
		return images.GetCatalogPoster(ctx, t, path, "", width)
	}
	return s.metadataImage(ctx, t, path, width)
}

// Poster decodes bounded images and uses a bounded generated-image cache.
func (s *Service) Poster(ctx context.Context, u *core.User, t *core.Title, lang string) ([]byte, string, error) {
	return s.PosterSized(ctx, u, t, lang, 500)
}

func (s *Service) PosterSized(ctx context.Context, u *core.User, t *core.Title, lang string, width int) ([]byte, string, error) {
	width = min(max(500, width), 4000)
	if s.o.Images == nil {
		return nil, "", errors.New("artwork unavailable")
	}
	cfg, err := s.resolvedSettings(ctx)
	if err != nil {
		return nil, "", err
	}
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	if preview == nil && episodeBadgesOff(t, cfg) {
		if data, ct, err := s.ownerArtwork(ctx, t, "still"); err == nil {
			return data, ct, nil
		}
		return s.metadataImage(ctx, t, s.stillPath(ctx, t), width)
	}
	ctx = context.WithValue(ctx, previewSettingsKey{}, cfg)
	evalCfg := cfg
	if preview != nil && cfg.Canvas != nil {
		evalCfg.Enabled = true
	}
	wantStudio := preview != nil || (cfg.UsesStudioCompositor() && cfg.Enabled)
	sourceCtx, sourceWidth := ctx, width
	if t.Type != core.TypeEpisode && evalCfg.Enabled {
		sourceCtx = kitimages.WithPosterRenderSource(ctx)
		sourceWidth = kitimages.PortraitCanvasWidth(ctx, width)
	}

	var data, logoBytes []byte
	var ct string
	ownerKind := studioArtworkKind(t, false)
	var ownerSelected, posterIsTextless bool
	if source := s.orderedStudioPosterSource(t); source != nil {
		var result artwork.PosterImage
		result, logoBytes, err = s.orderedStudioPoster(sourceCtx, source, u, t, evalCfg, lang, sourceWidth, wantStudio)
		data, ct, ownerSelected = result.Data, result.ContentType, result.Source == "owner"
		posterIsTextless = result.Textless
	} else {
		logoHidden := evalCfg.ArtworkMode != ArtworkModeTextlessOnly && preview == nil && cfg.Canvas != nil && cfg.Canvas.isHidden("logo")
		extOverride := s.usesExternalPosterOverride(ctx, t)
		var art resolvedArtwork
		if evalCfg.Enabled {
			art = s.resolveArtwork(ctx, u, t, evalCfg, lang, !extOverride && !logoHidden, artworkTargetPoster)
		} else {
			art = resolvedArtwork{Poster: t.PosterPath, FallbackPoster: t.PosterPath}
			if t.Type == core.TypeSeason {
				art = s.resolveArtwork(ctx, u, t, evalCfg, lang, false, artworkTargetPoster)
			}
		}
		path := art.Poster
		posterIsTextless = art.PosterTextless && !extOverride && !logoHidden
		if logoHidden {
			path = art.FallbackPoster
		}
		if t.Type == core.TypeEpisode {
			path = s.stillPath(ctx, t)
			art.FallbackPoster = path
			posterIsTextless = false
		}

		if wantStudio && evalCfg.ArtworkMode == ArtworkModeTextless && posterIsTextless {
			logoBytes = s.loadClearlogo(ctx, t)
			if len(logoBytes) == 0 && !evalCfg.wantsStudioTitle(t) {
				path = art.FallbackPoster
				posterIsTextless = false
			}
		}

		if t.Type != core.TypeMovie && t.Type != core.TypeShow || t.Key.Kind() == core.KindCollection || t.Key.Kind() == core.KindSmart {
			data, ct, _ = s.ownerArtwork(ctx, t, ownerKind)
		}
		ownerSelected = len(data) > 0
		if ownerSelected {
			logoBytes = nil
			posterIsTextless = false
		} else if posterIsTextless && (evalCfg.ArtworkMode == ArtworkModeTextlessOnly || len(logoBytes) > 0 || evalCfg.wantsStudioTitle(t)) {
			data, ct, err = s.posterInput(sourceCtx, t, path, sourceWidth)
			if err != nil && art.FallbackPoster != "" && art.FallbackPoster != path {
				logoBytes = nil
				posterIsTextless = false
				path = art.FallbackPoster
				if p, ok := s.o.Images.(posterSource); ok {
					data, ct, err = p.GetPoster(sourceCtx, t, path, sourceWidth)
				} else {
					data, ct, err = s.posterInput(sourceCtx, t, path, sourceWidth)
				}
			}
		} else {
			logoBytes = nil
			if p, ok := s.o.Images.(posterSource); ok {
				data, ct, err = p.GetPoster(sourceCtx, t, path, sourceWidth)
			} else {
				data, ct, err = s.posterInput(sourceCtx, t, path, sourceWidth)
			}
		}
	}
	if err != nil {
		if preview == nil || ctx.Err() != nil {
			return nil, "", err
		}
		data, logoBytes = nil, nil
	}
	if ownerSelected {
		s.creditMediuxArtwork(ctx, preview, t, ownerKind, data)
		if s.skipTitleLayers(ctx, t, ownerKind) {
			cfg = withoutTitleLayers(cfg)
			logoBytes = nil
		}
	}
	var titleFallback string
	if wantStudio {
		cfg, titleFallback = studioTitleTreatment(cfg, t, posterIsTextless, len(logoBytes) != 0)
	}
	plan := s.presentation(ctx, u, t, cfg, lang)
	if wantStudio {
		plan.Elements.titleFallback = titleFallback
		plan.Elements.loadNetwork(ctx, s, t, cfg, preview != nil)
		if preview == nil && !plan.Elements.hasVisualContent(cfg, len(logoBytes) > 0) && len(plan.Labels) == 0 {
			return data, ct, nil
		}
		return s.compositeStudioSized(ctx, data, plan.Elements, plan.Labels, logoBytes, cfg, width)
	}
	if len(plan.Labels) == 0 {
		return data, ct, nil
	}
	return s.compositeSized(ctx, data, plan.Labels, cfg, width, plan.legacyMarks())
}

func (s *Service) compositeContext(ctx context.Context, data []byte, labels []string, settings Settings) ([]byte, string, error) {
	return s.compositeSized(ctx, data, labels, settings, 500, legacyRatingMarks{})
}

func (s *Service) compositeSized(ctx context.Context, data []byte, labels []string, settings Settings, width int, marks legacyRatingMarks) ([]byte, string, error) {
	width = kitimages.PortraitCanvasWidth(ctx, width)
	settings = normalizeSettings(settings)
	if err := validateSettings(settings); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if kitimages.NoStore(ctx) {
		result, err := s.generated.render(ctx, func(ctx context.Context) ([]byte, error) {
			return s.renderPoster(ctx, data, labels, settings, width, marks)
		})
		return result, "image/jpeg", err
	}
	// Hash incrementally; never duplicate the source image on a warm request.
	hash := sha256.New()
	_, _ = hash.Write(data)
	parts := []any{labels, pixelStyle(settings, len(labels) > 0), legacyPosterRendererVersion, width}
	if len(marks.Icons) > 0 || marks.Certification != nil {
		parts = append(parts, marks)
	}
	if marks.Certification != nil {
		parts = append(parts, certificationArtworkVersion)
	}
	_ = json.NewEncoder(hash).Encode(parts)
	key := hex.EncodeToString(hash.Sum(nil))
	result, err := s.generated.getVariant(ctx, s.generated.styledPosterKey(key), key, func(workCtx context.Context) ([]byte, error) {
		return s.renderPoster(workCtx, data, labels, settings, width, marks)
	})
	return result, "image/jpeg", err
}

func (s *Service) compositeStudioSized(ctx context.Context, data []byte, elements PosterElements, labels []string, logoBytes []byte, settings Settings, width int) ([]byte, string, error) {
	width = kitimages.PortraitCanvasWidth(ctx, width)
	settings = normalizeSettings(settings)
	if err := validateSettings(settings); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	mime := "image/jpeg"
	if settings.usesLandscapeLook() {
		mime = "image/png"
	}
	if preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview); preview != nil || kitimages.NoStore(ctx) {
		result, err := s.generated.render(ctx, func(ctx context.Context) ([]byte, error) {
			return s.renderStudioPoster(ctx, data, elements, labels, logoBytes, settings, width)
		})
		return result, mime, err
	}
	hash := sha256.New()
	_, _ = hash.Write(data)
	if len(logoBytes) > 0 {
		logoSum := sha256.Sum256(logoBytes)
		_, _ = hash.Write(logoSum[:])
	}
	parts := []any{elements, elements.titleFallback, labels, len(logoBytes) > 0, pixelStyle(settings, len(labels) > 0), studioPixelStyle(settings), studioPosterRendererVersion, width}
	if settings.usesLandscapeLook() {
		parts = append(parts, "landscape-look-v1")
		if settings.containArtwork {
			parts = append(parts, "contain-artwork")
		}
	}
	if elements.networkImage != nil {
		parts = append(parts, elements.networkDigest)
	}
	if elements.certificationBadge != "" {
		parts = append(parts, elements.certificationBadge, certificationArtworkVersion)
	}
	if len(elements.ratingIcons) > 0 {
		parts = append(parts, elements.ratingIcons)
	}
	if settings.StatusFrame.active() {
		parts = append(parts, settings.StatusFrame, statusFrameRendererVersion)
	}
	_ = json.NewEncoder(hash).Encode(parts)
	key := hex.EncodeToString(hash.Sum(nil))
	result, err := s.generated.getVariant(ctx, s.generated.styledPosterKey(key), key, func(workCtx context.Context) ([]byte, error) {
		return s.renderStudioPoster(workCtx, data, elements, labels, logoBytes, settings, width)
	})
	return result, mime, err
}

// Only visual inputs belong in a generated-image key. Localization, taste and
// evidence toggles have already resolved to source bytes and visible labels.
func pixelStyle(v Settings, hasLabels bool) [5]string {
	if !hasLabels {
		return [5]string{}
	}
	return [5]string{v.Style, v.Position, v.Accent, v.Size, fmt.Sprint(v.HideDot)}
}

func studioPixelStyle(v Settings) []any {
	style := []any{
		v.ArtworkMode,
		v.LogoSize,
		v.Vignette,
		v.RatingLayout,
		v.RatingPalette,
		v.RibbonShape,
		v.RibbonFinish,
		v.RibbonTrigger,
		v.RibbonContent,
		v.RibbonText,
		v.RibbonColor,
		v.QualityStyle,
		v.AgeRatingFormat,
		v.AgeStyle,
		v.Style,
		v.Position,
		v.Size,
		v.Accent,
		fmt.Sprint(v.HideDot, v.HideDenominator, v.ShowAgeRating()),
		fmt.Sprint(v.Landscape),
		v.Canvas,
	}
	// Only designs with exact layers carry them, so other posters keep their
	// cached versions.
	if v.Layers != nil {
		style = append(style, v.Layers, designLayersRendererVersion)
	}
	return style
}

func (s *Service) decodeAndScale(ctx context.Context, data []byte, width int) (*image.RGBA, error) {
	cfg, _, e := image.DecodeConfig(bytes.NewReader(data))
	if e != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
		return nil, errors.New("poster dimensions invalid")
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	src, e := s.generated.decodeSource(ctx, data)
	if e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	w := max(1, min(width, cfg.Width, 4000*cfg.Width/cfg.Height))
	h := max(1, min(cfg.Height*w/cfg.Width, 4000))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if src.Bounds().Dx() == w && src.Bounds().Dy() == h {
		draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Src)
	} else {
		scalePoster(dst, dst.Bounds(), src, src.Bounds(), draw.Src)
	}
	return dst, ctx.Err()
}

func (s *Service) renderPoster(ctx context.Context, data []byte, labels []string, settings Settings, width int, marks legacyRatingMarks) ([]byte, error) {
	dst, e := s.decodeAndScale(ctx, data, width)
	if e != nil {
		return nil, e
	}
	if e = s.paintBadgesWithRatingMarks(ctx, dst, labels, settings, marks); e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	return encodePosterJPEG(dst)
}

func (s *Service) renderStudioPoster(ctx context.Context, data []byte, elements PosterElements, labels []string, logoBytes []byte, settings Settings, width int) ([]byte, error) {
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	dst, e := s.decodeAndScale(ctx, data, width)
	if e != nil {
		if preview == nil || ctx.Err() != nil {
			return nil, e
		}
		// Keep the editor usable when the title artwork is missing or unreadable.
		height := width * 3 / 2
		if preview.landscape {
			height = width * 9 / 16
		}
		dst = image.NewRGBA(image.Rect(0, 0, width, height))
		draw.Draw(dst, dst.Bounds(), image.NewUniform(color.RGBA{R: 24, G: 28, B: 36, A: 255}), image.Point{}, draw.Src)
		logoBytes = nil
	}
	if settings.usesLandscapeLook() {
		// The landscape editor uses a consistent 16:9 stage even when
		// the selected source artwork has different proportions.
		b := dst.Bounds()
		w, h := b.Dx(), b.Dy()
		if goal := (w*9 + 8) / 16; h > goal+1 {
			h = max(1, goal)
		} else if goal := (h*16 + 4) / 9; w > goal+1 {
			w = max(1, goal)
		}
		frameBounds := image.Rect(0, 0, w, h)
		content := frameBounds
		contained := settings.containArtwork || preview != nil && preview.MediuxAttribution != nil
		if contained && settings.Layers != nil {
			content = frameBounds.Inset(settings.Layers.Border.inset(frameBounds))
		}
		if frameBounds != b || content != frameBounds {
			frame := image.NewRGBA(frameBounds)
			if contained {
				// Fit before adding the border so every edge remains visible
				// inside the editable overlay area.
				draw.Draw(frame, frameBounds, image.Black, image.Point{}, draw.Src)
				fitW, fitH := content.Dx(), content.Dy()
				if fitW*b.Dy() < fitH*b.Dx() {
					fitH = max(1, fitW*b.Dy()/b.Dx())
				} else {
					fitW = max(1, fitH*b.Dx()/b.Dy())
				}
				offset := content.Min.Add(image.Pt((content.Dx()-fitW)/2, (content.Dy()-fitH)/2))
				target := image.Rect(0, 0, fitW, fitH).Add(offset)
				scalePoster(frame, target, dst, b, draw.Over)
			} else {
				draw.Draw(frame, frameBounds, dst, image.Pt((b.Dx()-w)/2, (b.Dy()-h)/2), draw.Src)
			}
			dst = frame
		}
	}
	if e = s.paintStudio(ctx, dst, elements, labels, logoBytes, settings); e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	if settings.usesLandscapeLook() {
		var output bytes.Buffer
		err := png.Encode(&output, dst)
		return output.Bytes(), err
	}
	return encodePosterJPEG(dst)
}

// LandscapeCard renders a 16:9 backdrop card (falling back to the title poster
// when no backdrop is available) composited with the active studio overlay.
func (v Settings) usesLandscapeLook() bool {
	return v.landscapeTarget && v.Canvas != nil && v.Canvas.LandscapeLook != nil
}

func (s *Service) LandscapeCard(ctx context.Context, u *core.User, t *core.Title, lang string, width int) ([]byte, string, error) {
	width = min(max(640, width), 4000)
	if s.o.Images == nil {
		return nil, "", errors.New("artwork unavailable")
	}
	cfg, err := s.resolvedSettings(ctx)
	if err != nil {
		return nil, "", err
	}
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	cfg.landscapeTarget = true
	ctx = context.WithValue(ctx, previewSettingsKey{}, cfg)
	evalCfg := cfg
	if preview != nil && cfg.Canvas != nil {
		evalCfg.Enabled = true
	}
	logoHidden := evalCfg.ArtworkMode != ArtworkModeTextlessOnly && preview == nil && cfg.Canvas != nil && cfg.Canvas.isHidden("logo")
	var art resolvedArtwork
	if evalCfg.Enabled {
		art = s.resolveArtwork(ctx, u, t, evalCfg, lang, !logoHidden, artworkTargetLandscape)
	} else {
		art = resolvedArtwork{
			Poster:           t.PosterPath,
			FallbackPoster:   t.PosterPath,
			Backdrop:         t.BackdropPath,
			FallbackBackdrop: t.BackdropPath,
		}
	}
	path := art.Backdrop
	fallbackPath := art.FallbackBackdrop
	artworkIsTextless := art.BackdropTextless && !logoHidden
	if logoHidden && art.FallbackBackdrop != "" {
		path = art.FallbackBackdrop
	}
	if path == "" {
		path = art.Poster
		fallbackPath = art.FallbackPoster
		artworkIsTextless = art.PosterTextless && !logoHidden
		if logoHidden {
			path = art.FallbackPoster
		}
	}
	ownerKind := studioArtworkKind(t, true)
	if t.Type == core.TypeEpisode {
		path, fallbackPath = s.stillPath(ctx, t), t.StillPath
		artworkIsTextless = false
	}
	wantStudio := preview != nil || (cfg.UsesStudioCompositor() && cfg.Enabled)
	var logoBytes []byte
	data, ct, err := s.ownerArtwork(ctx, t, ownerKind)
	if err != nil && ownerKind == "backdrop" && art.Backdrop == "" {
		ownerKind = "poster"
		if source := s.orderedStudioPosterSource(t); source != nil {
			var result artwork.PosterImage
			result, logoBytes, err = s.orderedStudioPoster(ctx, source, u, t, evalCfg, lang, width, wantStudio)
			data, ct = result.Data, result.ContentType
			artworkIsTextless = result.Textless
			if result.Source != "owner" {
				ownerKind = ""
			}
		} else {
			data, ct, err = s.ownerArtwork(ctx, t, ownerKind)
		}
	}
	if path == "" && len(data) == 0 && preview == nil {
		return nil, "", core.ErrNotAvailable
	}

	if len(data) == 0 && wantStudio && evalCfg.ArtworkMode == ArtworkModeTextless && artworkIsTextless {
		logoBytes = s.loadClearlogo(ctx, t)
		if len(logoBytes) == 0 && fallbackPath != "" && !evalCfg.wantsStudioTitle(t) {
			path = fallbackPath
			artworkIsTextless = false
		}
	}

	if len(data) == 0 {
		data, ct, err = s.metadataImage(ctx, t, path, width)
	} else if ownerKind != "" {
		// Applied artwork must use the same fit in the editor and in clients.
		// Only the selected owner's original bytes can establish provenance.
		if preview != nil {
			s.creditMediuxArtwork(ctx, preview, t, ownerKind, data)
		} else if wantStudio && cfg.usesLandscapeLook() && s.o.MediuxAttribution != nil {
			cfg.containArtwork = s.o.MediuxAttribution(ctx, t, ownerKind, data) != nil
		}
		logoBytes = nil
		artworkIsTextless = false
		if s.skipTitleLayers(ctx, t, ownerKind) {
			cfg = withoutTitleLayers(cfg)
		}
	}
	if err != nil && artworkIsTextless && fallbackPath != "" && fallbackPath != path {
		logoBytes = nil
		artworkIsTextless = false
		path = fallbackPath
		data, ct, err = s.metadataImage(ctx, t, path, width)
	}
	if err != nil {
		if preview == nil || ctx.Err() != nil {
			return nil, "", err
		}
		data, logoBytes = nil, nil
	}
	if preview == nil && !cfg.Enabled {
		return data, ct, nil
	}
	var titleFallback string
	if wantStudio {
		cfg, titleFallback = studioTitleTreatment(cfg, t, artworkIsTextless, len(logoBytes) != 0)
	}
	plan := s.presentation(ctx, u, t, cfg, lang)
	if wantStudio {
		plan.Elements.titleFallback = titleFallback
		plan.Elements.loadNetwork(ctx, s, t, cfg, preview != nil)
		if preview == nil && !plan.Elements.hasVisualContent(cfg, len(logoBytes) > 0) && len(plan.Labels) == 0 {
			return data, ct, nil
		}
		return s.compositeStudioSized(ctx, data, plan.Elements, plan.Labels, logoBytes, cfg, width)
	}
	if len(plan.Labels) == 0 {
		return data, ct, nil
	}
	return s.compositeSized(ctx, data, plan.Labels, cfg, width, plan.legacyMarks())
}

func (s *Service) Backdrop(ctx context.Context, u *core.User, t *core.Title, lang string) ([]byte, string, error) {
	if s.o.Images == nil {
		return nil, "", errors.New("artwork unavailable")
	}
	_, path := s.Paths(ctx, u, t, lang)
	return s.metadataImage(ctx, t, path, 1280)
}

func (s *Service) Logo(ctx context.Context, t *core.Title) ([]byte, string, error) {
	if s.o.Images == nil {
		return nil, "", errors.New("artwork unavailable")
	}
	return s.metadataImage(ctx, t, clearlogoPath(t), 500)
}

func (s *Service) visible(ctx context.Context, u *core.User, t *core.Title) bool {
	if t == nil || t.Adult {
		return false
	}
	if u != nil {
		if contentrating.Exceeds(t.ContentRating, u.MaxContentRating) {
			return false
		}
		if len(u.AllowedLibraries) > 0 {
			section := core.LibraryMovies
			if t.Type != core.TypeMovie {
				section = core.LibraryShows
			}
			found := false
			for _, id := range u.AllowedLibraries {
				found = found || id == section
			}
			if !found {
				return false
			}
		}
	}
	return s.o.Allowed == nil || s.o.Allowed(ctx, u, t)
}
