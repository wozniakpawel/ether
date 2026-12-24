package mediabrowser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/activity"
	"github.com/braedonsaunders/ether/internal/frontend/kit/conformance"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/webclient"
)

// Jellyfin provides the native Jellyfin API on an independent surface.
type Jellyfin struct{ MachineID string }

func (Jellyfin) ReservedPaths() []string {
	return []string{mountPath("jellyfin"), webPath}
}

func (Jellyfin) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "jellyfin", Name: "Jellyfin", Version: "12.4.0", DefaultPort: 8096, SettingsSchema: frontend.MediaBrowserSchema(true)}
}
func (Jellyfin) ValidateSettings(s frontend.Settings) error { return validatePersonalSettings(s, true) }
func (f Jellyfin) Mount(ctx context.Context, host frontend.Host) (frontend.Instance, error) {
	return mount(ctx, host, f.MachineID, "jellyfin")
}

// Emby shares the MediaBrowser engine but has a separate identity and surface.
type Emby struct{ MachineID string }

func (Emby) ReservedPaths() []string {
	return []string{mountPath("emby"), webPath}
}

func (Emby) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "emby", Name: "Emby", Version: "4.10.2.0", DefaultPort: 8097, SettingsSchema: frontend.MediaBrowserSchema(false)}
}
func (Emby) ValidateSettings(s frontend.Settings) error { return validatePersonalSettings(s, false) }
func (f Emby) Mount(ctx context.Context, host frontend.Host) (frontend.Instance, error) {
	return mount(ctx, host, f.MachineID, "emby")
}
func mount(ctx context.Context, host frontend.Host, machineID string, protocol frontend.Protocol) (frontend.Instance, error) {
	if machineID == "" || host.Identity == nil {
		return nil, fmt.Errorf("%s requires server identity and authentication", protocol)
	}
	sum := sha256.Sum256([]byte("ether:" + string(protocol) + ":" + machineID))
	info := PublicInfo{ID: hex.EncodeToString(sum[:16]), ServerName: "Ether", Version: "12.4.0", ProductName: "Jellyfin Server"}
	if protocol == "emby" {
		info.Version = "4.10.2.0"
		info.ProductName = "Emby Server"
	}
	r := &route.Router{}

	life, cancel := context.WithCancel(ctx)
	inst := &instance{host: host, info: info, router: r, protocol: protocol, life: life, cancel: cancel, extraClient: newExtraHTTPClient(host.DirectProxy), anon: newAnonIndex(), plays: foregroundPlays}
	if protocol == "jellyfin" && host.ClientsDir != "" {
		inst.webClient = webclient.New(filepath.Join(host.ClientsDir, "jellyfin-web"), host.MetadataHTTP)
		inst.webClient.ReadOnly = host.ClientsDirReadOnly
		// Turning Jellyfin on (setup, the Apps page, or a start with it
		// enabled) fetches the official Jellyfin Web build in the background,
		// so the first app that loads /web finds it ready. An installed
		// build is reused with no network; a read-only directory never downloads.
		inst.webClient.Begin()
	}
	if host.PageFreshness != nil {
		inst.pages = newBrowseCache()
	}
	r.SetMiddleware(inst.routeMiddleware)
	r.SetFallback(func(w http.ResponseWriter, req *http.Request, status int) {
		inst.requestLog(route.Route{Pattern: "<unmatched>"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mediaBrowserError(w, r, status)
		})).ServeHTTP(w, req)
	})
	unmatched := &unmatchedLogger{}
	r.SetUnmatched(func(req *http.Request, status int) { unmatched.log(inst, req, status) })
	mounted := false
	defer func() {
		if !mounted {
			cancel()
		}
	}()
	if err := publicRoutes(r, func() PublicInfo {
		current := info
		current.SetupComplete = host.Identity.SetupComplete()
		if host.Config != nil {
			current.ServerName = frontend.AdvertisedName(host.Config())
		}
		current.LoginHint = inst.loginHint
		if protocol == "jellyfin" {
			current.BrandingCSS = inst.brandingCSS
		}
		return current
	}, inst.publicViewers, host.ClientIP, host.Origin, host.SurfaceURL, inst.webClient, inst.playbackLAN); err != nil {
		return nil, err
	}

	if err := r.Handle("GET", "/Items/{itemId}/Images", http.HandlerFunc(inst.itemImages)); err != nil {
		return nil, err
	}

	if err := r.Handle("POST", "/Items/{itemId}/Images/{imageType}", http.HandlerFunc(inst.uploadImage)); err != nil {
		return nil, err
	}

	if err := r.Handle("POST", "/Items/{itemId}/Refresh", http.HandlerFunc(inst.refreshItem)); err != nil {
		return nil, err
	}

	for _, route := range []struct {
		path   string
		handle http.HandlerFunc
	}{
		{"/Items/RemoteSearch/Movie", inst.searchRemoteMatch(frontend.TypeMovie)},
		{"/Items/RemoteSearch/Series", inst.searchRemoteMatch(frontend.TypeShow)},
		{"/Items/RemoteSearch/Apply/{itemId}", inst.applyRemoteMatch},
	} {
		if err := r.Handle("POST", route.path, route.handle); err != nil {
			return nil, err
		}
	}

	for _, method := range []string{"GET", "HEAD"} {
		if err := r.Handle(method, "/Items/{itemId}/Images/{imageType}", http.HandlerFunc(inst.image)); err != nil {
			return nil, err
		}
		if err := r.Handle(method, "/Items/{itemId}/Images/{imageType}/{index}", http.HandlerFunc(inst.image)); err != nil {
			return nil, err
		}
		if err := r.Handle(method, "/Users/{userId}/Images/Primary", http.HandlerFunc(inst.userImage)); err != nil {
			return nil, err
		}
		if err := r.Handle(method, "/Users/{userId}/Images/Primary/{index}", http.HandlerFunc(inst.userImage)); err != nil {
			return nil, err
		}
		if err := r.Handle(method, "/UserImage", http.HandlerFunc(inst.userImage)); err != nil {
			return nil, err
		}
	}
	for _, method := range []string{"GET", "POST"} {
		if err := r.Handle(method, "/DisplayPreferences/{id}", http.HandlerFunc(inst.displayPreferences)); err != nil {
			return nil, err
		}
	}
	if err := r.Handle("GET", "/LiveTv/Info", http.HandlerFunc(inst.liveTVInfo)); err != nil {
		return nil, err
	}
	if err := r.Handle("GET", "/LiveTv/GuideInfo", http.HandlerFunc(inst.liveTVGuideInfo)); err != nil {
		return nil, err
	}
	if protocol == "emby" {
		if err := r.Handle("GET", "/LiveTv/ChannelTags", http.HandlerFunc(inst.channelTags)); err != nil {
			return nil, err
		}
	}
	if err := r.Handle("GET", "/LiveTv/Channels", http.HandlerFunc(inst.channels)); err != nil {
		return nil, err
	}
	if err := r.Handle("GET", "/LiveTv/Channels/{id}", http.HandlerFunc(inst.channel)); err != nil {
		return nil, err
	}
	if err := r.Handle("POST", "/LiveTv/Programs", http.HandlerFunc(inst.postProgrammes)); err != nil {
		return nil, err
	}
	if err := r.Handle("GET", "/LiveTv/Programs", http.HandlerFunc(inst.programmes)); err != nil {
		return nil, err
	}
	if err := r.Handle("GET", "/LiveTv/Programs/Recommended", http.HandlerFunc(inst.recommendedProgrammes)); err != nil {
		return nil, err
	}
	if err := r.Handle("GET", "/LiveTv/Programs/{id}", http.HandlerFunc(inst.programme)); err != nil {
		return nil, err
	}
	for _, path := range []string{"/LiveTv/Recordings", "/LiveTv/Recordings/Series", "/LiveTv/Recordings/Groups"} {
		if err := r.Handle("GET", path, http.HandlerFunc(inst.recordings)); err != nil {
			return nil, err
		}
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range []string{
			"/Videos/{id}/{source}/Subtitles/{index}/{name}",
			"/Videos/{id}/{source}/Subtitles/{index}/{start}/{name}",
		} {
			if err := r.Handle(method, path, http.HandlerFunc(inst.subtitle)); err != nil {
				return nil, err
			}
		}
		if protocol == "emby" {
			if err := r.Handle(method, "/Items/{id}/{source}/Subtitles/{index}/{name}", http.HandlerFunc(inst.embyItemSubtitle)); err != nil {
				return nil, err
			}
		}
	}
	if protocol == "jellyfin" {
		if err := r.Handle(http.MethodGet, "/Audio/{id}/Lyrics", http.HandlerFunc(inst.audioLyrics)); err != nil {
			return nil, err
		}
	}
	if err := inst.playbackRoutes(); err != nil {
		return nil, err
	}
	if err := r.Handle(http.MethodGet, "/GetUtcTime", http.HandlerFunc(inst.utcTime)); err != nil {
		return nil, err
	}
	if err := inst.syncPlayRoutes(); err != nil {
		return nil, err
	}
	if err := inst.mutationRoutes(); err != nil {
		return nil, err
	}
	if err := inst.browseRoutes(); err != nil {
		return nil, err
	}
	if err := inst.webSigninRoutes(); err != nil {
		return nil, err
	}
	if err := inst.routes(); err != nil {
		return nil, err
	}
	if err := inst.dashboardRoutes(); err != nil {
		return nil, err
	}
	if err := inst.adminRoutes(); err != nil {
		return nil, err
	}
	mounted = true
	return inst, nil
}

type instance struct {
	detailBursts  frontend.DetailBurstTracker
	protocol      frontend.Protocol
	life          context.Context
	cancel        context.CancelFunc
	workMu        sync.Mutex
	work          activity.Tracker
	host          frontend.Host
	info          PublicInfo
	router        *route.Router
	pages         *browseCache
	homeBuilds    mediaHomeCache
	itemJSON      itemJSONCache
	bookFiles     bookFileCache
	listed        listedParents
	credits       playCredits
	personal      personalIdentityCache
	views         viewFactCache
	extraClient   *http.Client
	extraGrants   extraStreamGrants
	introsPlaying frontend.PrerollSequences
	introStarts   introStarts
	listings      searchListings
	// webClient installs and serves the official Jellyfin Web build. Nil on
	// Emby and when the host supplies no clients directory.
	webClient               *webclient.Installer
	anon                    *anonIndex
	keyReveals              apiKeyRevealStore
	unsupportedPolicyLogged sync.Map
	// subtitleLists records whether the last item source sent to a viewer
	// listed subtitle tracks (see subtitle_lists.go).
	subtitleLists  subtitleListShown
	timelineMisses timelineMissLog
	// clientLogUploads counts client log uploads being read or stored.
	clientLogUploads atomic.Int32
	findroidOffers   findroidOffers
	rokuSegments     rokuSegmentSources
	// plays counts foreground play preparations; background saves wait for
	// them (see play_preparation.go). Nil never waits.
	plays *playPreparations
}

func (i *instance) Handler() http.Handler {
	var inner http.Handler = i.router
	next := StripPrefix("/"+string(i.protocol), inner)
	if i.protocol == "jellyfin" {
		// Stored blurhashes and dimensions are joined on every request. This
		// budget only covers hashing already in flight, and the page cache
		// clears it before a fill so the cache is never held open for it.
		inner := next
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := frontend.WithSynchronousArtworkBlurHash(r.Context(), 100*time.Millisecond)
			inner.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	// Jellyfin and Emby both answer cross-origin requests (Jellyfin's
	// default CorsHosts is "*"): web-based clients served from another
	// origin, such as desktop wrappers around a web app, preflight every
	// call and give up before connecting without these headers.
	jellyfin := i.protocol == "jellyfin"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Jellyfin's CORS middleware only answers requests that carry an
		// Origin (recorded server responses have no CORS headers otherwise).
		if jellyfin && r.Header.Get("Origin") == "" {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Expose-Headers", frontend.EncoderPacedHeader)
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Accept, Accept-Language, Authorization, Cache-Control, Content-Disposition, Content-Encoding, Content-Language, Content-Length, Content-MD5, Content-Range, Content-Type, Date, Host, If-Match, If-Modified-Since, If-None-Match, If-Unmodified-Since, Origin, OriginToken, Pragma, Range, Slug, Transfer-Encoding, Want-Digest, X-MediaBrowser-Token, X-Emby-Token, X-Emby-Client, X-Emby-Client-Version, X-Emby-Device-Id, X-Emby-Device-Name, X-Emby-Authorization, X-MediaBrowser-Client, X-MediaBrowser-Device-Id, X-Emby-Device-Screen-Resolution, X-Emby-Device-Pixel-Ratio, X-MediaBrowser-Device-Screen-Resolution, X-MediaBrowser-Device-Pixel-Ratio")
		h.Set("Access-Control-Allow-Private-Network", "true")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (i *instance) listenerPort() int {
	settings := frontend.Settings{}
	if i.host.Config != nil {
		settings = i.host.Config()
	}
	if n, ok := settings["port"].(float64); ok && n > 0 && n <= 65535 {
		return int(n)
	}
	if i.protocol == "emby" {
		return 8097
	}
	return 8096
}
func mountPath(protocol frontend.Protocol) string { return "/" + string(protocol) }

func (i *instance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Address: fmt.Sprintf(":%d", i.listenerPort())}, {Shared: true, PathPrefix: mountPath(i.protocol)}}
}

// UDP discovery is multiplexed by the host via DiscoveryResponder.
func (i *instance) Discovery() []frontend.Announcer { return nil }
func (i *instance) Status(context.Context) frontend.Status {
	ready := false
	if i.webClient != nil {
		st, _ := i.webClient.State()
		ready = st == webclient.StatusReady
	}
	return frontend.Status{WebPlayerReady: ready, TargetVersion: i.info.Version, Conformance: conformance.Status(string(i.protocol), i.info.Version)}
}

// startBackground admits work only while the instance is live. Serialize
// admission with Close so no worker can start after the shutdown wait.
func (i *instance) startBackground(run func(context.Context)) bool {
	i.workMu.Lock()
	defer i.workMu.Unlock()
	if i.life.Err() != nil {
		return false
	}
	i.work.Add()
	go func() {
		defer i.work.Done()
		run(i.life)
	}()
	return true
}

// BackgroundBusy includes delayed row credits before their worker starts.
func (i *instance) BackgroundBusy() int {
	i.personal.mu.Lock()
	pending := len(i.personal.pending)
	i.personal.mu.Unlock()
	if i.work.Idle() != nil {
		pending++
	}
	return pending
}

func (i *instance) Close(context.Context) error {
	i.workMu.Lock()
	i.cancel()
	i.workMu.Unlock()
	i.personal.mu.Lock()
	if i.personal.issueTimer != nil {
		i.personal.issueTimer.Stop()
	}
	pending := i.takePersonalCreditsLocked()
	i.personal.mu.Unlock()
	for _, credit := range pending {
		credit.done()
	}
	i.flushBackground()
	return nil
}

// flushBackground waits for the current batch of admitted workers without
// canceling it. Delayed credits enter the tracker when their timer fires.
func (i *instance) flushBackground() {
	if idle := i.work.Idle(); idle != nil {
		<-idle
	}
}

func (i *instance) BackgroundSignals() []<-chan struct{} {
	i.personal.mu.Lock()
	pending := i.personal.creditsReady
	i.personal.mu.Unlock()
	return []<-chan struct{}{pending, i.work.Idle()}
}
