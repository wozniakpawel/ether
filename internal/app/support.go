package app

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/logfile"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/speedtest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/shirou/gopsutil/v4/process"
)

func (a *App) supportDeps() diagnostics.Deps {
	started := time.Now()
	container := containerHint()
	return diagnostics.Deps{
		ClientSourceNames: a.clientDiagnosticSourceNames,
		CheckClientRate:   a.checkClientDiagnosticRate,
		SaveClientCapture: a.saveClientDiagnostic,
		LoadClientCapture: a.loadClientDiagnostic,
		LoadClientArchive: a.loadClientDiagnosticArchive,
		ClientReceived:    a.logClientDiagnostic,

		Now:                   parityClock(),
		Version:               a.opts.Version,
		Commit:                updater.Commit,
		CommitDate:            updater.Date,
		Platform:              runtime.GOOS + "/" + runtime.GOARCH,
		Container:             container,
		InstallType:           supportInstallType(container),
		Uptime:                func() time.Duration { return time.Since(started) },
		Resources:             a.supportResources,
		Secrets:               func() []string { return supportSecrets(a.cfg.Read()) },
		Settings:              func() (diagnostics.Settings, error) { return a.supportSettings(a.cfg.Read()), nil },
		Sessions:              a.supportSessions,
		RecentPlaybackDevices: a.supportPlaybackDevices,
		Hardware:              a.supportHardware,
		Storage:               a.supportStorage,
		Connectivity: func() (diagnostics.ConnectivityFact, error) {
			fact := supportConnectivity(a.cfg.Read())
			if a.registrar != nil {
				st := a.remoteStatus(context.Background())
				if d := st.TokenDiagnostics; d != nil {
					fact.PlexRegistration = map[string]any{
						"serverTokenRequired": st.ServerTokenRequired, "tokenPresent": d.TokenPresent,
						"serverResourcesStatus": d.ResourcesStatus, "ownerResourcesStatus": d.OwnerResourcesStatus,
						"ownerCredentialAvailable": d.OwnerCredentialAvailable,
						"matchingDevices":          d.MatchingDevices, "sameNameServers": d.SameNameServers,
						"tokenMatchesDevice": d.TokenMatchesDevice, "owned": d.Owned,
						"deviceTokenPresent": d.DeviceTokenPresent, "claimIdentityMatchesConfig": d.ClaimIdentityMatchesConfig,
						"provides": d.Provides, "product": d.Product, "sourceTitlePresent": d.SourceTitlePresent,
						"claimResponseShapes": d.ClaimResponseShapes,
					}
				}
			}
			return fact, nil
		},
		Viewer:        a.supportViewer,
		UsenetSpeed:   a.supportUsenetSpeed,
		DebridSpeed:   func() map[string]speedtest.Result { return a.supportProviderSpeed("debrid") },
		LogExtract:    a.supportLogs,
		ReleaseSearch: a.supportReleaseSearch,
	}
}

func (a *App) supportResources() diagnostics.ResourceFacts {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fact := diagnostics.ResourceFacts{
		HeapAllocBytes:        mem.HeapAlloc,
		HeapInUseBytes:        mem.HeapInuse,
		HeapIdleRetainedBytes: mem.HeapIdle - mem.HeapReleased,
		GoMemoryLimitBytes:    hoststat.MemoryTargetBytes(),
	}
	if self, err := process.NewProcess(int32(os.Getpid())); err == nil {
		if info, err := self.MemoryInfo(); err == nil && info != nil {
			fact.ProcessRSSBytes = &info.RSS
		}
	}
	if a.memoryCache != nil {
		cache := a.memoryCache.Stats()
		fact.MemoryCacheBudgetBytes = &cache.RequestedBytes
		fact.MemoryCacheLimitBytes = &cache.LimitBytes
		fact.MemoryCacheUsedBytes = &cache.UsedBytes
	}
	if a.engine != nil {
		cache := a.engine.Stats()
		fact.DecodedSegmentBytes = &cache.HotBytes
	}
	if a.cache != nil && !a.cache.Shared() {
		used, budget := a.cache.Usage()
		fact.LocalDiskCacheUsedBytes, fact.LocalDiskCacheBudgetBytes = &used, &budget
	}
	if a.users != nil {
		if viewers, err := a.users.Users(context.Background()); err == nil {
			active := len(viewers)
			fact.ActiveViewers = &active
		}
	}
	return fact
}

func (a *App) supportPlaybackDevices(ctx context.Context, since time.Time, limit int) ([]diagnostics.Event, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT d.client_identifier, d.name, d.platform, d.app_version, d.last_seen,
		       p.user_id, p.product, p.model, p.device_match
		FROM (
		    SELECT client_identifier, name, platform, app_version, last_seen, latest_play_id
		    FROM stats_device_registry
		    WHERE last_seen>? AND client_identifier<>''
		    ORDER BY last_seen DESC, id DESC LIMIT ?
		) d JOIN stats_plays p ON p.id=d.latest_play_id`, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]diagnostics.Event, 0, limit)
	for rows.Next() {
		e := diagnostics.Event{Kind: diagnostics.KindDevice}
		var seen int64
		var device string
		if err := rows.Scan(&e.DeviceKey, &e.DeviceName, &e.Platform, &e.AppVersion, &seen,
			&e.ViewerID, &e.Product, &e.Model, &device); err != nil {
			return nil, err
		}
		e.Time = time.Unix(seen, 0).UTC()
		e.DeviceName = cmp.Or(e.DeviceName, device)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (a *App) observeSupportPlayback(ev playback.Event) {
	p := ev.Session
	if a.support == nil || p == nil || p.Client.Protocol != "vela" || p.Client.NoPlaybackTelemetry || p.UserID == 0 {
		return
	}
	kind := diagnostics.KindDevice
	switch ev.Kind {
	case "start":
		kind = diagnostics.KindSourceChosen
	case "stop":
		// Keep a device whose playback outlasted the recent-device window.
	default:
		return
	}
	a.support.Observe(diagnostics.Event{
		Time: ev.At, Kind: kind, Protocol: "vela", ViewerID: p.UserID, SessionKey: p.ID,
		DeviceKey: cmp.Or(p.Client.ClientID, p.ClientID), DeviceName: cmp.Or(p.Client.DeviceName, p.Client.Device),
		Product: p.Client.Product, Platform: p.Client.Platform, AppVersion: p.Client.Version,
		Model: p.Client.Model, Decision: string(p.Decision), Title: p.TitleName, Username: p.Username,
	})
}

func supportSecrets(cfg config.Config) []string {
	out := config.ProtectedValues(cfg)
	for _, variable := range []string{"ETHER_DATABASE_URL", config.PlexClaimEnv} {
		if v := strings.TrimSpace(os.Getenv(variable)); v != "" {
			out = append(out, v)
		}
	}
	for _, key := range []string{tmdb.EnvKey(), tvdb.EnvKey(), fanart.EnvKey(), tmdb.EnvDefaultKey(), tvdb.EnvDefaultKey(), strings.TrimSpace(tmdb.BundledKey), strings.TrimSpace(tvdb.BundledKey)} {
		if key != "" {
			out = append(out, key)
		}
	}
	if v, err := config.EnvAIAPIKey(); err == nil && v != "" {
		out = append(out, v)
	}
	return out
}

func (a *App) supportSettings(cfg config.Config) diagnostics.Settings {
	name, height, hdr := profileFacts(cfg, cfg.Quality.Default)
	out := diagnostics.Settings{
		LogLevel:              cfg.Server.LogLevel,
		FriendlyName:          cfg.Server.FriendlyName,
		QualityDefault:        cfg.Quality.Default,
		QualityRemote:         cfg.Quality.DefaultAway,
		ProfileName:           name,
		ProfileMaxHeight:      height,
		ProfileAllowHDR:       hdr,
		VideoTranscoding:      cfg.Transcode.VideoTranscoding,
		HWAccel:               cfg.Transcode.HWAccel,
		MaxTranscodes:         cfg.Transcode.MaxTranscodes,
		RemoteMaxBitrateKbps:  cfg.Transcode.RemoteMaxBitrateKbps,
		SecureConnections:     cfg.Plex.SecureConnections,
		RemoteAccess:          cfg.Plex.RemoteAccess,
		CertificateConfigured: cfg.Plex.CertFile != "" || cfg.Plex.KeyFile != "",
		CacheBudgetBytes:      cfg.Cache.BudgetBytes,
		ReleaseMode:           cfg.Availability.EffectiveMode(),
		ShowUpcomingEpisodes:  cfg.Catalog.ShowUpcomingEpisodes,
		ShowUpcomingMovies:    cfg.Catalog.ShowUpcomingMovies,
		VisibilityDefault:     "show",
	}
	if a.transcoder != nil {
		limit := a.transcoder.EncoderLimitStatus()
		out.EffectiveMaxTranscodes = &limit.Effective
		out.AutomaticLimitMeasured = limit.Measured
	}
	pol := a.loadLibraryPolicies(context.Background())
	if pol.MovieDefault == "hide" && pol.ShowDefault == "hide" {
		out.VisibilityDefault = "hide"
	}
	allRules := append(append([]core.LibraryExclusion{}, pol.MovieRules...), pol.ShowRules...)
	for _, r := range allRules {
		if len(out.CatalogRules) >= 100 {
			out.CatalogRulesTruncated = true
			break
		}
		rule := diagnostics.CatalogRuleFact{Action: r.Action, MediaType: r.MediaType, Match: r.Match, Scope: r.Scope}
		for _, c := range r.Rules {
			if len(rule.Conditions) >= 50 {
				out.CatalogRulesTruncated = true
				break
			}
			value := ""
			if len(c.Value) <= 4096 {
				value = string(c.Value)
			} else {
				out.CatalogRulesTruncated = true
			}
			rule.Conditions = append(rule.Conditions, diagnostics.CatalogConditionFact{Field: c.Field, Op: c.Op, Value: value})
		}
		out.CatalogRules = append(out.CatalogRules, rule)
	}
	return out
}

func profileFacts(cfg config.Config, name string) (string, int, bool) {
	for _, p := range cfg.Quality.Profiles {
		if p.Name == name {
			return p.Name, p.MaxHeight, p.AllowHDR
		}
	}
	return name, 0, false
}

func (a *App) supportSessions(deviceKey string) ([]diagnostics.SessionFact, int, error) {
	if a.playback == nil {
		return nil, 0, errors.New("playback unavailable")
	}
	var matched []diagnostics.SessionFact
	omitted := 0
	for _, s := range a.playback.Sessions() {
		if s == nil {
			continue
		}
		if deviceKey == "" || s.Client.ClientID != deviceKey {
			omitted++
			continue
		}
		state := "open"
		if s.ViewOffset != nil {
			state = "reported"
		}
		matched = append(matched, diagnostics.SessionFact{
			DeviceKey:    s.Client.ClientID,
			State:        state,
			Decision:     string(s.Decision),
			Title:        s.TitleName,
			Username:     s.Username,
			Bytes:        s.BytesServed,
			ChapterCount: s.ProbedChapterCount(),
		})
	}
	return matched, omitted, nil
}

func (a *App) supportHardware() (diagnostics.HardwareFact, error) {
	if a.transcoder == nil {
		return diagnostics.HardwareFact{}, errors.New("transcoder unavailable")
	}
	hw := a.transcoder.HWAccel()
	return diagnostics.HardwareFact{Name: hw.Name, FFmpeg: a.transcoder.Version(), Available: hw.Name != "" && hw.Name != "none"}, nil
}

func (a *App) supportStorage() (diagnostics.StorageFact, error) {
	cfg := a.cfg.Get()
	fact := diagnostics.StorageFact{CacheBudgetBytes: cfg.Cache.BudgetBytes}
	collectDatabaseStorage(a.db, &fact)
	collectStorageDetail(a.db, a.opts.DataDir, cfg.Catalog, &fact)
	fact.Filesystem = supportFilesystem(a.opts.DataDir)
	if a.cache != nil {
		dir := a.cache.Directory()
		fact.CacheFilesystem = supportFilesystem(dir)
		if free, err := admin.DiskFree(dir); err == nil {
			fact.CacheFreeBytes = free
			fact.CacheFreeKnown = true
		}
	}
	if info, err := livestat.Stat(filepath.Join(a.opts.DataDir, "ether.db")); err == nil {
		fact.DatabaseBytes = info.Size()
		fact.DatabaseKnown = true
	}
	// The WAL that SQLite writes, named by the connection. One that is
	// there and cannot be measured is unknown, never 0 bytes.
	if a.db != nil && store.DialectOf(a.db) == store.SQLite {
		if size, err := store.WALSize(context.Background(), a.db); err == nil {
			fact.WALBytes = size
			fact.WALKnown = true
		}
	}
	if free, err := admin.DiskFree(a.opts.DataDir); err == nil {
		fact.DiskFreeBytes = free
		fact.DiskFreeKnown = true
	}
	return fact, nil
}

func supportConnectivity(cfg config.Config) diagnostics.ConnectivityFact {
	return diagnostics.ConnectivityFact{
		RemoteAccess:          cfg.Plex.RemoteAccess,
		SecureConnections:     cfg.Plex.SecureConnections,
		CertificateConfigured: cfg.Plex.CertFile != "" || cfg.Plex.KeyFile != "",
		PublicPort:            cfg.Plex.PublicPort,
	}
}

func (a *App) supportLogs(q diagnostics.LogQuery) ([]diagnostics.LogRecord, bool, error) {
	if q.MaxLines <= 0 {
		q.MaxLines = 200
	}
	var out []diagnostics.LogRecord
	truncated := false
	add := func(rec diagnostics.LogRecord) {
		if !diagnostics.LogCorrelated(rec, q) {
			return
		}
		if len(out) >= q.MaxLines {
			truncated = true
			return
		}
		out = append(out, rec)
	}
	if a.logs != nil {
		for _, e := range a.logs.Entries(0, "", "") {
			add(diagnostics.LogRecord{Time: e.Time, Level: e.Level, Message: e.Message, Attrs: e.Attrs})
		}
	}
	logfile.Flush()
	path := filepath.Join(a.opts.DataDir, "logs", logfile.MainLogName)
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, truncated, nil
		}
		return out, truncated, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return out, truncated, err
	}
	const tail = 64 << 10
	skipPartial := false
	if info.Size() > tail {
		if _, err := f.Seek(info.Size()-tail, io.SeekStart); err != nil {
			return out, truncated, err
		}
		skipPartial = true
		truncated = true
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 256<<10)
	for sc.Scan() {
		if skipPartial {
			skipPartial = false
			continue
		}
		rec, ok := diagnostics.ParseLogLine(sc.Text())
		if !ok {
			continue
		}
		add(rec)
	}
	if err := sc.Err(); err != nil {
		return out, true, err
	}
	return out, truncated, nil
}

func containerHint() string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "yes"
	}
	if os.Getenv("container") != "" {
		return "yes"
	}
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
			for _, marker := range []string{"docker", "kubepods", "containerd", "podman", "lxc"} {
				if strings.Contains(string(raw), marker) {
					return "yes"
				}
			}
		}
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return "no"
	}
	return ""
}

func supportInstallType(container string) string {
	if container == "yes" {
		return "container"
	}
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "macos"
	case "linux":
		if _, err := os.Stat("/etc/synoinfo.conf"); err == nil {
			return "synology"
		}
		if _, err := os.Stat("/etc/config/uLinux.conf"); err == nil {
			return "qnap"
		}
	}
	return "unknown"
}

func (a *App) supportViewer(userID int64) (diagnostics.ViewerFacts, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	user, err := a.users.ActiveUser(ctx, userID)
	if err != nil {
		return diagnostics.ViewerFacts{}, err
	}
	v, err := a.frontends.supportViewer(ctx, user)
	if err != nil {
		return v, err
	}
	if a.personalize != nil {
	pages:
		for _, p := range a.personalize.Pages(ctx) {
			for _, row := range p.Rows {
				if len(v.Layout) >= 256 {
					v.LayoutTruncated = true
					break pages
				}
				v.Layout = append(v.Layout, diagnostics.ViewerLayoutRow{Layer: "everyone", Section: string(p.Key), Row: row.Source.Kind, Status: row.Placement.Mode, Slot: row.Placement.Position})
			}
			if variant := p.VariantFor(userID); variant != nil {
				for _, o := range variant.Rows {
					if len(v.Layout) >= 256 {
						v.LayoutTruncated = true
						break pages
					}
					entry := diagnostics.ViewerLayoutRow{Layer: "viewer", Section: string(p.Key), Row: o.Row}
					if o.Placement != nil {
						entry.Status, entry.Slot = o.Placement.Mode, o.Placement.Position
					}
					v.Layout = append(v.Layout, entry)
				}
			}
		}
	}
	if a.state == nil {
		return v, nil
	}
	v.WatchSample, v.InProgress, v.Watched, v.WatchSampleTruncated, err = a.state.WatchSample(ctx, userID, 500)
	return v, err
}

// supportReleaseSearch reads the resolver outcomes behind a capture.
func (a *App) supportReleaseSearch(q diagnostics.ReleaseSearchQuery) (diagnostics.ReleaseSearchInput, error) {
	var in diagnostics.ReleaseSearchInput
	if a.resolver == nil {
		return in, errors.New("resolver unavailable")
	}
	for _, ix := range a.cfg.Get().Indexers {
		in.IndexerNames = append(in.IndexerNames, ix.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	traces, err := a.resolver.SupportTraces(ctx, q.From, q.Until, q.ViewerID, q.DeviceKey)
	if err != nil {
		return in, err
	}
	for _, st := range traces {
		at := supportResolverAttempt(st.Trace)
		if st.Earlier != nil {
			e := supportResolverAttempt(*st.Earlier)
			at.Earlier = &e
		}
		in.Attempts = append(in.Attempts, at)
	}
	return in, nil
}

func supportResolverAttempt(tr resolver.Trace) diagnostics.ResolverAttempt {
	out := diagnostics.ResolverAttempt{
		At: tr.At, Title: tr.TitleName, Speculative: tr.Speculative, Profile: tr.Profile,
		QueriesDropped: tr.QueriesDropped, CandidatesOmitted: tr.Omitted, Error: tr.Err,
		SearchDuration: tr.SearchDuration, TotalDuration: tr.TotalDuration,
	}
	for _, d := range tr.Discovery {
		label := d.Path
		if d.Rescue {
			label += " rescue"
		}
		out.Discovery = append(out.Discovery, label+": "+strconv.Itoa(d.Count))
	}
	for _, q := range tr.Queries {
		out.Queries = append(out.Queries, diagnostics.ResolverQuery{
			Indexer: q.Indexer, Kind: q.IndexerKind, Mode: q.Mode, Query: q.Query, Season: q.Season,
			Episode: q.Episode, IDs: q.IDs, Results: q.Results, Error: q.Err, Rescue: q.Rescue,
		})
	}
	for _, c := range tr.Candidates {
		chosen := tr.Winner != "" && c.ReleaseID == tr.Winner
		if chosen {
			out.Winner = c.Name
		}
		out.Candidates = append(out.Candidates, diagnostics.ResolverCandidate{
			Name: c.Name, Indexer: c.Indexer, Height: c.Height, Size: c.Size, Rejected: c.Rejected,
			Reason: c.Reason, Attempted: c.Attempted, Healthy: c.Healthy, Chosen: chosen,
		})
	}
	return out
}
