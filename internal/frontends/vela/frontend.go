// Package vela presents the Vela v0 protocol through neutral host services.
package vela

import (
	"cmp"
	"context"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/requestlog"
	"github.com/braedonsaunders/ether/internal/frontend/kit/support"
	"github.com/braedonsaunders/ether/internal/frontend/kit/writequeue"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/webclient"
)

type object = map[string]any

type Frontend struct {
	QueuePlaybackReplays bool
	NewDiscSessions      func(context.Context) frontend.DiscMenuSessions
	// DiscMenusEnabled is checked dynamically so a settings change does not
	// require remounting the frontend.
	DiscMenusEnabled  func() bool
	DiscSources       DiscSourceBackend
	AttachedSubtitles AttachedSubtitleReader
	AssetsDir         string
	DB                *sql.DB
	ReplayKey         []byte
	Skins             *SkinStore
}

const DefaultPort = 8098

// DedicatedPort extracts a valid optional dedicated listener port (1..65535)
// from Vela settings, or returns 0 when Vela uses only Ether's main port.
func DedicatedPort(s map[string]any) int {
	if s == nil {
		return 0
	}
	switch v := s["port"].(type) {
	case float64:
		if v >= 1 && v <= 65535 && math.Trunc(v) == v {
			return int(v)
		}
	case int:
		if v >= 1 && v <= 65535 {
			return v
		}
	}
	return 0
}

// ServeOnMainPort reports whether Vela should continue serving /vela and
// /sessions/media on Ether's main (Plex) port. Defaults to true when omitted.
func ServeOnMainPort(s map[string]any) bool {
	if s == nil {
		return true
	}
	if v, ok := s["serveOnMainPort"].(bool); ok {
		return v
	}
	return true
}

func (Frontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{
		ID:          "vela",
		Name:        "Vela",
		Version:     "0",
		DefaultPort: DefaultPort,
		SettingsSchema: frontend.SettingsSchema{
			SignInHelp: true,
			Sections: []frontend.SettingsSection{
				{
					Key: "appearance",
					Fields: []frontend.SettingsField{
						{Key: "defaultSkinId", Kind: "string"},
						{Key: "force", Kind: "bool"},
						{Key: "appName", Kind: "string", Max: frontend.Int(MaxAppNameChars)},
						{Key: "wordmark", Kind: "wordmark"},
						{Key: "appIcon", Kind: "appIcon"},
					},
				},
				{
					Key: "signIn",
					Fields: []frontend.SettingsField{
						{Key: "passwordSignIn", Kind: "bool"},
						{Key: "plexSignIn", Kind: "bool"},
						{Key: "quickConnect", Kind: "bool"},
					},
				},
				{
					Key: "trailers",
					Fields: []frontend.SettingsField{
						{Key: "trailerPlayback", Kind: "string", Options: []string{trailerPlaybackServer, trailerPlaybackClient}},
					},
				},
				{
					Key: "liveTV",
					Fields: []frontend.SettingsField{
						{Key: "livePreview", Kind: "string", Options: []string{LivePreviewAuto, LivePreviewOnClick, LivePreviewOff}},
					},
				},
				{
					Key: "find",
					Fields: []frontend.SettingsField{
						{Key: "port", Kind: "port", Min: frontend.Int(1), Max: frontend.Int(65535)},
						{Key: "serveOnMainPort", Kind: "bool"},
						{Key: "serverName", Kind: "serverName"},
					},
				},
			},
		},
	}
}

const (
	LivePreviewAuto    = "auto"
	LivePreviewOnClick = "on-click"
	LivePreviewOff     = "off"
)

// ValidLivePreviewMode reports whether mode is a supported Vela Live TV
// preview setting value.
func ValidLivePreviewMode(mode string) bool {
	return mode == LivePreviewAuto || mode == LivePreviewOnClick || mode == LivePreviewOff
}

func livePreviewModeFromSettings(settings map[string]any) string {
	if mode, ok := settings["livePreview"].(string); ok && ValidLivePreviewMode(mode) {
		return mode
	}
	return LivePreviewAuto
}

const (
	trailerPlaybackServer = "server"
	trailerPlaybackClient = "clientWhenPossible"
)

func trailerPlaybackMode(settings map[string]any) string {
	if mode, ok := settings["trailerPlayback"].(string); ok && mode == trailerPlaybackClient {
		return trailerPlaybackClient
	}
	return trailerPlaybackServer
}

// ValidateSettings keeps the owner setting additive without accepting arbitrary config.
func (f Frontend) ValidateSettings(s frontend.Settings) error {
	for key, value := range s {
		switch key {
		case "defaultSkinId":
			id, ok := value.(string)
			if !ok || !ValidSkinID(id) {
				return errors.New("invalid Vela setting")
			}
			if f.Skins != nil && !IsBuiltinSkinID(id) && !f.Skins.HasInstalled(context.Background(), id) {
				return errors.New("unknown Vela skin")
			}
		case "force", "passwordSignIn", "plexSignIn", "quickConnect", "serveOnMainPort", "offerPlaylists", "offerFavorites", "offerCalendar", "featuredBanner":
			if _, ok := value.(bool); !ok {
				return errors.New("invalid Vela setting")
			}
		case "port":
			n, ok := value.(float64)
			if !ok || n < 1 || n > 65535 || math.Trunc(n) != n {
				return errors.New("invalid port")
			}
		case "appName":
			name, ok := value.(string)
			if !ok {
				return errors.New("invalid Vela setting")
			}
			trimmed := strings.TrimSpace(name)
			if utf8.RuneCountInString(trimmed) > MaxAppNameChars || hasControlRune(trimmed) {
				return errors.New("invalid Vela setting")
			}
		case "wordmark":
			if value == nil {
				continue
			}
			wm, ok := parseWordmarkSetting(value)
			if !ok {
				return errors.New("invalid Vela setting")
			}
			if err := validateWordmarkInDB(f.DB, wm); err != nil {
				return err
			}
		case "trailerPlayback":
			mode, ok := value.(string)
			if !ok || (mode != trailerPlaybackServer && mode != trailerPlaybackClient) {
				return errors.New("invalid Vela setting")
			}
		case "livePreview":
			mode, ok := value.(string)
			if !ok || !ValidLivePreviewMode(mode) {
				return errors.New("invalid Vela setting")
			}
		case "appIcon":
			if value == nil {
				continue
			}
			icon, ok := parseAppIconSetting(value)
			if !ok {
				return errors.New("invalid Vela setting")
			}
			if err := validateAppIconInDB(f.DB, icon); err != nil {
				return err
			}
		default:
			return errors.New("invalid Vela setting")
		}
	}
	if serveMain, ok := s["serveOnMainPort"].(bool); ok && !serveMain && DedicatedPort(s) == 0 {
		return errors.New("turning off /vela on the main port requires a dedicated port")
	}
	return nil
}

func (f Frontend) Mount(ctx context.Context, host frontend.Host) (frontend.Instance, error) {
	if host.Identity == nil || host.Experience == nil || host.Sessions == nil {
		return nil, errors.New("vela requires identity, experience and sessions")
	}
	ctx, cancel := context.WithCancel(ctx)
	i := &instance{host: host, ctx: ctx, cancel: cancel, mux: http.NewServeMux(), sessions: map[string]*playSession{}, replays: map[string]*replay{}, assets: f.AssetsDir, skins: f.Skins, attachedSubtitles: f.AttachedSubtitles}
	seal, err := encryption(f.ReplayKey)
	if err != nil {
		cancel()
		return nil, err
	}
	i.db = f.DB
	i.seal = seal
	if len(f.ReplayKey) > 0 {
		i.nonceKey = append([]byte(nil), f.ReplayKey...)
	}
	i.discSources = f.DiscSources
	i.discMenusEnabled = f.DiscMenusEnabled
	if f.NewDiscSessions != nil {
		i.discs = f.NewDiscSessions(ctx)
	}
	if host.NewPreparedDownloads != nil {
		i.prepared, err = host.NewPreparedDownloads(ctx)
		if err != nil {
			cancel()
			return nil, err
		}
	}
	if f.QueuePlaybackReplays && i.db != nil {
		i.initPlaybackReplayWrites()
	}
	i.routes()
	return i, nil
}

type replay struct {
	digest  string
	done    chan struct{}
	status  int
	header  http.Header
	body    []byte
	expires time.Time
}
type instance struct {
	detailBursts     frontend.DetailBurstTracker
	searchTurns      frontend.SearchTurnTable
	typeAhead        typeAheadState
	discs            frontend.DiscMenuSessions
	discMenusEnabled func() bool
	discSources      DiscSourceBackend
	appearanceMu     sync.Mutex
	appearanceCache  *appearanceEntry
	skins            *SkinStore
	brandingMu       sync.Mutex
	brandingBlobs    map[string]brandingBlob
	iconMu           sync.Mutex
	iconBlobs        map[string]webclient.VelaIconAsset
	bootstrapMu      sync.Mutex
	bootstraps       map[string]*bootstrapEntry
	db               *sql.DB
	seal             cipher.AEAD
	nonceMu          sync.Mutex
	nonceKey         []byte

	preferenceWrites [64]sync.Mutex

	eventsHeartbeat          time.Duration
	eventsWriteTimeout       time.Duration
	disconnectGrace          time.Duration
	liveHeartbeatCh          <-chan time.Time
	liveEventInterval        time.Duration
	trickplayPollInterval    time.Duration
	trickplayPublishInterval time.Duration

	host                 frontend.Host
	attachedSubtitles    AttachedSubtitleReader
	ctx                  context.Context
	cancel               context.CancelFunc
	mux                  *http.ServeMux
	registered           []frontend.Route
	assets               string
	mu                   sync.Mutex
	previewRates         map[int64]previewRate
	previewRequests      map[previewRequestKey]previewRequest
	themes               map[string]themeGrant
	sessions             map[string]*playSession
	stallsMu             sync.Mutex // taken with a session's own lock held
	stalls               map[stallKey][3]time.Time
	replayMu             sync.Mutex
	replaySwept          atomic.Int64
	replays              map[string]*replay
	publicReplays        map[string]*replay
	playbackReplayWrites *writequeue.Queue[string, playbackReplayWrite]
	plexSelMu            sync.Mutex
	plexSels             map[string]*plexSelection
	aiMu                 sync.Mutex
	aiJobs               map[string]*aiSearchJob
	aiActive             int
	warmMu               sync.Mutex
	warmClients          map[string]negotiatedClient
	warmPending          map[string]bool
	readMu               sync.Mutex
	readTickets          map[string]*readTicket
	downloads            downloadTickets
	prepared             frontend.PreparedDownloads
}

func (i *instance) cursorNonce(domain string, plain []byte) ([]byte, error) {
	i.nonceMu.Lock()
	if len(i.nonceKey) == 0 {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			i.nonceMu.Unlock()
			return nil, err
		}
		i.nonceKey = key
	}
	key := i.nonceKey
	i.nonceMu.Unlock()
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("vela-cursor-nonce\x00"))
	mac.Write([]byte(domain))
	mac.Write([]byte{0})
	mac.Write(plain)
	sum := mac.Sum(nil)
	return sum[:i.seal.NonceSize()], nil
}

// cursorExpiry gives every cursor issued in one two-minute bucket the same
// expiry, eight to ten minutes out. Live ETags carry the bucket, so a page
// answered 304 never holds a cursor that has already expired.
func cursorExpiry(now time.Time) int64 {
	return (now.Unix()/120)*120 + 600
}

func (i *instance) Handler() http.Handler {
	next := http.HandlerFunc(i.serve)
	if i.host.Support == nil {
		return next
	}
	observed := support.Wrap(i.host.Support, "vela", func(r *http.Request) (*frontend.Viewer, frontend.Device) {
		withIdentity := r.WithContext(i.identityContext(r))
		v, _, err := i.resolveViewer(withIdentity)
		if err != nil {
			return nil, frontend.Device{}
		}
		return v, requestDevice(r)
	}, func(path string) string { return frontend.DiagnosticPlaybackTrafficRoute("vela", path) }, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodOptions && strings.HasPrefix(r.URL.Path, "/vela/v0/") &&
			frontend.DiagnosticPlaybackTrafficRoute("vela", r.URL.Path) != "" {
			observed.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (Frontend) ReservedPaths() []string { return []string{"/vela", "/sessions/media"} }

func (i *instance) Listeners() []frontend.ListenerSpec {
	var settings frontend.Settings
	if i.host.Config != nil {
		settings = i.host.Config()
	}
	port := DedicatedPort(settings)
	var specs []frontend.ListenerSpec
	if port > 0 {
		specs = append(specs, frontend.ListenerSpec{Address: fmt.Sprintf(":%d", port)})
	}
	// Never leave Vela unreachable on both ports: only disable /vela on the
	// main (Plex) port when a dedicated listener port is configured.
	shared := frontend.SharedListenerSpecs(Frontend{}.ReservedPaths())
	for idx := range shared {
		shared[idx].Shared = port == 0 || ServeOnMainPort(settings)
		shared[idx].SharedOnDedicated = true
	}
	return append(specs, shared...)
}

func (i *instance) MatchesDedicatedSharedRoute(path string) bool {
	rest, media := strings.CutPrefix(path, "/sessions/media/")
	if !media {
		return path == "/vela" || strings.HasPrefix(path, "/vela/")
	}
	id, tail, ok := strings.Cut(rest, "/")
	if !ok || id == "" {
		return false
	}
	// Disc menu streams have their own route and session store.
	if _, disc := discMediaGrant(tail); disc {
		return i.discs != nil && i.discs.HasSession(id)
	}
	// Choose by session identity before checking the grant or profile. A
	// denied request for a Vela session stays with the Vela handler.
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.sessions[id] != nil
}

func (*instance) Discovery() []frontend.Announcer { return nil }
func (i *instance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "0", Conformance: "unverified", WebPlayerReady: webclient.VelaReady(i.assets)}
}
func (i *instance) Close(ctx context.Context) error {
	if i.cancel != nil {
		i.cancel()
	}
	i.mu.Lock()
	for _, s := range i.sessions {
		s.mu.Lock()
		s.clearDisconnectTimerLocked()
		s.mu.Unlock()
	}
	i.mu.Unlock()
	if i.discs != nil {
		i.discs.Close()
	}
	i.closeReadTickets()
	i.downloads.close()
	if i.prepared != nil {
		i.prepared.Close()
	}
	if i.playbackReplayWrites != nil {
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return i.playbackReplayWrites.Close(drain)
	}
	return nil
}
func hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func problem(w http.ResponseWriter, status int, class, code string) {
	problemMessage(w, status, class, code, strings.ReplaceAll(code, "_", " "))
}
func problemMessage(w http.ResponseWriter, status int, class, code, message string) {
	send(w, status, object{"error": object{"class": class, "code": code, "message": message, "retry": object{"allowed": false}}})
}
func fail(w http.ResponseWriter, err error, requests ...*http.Request) {
	failWithPolicy(w, nil, nil, err, requests...)
}

func (i *instance) failFor(w http.ResponseWriter, v *frontend.Viewer, err error, requests ...*http.Request) {
	var policy any
	if i != nil {
		policy = i.host.ViewerPolicy
	}
	failWithPolicy(w, policy, v, err, requests...)
}

const (
	preparationPendingCode   = "preparation_pending"
	preparationRetryAttempts = 45
	// Preserve the previous overall budget: 45 polls at 750 ms plus a
	// one-second client delay take about as long as 105 immediate polls.
	playbackPreparationRetryAttempts = 105
)

func failWithPolicy(w http.ResponseWriter, policy any, viewer *frontend.Viewer, err error, requests ...*http.Request) {
	if code := frontend.LivePINCode(err); code != "" {
		problemMessage(w, http.StatusForbidden, "access", code, err.Error())
		return
	}
	if len(requests) > 0 && requests[0] != nil && frontend.SearchWasSuperseded(requests[0].Context()) {
		// The device's next keystroke replaced this search: an empty,
		// final answer, never an error a client might retry.
		var b searchRequest
		_ = body(requests[0], &b)
		send(w, http.StatusOK, object{"query": b.Query, "generation": b.Generation, "items": []object{}, "continuation": frontend.ContinuationExhausted, "match": string(frontend.SearchMatchNone), "state": "complete", "retry": object{"allowed": false}})
		return
	}
	var acceptLanguage string
	if len(requests) > 0 && requests[0] != nil {
		acceptLanguage = requestDevice(requests[0]).Language
	}
	if msg := frontend.PlaybackWithoutConversionMessage(err, acceptLanguage); msg != "" {
		send(w, http.StatusUnprocessableEntity, object{"error": object{"class": "playback", "code": "no_compatible_path", "message": msg, "rejectedPaths": []frontend.RejectedPlaybackPath{}, "retry": object{"allowed": false}}})
		return
	}
	if code, status, msg := frontend.PlaybackSourceProblem(err, acceptLanguage); msg != "" {
		if code == "not_available" {
			status = http.StatusConflict
		}
		class := "source"
		if status == http.StatusTooManyRequests {
			class = "capacity"
		}
		problem := object{"class": class, "code": code, "message": msg, "retry": object{"allowed": false}}
		if errors.Is(err, frontend.ErrPlaybackSourceTimeout) {
			// Only time ran out; nothing is known against the copies.
			problem["retry"] = object{"allowed": true, "afterSeconds": 1, "maxAttempts": 2}
			w.Header().Set("Retry-After", "1")
		}
		if code == frontend.PlaybackCapacityCode {
			status = http.StatusServiceUnavailable
			problem["code"] = "playback_capacity"
			problem["retry"] = object{"allowed": true, "afterSeconds": 5}
			w.Header().Set("Retry-After", "5")
		}
		send(w, status, object{"error": problem})
		return
	}
	pending := err
	if errors.Is(err, context.DeadlineExceeded) {
		pending = frontend.ErrPrepareSlow
	}
	if code, msg, seconds := frontend.PlaybackPending(pending, acceptLanguage); seconds > 0 {
		// Preparation still running is a source wait, not a full server.
		attempts := preparationRetryAttempts
		if code != preparationPendingCode {
			// A source search or a download service's queue is a wait, not
			// a failure: poll at most every 30 s for up to about 20 minutes.
			seconds, attempts = min(seconds, 30), 40
		}
		frontend.SetPlaybackRetry(w, code, seconds)
		if code == preparationPendingCode && len(requests) > 0 && requests[0] != nil && requests[0].Pattern == "POST /vela/v0/playback" {
			w.Header().Del("Retry-After")
			seconds, attempts = 0, playbackPreparationRetryAttempts
		}
		send(w, http.StatusServiceUnavailable, object{"error": object{"class": "source", "code": code, "message": msg, "retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": attempts}}})
		return
	}
	var capErr *frontend.ProviderConnectionCapError
	if errors.As(err, &capErr) {
		sendProviderConnectionCap(w, acceptLanguage)
		return
	}
	var bedtime *frontend.ErrBedtime
	if errors.As(err, &bedtime) {
		send(w, http.StatusForbidden, object{"error": object{"class": "policy", "code": bedtime.Code(), "message": bedtime.Error(), "nextAllowedAt": bedtime.NextAllowedAt.UTC().Format(time.RFC3339), "retry": object{"allowed": false}}})
		return
	}

	var ineligible *frontend.VersionIneligibleError
	var incompatible *frontend.NoCompatiblePathError
	var reqLang *frontend.RequiredAudioLanguageError
	var changed *bootstrapChangedError
	switch {
	case errors.As(err, &ineligible):
		send(w, http.StatusConflict, object{"error": object{"class": "source", "code": "version_unavailable", "reason": ineligible.Code, "retry": object{"allowed": false}}})
	case errors.As(err, &incompatible):
		message := "no compatible playback path"
		if errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
			message = frontend.VideoTranscodingOffMessage(policy, viewer)
		} else if errors.As(err, &reqLang) {
			message = reqLang.Error()
		}
		send(w, 422, object{"error": object{"class": "playback", "code": "no_compatible_path", "message": message, "rejectedPaths": incompatible.RejectedPaths, "retry": object{"allowed": false}}})
	case errors.Is(err, frontend.ErrVideoTranscodingDisabled):
		send(w, 422, object{"error": object{"class": "playback", "code": "no_compatible_path", "message": frontend.VideoTranscodingOffMessage(policy, viewer), "rejectedPaths": []frontend.RejectedPlaybackPath{{Path: "video", Reasons: []string{frontend.ErrVideoTranscodingDisabled.Error()}}}, "retry": object{"allowed": false}}})
	case errors.As(err, &reqLang):
		send(w, http.StatusUnprocessableEntity, object{"error": object{"class": "source", "code": "required_audio_language", "message": reqLang.Error(), "retry": object{"allowed": false}}})
	case errors.As(err, &changed):
		w.Header().Set("Retry-After", "1")
		send(w, 409, object{"error": object{"class": "conflict", "code": "bootstrap_changed", "message": "home changed while loading", "retry": object{"allowed": true, "afterSeconds": 1, "maxAttempts": 3}}})
	case errors.Is(err, frontend.ErrPolicyUnconfirmed):
		problem(w, 403, "policy", "policy_unconfirmed")
	case errors.Is(err, frontend.ErrTrackNotFound):
		problem(w, 422, "playback", "track_not_found")
	case errors.Is(err, frontend.ErrDownloadNeedsTranscode), errors.Is(err, frontend.ErrSubtitleAuthoringUnavailable), errors.Is(err, frontend.ErrSubtitleFontsUnavailable):
		problem(w, 422, "playback", "unsupported_conversion")
	case errors.Is(err, frontend.ErrArchiveUnstreamable):
		logFailure(err, requests...)
		send(w, http.StatusUnprocessableEntity, object{"error": object{"class": "source", "code": "archive_unstreamable", "message": frontend.ErrArchiveUnstreamable.Error(), "retry": object{"allowed": false}}})
	case errors.Is(err, frontend.ErrInvalidMultiview):
		problem(w, 400, "request", "invalid_multiview")
	case errors.Is(err, frontend.ErrInvalidPreferences), errors.Is(err, frontend.ErrBadPlaylist), errors.Is(err, frontend.ErrPeopleQuery), errors.Is(err, frontend.ErrImageBatchLimit):
		problem(w, 400, "request", "invalid_request")
	case errors.Is(err, frontend.ErrPreferencesLimit), errors.Is(err, frontend.ErrDownloadBudget):
		problem(w, 429, "capacity", "resource_capacity")
	case errors.Is(err, frontend.ErrQuickConnectPending):
		w.Header().Set("Retry-After", "2")
		send(w, 409, object{"error": object{"class": "conflict", "code": "authorization_pending", "message": "authorization pending", "retry": object{"allowed": true, "afterSeconds": 2, "maxAttempts": 3}}})
	case errors.Is(err, frontend.ErrIdentityUnavailable):
		problem(w, 403, "policy", "identity_unavailable")
	case errors.Is(err, context.Canceled):
		problem(w, 408, "request", "request_canceled")
	case errors.Is(err, frontend.ErrJobsBusy):
		seconds := frontend.JobsBusyRetrySeconds(err, 5)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		w.Header().Set("X-Ether-Media-Error", "jobs_busy")
		send(w, http.StatusServiceUnavailable, object{"error": object{"class": "capacity", "code": "jobs_busy", "message": frontend.JobsBusyMessage(err), "retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": 3}}})
	case errors.Is(err, frontend.ErrDownloadLimit), errors.Is(err, frontend.ErrDownloadPaused):
		problemMessage(w, 503, "capacity", frontend.PlaybackCapacityCode, frontend.PlaybackUnavailableMessage(acceptLanguage))
	case errors.Is(err, frontend.ErrDebridAuth):
		problemMessage(w, 502, "source", "playback_unavailable", frontend.PlaybackUnavailableMessage(acceptLanguage))
	case errors.Is(err, frontend.ErrDownloadRefused), errors.Is(err, frontend.ErrNotCached), errors.Is(err, frontend.ErrReleaseRejected), errors.Is(err, frontend.ErrArticleCorrupt), errors.Is(err, frontend.ErrArticleMissing):
		problemMessage(w, 502, "source", "playback_unavailable", frontend.PlaybackUnavailableMessage(acceptLanguage))
	case errors.Is(err, frontend.ErrReceiptCapacity):
		var capacity *frontend.ReceiptCapacityError
		seconds := 1
		if errors.As(err, &capacity) {
			seconds = max(1, int((capacity.RetryAfter+time.Second-1)/time.Second))
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		send(w, 429, object{"error": object{"class": "capacity", "code": "receipt_capacity", "message": "receipt capacity", "retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": 3}}})
	case errors.Is(err, frontend.ErrTrackSourceUnavailable):
		w.Header().Set("Retry-After", "2")
		send(w, 502, object{"error": object{"class": "source", "code": "track_source_unavailable", "message": "track source unavailable", "retry": object{"allowed": true, "afterSeconds": 2, "maxAttempts": 3}}})
	case errors.Is(err, frontend.ErrInteractionReceipt):
		problem(w, 400, "request", "invalid_receipt")
	case errors.Is(err, frontend.ErrSourceChanged):
		problem(w, 409, "conflict", "source_changed")
	case errors.Is(err, frontend.ErrSeekUnavailable):
		problem(w, 409, "playback", "seek_unavailable")
	case errors.Is(err, frontend.ErrRowViewStale), errors.Is(err, frontend.ErrLiveGuideStale):
		problem(w, 409, "conflict", "cursor_expired")
	case errors.Is(err, frontend.ErrTooManyTranscodes), errors.Is(err, frontend.ErrTranscodeCapacity), errors.Is(err, frontend.ErrStreamLimit), errors.Is(err, frontend.ErrSessionBusy):
		var delay time.Duration
		var busy *frontend.SessionBusyError
		var encoder *frontend.TranscodeCapacityError
		if errors.As(err, &busy) {
			delay = busy.RetryAfter
		}
		if errors.As(err, &encoder) {
			delay = encoder.RetryAfter
		}
		message := frontend.VideoEncoderCapacityMessage(err, acceptLanguage)
		if message == "" {
			message = frontend.PlaybackUnavailableMessage(acceptLanguage)
		} else if delay == 0 {
			delay = 5 * time.Second
		}
		w.Header().Set("X-Ether-Media-Error", "playback_capacity")
		if delay > 0 && delay <= 5*time.Minute {
			seconds := min(300, int(delay/time.Second))
			if delay%time.Second != 0 && seconds < 300 {
				seconds++
			}
			seconds = max(seconds, 1)
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			send(w, 503, object{"error": object{"class": "capacity", "code": "playback_capacity", "message": message, "retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": 3}}})
		} else {
			problemMessage(w, 503, "capacity", frontend.PlaybackCapacityCode, frontend.PlaybackUnavailableMessage(acceptLanguage))
		}
	case errors.Is(err, frontend.ErrNoSources):
		problemMessage(w, 502, "source", "playback_unavailable", frontend.NoCopyFoundMessage(acceptLanguage))
	case errors.Is(err, frontend.ErrSourceUnavailable), errors.Is(err, frontend.ErrSourceGone):
		problemMessage(w, 502, "source", "playback_unavailable", frontend.PlaybackUnavailableMessage(acceptLanguage))
	case errors.Is(err, frontend.ErrBadPlaylist):
		problem(w, 400, "request", "invalid_request")
	case errors.Is(err, frontend.ErrPlaylistReadOnly):
		problem(w, 409, "conflict", "playlist_read_only")
	case errors.Is(err, frontend.ErrPlaylistTooLarge):
		problem(w, 422, "request", "playlist_too_large")
	case errors.Is(err, frontend.ErrPlaylistUnsupportedKind):
		problem(w, 422, "request", "unsupported_kind")
	case errors.Is(err, frontend.ErrVersionUnavailable):
		problem(w, 409, "source", "version_unavailable")
	case errors.Is(err, frontend.ErrNotAvailable):
		problem(w, 409, "source", "not_available")
	case errors.Is(err, frontend.ErrImageGrantSigning):
		logFailure(err, requests...)
		problem(w, http.StatusInternalServerError, "transient", "service_unavailable")
	case errors.Is(err, frontend.ErrNotFound):
		problem(w, 404, "not-found", "not_found")
	case errors.Is(err, frontend.ErrForbidden):
		problem(w, 403, "policy", "forbidden")
	case errors.Is(err, frontend.ErrUnauthorized):
		problem(w, 401, "auth", "unauthorized")
	case errors.Is(err, frontend.ErrRateLimited):
		var limited *frontend.IdentityRateLimitError
		if errors.As(err, &limited) && limited.RetryAfter > 0 && limited.RetryAfter <= 15*time.Minute {
			seconds := int((limited.RetryAfter + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			send(w, 503, object{"error": object{"class": "capacity", "code": "rate_limited", "message": "rate limited", "retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": 2}}})
		} else {
			problem(w, 503, "capacity", "rate_limited")
		}
	default:
		logFailure(err, requests...)
		problem(w, 503, "transient", "service_unavailable")
	}
}

// Partial detail snapshots always return a body, even when a client presents
// their weak ETag again: it must keep polling until the missing fields arrive.
func cacheDetail(w http.ResponseWriter, r *http.Request, out object, pending *frontend.DetailPending) {
	fields := pending.Fields()
	if len(fields) == 0 {
		cache(w, r, out)
		return
	}
	out["pending"] = fields
	out["refreshAfterMs"] = 2000
	b, err := json.Marshal(out)
	if err != nil {
		fail(w, err, r)
		return
	}
	tag := `W/"` + hash(string(b)+r.Header.Get("Authorization")+r.Header.Get("X-Vela-Device-Id")+r.URL.RequestURI()) + `"`
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("ETag", tag)
	if w.Header().Get("Vary") == "" {
		w.Header().Set("Vary", "Authorization, X-Vela-Device-Id")
	}
	_, _ = w.Write(b)
}

func cache(w http.ResponseWriter, r *http.Request, v any) {
	cacheWithRevision(w, r, v, "")
}

func cacheWithRevision(w http.ResponseWriter, r *http.Request, v any, revision string) {
	done := frontend.MeasureSearch(r.Context(), "encode")
	b, err := json.Marshal(v)
	done()
	if err != nil {
		fail(w, err, r)
		return
	}
	tag := `"` + hash(revision+string(b)+r.Header.Get("X-Vela-Language")+"\x00"+r.Header.Get("Accept-Language")+"\x00"+r.Header.Get("Authorization")+r.Header.Get("X-Vela-Device-Id")+r.URL.RequestURI()) + `"`
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	w.Header().Set("ETag", tag)
	if w.Header().Get("Vary") == "" {
		w.Header().Set("Vary", "Authorization, X-Vela-Device-Id")
	}
	for _, candidate := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if strings.TrimSpace(candidate) == tag || strings.TrimSpace(candidate) == "*" {
			w.WriteHeader(304)
			return
		}
	}
	_, _ = w.Write(b)
}
func (i *instance) identityContext(r *http.Request) context.Context {
	ctx := r.Context()
	if i.host.ClientIP != nil {
		if ip, ok := i.host.ClientIP(r); ok {
			ctx = frontend.WithClientIP(ctx, ip)
		}
	}
	return ctx
}

type device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	AppVersion string `json:"appVersion"`
}

func (d device) neutral() frontend.Device {
	return frontend.Device{ID: d.ID, DeviceName: d.Name, Platform: d.Platform, Version: d.AppVersion, Client: "Vela", Product: "Vela"}
}
func requestDevice(r *http.Request) frontend.Device {
	d := device{ID: r.Header.Get("X-Vela-Device-Id"), Name: r.Header.Get("X-Vela-Device-Name"), Platform: r.Header.Get("X-Vela-Platform"), AppVersion: r.Header.Get("X-Vela-Version")}.neutral()
	d.Language = cmp.Or(r.Header.Get("X-Vela-Language"), r.Header.Get("Accept-Language"))
	return d
}
func (i *instance) viewer(r *http.Request) (*frontend.Viewer, string, error) {
	v, token, err := i.resolveViewer(r)
	if err == nil {
		support.SeenRequest(r, i.host.Support, "vela", v, requestDevice(r))
	}
	return v, token, err
}

func (i *instance) resolveViewer(r *http.Request) (*frontend.Viewer, string, error) {
	token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
	if !ok {
		return nil, "", frontend.ErrUnauthorized
	}
	resolver, ok := i.host.Identity.(frontend.DeviceIdentity)
	if !ok || requestDevice(r).ID == "" {
		return nil, "", frontend.ErrUnauthorized
	}
	v, _, err := resolver.ResolveDevice(r.Context(), token, requestDevice(r))
	if err != nil || v == nil {
		return nil, "", frontend.ErrUnauthorized
	}
	return v, token, nil
}
func (i *instance) resolvedRedirectPrefix(r *http.Request) string {
	if i.host.SurfaceURL != nil {
		if raw, err := i.host.SurfaceURL(r.Context(), r); err == nil {
			if u, err := url.Parse(raw); err == nil {
				p := strings.TrimRight(u.Path, "/")
				if p == "/vela" || strings.HasSuffix(p, "/vela") {
					p = strings.TrimSuffix(p, "/vela")
				}
				if p != "" && p != "/" {
					return p
				}
			}
		}
	}
	if origin, ok := i.host.Origin(r); ok {
		return origin.Prefix
	}
	return ""
}

type requestReceivedKey struct{}
type playbackRequestTimeKey struct{}

func (i *instance) serverNow() time.Time {
	if i.host.Now != nil {
		return i.host.Now().UTC()
	}
	return time.Now().UTC()
}

func (i *instance) serve(w http.ResponseWriter, r *http.Request) {
	playbackRequestTime := time.Now()
	received := i.serverNow()
	if i.host.ClientLaunch != nil && i.host.ClientLaunch.Scoped(r.URL.Path) {
		i.host.ClientLaunch.ServeHTTP(w, r.WithContext(i.identityContext(r)))
		return
	}
	if (strings.HasPrefix(r.URL.Path, "/vela/v0/") || strings.HasPrefix(r.URL.Path, "/sessions/media/")) && cors(w, r) {
		return
	}
	if strings.HasPrefix(r.URL.Path, "/sessions/media/") {
		w.Header().Set("Cache-Control", "no-store")
		// Media elements cannot attach the API bearer/device headers. The
		// surface-bound broker authenticates the URL grant, viewer and current
		// policy on every read, including playlists, segments and subtitles.
		i.serveMedia(w, r.WithContext(i.identityContext(r)))
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/vela/v0/") {
		brand := i.velaBrand()
		brand.RedirectPrefix = i.resolvedRedirectPrefix(r)
		webclient.ServeVelaWithBrand(w, r, i.assets, brand)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := i.identityContext(r)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if !reqmemo.Active(ctx) {
			ctx = reqmemo.With(ctx)
		}
		if frontend.RequestMemoFrom(ctx) == nil {
			ctx = frontend.WithRequestMemo(ctx)
		}
	}
	if token := strings.TrimSpace(r.Header.Get("X-Vela-Screen-Preview")); token != "" && len(token) <= 128 {
		// A Studio preview: this request sees the draft documents.
		ctx = frontend.WithScreenPreview(ctx, token)
	}
	r = r.WithContext(ctx)
	// Authentication/idempotency can fail before ServeMux dispatches. Record
	// only its registered route template for those warnings too. Unknown routes
	// and unsupported methods dispatch straight to ServeMux so they answer 404
	// or 405 instead of 400/401.
	_, r.Pattern = i.mux.Handler(r)
	switch r.Pattern {
	case "GET /vela/v0/bootstrap", "GET /vela/v0/rows", "GET /vela/v0/rows/{id}", "GET /vela/v0/libraries/{id}/rows", "GET /vela/v0/titles/{id}/versions":
		r = r.WithContext(frontend.WithQuietIdentity(r.Context()))
	case "GET /vela/v0/live/guide", "POST /vela/v0/live/guide/window":
		w, r = timeLiveGuide(w, r)
	}
	if r.Pattern == "POST /vela/v0/titles/{id}/watch" || r.Pattern == "POST /vela/v0/playback" {
		r = r.WithContext(context.WithValue(r.Context(), requestReceivedKey{}, received))
	}
	if r.Pattern == "POST /vela/v0/playback" {
		r = r.WithContext(context.WithValue(r.Context(), playbackRequestTimeKey{}, playbackRequestTime))
	}
	if r.Pattern == "" || r.Pattern == "/vela/v0/" || (r.Method != "POST" && r.Method != "PATCH" && r.Method != "DELETE") {
		i.mux.ServeHTTP(w, r)
		return
	}
	// Sign-out has no request payload or replay result that needs persistence.
	if r.Pattern == "POST /vela/v0/profiles/switch" || r.Pattern == "POST /vela/v0/titles/{id}/launch" || r.Pattern == "POST /vela/v0/auth/revoke" || r.Pattern == "DELETE /vela/v0/disc-sessions/{id}" {
		i.mux.ServeHTTP(w, r)
		return
	}
	switch r.Pattern {
	case "DELETE /vela/v0/downloads/{job}", "POST /vela/v0/diagnostics":
		i.mux.ServeHTTP(w, r)
		return
	}
	recordingDelete := r.Pattern == "DELETE /vela/v0/live/recordings/{id}" || r.Pattern == "DELETE /vela/v0/live/recording-rules/{id}"
	// Recording mutations can be replayed from storage without dispatching
	// to their handlers. Check current access before touching those receipts.
	switch r.Pattern {
	case "POST /vela/v0/live/recordings", "POST /vela/v0/live/recording-rules", "DELETE /vela/v0/live/recordings/{id}", "DELETE /vela/v0/live/recording-rules/{id}":
		if _, _, ok := i.liveRecordingViewer(w, r); !ok {
			return
		}
	}
	// A bounded read, followed by per-key serialization, makes refresh rotation
	// and playback admission safe to retry. No worker or allocation exists at idle.
	optionalMultiviewIdem := (r.Method == http.MethodPost && r.URL.Path == "/vela/v0/multiview") ||
		(r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/vela/v0/multiview/"))
	var raw json.RawMessage
	maxBody := int64(1 << 20)
	switch r.Pattern {
	case "POST /vela/v0/interactions":
		// This route accepts up to 100 self-contained impression receipts.
		maxBody = 100*(128<<10) + (1 << 20)
	case "POST /vela/v0/playlists/import":
		maxBody = maxPlaylistImportBody
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(&raw); err != nil {
		// DELETE /vela/v0/multiview/{groupId} is naturally idempotent and may
		// be called with an empty body.
		if errors.Is(err, io.EOF) && r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/vela/v0/multiview/") {
			r.Body = http.NoBody
			i.mux.ServeHTTP(w, r)
			return
		}
		if recordingDelete && errors.Is(err, io.EOF) {
			raw = json.RawMessage("{}")
		} else {
			problem(w, 400, "request", "invalid_json")
			return
		}
	}
	if r.Pattern == "POST /vela/v0/sessions/{id}/observations" ||
		r.Pattern == "POST /vela/v0/sessions/{id}/warm" ||
		r.Pattern == "POST /vela/v0/titles/{id}/download" || r.Pattern == "POST /vela/v0/titles/{id}/download/prepare" ||
		r.Pattern == "POST /vela/v0/downloads/{job}/grant" ||
		(r.Method == "POST" && (r.URL.Path == "/vela/v0/live/guide/window" || r.URL.Path == "/vela/v0/search")) {
		// Bulk guide window is a pure read with optional idempotencyKey and
		// ETag revalidation rather than a persisted mutation. So is a
		// search, sent per keystroke: persisting a replay would make every
		// keystroke queue for the database writer behind background writes.
		// A download POST deduplicates quota usage, but issues a fresh ticket.
		// A warm hint is transient and the encoder applies its own cooldown.
		// A playback observation is deduplicated by generation and sequence.
		var trailing any
		if dec.Decode(&trailing) != io.EOF {
			problem(w, 400, "request", "invalid_json")
			return
		}
		r.Body = http.NoBody
		i.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), bodyKey{}, raw)))
		return
	}
	var envelope struct {
		IdempotencyKey *string         `json:"idempotencyKey"`
		Kind           string          `json:"kind"`
		Device         json.RawMessage `json:"device"`
		Client         struct {
			Device device `json:"device"`
		} `json:"client"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		problem(w, 400, "request", "idempotency_key_required")
		return
	}
	optionalReplanIdem := r.Method == http.MethodPost && r.Pattern == "POST /vela/v0/sessions/{id}/commands" && envelope.Kind == "replan"
	if (optionalMultiviewIdem || optionalReplanIdem) && envelope.IdempotencyKey == nil {
		var trailing any
		if dec.Decode(&trailing) != io.EOF {
			problem(w, 400, "request", "invalid_json")
			return
		}
		r.Body = http.NoBody
		i.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), bodyKey{}, raw)))
		return
	}
	if h := strings.TrimSpace(r.Header.Get("Idempotency-Key")); h != "" {
		// The header wins over body.idempotencyKey when a client sends both.
		envelope.IdempotencyKey = &h
	}
	if envelope.IdempotencyKey == nil || *envelope.IdempotencyKey == "" || len(*envelope.IdempotencyKey) > 256 {
		problem(w, 400, "request", "idempotency_key_required")
		return
	}
	idemKey := *envelope.IdempotencyKey
	authPath, authRoute := strings.CutPrefix(r.URL.Path, "/vela/v0/auth/")
	public := authRoute && !strings.HasSuffix(authPath, "/approve")
	switch authPath {
	case "web-code", plexProfileChallengeRoute, plexProfileEnrollRoute:
		public = false
	}
	negotiate := r.Pattern == "POST /vela/v0/negotiate"
	public = public || negotiate
	scope := ""
	var replayDevice device
	var declaredDevice device
	if !public {
		_, token, err := i.viewer(r)
		if err == nil {
			scope, err = i.grantScope(r.Context(), token, requestDevice(r))
		}
		if err != nil {
			fail(w, err, r)
			return
		}
	} else {
		if len(envelope.Device) > 0 && json.Unmarshal(envelope.Device, &declaredDevice) != nil {
			problem(w, 400, "request", "idempotency_key_required")
			return
		}
		replayDevice = declaredDevice
		if replayDevice.ID == "" {
			replayDevice = envelope.Client.Device
		}
		if replayDevice.ID == "" {
			problem(w, 400, "request", "device_required")
			return
		}
		scope = replayDevice.ID
	}
	r.Body = http.NoBody
	ctx = context.WithValue(r.Context(), bodyKey{}, raw)
	if negotiate {
		i.mux.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	durable := !public
	if authPath == "refresh" && declaredDevice.ID != "" {
		// A refresh credential can authenticate the device after its access
		// token expires. Verify it before making any durable replay claim.
		if verifier, ok := i.host.Identity.(interface {
			VerifyRefreshDevice(context.Context, string, frontend.Device) (bool, error)
		}); ok {
			var refresh struct {
				Token string `json:"refreshToken"`
			}
			if json.Unmarshal(raw, &refresh) != nil {
				problem(w, 400, "request", "invalid_request")
				return
			}
			verified, err := verifier.VerifyRefreshDevice(ctx, refresh.Token, declaredDevice.neutral())
			if err != nil {
				fail(w, err, r)
				return
			}
			durable = verified
		}
	}
	key := hash(scope + "\x00" + r.Method + "\x00" + r.URL.Path + "\x00" + idemKey)
	digest := hash(string(raw))
	i.replayMu.Lock()
	entries := i.replays
	if !durable {
		if i.publicReplays == nil {
			i.publicReplays = make(map[string]*replay)
		}
		entries = i.publicReplays
		i.prunePublicReplays(time.Now())
	}
	if old := entries[key]; old != nil {
		i.replayMu.Unlock()
		if old.digest != digest {
			problem(w, 409, "conflict", "idempotency_conflict")
			return
		}
		select {
		case <-old.done:
		case <-r.Context().Done():
			return
		case <-i.ctx.Done():
			return
		}
		i.writeMutationReplay(w, r, replayDevice, savedResponse{Status: old.status, Header: old.header, Body: old.body})
		return
	}
	if (durable && len(entries) >= 10000) || (!durable && !i.makePublicReplayRoom()) {
		i.replayMu.Unlock()
		problem(w, 503, "capacity", "idempotency_capacity")
		return
	}
	entry := &replay{digest: digest, done: make(chan struct{})}
	entries[key] = entry
	i.replayMu.Unlock()
	var mutationBound time.Duration
	switch {
	case authRoute:
		// Finish short identity mutations after a transport disconnect.
		mutationBound = authMutationBound
	case recordingDelete || r.Pattern == "POST /vela/v0/live/recording-rules":
		mutationBound = liveRecordingMutationBound
	case r.Pattern == "POST /vela/v0/playback":
		var target struct {
			ChannelID string
			catchUpTarget
		}
		if json.Unmarshal(raw, &target) == nil && target.ChannelID != "" && !target.catchUpTarget.specified() {
			// A disconnect between tune and stream projection would release the
			// claim and let the same Play tune again. Finish the receipt so a
			// reconnect with the same key gets the original session.
			mutationBound = livePlaybackMutationBound
		}
	}
	if mutationBound > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), mutationBound)
		defer cancel()
		if i.ctx != nil {
			stop := context.AfterFunc(i.ctx, cancel)
			defer stop()
		}
	}
	r = r.WithContext(ctx)
	out := httptest.NewRecorder()
	claimed := false
	defer func() {
		// A panicking handler must not strand the key: release it and wake
		// waiters before the panic propagates.
		if p := recover(); p != nil {
			if claimed {
				// A fresh bound: the claim's context may have expired while
				// the handler ran.
				rctx, rcancel := persistContext(r)
				if err := i.release(rctx, key); err != nil {
					slog.Warn("vela replay claim not released", "route", r.Pattern, "err", err)
				}
				rcancel()
			}
			entry.status = http.StatusInternalServerError
			close(entry.done)
			i.replayMu.Lock()
			delete(entries, key)
			i.replayMu.Unlock()
			panic(p)
		}
	}()
	if !durable {
		i.mux.ServeHTTP(out, r)
	} else if i.playbackReplayWrites != nil && playbackReplayRoute(r.Pattern) {
		i.serveLocalPlaybackMutation(out, r, replayDevice, key, digest)
	} else {
		i.serveDurableMutation(out, r, replayDevice, key, digest, &claimed)
	}

	entry.status = out.Code
	entry.header = out.Header().Clone()
	entry.body = append([]byte(nil), out.Body.Bytes()...)
	i.replayMu.Lock()
	if !durable && cachePublicReplay(out) {
		entry.expires = time.Now().Add(publicReplayRetention)
	} else {
		delete(entries, key)
	}
	close(entry.done)
	i.replayMu.Unlock()
	for k, v := range entry.header {
		w.Header()[k] = v
	}
	w.WriteHeader(entry.status)
	if len(entry.body) > 0 {
		_, _ = w.Write(entry.body)
	}
}

func (i *instance) serveDurableMutation(out *httptest.ResponseRecorder, r *http.Request, replayDevice device, key, digest string, claimed *bool) {
	pctx, pcancel := persistContext(r)
	persisted, conflict, claimErr := i.claim(pctx, key, digest)
	pcancel()
	if claimErr != nil {
		if errors.Is(claimErr, errPending) {
			pendingProblem(out, claimErr)
		} else {
			fail(out, claimErr, r)
		}
	} else if conflict {
		problem(out, 409, "conflict", "idempotency_conflict")
	} else if persisted != nil {
		i.writeMutationReplay(out, r, replayDevice, *persisted)
	} else {
		*claimed = true
		i.mux.ServeHTTP(out, r)
		// The claim's 5 s bound covers the claim only: a slow handler (a
		// release still being prepared) outlives it, and releasing or saving
		// with that expired context left the key pending for the whole lease,
		// so the protocol retry got 409 mutation_outcome_unknown.
		sctx, scancel := persistContext(r)
		defer scancel()
		if releasable(r, out, r.Context().Err() != nil) {
			if err := i.release(sctx, key); err != nil {
				slog.Warn("vela replay claim not released", "route", r.Pattern, "status", out.Code, "err", err)
			}
		} else if err := i.save(sctx, key, savedResponse{Status: out.Code, Header: out.Header(), Body: out.Body.Bytes()}, time.Time{}); err != nil {
			// The mutation's result is in hand: deliver it. The claim stays
			// pending only until replayLease lapses, then the key runs again.
			slog.Warn("vela replay not recorded", "route", r.Pattern, "status", out.Code, "err", err)
		}
	}
}

// authMutationBound caps an auth mutation that runs on after its caller
// disconnected. Well under replayLease.
const authMutationBound = 15 * time.Second

// Allow for guide preparation, encoder admission and playback projection while
// leaving time to save the response before another node can take the claim.
const livePlaybackMutationBound = 30 * time.Second

// releasable reports a response that is not an outcome worth replaying, so
// the key is freed for the retry instead of pinned to it:
//   - an accepted-but-unfinished playback admission;
//   - any client refusal or response asking for a retry;
//   - any 5xx on an auth route: Vela derives a refresh's key from its
//     token, so a stored server error would lock the device out for a day
//     (other 5xx responses without a retry invitation stay the key's final answer);
//   - a non-2xx answer from a handler whose context ended mid-flight: the
//     cancellation, not the request, produced it.
func releasable(r *http.Request, out *httptest.ResponseRecorder, cancelled bool) bool {
	switch {
	case out.Code == http.StatusAccepted && r.URL.Path == "/vela/v0/playback":
		return true
	case out.Code >= 400 && out.Code < 500:
		return true
	case (out.Code < 200 || out.Code > 299) && out.Header().Get("Retry-After") != "":
		return true
	case out.Code == http.StatusServiceUnavailable && r.Pattern == "POST /vela/v0/playback" && out.Header().Get("X-Ether-Media-Error") == preparationPendingCode:
		return true
	case out.Code >= 500 && (strings.HasPrefix(r.URL.Path, "/vela/v0/auth/") || r.Pattern == "POST /vela/v0/live/recording-rules"):
		// Series rule planning can be retried against a rule already created.
		return true
	case cancelled && (out.Code < 200 || out.Code > 299):
		return true
	}
	return false
}

type bodyKey struct{}

func body(r *http.Request, v any) error {
	b, _ := r.Context().Value(bodyKey{}).(json.RawMessage)
	return json.Unmarshal(b, v)
}

func (i *instance) Routes() []frontend.Route {
	return append([]frontend.Route(nil), i.registered...)
}

func (i *instance) route(method, path string, h http.HandlerFunc) {
	pattern := "/vela/v0" + path
	if strings.HasPrefix(path, "/playlists") || strings.HasSuffix(path, "/playlists") || path == "/recent" {
		handler := h
		h = func(w http.ResponseWriter, r *http.Request) {
			if !i.offersFavorites() {
				r = r.WithContext(frontend.WithHiddenFavoritesPlaylist(r.Context()))
			}
			handler(w, r)
		}
	}
	route := method + " " + pattern
	i.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		if details := perftrace.FromContext(r.Context()); details != nil {
			details.Route, details.Registration = route, route
		}
		h(w, r)
	})
	i.registered = append(i.registered, frontend.Route{Method: method, Pattern: pattern})
}
func (i *instance) routes() {
	i.route("POST", "/diagnostics", i.clientDiagnostics)
	i.route("GET", "/appearance", i.appearance)
	i.route("HEAD", "/appearance", i.appearance)
	i.route("GET", "/appearance/packs/{id}/{version}/{file}", i.servePackAsset)
	i.route("HEAD", "/appearance/packs/{id}/{version}/{file}", i.servePackAsset)
	i.route("GET", "/appearance/skins/{id}/{versionJSON}", i.serveSkinDocumentJSON)
	i.route("HEAD", "/appearance/skins/{id}/{versionJSON}", i.serveSkinDocumentJSON)
	i.route("GET", "/appearance/skins/{id}/{version}/{file}", i.serveSkinDocumentAsset)
	i.route("HEAD", "/appearance/skins/{id}/{version}/{file}", i.serveSkinDocumentAsset)
	i.route("GET", "/branding/{asset}", i.brandingAsset)
	i.route("HEAD", "/branding/{asset}", i.brandingAsset)
	i.route("GET", "/events", i.appearanceEvents)
	i.route("GET", "/libraries", i.libraries)
	i.route("GET", "/libraries/{id}/items", i.libraryItems)
	i.route("GET", "/libraries/{id}/jump", i.libraryJump)
	i.route("GET", "/libraries/{id}/collections", i.libraryCollections)
	i.route("GET", "/libraries/{id}/facets/{field}", i.libraryFacets)
	i.route("GET", "/libraries/{id}/rows", i.libraryRows)
	i.route("GET", "/libraries/{id}/live", i.libraryLive)
	i.route("POST", "/libraries/{id}/live/play", i.libraryLivePlay)
	i.route("GET", "/people/{id}", i.person)
	i.route("GET", "/people/{id}/titles", i.personTitles)
	i.route("GET", "/collections/{id}", i.openCollectionCard)
	i.route("GET", "/collections/{id}/page", i.openCollectionLayout)
	i.route("GET", "/capabilities", func(w http.ResponseWriter, r *http.Request) { cache(w, r, i.requestCapabilities(r)) })
	i.route("POST", "/negotiate", i.negotiate)
	i.route("POST", "/auth/revoke", i.revoke)
	for _, p := range []string{"sign-in", "plex", "plex/profile", plexProfileChallengeRoute, plexProfileEnrollRoute, "refresh", "web-code", "web-code/redeem", "device", "device/poll", "device/approve", "quick-connect", "quick-connect/poll", "quick-connect/approve"} {
		i.route("POST", "/auth/"+p, i.auth)
	}
	i.route("GET", "/profiles", i.profiles)
	i.route("POST", "/profiles/switch", i.switchProfile)
	i.route("GET", "/bootstrap", i.bootstrap)
	i.route("GET", "/calendar", i.calendar)
	i.route("GET", "/rows", i.rows)
	i.route("GET", "/rows/{id}", i.rows)
	i.route("GET", "/themes/{secret}/theme.m4a", i.theme)
	i.route("HEAD", "/themes/{secret}/theme.m4a", i.theme)
	i.route("GET", "/themes/{secret}/theme.mp3", i.theme)
	i.route("HEAD", "/themes/{secret}/theme.mp3", i.theme)
	i.route("GET", "/titles/{id}", i.detail)
	i.route("GET", "/titles/{id}/children", i.children)
	i.route("GET", "/titles/{id}/extras", i.detail)
	i.route("GET", "/titles/{id}/versions", i.versions)
	i.route("GET", "/titles/{id}/lyrics", i.titleLyrics)
	i.route("GET", "/titles/{id}/continuation", i.titleContinuation)
	i.route("DELETE", "/titles/{id}/versions/choice", i.clearVersionChoice)
	i.route("POST", "/search", i.search)
	i.route("GET", "/search/updates", i.typeAheadUpdates)
	i.route("POST", "/search/ai", i.startAISearch)
	i.route("GET", "/search/ai/{id}", i.pollAISearch)
	i.route("POST", "/search/ai/{id}/cancel", i.cancelAISearch)
	i.route("GET", "/images/{secret}", i.image)
	i.route("POST", "/interactions", i.interactions)
	i.route("POST", "/multiview", i.createMultiviewGroup)
	i.route("DELETE", "/multiview/{groupId}", i.deleteMultiviewGroup)
	i.route("POST", "/playback", i.playback)
	if i.discs != nil {
		i.route("POST", "/disc-sessions", i.newDiscSession)
		i.route("GET", "/disc-sessions/{id}/state", i.discState)
		i.route("POST", "/disc-sessions/{id}/input", i.discInput)
		i.route("DELETE", "/disc-sessions/{id}", i.deleteDisc)
		i.route("GET", "/disc-sessions/{id}/assets/{asset}", i.discAsset)
	}
	i.route("POST", "/titles/{id}/trailer-preview", i.trailerPreview)
	i.route("GET", "/titles/{id}/trailer-preview", i.trailerPreviewStatus)
	i.route("POST", "/sessions/{id}/audio-fallback", i.audioFallback)
	i.route("DELETE", "/sessions/{id}/audio-fallback/{audioId}", i.audioFallback)
	i.route("GET", "/sessions/{id}", i.snapshot)
	i.route("GET", "/sessions/{id}/events", i.events)
	i.route("GET", "/sessions/{id}/trickplay/{width}/{sheet}", i.trickplaySheet)
	i.route("HEAD", "/sessions/{id}/trickplay/{width}/{sheet}", i.trickplaySheet)
	i.route("POST", "/sessions/{id}/commands", i.command)
	i.route("POST", "/sessions/{id}/observations", i.observe)
	i.route("POST", "/sessions/{id}/warm", i.warmRung)
	i.route("GET", "/live/channels", i.channels)
	i.route("PUT", "/live/channels/{id}/favorite", i.setLiveChannelFavorite)
	i.route("GET", "/live/guide", i.guide)
	i.route("POST", "/live/guide/window", i.guideWindow)
	i.route("GET", "/live/stream", i.liveEventsStream)
	i.route("GET", "/live/recordings", i.liveRecordings)
	i.route("POST", "/live/recordings", i.recordLive)
	i.route("POST", "/live/recording-rules", i.createLiveRecordingRule)
	i.route("DELETE", "/live/recordings/{id}", i.cancelLiveRecording)
	i.route("DELETE", "/live/recording-rules/{id}", i.deleteLiveRecordingRule)
	i.route("GET", "/screens/{id}/pages/{page}/document", i.screenDocument)
	i.route("GET", "/screens/{id}/pages/{page}/data", i.screenData)
	i.route("POST", "/screens/{id}/actions/{action}", i.screenAction)
	i.route("GET", "/surfaces/{id}/document", i.surfaceDocument)
	i.route("GET", "/surfaces/{id}/data", i.surfaceData)
	i.route("POST", "/surfaces/{id}/actions/{action}", i.surfaceAction)
	i.route("PUT", "/surfaces/{id}/setting", i.surfaceSetting)
	i.route("GET", "/screen-assets/{plugin}/{version}/{path...}", i.screenAsset)
	i.route("GET", "/favorites/titles", i.favoriteTitles)
	i.route("GET", "/history/recap", i.historyRecap)
	i.route("GET", "/libraries/{id}/duplicates", i.libraryDuplicates)
	i.route("POST", "/libraries/{id}/duplicates/{recordingId}", i.preferRecording)
	i.route("GET", "/titles/{id}/recording", i.titleRecording)
	i.route("POST", "/playlists/import", i.startPlaylistImport)
	i.route("GET", "/playlists/import/{id}", i.playlistImport)
	i.route("POST", "/playlists/import/{id}/save", i.savePlaylistImport)
	i.route("POST", "/playlists/import/{id}/retry", i.retryPlaylistImport)
	i.route("GET", "/recent", i.recentPlayContexts)
	if i.host.ViewerReports != nil {
		i.route("GET", "/reports", i.releaseReports)
		i.route("POST", "/reports", i.releaseReports)
	}
	i.route("POST", "/titles/{id}/watch", i.watch)
	i.route("POST", "/titles/{id}/download", i.grantDownload)
	i.route("GET", "/titles/{id}/download/options", i.downloadOptionsRoute)
	i.route("POST", "/titles/{id}/download/prepare", i.prepareDownload)
	i.route("GET", "/downloads/{job}", i.statusPrepared)
	i.route("DELETE", "/downloads/{job}", i.cancelPrepared)
	i.route("POST", "/downloads/{job}/grant", i.grantPrepared)
	i.route("GET", "/download/{ticket}", i.downloadFile)
	i.route("HEAD", "/download/{ticket}", i.downloadFile)
	i.route("GET", "/download/{ticket}/subtitles/{track}", i.downloadSubtitle)
	i.route("HEAD", "/download/{ticket}/subtitles/{track}", i.downloadSubtitle)
	i.route("POST", "/titles/{id}/read", i.read)
	i.route("POST", "/titles/{id}/launch", i.launchClient)
	i.route("GET", "/read/{ticket}", i.readFile)
	i.route("HEAD", "/read/{ticket}", i.readFile)
	i.route("POST", "/titles/{id}/reading-progress", i.readingProgress)
	i.route("GET", "/titles/{id}/playlists", i.titlePlaylists)
	i.route("GET", "/playlists", i.listPlaylists)
	i.route("POST", "/playlists", i.createPlaylist)
	i.route("GET", "/playlists/{id}", i.playlistDetail)
	i.route("PATCH", "/playlists/{id}", i.renamePlaylist)
	i.route("DELETE", "/playlists/{id}", i.deletePlaylist)
	i.route("POST", "/playlists/{id}/entries", i.addPlaylistEntries)
	i.route("DELETE", "/playlists/{id}/entries/{entryId}", i.removePlaylistEntry)
	i.route("POST", "/playlists/{id}/entries/{entryId}/move", i.movePlaylistEntry)
	i.mux.HandleFunc("/vela/v0/", func(w http.ResponseWriter, r *http.Request) { problem(w, 404, "not-found", "not_found") })
}
func (*instance) unavailable(w http.ResponseWriter, r *http.Request) {
	problem(w, 403, "policy", "feature_unavailable")
}
func (i *instance) velaSettings() (map[string]any, uint64) {
	if i.host.HostConfig != nil {
		cfg := i.host.HostConfig().Frontends["vela"]
		return cfg.Settings, cfg.CapabilitiesRevision
	}
	if i.host.Config != nil {
		return i.host.Config(), 0
	}
	return nil, 0
}

func (i *instance) livePreviewMode() string {
	settings, _ := i.velaSettings()
	return livePreviewModeFromSettings(settings)
}

func (i *instance) trailerPlaybackMode() string {
	settings, _ := i.velaSettings()
	return trailerPlaybackMode(settings)
}

func (i *instance) signInMethods() SignInMethods {
	settings, _ := i.velaSettings()
	return SignInMethodsFromSettings(settings)
}

func (i *instance) capabilitiesRevision() uint64 {
	_, rev := i.velaSettings()
	return rev
}

func (i *instance) quickConnectApprovalAvailable(v *frontend.Viewer) bool {
	if v == nil || v.ID <= 0 || v.Delegated {
		return false
	}
	auth := frontend.AuthenticationFeatures{}
	if source, ok := i.host.Identity.(frontend.AuthenticationFeatureSource); ok {
		auth = source.AuthenticationFeatures()
	}
	return auth.QuickConnect && i.signInMethods().QuickConnect
}

func (i *instance) capabilitiesForLive(live bool) object {
	f := func(v bool) object { return object{"available": v} }
	s := i.host.ServerIdentity
	descriptive := false
	if source, ok := i.host.Experience.(frontend.DescriptiveSearcher); ok {
		descriptive = source.DescriptiveSearchAvailable() && i.aiSearchAvailable()
	}
	_, unified := i.host.Experience.(frontend.UnifiedSearcher)
	_, trackChanges := i.host.Sessions.(frontend.StreamDecisionReader)
	auth := frontend.AuthenticationFeatures{}
	if source, ok := i.host.Identity.(frontend.AuthenticationFeatureSource); ok {
		auth = source.AuthenticationFeatures()
	}
	settings, revision := i.velaSettings()
	// The wire revision includes changes to the built-in capability set.
	const builtInRevision = 2
	const maxWireRevision = 9007199254740991
	revision = min(revision, maxWireRevision-builtInRevision) + builtInRevision
	_, playlists := i.offeredViewerPlaylists(settings)
	_, favoritesList := i.favoriteTitlesSource(settings)
	methods := SignInMethodsFromSettings(settings)
	passwordAvail := auth.Password && methods.Password
	plexAvail := auth.PlexAccountSignIn && methods.Plex
	quickAvail := auth.QuickConnect && methods.QuickConnect
	trailerMode := trailerPlaybackMode(settings)
	trailerEmbed := object{"available": trailerMode == trailerPlaybackClient, "mode": trailerMode}
	caps := object{"protocolVersion": 0, "revision": revision, "compatibleClientBuilds": object{"minInclusive": "0.1.0", "maxExclusive": "0.4.0"}, "server": object{"id": s.MachineID, "name": s.FriendlyName, "version": cmp.Or(s.EtherVersion, s.Version)}, "features": object{"versions": f(i.versionsAvailable()), "passwordSignIn": f(passwordAvail), "deviceGrant": f(quickAvail && i.host.ViewerPortalURL != nil), "quickConnect": f(quickAvail), "descriptiveSearch": f(descriptive), "unifiedSearch": f(unified), "aiSearch": f(i.aiSearchAvailable()), "proactiveFallback": f(i.proactiveFallbackAvailable()), "liveTV": f(live), "liveEvents": f(i.liveEventsAvailable()), "multiview": object{"available": live && i.multiviewAvailable(), "maxTiles": frontend.MaxMultiviewTiles}, "livePreview": object{"available": live, "mode": i.livePreviewMode()}, "libraryLive": f(i.host.LibraryLive != nil && i.host.Sessions != nil), "extras": f(i.extrasAvailable()), "initialTrackSelection": f(true), "audioFallback": f(i.audioFallbackAvailable()), "sessionTrackChanges": f(trackChanges), "extraPlayback": f(i.extraPlaybackAvailable()), "trailerPreview": f(i.previewAvailable()), "trailerEmbed": trailerEmbed, "themeMusic": f(i.themeAvailable()), "playlists": object{"available": playlists, "maxEntries": frontend.MaxPlaylistEntries}, "removeFromContinue": f(true), "libraryJump": f(true), "favorites": ownerOfferFeature(offersFavorites(settings)), "calendar": ownerOfferFeature(offersCalendar(settings)), "featuredBanner": ownerOfferFeature(offersFeaturedBanner(settings)), "favoritesList": f(favoritesList), "lyrics": object{"available": i.lyricsAvailable(), "words": i.lyricsAvailable(), "romanization": i.lyricsAvailable(), "translation": false}, "playContexts": f(i.playContextsAvailable()), "queuedPlayback": object{"available": true, "handoverSeconds": int(frontend.QueuedHandover.Seconds())}, "continuation": f(i.continuationAvailable()), "libraryExperiences": object{"available": true, "experiences": frontend.LibraryExperiences}, "loudness": object{"available": i.host.Loudness != nil, "album": i.host.Loudness != nil, "fades": i.host.Loudness != nil}, "audioQuality": f(true), "historyRecap": object{"available": i.recapAvailable(), "periods": frontend.RecapPeriods}, "duplicates": f(i.duplicatesAvailable()), "mediaClasses": object{"available": true, "classes": []string{string(frontend.MediaClassVideo), string(frontend.MediaClassMusic), string(frontend.MediaClassAudiobook), string(frontend.MediaClassBook), string(frontend.MediaClassPodcast), string(frontend.MediaClassPhoto)}}, "audioPlayback": f(true), "reading": object{"available": i.readingAvailable(), "formats": readingFormats}, "pluginLevels": object{"available": true, "tabRows": true, "childRoles": true, "expandOnOpen": true}}, "searchSorts": []object{{"id": "relevance", "directions": []string{"asc"}}, {"id": "title", "directions": []string{"asc", "desc"}}, {"id": "released", "directions": []string{"asc", "desc"}}, {"id": "added", "directions": []string{"asc", "desc"}}, {"id": "rating", "directions": []string{"asc", "desc"}}, {"id": "popularity", "directions": []string{"asc", "desc"}}}, "searchKinds": []object{{"id": "movie", "label": "Movies"}, {"id": "show", "label": "Shows"}}, "searchLibraries": true, "skins": []object{{"id": "cinematic", "name": "Cinematic"}}}
	reportPolicy := i.host.ClientReportPolicy()
	caps["features"].(object)["clientDiagnostics"] = object{
		"available": reportPolicy.Available, "maxBytes": reportPolicy.MaxBytes,
		"minIntervalSeconds": int(reportPolicy.MinInterval.Seconds()),
	}
	caps["features"].(object)["audioShaping"] = f(true)
	caps["features"].(object)["sdrViewport"] = f(true)
	if _, ok := i.host.Experience.(frontend.TypeAheadSearcher); ok {
		caps["features"].(object)["typeAheadSearch"] = object{"available": true, "version": 1, "maxCards": frontend.TypeAheadMaxCards}
	}
	preferencesAvailable := i.host.Experience != nil
	adaptive := i.proactiveFallbackAvailable()
	discFeature := frontend.DiscMenusFeature{Version: 1, Formats: []frontend.DiscFormat{}}
	if i.discs != nil && i.discSources != nil && i.host.Capabilities != nil {
		discFeature = i.discs.Feature()
	}
	_, watchOrder := i.host.Experience.(frontend.WatchOrderSuccessors)
	caps["features"].(object)["watchOrderNextUp"] = f(watchOrder)
	caps["features"].(object)["discMenus"] = discFeature
	caps["features"].(object)["adaptiveHLS"] = object{"available": adaptive, "serverHandoff": adaptive}
	caps["features"].(object)["releaseReports"] = f(i.host.ViewerReports != nil)
	caps["features"].(object)["notInterested"] = object{"available": preferencesAvailable, "thumbsUp": preferencesAvailable}
	if plexAvail {
		caps["plexAccountSignIn"] = true
	}
	if plexAvail && auth.HouseholdProfiles {
		if _, ok := i.host.Identity.(frontend.HouseholdProfileAuth); ok {
			caps["plexHomeProfiles"] = true
			caps[plexProfileEnrollFeature] = true
		}
	}
	if live {
		caps["features"].(object)["liveLineupBatch"] = object{"available": true, "maxLimit": maxCompactLiveChannels}
	}
	if _, ok := i.liveGuideWindowReader(); ok {
		caps["liveGuideWindow"] = object{
			"maxChannels":      frontend.MaxLiveGuideWindowChannels,
			"maxWindowMinutes": frontend.MaxLiveGuideWindowMinutes,
		}
	}
	return caps
}
func (i *instance) negotiate(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Client client `json:"client"`
	}
	if body(r, &b) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	for _, v := range b.Client.ProtocolVersions {
		if v == 0 {
			if !compatibleBuild(b.Client.Device.AppVersion) {
				problem(w, 400, "request", "unsupported_client_build")
				return
			}
			i.rememberNegotiatedClient(r, b.Client)
			send(w, 200, object{"capabilities": i.requestCapabilities(r), "client": b.Client})
			return
		}
	}
	problem(w, 400, "request", "unsupported_version")
}

func (i *instance) grantScope(ctx context.Context, token string, device frontend.Device) (string, error) {
	service, ok := i.host.Identity.(frontend.GrantScopes)
	if !ok {
		return "", frontend.ErrIdentityUnavailable
	}
	return service.GrantScope(ctx, token, device)
}

func (i *instance) requestCapabilities(r *http.Request) object {
	v, _, err := i.viewer(r)
	if err != nil {
		v = nil
	}
	return i.requestCapabilitiesFor(r, v, i.plexHomeSwitchAllowed(v))
}

// plexHomeSwitchAllowed preserves the sign-in capability for public requests
// and only suppresses it for a signed-in viewer with known ineligibility.
func (i *instance) plexHomeSwitchAllowed(v *frontend.Viewer) bool {
	if v != nil {
		if source, ok := i.host.Identity.(frontend.HouseholdProfileAvailability); ok {
			available, known := source.PlexHomeSwitchAvailable(v)
			return !known || available
		}
	}
	return true
}

type liveTVCapabilityKey struct{}

func (i *instance) liveTVAvailable(ctx context.Context, v *frontend.Viewer) bool {
	_, pager := i.host.LiveTV.(frontend.LiveGuidePager)
	return pager && v != nil && i.host.LiveTV.VisibleTo(ctx, v)
}

// requestCapabilitiesFor adds features and search kinds for the resolved viewer.
func (i *instance) requestCapabilitiesFor(r *http.Request, v *frontend.Viewer, plexHomeSwitchAllowed bool) object {
	live, ok := r.Context().Value(liveTVCapabilityKey{}).(bool)
	if !ok {
		live = i.liveTVAvailable(r.Context(), v)
	}
	c := i.capabilitiesForLive(live)
	settings, _ := i.velaSettings()
	c["features"].(object)["playlistImport"] = i.playlistImportFeature(r.Context(), settings)
	c["defaultSkinId"] = i.appearanceDocumentWithContext(r.Context()).skinID
	canSignIn := true
	if v != nil {
		access, _ := authhdr.Bearer(r.Header.Get("Authorization"))
		canSignIn = i.profileCredentialCanSignIn(r, access)
	}
	if !plexHomeSwitchAllowed || !canSignIn {
		delete(c, "plexHomeProfiles")
		delete(c, plexProfileEnrollFeature)
	}
	c["features"].(object)["liveCatchUp"] = i.catchUpFeature(r, v, live)
	if recording, ok := i.liveRecordingFeature(r, v, live); ok {
		c["features"].(object)["liveRecording"] = recording
	}
	downloads, ok := r.Context().Value(downloadCapabilityKey{}).(downloadCapability)
	if !ok {
		downloads = i.downloadsFeature(r.Context(), v)
	}
	c["features"].(object)["downloads"] = downloads
	if v != nil {
		c["searchKinds"], _ = i.searchKinds(r, v)
		if features, ok := c["features"].(object); ok {
			if _, available := i.profileIdentity(); available {
				features["profileSwitching"] = object{"available": true}
			}
			features["quickConnectApproval"] = object{"available": canSignIn && i.quickConnectApprovalAvailable(v)}
			adaptive := i.proactiveFallbackAvailableFor(v)
			features["proactiveFallback"] = object{"available": adaptive}
			features["adaptiveHLS"] = object{"available": adaptive, "serverHandoff": adaptive}
		}
	}
	if i.host.SecureOrigins != nil {
		if origins := i.host.SecureOrigins(r.Context(), r); len(origins) > 0 {
			c["secureOrigins"] = origins
		}
	}
	return c
}

// Check the refresh family on every media request, rather than waiting for the
// event subscription's expiry ticker. The broker still validates the URL grant
// and current title/source policy before accessing the shared byte engine.
func (i *instance) serveMedia(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/sessions/media/")
	id, tail, ok := strings.Cut(rest, "/")
	log := slog.Default()
	var sessionID, clientID string
	var viewerID int64
	logEnabled := i.host.LogEnabled
	if logEnabled == nil {
		logEnabled = log.Enabled
	}
	debug := logEnabled(r.Context(), slog.LevelDebug)
	recording := i.host.Support != nil && i.host.Support.Recording()
	if debug || recording {
		requestContext := r.Context()
		recorder := mediaRequestRecorders.Get().(*requestlog.Recorder)
		recorder.ResponseWriter = w
		w = recorder
		start := time.Now()
		defer func() {
			defer func() {
				*recorder = requestlog.Recorder{}
				mediaRequestRecorders.Put(recorder)
			}()
			if debug {
				logMediaRequest(log, r, recorder, start, tail, sessionID, clientID)
			}
			if recording && clientID != "" && recorder.Status >= 200 && recorder.Status < 300 {
				i.host.Support.Observe(frontend.DiagnosticEvent{
					Kind: frontend.DiagnosticKindRequest, Protocol: "vela", Route: "/sessions/media/*",
					DeviceKey: frontend.PlaybackClientID("vela", clientID), SessionKey: sessionID, ViewerID: viewerID,
					Method: r.Method, Status: recorder.Status, Bytes: recorder.Bytes, Duration: time.Since(start),
					Cancelled: requestContext.Err() != nil,
				})
			}
		}()
	}
	if grant, disc := discMediaGrant(tail); disc {
		if device, found := i.serveDiscMedia(w, r, id, grant); found {
			sessionID, clientID = id, device
		}
		return
	}
	i.mu.Lock()
	s := i.sessions[id]
	i.mu.Unlock()
	scopes, has := i.host.Identity.(frontend.GrantScopes)
	if !ok || s == nil || !has {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	now := time.Now()
	ended := !s.ended.IsZero() || (!s.previewExpires.IsZero() && !s.previewExpires.After(now))
	_, resource, _ := strings.Cut(tail, "/")
	if resource == "preview.mp4" && s.plan["purpose"] == "preview" {
		ended = !now.Before(s.previewRouteExpiryLocked())
	}
	scope, deviceID := s.scope, s.device
	s.mu.Unlock()
	sessionID, clientID = id, deviceID
	if ended {
		http.NotFound(w, r)
		return
	}
	viewer, err := scopes.GrantScopeCurrent(r.Context(), scope, frontend.Device{ID: deviceID})
	if err != nil || viewer == nil {
		http.NotFound(w, r)
		return
	}
	viewerID = viewer.ID
	ctx, cancel := i.watchProfileScope(r.Context(), scope, frontend.Device{ID: deviceID})
	defer cancel()
	r = r.WithContext(ctx)
	if strings.HasPrefix(tail, "archive/") {
		i.serveCatchUpMedia(w, r, viewer, s, strings.TrimPrefix(tail, "archive/"))
		return
	}
	if key, resource, ok := strings.Cut(tail, "/"); ok {
		if file, live := strings.CutPrefix(resource, "live/"); live && i.serveCatchUpHandoff(w, r, viewer, s, key, file) {
			return
		}
	}
	i.serveObservedMedia(w, r)
}
