package app

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/cachefill"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/spike"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
)

func (a *App) buildIntegrations(ctx context.Context, cfg config.Config) error {
	var err error
	step := a.startupStep("managed cache")
	var sharedShelf *cachefill.SharedStore
	if a.cache.Shared() {
		sharedShelf = cachefill.NewSharedStore(a.db, a.cacheNodeID())
	}
	a.cachefill, err = cachefill.New(a.cache.Directory(), cachefill.Deps{
		Shared:            sharedShelf,
		Allowed:           a.safety.ScheduledAllowedInContext,
		WatchlistPosition: a.cacheWatchlistPosition,
		WatchlistIntents:  a.cacheWatchlistIntents,
		WatchlistDone:     a.cacheWatchlistDone,
		WatchlistDefer:    a.cacheWatchlistDefer,
		Catalog:           a.catalog, Resolver: a.resolver, Engine: a.media, Cache: a.cache,
		State: a.state, Household: a.cacheHousehold,
		Config: a.runningCacheConfig, Owner: a.users.Owner,
		Active: func() bool {
			if len(a.playback.Sessions()) > 0 {
				return true
			}
			if a.cache.Shared() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return len(a.playback.RemoteSessions(ctx)) > 0
			}
			return false
		},
		FreeBytes: func() (int64, error) {
			if usage := a.cache.NASDiskUsage(); usage != nil {
				_, free, err := usage()
				return free, err
			}
			return admin.DiskFree(a.cache.Directory())
		},
		Remember: a.playback.Remember, Logger: a.log.With("component", "managed-cache"),
	})
	a.optionalStartup(ctx, "managed-cache", "Cache warming", err)
	step()
	step = a.startupStep("notifications and insights")
	a.buildInsights()
	a.optionalStartup(ctx, "push", "Push notifications", a.notifications.InitializePush(ctx))
	a.buildDiscovery()
	a.episodeorder = episodeorder.New(a.db, a.tmdb, a.catalog)
	a.closers = append(a.closers, a.episodeorder.StartGroupWrites(a.log))
	a.catalog.SetMetadataEpisodeGroupMapping(a.episodeorder.MetadataGroupMapping)
	a.buildUploadBudget()
	step()
	step = a.startupStep("live TV and calendar")
	a.optionalStartup(ctx, "live-tv", "Live TV", a.buildLiveTV())
	a.buildCalendar()
	a.cfg.Subscribe(a.applyConfig)

	step()
	step = a.startupStep("availability and previews")
	a.buildExtras()
	a.optionalStartup(ctx, "prerolls", "Pre-rolls", a.buildPrerolls())
	step()
	step = a.startupStep("plugins and extensibility")
	err = a.buildExtensibility(ctx, cfg)
	step()
	if err != nil {
		return err
	}
	step = a.startupStep("row options and DVR library")
	a.optionalStartup(ctx, "row-options", "Home screen row settings", a.personalize.MigrateEtherRowOptions(ctx))
	a.optionalStartup(ctx, "plugin-rows", "Add-on rows", a.collections.PruneEtherRowPlugins(ctx))
	a.buildDVRLibrary(ctx)
	step()
	step = a.startupStep("seek previews and local playback")
	if a.transcoder != nil {
		if a.subtitles != nil {
			a.subtitles.SetFFmpeg(a.transcoder.FFmpegPath())
		}
		previews := transcode.NewThumbnails(transcode.ThumbOptions{
			FFmpeg: a.transcoder.FFmpegPath(), Logger: a.log,
			CacheDir: filepath.Join(a.opts.DataDir, "seek-previews-v1"),
			OnDemand: true, Disabled: !cfg.Transcode.SeekPreviews,
			WaitForPlayback: a.waitForPreviewCapacity,
			PreviewInput:    a.previewInput,
			StoredPreview:   a.storedPreview,
			IndexedPreviewInput: func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
				return a.playback.IndexedPreviewInput(ctx, input, at)
			},
			Hardware: a.transcoder.PreviewHardware,
		})
		a.transcoder.SetSeekPreviewTap(previews)
		a.cfg.Subscribe(func(c config.Config) { previews.SetPreviewEnabled(c.Transcode.SeekPreviews) })
		a.trickplay = trickplay.New(previews)
		a.closers = append(a.closers, func() { _ = a.trickplay.Close() })
	}
	a.frontendClients = newFrontendClients(a.db, a.log.With("component", "frontend-clients"), nil)
	a.closers = append(a.closers, a.frontendClients.Close)
	_, envFilesSet, testFilesErr := config.EnvSpikeLocalFiles()
	if len(cfg.Spike.LocalFiles) == 0 && cfg.Spike.Enabled && !envFilesSet {
		a.log.Warn("No test files were added. Ether will start with its usual library.")
	}
	if len(cfg.Spike.LocalFiles) > 0 {
		a.spikeLibrary, testFilesErr = spike.New(ctx, a.cfg.Read, spike.Options{Logger: a.log.With("component", "spike")})
	}
	a.optionalStartup(ctx, "test-files", "Test files", testFilesErr)
	if a.spikeLibrary != nil {
		if mgr, ok := a.spikeLibrary.Playback().(*playback.Manager); ok && mgr != nil {
			mgr.Subscribe(func(playback.Event) {
				a.notifySessionsChanged()
			})
		}
		a.closers = append(a.closers, func() { _ = a.spikeLibrary.Close() })
	}
	if a.transcoder != nil && a.spikeLibrary == nil {
		download, err := a.transcoder.NewDownloadRemuxer(cfg.Downloads)
		a.optionalStartup(ctx, "offline-downloads", "Offline downloads", err)
		if err == nil {
			a.downloadRemuxer = download
		}
	}
	step()
	step = a.startupStep("client adapters")
	a.frontends, err = newFrontendRuntime(a, cfg)
	if err != nil {
		return fmt.Errorf("front-end registry: %w", err)
	}
	a.closers = append(a.closers, a.frontends.close)
	a.cfg.Subscribe(a.frontends.reconcile)
	step()
	step = a.startupStep("console and media routes")
	consoleMux := http.NewServeMux()
	consoleMux.HandleFunc("POST "+arrWebhookRoute+"{connection}", a.receiveArrEvent)
	console := a.buildAdmin()
	if a.clustered() && a.catalog != nil {
		console = withCatalogueRevision(console, a.catalog.PrepareCatalogueRequest)
	}
	consoleMux.Handle("/ether/", a.perf.wrap("console", console))
	a.mountExtensibility(consoleMux)
	consoleRedirect := a.consoleRedirect()
	consoleMux.Handle("/ether", consoleRedirect)
	consoleMux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			consoleRedirect.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	a.consoleHandler = consoleMux

	a.arrDownloads = &arrdownload.Service{DB: a.db, Lookup: a.downloadConnection, Source: arrDownloadSource{a}}
	mux := http.NewServeMux()
	mux.Handle(arrdownload.Prefix, arrdownload.Handler{
		Backend: a.arrDownloads,
		ArticlePrefixEnabled: func() bool {
			return a.cfg.Get().Usenet.ServeArticlePrefix
		},
	})
	a.mountAdapterMedia(mux)
	gateConsole := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !a.consoleOnMain() {
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	mux.Handle("/ether/", gateConsole(consoleMux))
	mux.Handle("/ether", gateConsole(consoleMux))
	mux.Handle("/.well-known/oauth-protected-resource", gateConsole(consoleMux))
	mux.Handle("/.well-known/oauth-protected-resource/ether/mcp", gateConsole(consoleMux))
	mux.Handle("/.well-known/oauth-authorization-server", gateConsole(consoleMux))
	frontendHandler := a.frontends.plexHandler()
	mux.Handle("/", browserRootRedirectWhen(a.consoleOnMain, frontendHandler))
	a.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Roku sends an empty show ID with an explicit episode anchor. Let the
		// MediaBrowser router handle that registered path before ServeMux cleans it.
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "//") &&
			(strings.EqualFold(r.URL.Path, "/jellyfin/shows//episodes") || strings.EqualFold(r.URL.Path, "/emby/shows//episodes")) {
			if h := a.frontends.control.listeners.sharedHandler(r.URL.Path); h != nil {
				h.ServeHTTP(w, r)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
	step()
	return nil
}

// consoleOnMain reports whether /ether and its console APIs are currently
// served on Ether's main (Plex) port. Always true unless a dedicated console
// listener is bound and DisableConsoleOnMainPort is enabled.
func (a *App) consoleOnMain() bool {
	if f := a.front.Load(); f != nil {
		return f.consoleOnMain.Load()
	}
	return true
}

func (a *App) consoleListenerStatus() admin.ConsoleListenerStatus {
	if f := a.front.Load(); f != nil {
		return f.consoleStatus()
	}
	cfg := a.cfg.Get()
	return admin.ConsoleListenerStatus{
		ConfiguredPort: cfg.Server.ConsolePort,
		ActivePort:     0,
		MainPort:       cfg.Server.Port,
		OnMainPort:     true,
	}
}

// browserRootRedirectWhen sends a person who types the server's address into a
// browser to the console instead of Plex's 401. Only a bare GET or HEAD of
// "/" that asks for HTML and carries nothing of Plex's (no X-Plex-* header,
// no query) is redirected; every client request reaches Plex unchanged.
func browserRootRedirectWhen(allow func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (allow == nil || allow()) && isBrowserRootRequest(r) {
			http.Redirect(w, r, "/ether/", http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isBrowserRootRequest(r *http.Request) bool {
	if r.URL.Path != "/" || r.URL.RawQuery != "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	for k := range r.Header {
		if len(k) >= len("X-Plex-") && strings.EqualFold(k[:len("X-Plex-")], "X-Plex-") {
			return false
		}
	}
	for _, part := range strings.Split(strings.Join(r.Header.Values("Accept"), ","), ",") {
		mt, _, _ := strings.Cut(part, ";")
		if strings.EqualFold(strings.TrimSpace(mt), "text/html") {
			return true
		}
	}
	return false
}
