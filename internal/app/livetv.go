package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plexguide"
)

func (a *App) buildLiveTV() error {
	if !a.cfg.OperatorPolicy().Allows(operatorpolicy.LiveTV) {
		return nil
	}
	if err := a.buildOnAir(); err != nil {
		return err
	}
	var tc core.Transcoder
	if a.transcoder != nil {
		tc = a.transcoder
	}
	var avail core.AvailabilitySource
	if a.resolver != nil {
		avail = a.resolver
	}
	ffmpeg := ""
	if a.transcoder != nil {
		ffmpeg = a.transcoder.FFmpegPath()
	}
	var imageURL core.ImageURLFunc
	if a.tmdb != nil {
		imageURL = a.tmdb.ImageURL
	}
	workAllowed, placedGuide := a.liveTVWorkAllowed, a.loadPlacedGuide
	if a.opts.liveTVGuide != nil {
		workAllowed, placedGuide = func() bool { return false }, a.opts.liveTVGuide
	}
	svc, err := livetv.New(livetv.Options{Offers: liveOffers{a.personalHomeDisk()}, Settled: a.settled, CatchUpTitleAdmission: a.catchUpTitleAdmission, WorkAllowed: workAllowed, AdmitWork: a.admitLiveTVWork, PlacedVODSearch: a.searchPlacedVOD, PlacedGuide: placedGuide, CheckProfilePIN: func(ctx context.Context, viewer int64, pin core.LivePIN) error {
		return identity.CheckLivePIN(ctx, a.db, viewer, pin)
	}, OperatorPolicy: a.cfg.OperatorPolicy(), ActivityChanged: a.onair.SetEnabled, SessionsChanged: a.notifySessionsChanged, UHDPaused: a.reportUHDPaused, UHDWorks: a.resolveUHDPaused, SessionExpired: a.liveTVSessionExpired, VelaPlaybackEvent: a.publishVelaDirectLiveEvent, ObserveSession: func(p *core.PlaySession, ended bool, problem string) {
		if a.stats == nil || p == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.stats.QueueRecord(ctx, p, ended, problem); err != nil {
			a.log.Warn("record live tv stats", "err", err)
		}
	}, RemoteUploadCap: a.remoteUploadCap, SourcesChanged: func() {
		a.publishDashboard()
		if a.streamRT != nil {
			if err := a.streamRT.Publish(context.Background(), admin.StreamLiveTVChanged, nil); err != nil {
				a.log.Warn("publish live TV source change", "error", err)
			}
		}
	}, VODChanged: func() {
		if a.resolver != nil {
			a.resolver.VODCatalogChanged(context.Background())
		}
	}, VODSourceChanged: a.onIPTVVODSourceChanged, BreakInput: a.channelBreakInput, BreakAnalyzer: &markers.BreakAnalyzer{DB: a.db, FFmpeg: ffmpeg, OnEvidence: a.opts.BreakEvidenceObserver, Hardware: func() core.HWAccel {
		if a.transcoder == nil {
			return core.HWAccel{}
		}
		return a.transcoder.HWAccel()
	}, ScanPolicy: func() markers.BreakScanPolicy {
		c := a.cfg.Read().LiveTV
		return markers.BreakScanPolicy{DailyBytes: c.BreakScanDailyBytes, ReleaseBytes: c.BreakScanReleaseBytes, LargeReleaseBytes: c.BreakScanLargeReleaseBytes, AllowLarge: c.BreakScanAllowLarge}
	}}, GuideAI: a.llm, Reels: a.onairReelSnapshot, Graphics: a.onair, InputUser: a.liveTVInputUser, StyleScreens: a.onair.StyleScreens, AudioTrack: a.liveTVAudioTrack, PersonalChanged: func(viewer int64) {
		a.frontends.notifyLiveLineup(viewer)
	}, Picker: a.personalize, Watchlist: a.watchlist, State: a.state, Users: a.users, Logger: a.log.With("component", "livetv"), Events: a.eventBus, GuideProvider: &guide.Client{DB: a.db, HTTPClient: egress.Client(egress.CapDirect, 20*time.Second), Token: func() string { return a.cfg.Read().Plex.Token }}, Now: a.fixtureClock(), Showcase: parityShowcase(), DB: a.db, Sealer: a.cfg, Catalog: a.catalog, ImageURL: imageURL, Collections: a.collections, Playback: a.playback, Transcoder: tc, Availability: avail, CheckAvailability: func(ctx context.Context, key core.RatingKey) (bool, bool) {
		if a.resolver == nil {
			return false, false
		}
		title, err := a.catalog.Get(ctx, key)
		if err != nil {
			return false, false
		}
		if a.availability != nil {
			ctx = a.availability.ChannelCheckContext(ctx)
		}
		return a.resolver.CheckChannelAvailability(ctx, title)
	}, Allowed: a.safety.ScheduledAllowedInContext, TitlesRestricted: a.liveTitlesRestricted, BlockedGenres: a.liveBlockedGenres, CanPlay: a.safety.CanPlay, ConfirmAdmission: a.safety.ConfirmAdmission, LogoIndexURL: func() string { return a.cfg.Read().LiveTV.LogoIndexURL }, LogoHosts: func() []string { return a.cfg.Read().LiveTV.LogoHosts }, LatencyProfile: func() string { return a.cfg.Read().LiveTV.LatencyProfile }, Stability: func() string { return a.cfg.Read().LiveTV.Stability }, StreamLimit: func(u *core.User) int { return playback.UserStreamLimit(a.cfg.Read(), a.safety.UserPolicy(u)) }, Warm: func(ctx context.Context, key core.RatingKey, at time.Duration) error {
		if !a.registrar.Status().PlexPass {
			return core.ErrUnauthorized
		}
		u, err := a.users.Owner(ctx)
		if err != nil {
			return err
		}
		a.playback.Prewarm(ctx, u, key, core.ClientCaps{Product: "Ether Live TV", ClientID: "ether-channel-prewarm", MaxHeight: 1080, MaxBitrateKbps: 6000, BroadcastBitrateKbps: 6000, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"}, Containers: []string{"mp4", "mkv"}}, core.PrewarmOptions{Reason: core.PrewarmDetail, StartOffset: at, DuringPlayback: true, PrefetchBytes: 32 << 20})
		return nil
	}, TimeshiftMinutes: func() int { return a.cfg.Read().LiveTV.EffectiveTimeshiftMinutes() },
		TimeshiftBudgetBytes: func() int64 { return a.cfg.Read().EffectiveCache().BudgetBytes },
		TimeshiftDir:         a.cfg.Read().Transcode.TempDir,
		DVR:                  a.liveTVDVRSettings,
		FileLengths:          a.titleFileLengths,
		MeasureFile:          a.measureTitleFile,
		Clustered:            a.clustered,
		LengthsReady:         a.nodesShareVersion,
	})
	if err != nil {
		return err
	}
	a.livetv = svc
	svc.SetOnChange(func() {
		a.publishLiveTVNotice("lineup", "")
		a.frontends.notifyLiveLineup(0)
	})
	a.subscribeLiveTVConfig(svc)
	a.onair.SetEnabled(svc.WorkAllowed() && svc.Enabled())
	svc.SetBus(a.clusterNode())
	a.closers = append(a.closers, a.shutdownCloser("live TV tuners and workers", "live_tv", func() {
		svc.SetBus(nil)
		svc.Close()
	}))
	a.subscribeLiveTVWorker()
	return nil
}

func (a *App) subscribeLiveTVConfig(svc *livetv.Service) {
	initial := a.cfg.Read().LiveTV
	var offered atomic.Bool
	var placement atomic.Value
	offered.Store(initial.AppsOffered())
	placement.Store(initial.NodeID)
	a.cfg.Subscribe(func(cfg config.Config) {
		changed := placement.Swap(cfg.LiveTV.NodeID) != cfg.LiveTV.NodeID
		if changed {
			svc.InvalidatePlacedGuide()
			a.liveTVActivityAt.Store(0)
		}
		if offered.Swap(cfg.LiveTV.AppsOffered()) != cfg.LiveTV.AppsOffered() || changed {
			a.frontends.notifyLiveLineup(0)
		}
		svc.RequestGuideRefresh()
	})
}

// liveTVDVRSettings maps the owner's recording settings onto the Live TV
// service. Recordings default to a folder in the data directory.
func (a *App) liveTVDVRSettings() livetv.DVRSettings {
	c := a.cfg.Read().LiveTV.DVR
	dir := c.Path
	if dir == "" {
		dir = filepath.Join(a.opts.DataDir, "recordings")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	const gb = int64(1) << 30
	minFree := int64(10) * gb
	switch {
	case c.MinFreeGB < 0:
		minFree = 0
	case c.MinFreeGB > 0:
		minFree = int64(c.MinFreeGB) * gb
	}
	return livetv.DVRSettings{
		Dir:          dir,
		Placed:       a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV),
		PrePad:       time.Duration(c.PrePadSeconds) * time.Second,
		PostPad:      time.Duration(c.PostPadSeconds) * time.Second,
		MaxBytes:     int64(c.MaxGB) * gb,
		MinFreeBytes: minFree,
	}
}

// liveTVInputUser supplies source identity only after admin auth has admitted
// a tokenless LAN setup request. It never grants channel or HTTP access.
func (a *App) liveTVInputUser(ctx context.Context) (*core.User, error) {
	u, err := a.users.Owner(ctx)
	if err == nil {
		return u, nil
	}
	c := a.cfg.Read()
	access, admitted := admin.RequestAccess(ctx)
	if errors.Is(err, core.ErrNotFound) && admitted && access.SetupPlayback && !access.Owner && !access.SetupComplete && !c.SetupComplete && !c.Plex.Claimed && c.Plex.OwnerPlexID == 0 {
		return &core.User{ID: core.SetupOwnerID, Username: "setup-owner", IsOwner: true}, nil
	}
	return nil, err
}

// liveTVAudioTrack chooses a channel programme's audio with the user's stream
// preferences, the same rules normal playback applies.
func (a *App) liveTVAudioTrack(ctx context.Context, user *core.User, key core.RatingKey, info core.MediaInfo, original string) int {
	if a.trackprefs == nil || user == nil {
		return -1
	}
	sel, err := a.trackprefs.Select(ctx, user.ID, key, info, original)
	if err != nil {
		a.log.Warn("livetv: stream preferences for channel audio", "err", err, "key", key)
		return -1
	}
	return sel.Audio
}

func (a *App) catchUpTitleAdmission(ctx context.Context, viewer *core.User, liveRating, key string) (string, []any, error) {
	if a.catalog == nil {
		return "0=1", nil, nil
	}
	filters := a.titlePolicyFilters(viewer, liveRating, core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode)
	return a.catalog.CatchUpTitleAdmission(core.WithCatalogViewer(ctx, viewer), key, filters)
}

// titlePolicyFilters compiles the viewer's library, rating, block and share
// limits, one filter per kind the viewer may see.
func (a *App) titlePolicyFilters(viewer *core.User, liveRating string, types ...core.MediaType) []core.Filter {
	var filters []core.Filter
	for _, typ := range types {
		section := core.LibraryShows
		shareType := core.TypeShow
		if typ == core.TypeMovie {
			section, shareType = core.LibraryMovies, core.TypeMovie
		}
		if len(viewer.AllowedLibraries) > 0 && !slices.Contains(viewer.AllowedLibraries, section) {
			continue
		}
		filter := core.Filter{Type: typ, MaxContentRating: liveRating}
		if viewer.MaxContentRating != "" && (liveRating == "" || contentrating.EnforceLevelOf(viewer.MaxContentRating) < contentrating.EnforceLevelOf(liveRating)) {
			filter.MaxContentRating = viewer.MaxContentRating
		}
		if a.safety != nil {
			filter.ExcludeGenres, filter.ExcludeKeywords = a.safety.BrowseBlocks(viewer)
			var none bool
			filter, none = experience.MergeShareFilter(filter, a.safety.BrowseShareFilter(viewer, shareType))
			if none {
				continue
			}
		}
		filters = append(filters, filter)
	}
	return filters
}

func (a *App) liveBlockedGenres(u *core.User) []string {
	if a.safety == nil {
		return nil
	}
	genres, _ := a.safety.BrowseBlocks(u)
	return genres
}

// liveTitlesRestricted reports whether the title policy behind safety.Allowed
// has rules of u's own that can hide a title the owner would see.
func (a *App) liveTitlesRestricted(u *core.User) bool {
	if a.safety != nil && a.safety.RestrictsTitles(u) {
		return true
	}
	return a.catalog != nil && a.catalog.StrictViewer(u)
}

// titleFileLengths is how long the owner's files of these titles run.
func (a *App) titleFileLengths(ctx context.Context, keys []core.RatingKey, since time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
	files := a.localMediaService()
	if files == nil {
		return nil, nil, nil
	}
	return files.TitleLengths(ctx, keys, since)
}

func (a *App) measureTitleFile(ctx context.Context, key core.RatingKey) ([]time.Duration, error) {
	runner := a.localRunner()
	if runner == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // a folder in the cloud is slow
	defer cancel()
	return runner.MeasureTitle(ctx, key)
}

// nodesShareVersion reports that every running node of a cluster has this release.
func (a *App) nodesShareVersion() bool {
	if !a.clustered() {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nodes, err := a.cluster.Nodes(ctx)
	return err == nil && !slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.Version != a.opts.Version })
}
