package app

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/watchlist"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func discoveryLibraryAllowed(vis experience.Visibility) func(context.Context, *core.User, []core.Title) map[core.RatingKey]bool {
	return func(ctx context.Context, u *core.User, titles []core.Title) map[core.RatingKey]bool {
		allowed := make(map[core.RatingKey]bool)
		for _, title := range vis.TitlesAllowedContext(ctx, u, titles) {
			allowed[title.Key] = true
		}
		return allowed
	}
}

func (a *App) buildDiscovery() {
	a.ratings = ratings.New(a.db, ratings.Options{Sealer: a.cfg, Certification: a.catalog.ApplyProviderCertification, Unrated: a.catalog.UnratedTitles, PosterSources: a.explicitPosterRatings, Log: a.log.With("component", "ratings")})
	var sourceResolver core.Resolver
	var sourceEngine core.Engine
	var sourceCache core.CacheProvenanceRecorder
	if a.resolver != nil {
		sourceResolver = a.resolver
	}
	if a.media != nil {
		sourceEngine = a.media
	}
	if a.cache != nil {
		sourceCache = a.cache
	}
	a.watchlist = watchlist.New(a.db, watchlist.Options{
		Logger:   a.log.With("component", "watchlist"),
		Sealer:   a.cfg,
		Catalog:  a.catalog,
		Resolver: sourceResolver,
		Engine:   sourceEngine,
		Cache:    sourceCache,
		Trakt:    a.trakt,
		MDBList: &mdblist.WatchlistSource{
			Tokens:  a.mdblistService().Tokens,
			Catalog: a.catalog,
			OwnerKey: func(ctx context.Context, userID int64) string {
				if viewer, err := a.users.User(ctx, userID); err == nil && viewer != nil && viewer.IsOwner {
					return ratings.MDBListAPIKey(ctx, a.db, a.cfg)
				}
				return ""
			},
		},
		Users: a.users.Users,
		User:  a.users.User,
		Rows: func(ctx context.Context, viewer *core.User) []core.Row {
			if a.personalize == nil {
				return nil
			}
			return a.personalize.WatchlistRows(ctx, viewer)
		},
		HomeMembership: func(ctx context.Context, id core.LibraryID) (string, []any, error) {
			if a.libraries == nil || a.catalog == nil {
				return "", nil, nil
			}
			lib, err := a.libraries.Get(ctx, id)
			if err != nil {
				return "", nil, err
			}
			return a.catalog.HomeMembershipWhere(ctx, libraryScopeFilter(lib, core.Filter{}))
		},
		HomeScopes: func(ctx context.Context, viewer *core.User, row core.Row) []watchlist.RowScope {
			if a.personalize == nil {
				return nil
			}
			var out []watchlist.RowScope
			for _, scope := range a.personalize.HomeTitleScopes(ctx, viewer, row) {
				out = append(out, watchlist.RowScope(scope))
			}
			return out
		},
		Allowed:       a.safety.ScheduledAllowedInContext,
		PreparePolicy: a.safety.PrepareVisibilityEvidence,
		Notifier:      a.notifications,
		Tokens:        a.discoveryToken,
		OwnerToken:    func(context.Context) (string, error) { return a.cfg.Read().Plex.Token, nil },
		PlexLookup: func(ctx context.Context, guid string) (core.RatingKey, error) {
			if a.plexGUID == nil {
				return 0, core.ErrNotFound
			}
			return a.plexGUID.Lookup(ctx, guid)
		},
		ClientIdentifier: plexguid.ClientIdentifier(a.cfg.Get().Plex.ClientIdentifier, a.cfg.Get().Server.MachineIdentifier),
		PrewarmBytes:     a.cfg.Get().Cache.PrefetchBytes,
		ManagedWarming:   true,
		Availability: func(ctx context.Context, title *core.Title) (bool, bool, error) {
			if a.availability == nil {
				return false, false, nil
			}
			return a.availability.WatchlistEvidence(ctx, title)
		},
		OnAdded: func() {
			a.cachefill.WakeIntents()
			if a.calendar != nil {
				a.calendar.Wake()
			}
		},
		ResumeSchedule: a.clustered(), // a new leader continues the schedule
		OnAvailable: func(ctx context.Context, userID int64, key core.RatingKey) {
			warmKey := key
			if key.Kind() == core.KindEpisode {
				parents, err := a.catalog.ChildAncestry(ctx, []core.RatingKey{key})
				if err != nil {
					a.log.Warn("look up watchlist episode parent", "key", key, "err", err)
				}
				if parent := parents[key].ShowKey; parent != 0 {
					warmKey = parent
				}
			}
			err := a.watchlist.RefreshWarmIntent(ctx, userID, warmKey, time.Now())
			if err != nil {
				a.log.Warn("queue watchlist warm intent", "err", err)
			}
			a.cachefill.WakeIntents()
			a.onWatchlistAvailable(ctx, userID, key)
			if a.personalize != nil {
				a.personalize.InvalidateViewerOwnerRows(userID)
			}
			a.publishWatchlistChange(ctx, userID, key, frontend.EventCauseAvailable)
		},
		OnUnavailable: func(ctx context.Context, userID int64, title core.Title, reason string) {
			a.onWatchlistUnavailable(ctx, userID, title, reason)
			if a.personalize != nil {
				a.personalize.InvalidateViewerOwnerRows(userID)
			}
			a.publishWatchlistChange(ctx, userID, title.Key, frontend.EventCauseUnavailable)
		},
		OnSynced: a.onWatchlistSynced,
		OnFriendsRSSChanged: func(ctx context.Context) {
			if a.collections != nil {
				if err := a.collections.SyncFriendsWatchlist(ctx); err != nil && a.log != nil {
					a.log.Warn("watchlist friends collection sync failed", "err", err)
				}
			}
			if a.personalize != nil {
				a.personalize.InvalidateOwnerRows()
			}
		},
	})
	repairCtx, cancelRepair := context.WithTimeout(context.Background(), 10*time.Second)
	repaired, err := a.watchlist.RepairTitleSnapshots(repairCtx, a.catalog.StoredTitle)
	if err != nil && a.log != nil {
		a.log.Warn("repair watchlist title snapshots", "err", err)
	}
	cancelRepair()
	if a.collections != nil {
		ensureCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if repaired {
			err = a.collections.SyncFriendsWatchlist(ensureCtx)
		} else {
			err = a.collections.EnsureFriendsWatchlist(ensureCtx)
		}
		if err != nil && a.log != nil {
			a.log.Warn("watchlist friends collection startup check failed", "err", err)
		}
		cancel()
	}
	a.discoveryPersonal = personalize.NewDiscovery(a.db, a.catalog, a.state, a.safety.ScheduledAllowedInContext)
	a.discoveryPersonal.PreparePolicy = a.safety.PrepareVisibilityEvidence
	a.discoveryPersonal.HomeLayout = a.personalize
	a.discoveryPersonal.NotInterested = a.notInterestedSignals
	a.discoveryPersonal.AllowedFacts = a.safety.TitleFacts
	a.discoveryPersonal.LibraryAllowed = func(ctx context.Context, u *core.User, titles []core.Title) map[core.RatingKey]bool {
		protocol := core.Protocol(core.LiveApp(ctx))
		if protocol == "" {
			protocol = designerProtocol
		}
		vis := frontend.Visibility{Policy: surfaceViewerPolicy{app: a}}
		deps := a.experienceLibraryDeps(protocol)
		deps.Visibility = vis
		return discoveryLibraryAllowed(experience.BindLibraryTitleScope(vis, deps))(ctx, u, titles)
	}
	a.overlays = overlays.New(a.db, overlays.Options{CacheDir: filepath.Join(a.localCacheRoot(), "overlays"), BackgroundDisk: true, PlaybackBusy: func() bool { return a.transcoder.LocalEncodingCount() > 0 }, Images: a.images, PosterSources: a.posterSources, OwnerArtworkVersion: a.studioOwnerArtworkVersion, OwnerArtwork: a.studioOwnerArtwork, MediuxAttribution: a.studioMediuxAttribution, SkipTitleLayers: a.studioSkipTitleLayers, CollectionSubject: a.studioCollectionSubject, Allowed: a.safety.ScheduledAllowedInContext, Ratings: a.ratings, CatalogueRatings: a.catalog.TMDBConfigured, CatalogRegion: func() string { return a.cfg.Read().Catalog.Region }, FactsFor: a.overlayFacts, PreparePage: a.prepareOverlayPage, CreditsPage: a.catalog.CreditsPage, ReleaseEvidence: a.posterReleaseEvidence, Variants: a.artworkVariants, PickerVariants: a.posterPickerVariants, PluginBadges: a.overlayPluginBadgeSets, Taste: func(ctx context.Context, u *core.User) []string {
		p, err := a.personalize.Taste(ctx, u)
		if err != nil {
			return nil
		}
		var tags []string
		for _, g := range p.Genres {
			if g.Weight > 0 {
				tags = append(tags, strings.ToLower(g.Name))
			}
		}
		for _, person := range p.People {
			if person.Weight > 0 {
				tags = append(tags, strings.ToLower(person.Name))
			}
		}
		for _, kw := range p.Keywords {
			if kw.Weight > 0 {
				tags = append(tags, strings.ToLower(kw.Name))
			}
		}
		return tags
	}})
	a.closers = append(a.closers, a.ratings.CacheSettings(a.clusterNode()), a.overlays.CacheSettings(a.clusterNode()), a.overlays.Close)
	a.discoveryFeatures = &discovery.Features{Watchlist: a.watchlist, Ratings: a.ratings, Overlays: a.overlays, Personal: a.discoveryPersonal, LLM: a.llm, Localize: a.localizedMetadata}
	a.lang = langfeat.New(langfeat.Options{
		Dir:           filepath.Join(a.localCacheRoot(), "langfeat"),
		Gates:         a.languageGates,
		Translate:     a.languageChat,
		Transcribe:    a.languageTranscribe,
		Subtitles:     a.subtitles,
		AudioSource:   a.languageAudioSource,
		SourceRelease: a.languageSourceRelease,
		SourceText:    a.languageSourceText,
	})
	a.closers = append(a.closers, a.lang.Close)
	a.discoveryFeatures.OverviewTranslate = a.lang.Overview
}

func (a *App) publishWatchlistChange(ctx context.Context, userID int64, key core.RatingKey, cause frontend.EventCause) {
	if a.sessionEvents == nil {
		return
	}
	event := frontend.Event{Type: "LibraryChanged", Cause: cause, ViewerID: userID, Item: key}
	if userID > 0 {
		if viewer, err := a.users.User(ctx, userID); err == nil && viewer != nil {
			event.RowIDs = a.watchlist.HomeHubIDs(ctx, viewer)
		}
	}
	if err := a.sessionEvents.Publish(ctx, event); err != nil && a.log != nil {
		a.log.Warn("watchlist change publication failed")
	}
}

type overlayPageFactsKey struct {
	app    *App
	userID int64
}

type overlayShowStatus struct {
	newEpisode bool
	newSeason  bool
}

func recentEpisodeStatus(episodes []core.Title, watched map[core.RatingKey]core.WatchStatus) overlayShowStatus {
	var status overlayShowStatus
	for _, ep := range episodes {
		if watched[ep.Key].ViewCount == 0 {
			status.newEpisode = true
			if ep.Season > 0 && ep.Episode == 1 {
				status.newSeason = true
				break
			}
		}
	}
	return status
}

type overlayPageFacts struct {
	showChecked    map[core.RatingKey]bool
	showStatus     map[core.RatingKey]overlayShowStatus
	qualityChecked map[core.RatingKey]bool
	qualityInfo    map[core.RatingKey]core.MediaInfo
}

func (a *App) posterReleaseEvidence(ctx context.Context, titles []core.Title) (map[core.RatingKey]bool, map[core.RatingKey]bool) {
	awaiting, _ := a.availability.AwaitingDigitalReleases(ctx, titles)
	var keys []core.RatingKey
	playable := make(map[core.RatingKey]bool)
	now := time.Now()
	for _, t := range titles {
		if t.Key.IsPluginKey() || (!awaiting[t.Key] && !t.IsFutureRelease(now)) {
			continue
		}
		if t.AttachedSource || a.catalog.HasPlaybackPin(t.Key) {
			playable[t.Key] = true
		} else {
			keys = append(keys, t.Key)
		}
	}
	local, _ := a.catalog.ArrLibraryDownloadedMany(ctx, keys)
	for key := range local {
		playable[key] = true
	}
	return awaiting, playable
}

func (a *App) prepareOverlayPage(ctx context.Context, u *core.User, titles []core.Title, status, quality bool) context.Context {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	if u == nil || len(titles) == 0 {
		return ctx
	}
	key := overlayPageFactsKey{app: a, userID: u.ID}
	prev, _ := ctx.Value(key).(overlayPageFacts)
	next := overlayPageFacts{
		showChecked:    make(map[core.RatingKey]bool, len(prev.showChecked)),
		showStatus:     make(map[core.RatingKey]overlayShowStatus, len(prev.showStatus)),
		qualityChecked: make(map[core.RatingKey]bool, len(prev.qualityChecked)),
		qualityInfo:    make(map[core.RatingKey]core.MediaInfo, len(prev.qualityInfo)),
	}
	for k, v := range prev.showChecked {
		next.showChecked[k] = v
	}
	for k, v := range prev.showStatus {
		next.showStatus[k] = v
	}
	for k, v := range prev.qualityChecked {
		next.qualityChecked[k] = v
	}
	for k, v := range prev.qualityInfo {
		next.qualityInfo[k] = v
	}

	if status && a.catalog != nil && a.state != nil {
		var shows []core.RatingKey
		seenShow := make(map[core.RatingKey]bool)
		for i := range titles {
			if titles[i].Type == core.TypeShow && titles[i].Key > 0 && !next.showChecked[titles[i].Key] && !seenShow[titles[i].Key] {
				seenShow[titles[i].Key] = true
				shows = append(shows, titles[i].Key)
			}
		}
		if len(shows) > 0 {
			epByShow, err := a.catalog.RecentEpisodesMany(ctx, shows, time.Now().Add(-30*24*time.Hour))
			if err == nil {
				var epKeys []core.RatingKey
				seenEp := make(map[core.RatingKey]bool)
				for _, eps := range epByShow {
					for _, ep := range eps {
						if ep.Key > 0 && !seenEp[ep.Key] {
							seenEp[ep.Key] = true
							epKeys = append(epKeys, ep.Key)
						}
					}
				}
				var watched map[core.RatingKey]core.WatchStatus
				if len(epKeys) > 0 {
					watched, err = a.state.GetMany(ctx, u.ID, epKeys)
				}
				if err == nil {
					for _, sk := range shows {
						next.showChecked[sk] = true
						st := recentEpisodeStatus(epByShow[sk], watched)
						if st.newEpisode || st.newSeason {
							next.showStatus[sk] = st
						}
					}
				}
			}
		}
	}

	if quality {
		var qKeys []core.RatingKey
		seenQ := make(map[core.RatingKey]bool)
		for i := range titles {
			k := titles[i].Key
			if k > 0 && !next.qualityChecked[k] && !seenQ[k] {
				seenQ[k] = true
				qKeys = append(qKeys, k)
			}
		}
		if len(qKeys) > 0 {
			if a.playback != nil {
				if obs, err := a.playback.ObservedMediaInfoMany(ctx, u.ID, qKeys); err == nil {
					for _, k := range qKeys {
						next.qualityChecked[k] = true
						if o := obs[k]; o != nil {
							next.qualityInfo[k] = o.Info
						}
					}
				}
			} else if a.brokerPlayback != nil {
				wanted := make(map[core.RatingKey]bool, len(qKeys))
				for _, k := range qKeys {
					wanted[k] = true
					next.qualityChecked[k] = true
				}
				for _, session := range a.brokerPlayback.Sessions() {
					if session != nil && session.UserID == u.ID && wanted[session.Key] && !session.Info.Estimated {
						if _, exists := next.qualityInfo[session.Key]; !exists {
							next.qualityInfo[session.Key] = session.Info
						}
					}
				}
			}
		}
	}

	return context.WithValue(ctx, key, next)
}

func (a *App) overlayFacts(ctx context.Context, u *core.User, t *core.Title, status, quality bool) overlays.Facts {
	f := overlays.Facts{}
	var (
		pf    overlayPageFacts
		hasPF bool
	)
	if u != nil {
		pf, hasPF = ctx.Value(overlayPageFactsKey{app: a, userID: u.ID}).(overlayPageFacts)
	}
	if status {
		if expiry, err := a.collections.LastChance(ctx, u, t.Key); err == nil {
			f.LastChance = expiry
		}
	}
	if status && t.Type == core.TypeShow && u != nil {
		if hasPF && pf.showChecked[t.Key] {
			st := pf.showStatus[t.Key]
			f.NewEpisode = st.newEpisode
			f.NewSeason = st.newSeason
		} else {
			episodes, err := a.catalog.RecentEpisodes(ctx, t.Key, time.Now().Add(-30*24*time.Hour))
			if err == nil {
				keys := make([]core.RatingKey, len(episodes))
				for i, ep := range episodes {
					keys[i] = ep.Key
				}
				if watched, err := a.state.GetMany(ctx, u.ID, keys); err == nil {
					st := recentEpisodeStatus(episodes, watched)
					f.NewEpisode = st.newEpisode
					f.NewSeason = st.newSeason
				}
			}
		}
	}
	// Only exact facts belonging to the selected viewer can decorate their
	// poster. Historical probes survive a restart and are bound to the current
	// resume release by the playback package; no resolving/probing happens here.
	if quality && u != nil {
		if hasPF && pf.qualityChecked[t.Key] {
			if info, ok := pf.qualityInfo[t.Key]; ok {
				applyOverlayQuality(&f, info)
			}
		} else if a.playback != nil {
			if observed, err := a.playback.ObservedMediaInfo(ctx, u.ID, t.Key); err == nil && observed != nil {
				applyOverlayQuality(&f, observed.Info)
			}
		} else if a.brokerPlayback != nil {
			// Remote preparation snapshots contain exact owner-probed metadata for an
			// immutable pinned revision. Do not resolve/probe/network during artwork.
			for _, session := range a.brokerPlayback.Sessions() {
				if session != nil && session.UserID == u.ID && session.Key == t.Key && !session.Info.Estimated {
					applyOverlayQuality(&f, session.Info)
					break
				}
			}
		}
	}
	return f
}
func (a *App) discoveryHandlers(m map[string]http.Handler) {
	discovery := route.NewSwitch(route.Segments, route.OpaqueChi(a.watchlist.Router()))
	discovery.HandleFunc(http.MethodPost, "/translate", a.translateOverview)
	m["discovery"] = discovery
	m["discovery/ratings"] = a.ratings.Router(a.catalog)
	m["discovery/overlays"] = a.overlays.Router(a.catalog, func(r *http.Request, id int64) (*core.User, error) {
		if id == 0 {
			owner, err := a.users.Owner(r.Context())
			if err != nil {
				return nil, err
			}
			return a.safety.UserPolicy(owner), nil
		}
		u, err := a.users.User(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return a.safety.UserPolicy(u), nil
	})
}

func (a *App) discoveryToken(ctx context.Context, id int64) (string, error) {
	u, err := a.users.User(ctx, id)
	if err != nil {
		return "", err
	}
	return discoveryViewerToken(ctx, u, a.users.HomeMember(id), a.cfg.Read().Plex.Token, a.plextv.HomeUserToken)
}

func discoveryViewerToken(ctx context.Context, u *core.User, home bool, ownerToken string, switchHome func(context.Context, string, int64, string) (string, error)) (string, error) {
	if u.IsOwner {
		return ownerToken, nil
	}
	if home && u.PlexID > 0 {
		return switchHome(ctx, ownerToken, u.PlexID, "")
	}
	return "", core.ErrUnauthorized
}

func (a *App) localizedMetadata(ctx context.Context, t *core.Title, lang string) (*core.Title, error) {
	if !a.catalog.TMDBConfigured() || !hasTMDBArtwork(t) {
		return t, nil
	}
	return a.tmdb.Localized(ctx, t, lang)
}

func hasTMDBArtwork(t *core.Title) bool {
	if t == nil {
		return false
	}
	switch t.Type {
	case core.TypeMovie, core.TypeShow:
		return t.IDs.TMDB > 0
	case core.TypeSeason, core.TypeEpisode:
		if t.EpisodeOrder.Source != "" && (t.EpisodeOrder.Source != core.MetadataTMDB || t.EpisodeOrder.Kind != core.OrderAired) {
			return false
		}
		return !t.Key.Allocated() && t.ShowIDs.TMDB > 0 && t.Season == t.Key.Season() && t.Episode == t.Key.Episode()
	}
	return false
}

func (a *App) sourceArtworkVariants(ctx context.Context, t *core.Title, source core.MetadataSource) *core.Artwork {
	if t == nil || a.catalog == nil || source == nil || !source.Configured() || !source.Capabilities().Images {
		return nil
	}
	ref, err := a.catalog.TitleSourceRef(ctx, t, source)
	if err != nil {
		return nil
	}
	got, err := source.Images(ctx, ref)
	if err != nil || (len(got.Posters) == 0 && len(got.Backdrops) == 0 && len(got.Thumbs) == 0) {
		return nil
	}
	return &got
}

func (a *App) artworkVariants(ctx context.Context, t *core.Title, lang string) (overlays.Artwork, error) {
	var images *core.Artwork
	if t != nil && a.catalog != nil {
		if sourceID, err := a.libraryMetadataSource(ctx, t); err == nil && sourceID != "" && sourceID != core.MetadataTMDB {
			images = a.sourceArtworkVariants(ctx, t, a.catalog.MetadataSources().Get(sourceID))
		}
	}
	if images == nil {
		switch {
		case a.catalog.TMDBConfigured() && hasTMDBArtwork(t):
			var err error
			images, err = a.tmdb.ArtworkVariants(ctx, t, lang)
			if err != nil {
				return overlays.Artwork{}, err
			}
		case t != nil && t.IDs.TVDB > 0:
			source := a.catalog.MetadataSources().Get(core.MetadataTVDB)
			if source == nil || !source.Configured() || !source.Capabilities().Images {
				return overlays.Artwork{}, nil
			}
			var err error
			got, err := source.Images(ctx, core.ProviderRef{Source: source.ID(), ID: strconv.FormatInt(t.IDs.TVDB, 10), Type: t.Type})
			if errors.Is(err, core.ErrUnsupported) || errors.Is(err, core.ErrNotFound) {
				return overlays.Artwork{}, nil
			}
			if err != nil {
				return overlays.Artwork{}, err
			}
			images = &got
		default:
			if t != nil && a.catalog != nil {
				for _, source := range a.catalog.MetadataSources().Configured() {
					if source.ID() == core.MetadataTMDB || source.ID() == core.MetadataTVDB || source.ID() == core.MetadataFanart {
						continue
					}
					if got := a.sourceArtworkVariants(ctx, t, source); got != nil {
						images = got
						break
					}
				}
			}
			if images == nil {
				return overlays.Artwork{}, nil
			}
		}
	}
	out := overlays.Artwork{}
	for _, img := range images.Posters {
		out.Posters = append(out.Posters, overlays.Variant{Path: img.FilePath, Language: img.ISO639})
	}
	for _, img := range images.Backdrops {
		out.Backdrops = append(out.Backdrops, overlays.Variant{Path: img.FilePath, Language: img.ISO639})
	}
	for _, img := range images.Still {
		out.Stills = append(out.Stills, overlays.Variant{Path: img.FilePath, Language: img.ISO639})
	}
	return out, nil
}

// The Studio picker can offer manual pins from Fanart.tv even when it is not
// in the automatic poster order.
func (a *App) posterPickerVariants(ctx context.Context, t *core.Title, lang string) (overlays.Artwork, error) {
	out, err := a.artworkVariants(ctx, t, lang)
	if t == nil || t.Type != core.TypeMovie && t.Type != core.TypeShow && t.Type != core.TypeSeason {
		return out, err
	}
	source := a.catalog.MetadataSources().Get(core.MetadataFanart)
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	images := a.sourceArtworkVariants(bounded, t, source)
	if images == nil || len(images.Posters) == 0 && len(images.Backdrops) == 0 {
		return out, err
	}
	out.Posters = appendFanartVariants(out.Posters, images.Posters)
	out.Backdrops = appendFanartVariants(out.Backdrops, images.Backdrops)
	return out, nil
}

func appendFanartVariants(dst []overlays.Variant, images []core.ArtworkImageFile) []overlays.Variant {
	seen := make(map[string]bool, len(dst)+len(images))
	for _, variant := range dst {
		seen[variant.Path] = true
	}
	for _, image := range images {
		if !seen[image.FilePath] {
			dst = append(dst, overlays.Variant{Path: image.FilePath, Language: image.ISO639})
			seen[image.FilePath] = true
		}
	}
	return dst
}

// Keep one release's facts together: never combine 4K from one stream/release
// with Dolby Vision or Atmos from an unrelated one.
func applyOverlayQuality(f *overlays.Facts, info core.MediaInfo) {
	if info.Estimated {
		return
	}
	video := info.Video()
	if video == nil || video.Height <= 0 {
		return
	}
	f.Width = video.Width
	f.Height = video.Height
	f.HDR = video.ColorTransfer == "smpte2084" || video.ColorTransfer == "arib-std-b67"
	f.DolbyVision = video.DolbyVision
	f.Atmos = false
	for _, stream := range info.Streams {
		if stream.Type == "audio" && (strings.EqualFold(stream.Codec, "truehd") || strings.EqualFold(stream.Codec, "eac3")) {
			for _, word := range strings.FieldsFunc(strings.ToLower(stream.Profile), func(r rune) bool { return !unicode.IsLetter(r) }) {
				if word == "atmos" {
					f.Atmos = true
				}
			}
		}
	}
}

func (a *App) overlayPluginBadgeSets(ctx context.Context) []overlays.PluginBadgeSet {
	if a == nil || a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil
	}
	active := a.pluginsRT.mgr.ActivePosterBadgeSets(ctx)
	if len(active) == 0 {
		return nil
	}
	out := make([]overlays.PluginBadgeSet, len(active))
	for i, ps := range active {
		out[i] = overlays.PluginBadgeSet{
			RatingMark:    ps.RatingMark,
			RatingIconSVG: ps.RatingIconSVG,
			PluginID:      ps.PluginID,
			PluginName:    ps.PluginName,
			Key:           ps.Key,
			LayerKey:      ps.LayerKey,
			Label:         ps.Label,
			Description:   ps.Description,
		}
	}
	return out
}
