package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (a *App) transcodeCPUPercent() float64 {
	if a.load != nil {
		cpu, _ := a.load.CurrentLoad()
		return cpu.Percent
	}
	return 0
}

func (a *App) buildPlayback(ctx context.Context, cfg config.Config) error {
	log := a.log
	dataDir := a.opts.DataDir
	var err error
	if err := a.buildEncoder(ctx, cfg); err != nil {
		return err
	}
	tracePlayback := a.tracePlayback
	var tc core.Transcoder = directOnly{}
	if got := a.activeTranscoder(); got != nil {
		tc = got
	}

	a.buildPlaybackPresentation()
	// Playback and prefetch.
	a.playback, err = playback.New(playback.Deps{
		AwaitingDigitalRelease: a.awaitingDigitalRelease,
		QueueVideoLoudness: func(input core.VideoLoudnessInput) {
			if a.loudness != nil {
				a.loudness.VideoCompleted(input)
			}
		},
		OpenResolution:  a.openVaultResolution,
		CheckResolution: a.checkReleaseResolution,
		AddonSecrets:    a.deliveryProtectedAddonData,
		AugmentMedia:    a.enrichSubtitles,
		OnDetailTracks:  a.prepareDetailTracks,
		OnPlayTracks:    a.beginPlayTracks,
		NativeProbe: func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return transcode.ProbeSource(ctx, src, src.Size())
		},
		NativeTrailer: func(ctx context.Context, src core.MediaSource, info *core.MediaInfo) bool {
			return transcode.ProbeTrailer(ctx, src, src.Size(), info)
		},
		ReadMatroskaTracks:        transcode.ReadMatroskaTracks,
		Resolver:                  a.resolver,
		Engine:                    playbackEngine(a),
		Transcoder:                tc,
		Catalog:                   a.catalog,
		Cache:                     a.cache,
		State:                     a.state,
		ResolveViewerLanguages:    a.withEffectiveLanguages,
		SelectTitleProfile:        a.playbackProfile,
		SelectTitleProfileContext: a.playbackProfileContext,
		SelectProfile: func(caps core.ClientCaps, u *core.User, media string) core.QualityProfile {
			return resolver.SelectProfileForMedia(a.cfg.Read().Quality, caps, u, media)
		},
		FetchNZB:           playbackFetchNZB(a, dataDir),
		UnreachableRelease: a.debrid.UnreachableRelease,
		Aligner: func() core.TimelineAligner {
			if a.subtitles == nil {
				return nil
			}
			return a.subtitles.TimelineAligner()
		}(),
		// Transcode sessions are keyed by the client session id. The broker
		// owns published sessions; Live TV and the process transcoder cover
		// sessions that were not published there.
		HLSLookup: func(id string) (core.HLSSession, bool) {
			if a.frontends != nil && a.frontends.broker != nil {
				if hs, ok := a.frontends.broker.TranscodeFor(context.Background(), id); ok {
					return hs, true
				}
			}
			if a.livetv != nil {
				if hs, ok := a.livetv.TranscodeFor(id); ok {
					return hs, true
				}
			}
			if got := a.activeTranscoder(); got != nil {
				return got.Session(id)
			}
			return nil, false
		},
		DB:               a.db,
		Logger:           log,
		Timeline:         a.observePlayTimeline,
		Cluster:          a.clusterNode(),
		DescribeGroup:    a.describeLiveGroup,
		Availability:     a.dbAvail,
		SeasonRevealer:   a.revealTitleSeason,
		Vault:            a.vault,
		OpenVaulted:      a.openVaultedForProbe,
		OpenCachedDebrid: a.openCachedDebridForProbe,
		DebridFileMeta: func(rel core.Release) (string, int64, bool) {
			if a.debrid == nil {
				return "", 0, false
			}
			meta, ok := a.debrid.CachedFileMetadata(rel)
			if !ok {
				return "", 0, false
			}
			return meta.Path, meta.Size, true
		},
		ArrPlaybackFacts: func(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
			if svc := a.localMediaService(); svc != nil {
				return svc.ArrPlaybackFacts(ctx, rel)
			}
			return core.MediaInfo{}, false
		},
		ProbeDeferredLocal: func(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
			return a.probeDeferredLocal(ctx, rel, true)
		},
		ExternalMediaInfo: func(_ *core.Title, rel core.Release, _ string) (core.MediaInfo, bool) {
			if svc := a.localMediaService(); svc != nil {
				return svc.ReleaseMediaInfo(context.Background(), rel)
			}
			return core.MediaInfo{}, false
		},
		RemuxDBMediaInfo: a.newRemuxDB(),
		ContentIDOf: func(releaseID string) string {
			if a.resolver == nil {
				return ""
			}
			return a.resolver.ContentIDForRelease(releaseID)
		},
		OnVersionProbed: func(_ core.RatingKey, _ core.Release) {
			if a.resolver != nil {
				a.resolver.RefreshDetailVariants()
			}
		},
		OnChaptersProbed:   a.resolver.RecordChapterProbe,
		Events:             a.eventBus,
		EnrichEventContext: a.enrichPlaybackEventContext,
		CachedMarkers:      a.cachedPlaybackMarkers,
	}, cfg, playback.Options{EtherVersion: a.opts.Version, SessionSurface: sessionSurface, Now: parityClock(), DataDir: dataDir, PayloadReplayGrace: 5 * time.Second, VerifyNativeProbe: os.Getenv("ETHER_VERIFY_NATIVE_PROBE") == "1", TracePlayback: tracePlayback, Listen: a.opts.fixtureListen})
	if err != nil {
		return fmt.Errorf("playback: %w", err)
	}
	a.initMediaEventBridges()
	if a.resolver != nil {
		a.resolver.SetCachedCopyPlayback(a.playback.PlayingCopies,
			func(ctx context.Context, viewer *core.User, title *core.Title) bool {
				return frontend.TitleAllowedContext(ctx, surfaceViewerPolicy{app: a}, viewer, title) &&
					!frontend.PlaybackRatingBlocked(ctx, viewer, title, a.catalog.CachedTitle)
			}, (subtitleSurface{app: a}).CachedReleaseSidecars, a.cachedCopyViewer)
		a.resolver.SetProbedMediaPage(func(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
			if svc := a.localMediaService(); svc != nil {
				if info, ok := svc.ReleaseMediaInfo(ctx, rel); ok {
					return info, true
				}
			}
			return a.playback.CachedReleaseProbeIn(ctx, rel)
		}, a.playback.WithReleaseProbePage)
		if video, ok := tc.(interface{ VideoTranscodingOff() bool }); ok {
			a.resolver.SetVideoUnavailable(video.VideoTranscodingOff)
		}
		if a.cache != nil {
			a.resolver.SetLocalCacheLookup(func(releaseID string) bool {
				return releaseID != "" && a.cache.ReleaseBytes(releaseID) > 0
			})
			a.resolver.SetLocalCacheStates(a.cache.ReleaseCacheStates)
			a.resolver.SetActiveCachedReleases(a.cache.ActiveCachedReleases)
		}
	}
	a.playback.Subscribe(func(ev playback.Event) {
		a.observeSupportPlayback(ev)
		a.onPlaybackSubtitleEvent(ev)
		a.onPlaybackMarkerEvent(ev)
		if ev.Kind == "stop" && ev.Session != nil && ev.Session.ID != "" && a.frontends != nil && a.frontends.broker != nil {
			broker := a.frontends.broker
			playID := ev.Session.ID
			a.background.Start(func(parent context.Context) {
				ctx, cancel := context.WithTimeout(parent, 5*time.Second)
				defer cancel()
				broker.CleanupStoppedPlayback(ctx, playID)
			})
		}
		a.notifySessionsChanged()
	})
	a.closers = append(a.closers, a.shutdownCloser("playback and media sources", "plays", func() { _ = a.playback.Close() }))
	a.cache.Protect(a.protectedReleases)

	return nil
}

func (a *App) buildPlaybackPresentation() {
	log := a.log
	a.trackprefs = trackprefs.New(a.db, trackprefs.Options{
		ShowName: func(ctx context.Context, id int64) string {
			if title, err := a.catalog.CachedTitle(ctx, core.ShowKey(id)); err == nil {
				return title.Title
			}
			return ""
		},
		SyncLanguages:        a.syncLanguages,
		SharedRulesCommitted: a.users.TrackLanguagesCommitted,
		ServerLanguage: func() string {
			if a.cfg == nil {
				return ""
			}
			return a.cfg.Read().Catalog.Language
		},
		ViewerAudioLanguages: func(_ context.Context, user int64) []string {
			if a.users == nil {
				return nil
			}
			return a.users.PersonalAudioLanguages(user)
		},
		ProfileLanguages: func(ctx context.Context, user int64, _ core.RatingKey) []string {
			if a.resolver == nil || a.users == nil {
				return nil
			}
			langs, _ := reqmemo.Do(ctx, "trackprefs:profile-langs:"+strconv.FormatInt(user, 10), func() ([]string, error) {
				u, err := a.users.ActiveUser(ctx, user)
				if err != nil || u == nil {
					return nil, nil
				}
				profile := a.resolver.ProfileFor(core.ClientCaps{}, u)
				if lang := releaseparse.LanguageName(profile.Language); releaseparse.KnownLanguage(lang) {
					return []string{lang}, nil
				}
				return profile.PreferredLanguages, nil
			})
			return langs
		},
		ViewerGeneration: func() uint64 {
			if a.users == nil {
				return 0
			}
			return a.users.Generation()
		},
		AccountLayer: func(_ context.Context, user int64) (trackprefs.AccountLayer, bool) {
			if a.users == nil {
				return trackprefs.AccountLayer{}, false
			}
			d, ok := a.users.PlexDefaults(user)
			if !ok || !d.HasProfile {
				return trackprefs.AccountLayer{}, false
			}
			return trackprefs.AccountLayer{
				Source:           "plex", // Account provenance identity, not a behavior switch.
				AudioLanguage:    d.AudioLanguage,
				AutoSelectAudio:  d.AutoSelectAudio,
				SubtitleLanguage: d.SubtitleLanguage,
				SubtitleMode:     d.EtherMode(),
			}, true
		},
	})
	a.markers = markers.New(markers.Options{DB: a.db, Logger: log.With("component", "markers"), Config: func() markers.Lookup {
		c := a.cfg.Read().Markers
		return markers.Lookup{Enabled: c.TheIntroDB, APIKey: c.APIKey, IntroOff: !c.OfferIntro(), CreditsOff: !c.OfferCredits(), SourceOrder: append([]string(nil), c.SourceOrder...), SkipDB: c.SkipDB, SkipDBAPIKey: c.SkipDBAPIKey}
	}, Aligner: a.subtitles.TimelineAligner(), Dialogue: a.markerDialogue})
	a.closers = append(a.closers, a.markers.Close)
	a.buildAdoption()
}

func (a *App) openTranscodeSubtitle(id, format, source string) (io.ReadCloser, string, error) {
	if a == nil || a.subtitles == nil {
		return nil, "", core.ErrNotAvailable
	}
	return a.subtitles.OpenFormatFrom(id, format, source)
}

// buildEncoder constructs only local encoding, without catalogue, providers or playback.
func (a *App) buildEncoder(ctx context.Context, cfg config.Config) error {
	log := a.log
	dataDir := a.opts.DataDir
	var err error
	// Transcoder. A missing ffmpeg is not fatal: direct play still works.
	// A fixture transcoder is shared by Plex and every other protocol without
	// starting ffmpeg.
	tracePlayback := os.Getenv("ETHER_TRACE_PLAYBACK") == "1"
	a.tracePlayback = tracePlayback
	if a.opts.FixtureTranscoder == nil {
		var tcPtr atomic.Pointer[transcode.Manager]
		var tc *transcode.Manager
		tc, err = transcode.New(cfg.Transcode, log, transcode.WithMemoryCache(a.memoryCache), transcode.WithPauseRetention(cfg.Server.PausedStreamRetention()), transcode.WithEvents(a.eventBus), transcode.WithDecodeStore(a.db), transcode.WithCapabilityIdentity(a.clusterNodeID(), a.opts.Version), transcode.WithHardwareCapabilityCache(transcode.CapabilityCachePath(dataDir, "hardware.json")), transcode.WithRuntimeDir(filepath.Join(dataDir, "tools")), transcode.WithTracePlayback(tracePlayback), transcode.WithCPULoad(a.transcodeCPUPercent), transcode.WithDeferredDetection(), transcode.WithOnChange(func() {
			if cur := tcPtr.Load(); cur != nil && a.subtitles != nil {
				a.subtitles.SetFFmpeg(cur.FFmpegPath())
			}
			a.publishDashboard()
		}), transcode.WithHardwareProbeIdle(func() bool {
			p := ownerPlayback{Playback: a.playback, app: a}
			return !slices.ContainsFunc(p.localSessions(), core.SessionCountsForLimit)
		}), transcode.WithChannelCheckReady(func() bool {
			// A database upgrade keeps the processor and disk busy for a while. One
			// that no longer moves does not, and must not hold the check back forever.
			upgrade := store.OnlineUpgrade(context.Background(), a.db)
			return !upgrade.Pending() || upgrade.Stalled > 0
		}), transcode.WithFirstSync(a.firstSyncRuns.Load), transcode.WithSubtitleOpener(a.openTranscodeSubtitle), transcode.WithEncoderObserver(func(sessionID string, started bool, excerpt string) {
			if !started && excerpt != "" {
				a.observePlayTimeline(playback.TimelineEvent{
					SessionID: a.resolvePlayLogSession(sessionID),
					Kind:      "error",
					Level:     "error",
					Failing:   true,
					Message:   "Encoder failed",
					Detail:    playback.OwnerError(errors.New(excerpt)),
				})
			}
			if a.support == nil {
				return
			}
			kind := diagnostics.KindEncoderFailed
			if started {
				kind = diagnostics.KindEncoderStarted
			}
			event := diagnostics.Event{Kind: kind, SessionKey: sessionID, FFmpegExcerpt: excerpt}
			if a.frontends != nil && a.frontends.broker != nil {
				if p := a.frontends.broker.EncoderPlayback(sessionID); p != nil && p.Client.Protocol == "vela" {
					event.DeviceKey, event.ViewerID = p.ClientID, p.UserID
				}
			}
			a.support.Observe(event)
		}), transcode.WithRunStartHandler(func(input string, from, to time.Duration) {
			if a.playback != nil {
				a.playback.WarmInput(input, from, to)
			}
		}), transcode.WithInputFailureHandler(func(id, input string, at time.Duration, failure error) {
			if ctx.Err() != nil {
				return
			}
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			log.Warn("recovering failed encoder run", "session", id, "at", at, "err", failure)
			var recoverErr error
			if a.frontends != nil && a.frontends.broker != nil && a.frontends.broker.HasBinding(id) {
				broker := a.frontends.broker
				if a.playback != nil {
					a.playback.NoteEncoderInputFailure(broker.PlayIDFor(id), input, failure)
				}
				if errors.Is(failure, transcode.ErrStartupOutput) {
					broker.NoteEncoderStartupFailure(rctx, id, input)
				}
				recoverErr = broker.Recover(rctx, id, input, at)
			}
			if recoverErr != nil {
				log.Warn("encoder recovery exhausted", "session", id, "err", recoverErr)
			}
		}))
		a.optionalStartup(ctx, "transcoder", "Video conversion", err)
		if err != nil {
			a.transcoder = nil
		} else {
			tcPtr.Store(tc)
			a.transcoder = tc
			a.closers = append(a.closers, a.shutdownCloser("transcodes and FFmpeg", "plays", func() { _ = tc.Close() }))
		}
	}

	return nil
}

// startHardwareChecks validates saved hardware once the server listens. Playback
// uses the saved result or the software route while the worker checks it. The
// checks ask who is playing, so the App must be complete: one that is not started
// through Serve counts as listening from the beginning.
func (a *App) startHardwareChecks(ctx context.Context) {
	tc := a.transcoder
	if tc == nil {
		return
	}
	go func() {
		if a.listening.wait(ctx) {
			tc.StartHardwareDetection()
			tc.StartChannelCheck(ctx, transcode.CapabilityCachePath(a.opts.DataDir, "channel-capability.json"))
		}
	}()
}

func (a *App) activeTranscoder() core.Transcoder {
	if a.brokerTranscoder != nil {
		return a.brokerTranscoder
	}
	if a.opts.FixtureTranscoder != nil {
		return a.opts.FixtureTranscoder
	}
	if a.transcoder != nil {
		return a.transcoder
	}
	return nil
}

func playbackEngine(a *App) core.Engine {
	if a.opts.FixtureMedia != nil {
		if ss := a.streamSources(); ss != nil {
			return ss.WrapEngine(a.opts.FixtureMedia)
		}
		return a.opts.FixtureMedia
	}
	return parityEngine(a.media, a.opts.DataDir)
}

func playbackFetchNZB(a *App, dataDir string) func(context.Context, core.Release) ([]byte, error) {
	if a.opts.FixtureMedia != nil {
		if ss := a.streamSources(); ss != nil {
			return ss.FetchNZB
		}
		return a.opts.FixtureMedia.FetchNZB
	}
	fetch := parityIndexer(a.sources, dataDir).FetchNZB
	return func(ctx context.Context, release core.Release) ([]byte, error) {
		return a.resolver.FetchPlaybackNZB(ctx, release, fetch)
	}
}
