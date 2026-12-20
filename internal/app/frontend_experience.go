package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

type experienceSituationKey struct{}

const designerProtocol core.Protocol = "designer"

func situationFor(req frontend.RowRequest) core.HomeSituation {
	return situationAt(req, time.Now())
}

func situationAt(req frontend.RowRequest, at time.Time) core.HomeSituation {
	h := core.NewHubContext(at.Local(), req.Device.Product, req.Device.Platform, req.Device.DeviceName)
	h.ClientID = req.Device.ID
	h.SectionID, _ = strconv.Atoi(req.ViewID)
	return core.HomeSituation{Device: h.Device, Daypart: h.Daypart, Weekend: h.Weekend, Now: h.Now, LibraryID: h.SectionID, Tab: req.Tab, Product: h.Product, Platform: h.Platform, ClientID: h.ClientID, SessionID: h.SessionID}
}

// Client browse rendering reuses the active profile maintained by auth.
// Receipts and routes that need a durable authorization read use PolicyUser.
func (a *App) experienceViewer(ctx context.Context, id int64) (*core.User, error) {
	if frontend.QuietIdentity(ctx) && reqmemo.Active(ctx) {
		return a.users.ActiveUser(ctx, id)
	}
	return a.users.PolicyUser(ctx, id)
}

func (a *App) scheduledEpisodes(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if a.catalog == nil {
		return nil, core.ErrNotFound
	}
	return a.catalog.ScheduledEpisodes(ctx, key)
}

func (a *App) groupedShows(ctx context.Context, viewer *core.User, shows []core.RatingKey) (map[core.RatingKey]bool, error) {
	if a.episodeorder == nil {
		return map[core.RatingKey]bool{}, nil
	}
	return a.episodeorder.Grouped(ctx, viewer, shows)
}

func (a *App) experienceSearch(vis experience.Visibility, stepAside *experience.StepAside) experience.Search {
	unrestricted := func(viewer *core.User) bool {
		if stepAside != nil && stepAside.Active() {
			return false
		}
		return a.safety != nil && viewer != nil && !a.safety.Restricted(viewer)
	}
	search := experience.SearchFor(a.searchSourcesFor(stepAside), vis, unrestricted)
	search.PrefetchParents = a.catalog.PreloadStored
	search.Vibe.PrefetchParents = a.catalog.PreloadStored
	search.CandidateParents = func(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return a.catalog.CachedVisibilityRows(ctx, keys, vis.TitleFacts(viewer))
	}
	return search
}

func (a *App) searchSourcesFor(stepAside *experience.StepAside) experience.SearchSources {
	src := experience.SearchSources{
		Catalog:      a.catalog.Search,
		PeopleTitles: a.catalog.PeopleTitles,
		Details:      a.catalog.SearchDetails,
	}
	if a.availability != nil && a.spikeLibrary == nil {
		availCat := &availabilityCatalog{Catalog: a.catalog, availability: a.availability}
		src.Catalog = availCat.Search
		src.PeopleTitles = availCat.PeopleTitles
	}
	if stepAside != nil {
		baseCatalog := src.Catalog
		src.Catalog = func(ctx context.Context, q string, types []core.MediaType, n int) ([]core.Title, error) {
			ts, err := baseCatalog(ctx, q, types, n)
			if err != nil {
				return nil, err
			}
			return stepAside.FilterAvailable(ctx, ts), nil
		}
		basePeopleTitles := src.PeopleTitles
		if basePeopleTitles != nil {
			src.PeopleTitles = func(ctx context.Context, viewer *core.User, q string, n int) ([]core.Title, error) {
				ts, err := basePeopleTitles(ctx, viewer, q, n)
				if err != nil {
					return nil, err
				}
				return stepAside.FilterAvailable(core.WithCatalogViewer(ctx, viewer), ts), nil
			}
		}
	}
	if a.state != nil {
		src.Familiar = experience.FamiliarFrom(a.state)
	}
	if a.collections != nil {
		src.Vibe = a.collections
		if stepAside != nil {
			src.Vibe = stepAsideVibe{VibeSearcher: a.collections, stepAside: stepAside}
		}
	}
	return src
}

// peopleIndex adapts the catalogue's people-name index to experience.
func (a *App) peopleIndex(ctx context.Context, terms []string, limit int) ([]experience.PersonCandidate, error) {
	found, err := a.catalog.MatchPeople(ctx, terms, limit)
	if err != nil {
		return nil, err
	}
	out := make([]experience.PersonCandidate, len(found))
	for i, m := range found {
		out[i] = experience.PersonCandidate{TMDB: m.TMDB, Name: m.Name}
	}
	return out, nil
}

// libraryName is the live name of library id from the libraries
// service, or fallback when the service is not wired (hand-built Apps
// in tests) or the row cannot be read.
func (a *App) libraryName(id core.LibraryID, fallback string) string {
	if a.libraries != nil {
		if lib, err := a.libraries.Get(context.Background(), id); err == nil {
			if n := strings.TrimSpace(lib.Name); n != "" {
				return n
			}
		}
	}
	return fallback
}

// libraryTitles is the live Movies / TV Shows name pair.
func (a *App) libraryTitles() (movies, shows string) {
	return a.libraryName(core.LibraryMovies, "Movies"), a.libraryName(core.LibraryShows, "TV Shows")
}

// configuredLibraries reads current catalogue declarations. An empty stored
// list remains empty; only hosts without a library store use legacy defaults.
func (a *App) configuredLibraries() []experience.Library {
	if a.libraries == nil {
		movies, shows := a.libraryTitles()
		return []experience.Library{{ID: 1, Name: movies, Type: core.TypeMovie, Virtual: true}, {ID: 2, Name: shows, Type: core.TypeShow, Virtual: true}}
	}
	out := []experience.Library{}
	libs, err := a.libraries.List(context.Background())
	if err != nil {
		return out
	}
	for _, lib := range libs {
		if lib.Hidden || lib.Source == core.LibraryPlugin {
			continue
		}
		out = append(out, experience.Library{ID: int(lib.ID), Name: lib.Name, Type: lib.MediaType, Virtual: true})
	}
	return out
}

func (a *App) experienceLibraryDeps(protocol core.Protocol) experience.ServiceDeps {
	deps := experience.ServiceDeps{
		Protocol:            protocol,
		LocalMovieTitles:    a.admittedLocalMovies,
		ResolveTitleAliases: a.catalog.ResolveTitleAliases,
		StepAside:           a.newStepAsideFor(protocol),
		BuiltinNative:       func(mt core.MediaType) string { return builtinNative(mt, protocol) },
		LibraryPresentation: func(p core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
			if protocol == designerProtocol {
				return mt, string(mt), !p.AdapterOnly
			}
			return presentLibraryForProtocol(p, protocol, mt)
		},
		CachedGet:     a.catalog.CachedGet,
		CachedGetMany: a.catalog.CachedAdmittedLocalTitles,
	}
	if a.pluginsRT != nil && a.pluginsRT.kindCatalog != nil {
		deps.PluginLibraries = a.pluginsRT.kindCatalog
	} else if a.libraries != nil {
		deps.PluginLibraries = adapters.AttachKindCatalog(context.Background(), adapters.KindCatalogDeps{
			TitleInLibrary: func(ctx context.Context, lib core.Library, key core.RatingKey) (bool, error) {
				return a.catalog.TitleInFilter(ctx, libraryTitleAccessFilter(lib, key), key)
			},
			TitlesInLibrary: func(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
				return a.titlesInLibrary(ctx, lib, keys)
			},
			Libraries: a.libraries,
			Logger:    a.log.With("component", "kind-catalog"),
		})
	}
	return deps
}

// newSurfaceExperience builds an explicitly surface-bound service. A shared
// situation is inserted by surfaceExperience.Rows before ranking and receipt issuance.
func (a *App) newSurfaceExperience(protocol core.Protocol, artwork ...frontend.Artwork) (frontend.Experience, error) {
	policy := frontendHostPolicy(protocol)
	heart := heartWatchlist{a: a, protocol: protocol}
	if a.spikeLibrary != nil && policy.SpikeExperience {
		return a.spikeLibrary.Experience(), nil
	}
	if a.users == nil || a.catalog == nil || a.safety == nil || a.state == nil || a.personalize == nil || a.favorites == nil || a.playlists == nil || a.db == nil {
		return nil, errors.New("experience: dependencies unavailable")
	}
	liveLibraries := func() []experience.Library {
		if a.libraries == nil || protocol == designerProtocol {
			return a.configuredLibraries()
		}
		stored, err := a.libraries.List(context.Background())
		if err != nil {
			return nil
		}
		var out []experience.Library
		for _, lib := range stored {
			if lib.Hidden || lib.Source == core.LibraryPlugin {
				continue
			}
			if _, _, published := presentLibraryForProtocol(lib.Present, protocol, lib.MediaType); published {
				out = append(out, experience.Library{ID: int(lib.ID), Name: lib.Name, Type: lib.MediaType, Virtual: true})
			}
		}
		return out
	}
	titleContext := func(ctx context.Context) context.Context {
		return core.WithLiveApp(ctx, string(protocol))
	}
	libs := liveLibraries()
	stepAside := a.newStepAsideFor(protocol)
	filter := func(ctx context.Context, ts []core.Title) []core.Title {
		if a.availability == nil {
			return ts
		}
		return a.availability.FilterDiscoveryAtRevision(ctx, ts, frontend.SectionHubScopeFrom(ctx).GateRevision)
	}
	if stepAside != nil {
		filter = stepAside.WrapAvailable(filter)
	}
	sessions := func() []*core.PlaySession {
		if a.playback == nil {
			return nil
		}
		return a.playback.OpenSessions()
	}
	// Home, library rows, and card user-data read the mirror. Refreshing a
	// show from a provider stays on the single-title detail and playback path.
	vis := experienceVisibility(surfaceViewerPolicy{app: a, stepAside: stepAside}, a.catalog.CachedGet, filter, sessions, libs)
	vis.SectionFor = func(kind core.MediaType) (int, bool) {
		return experience.LibrarySection(liveLibraries(), kind)
	}
	vis.JudgedOnFacts = func(ctx context.Context) func(core.Title) bool {
		if a.availability == nil {
			return nil
		}
		return a.availability.JudgedOnFacts(ctx)
	}
	libraryDeps := a.experienceLibraryDeps(protocol)
	libraryDeps.Visibility = vis
	vis = experience.BindLibraryTitleScope(vis, libraryDeps)
	vis.PluginParents = a.pluginParentsFor(protocol)
	rowVis := vis
	rowVis.LocalMovies = func(ctx context.Context, u *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return a.viewerLocalMovies(titleContext(ctx), u, keys)
	}
	source := experience.CandidateRowSource{Kind: a.personalize.SemanticRowKind, Load: func(ctx context.Context, req frontend.RowRequest) ([]experience.RankedCandidate, error) {
		rows, err := a.productionExperienceRows(titleContext(ctx), req, liveLibraries(), rowVis, stepAside)
		if protocol == "vela" && req.Placement == frontend.PlacementDetail {
			rows = orderVelaDetailRows(rows, req.Item)
		}
		return rows, err
	}, Additional: func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		rows, err := a.experienceAdditionalRows(core.WithLiveApp(ctx, string(protocol)), req, a.playlists, rowVis)
		if err != nil || req.Placement != frontend.PlacementHome || req.Purpose != "" && req.Purpose != frontend.RowCollection {
			return rows, err
		}
		if sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation); ok {
			hubs := a.personalize.CollectionCardHubs(ctx, req.Viewer, candidateHubContext(sit), req.Limit)
			cards, _ := rankedCandidates(hubs, nil)
			rows = append(rows, experience.CandidateRows(cards)...)
		}
		return rows, nil
	}}
	var cols core.Collections
	if a.collections != nil {
		cols = a.collections
	}
	var playlistExistsBatch func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	if batch, ok := a.playlists.(interface {
		ExistsBatch(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	}); ok {
		playlistExistsBatch = batch.ExistsBatch
	}
	var channelPermissions func(context.Context, *core.User, []string) (map[string]bool, error)
	if a.livetv != nil {
		channelPermissions = func(ctx context.Context, viewer *core.User, ids []string) (map[string]bool, error) {
			if sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation); ok && protocol == "vela" && !sit.Now.IsZero() {
				channels, _, err := a.livetv.OnNowForIDs(core.WithLiveApp(ctx, "vela"), viewer, sit.Now, sit.Now.Add(time.Second), ids)
				allowed := make(map[string]bool, len(channels))
				for _, channel := range channels {
					allowed[channel.ID] = true
				}
				return allowed, err
			}
			return a.livetv.ChannelPermissions(ctx, viewer, ids)
		}
	}
	entryPolicy := experience.RowEntryPolicy{Visibility: rowVis, Collections: cols, ChannelPermissions: channelPermissions, PlaylistExistsBatch: playlistExistsBatch, Favorite: func(ctx context.Context, u *core.User, subject experience.FavoriteSubject) bool {
		return a.favoriteAllowedStored(titleContext(ctx), u, favorites.Subject{Kind: favorites.Kind(subject.Kind), ID: subject.ID}, rowVis)
	}, Playlist: func(ctx context.Context, u *core.User, key core.RatingKey) bool {
		if ex, ok := a.playlists.(interface {
			Exists(context.Context, int64, core.RatingKey) (bool, error)
		}); ok {
			ok, err := ex.Exists(ctx, u.ID, key)
			return err == nil && ok
		}
		if hdr, ok := a.playlists.(interface {
			GetHeader(context.Context, int64, core.RatingKey) (*core.Playlist, error)
		}); ok {
			_, err := hdr.GetHeader(ctx, u.ID, key)
			return err == nil
		}
		_, err := a.playlists.Get(ctx, u.ID, key)
		return err == nil
	}}
	pluginLibraryAllowed := func(ctx context.Context, u *core.User, id core.LibraryID) bool {
		if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil || !u.AllowsLibrary(id) {
			return false
		}
		catalog := a.pluginsRT.kindCatalog
		lib, err := catalog.Library(ctx, id)
		if err != nil || lib.Hidden || lib.Source != core.LibraryPlugin || !catalog.IsPluginLibraryActive(ctx, lib) {
			return false
		}
		_, _, published := presentLibraryForProtocol(lib.Present, protocol, catalog.RootMediaType(ctx, lib))
		return published
	}
	interactions := experience.RowInteractionPolicy{Libraries: libs, LiveLibraries: liveLibraries, PluginLibraryAllowed: pluginLibraryAllowed, ScopeLibrary: a.withArrLibraryScope, Visibility: rowVis, Get: func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		return a.cachedOrLocalPersonalGet(titleContext(ctx), key)
	}, GetScopeTitles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return a.cachedOrLocalPersonalGetMany(titleContext(ctx), keys)
	}, AllowEntry: entryPolicy.Subject, AllowTitles: func(ctx context.Context, u *core.User, keys []core.RatingKey) map[core.RatingKey]bool {
		return a.favoriteStoredTitleKeys(titleContext(ctx), u, keys, rowVis)
	}, Collections: cols, ChannelPermissions: channelPermissions, PlaylistExistsBatch: playlistExistsBatch, CollectionMembers: func(ctx context.Context, u *core.User, key core.RatingKey, entries []core.NeutralEntryRef) bool {
		return rowViewCollectionMembers(ctx, a.collections, u, key, entries)
	}, Impression: a.personalize.RecordNeutralImpression, EntryImpression: a.personalize.RecordNeutralEntryImpression, DetailOpen: a.personalize.RecordDetailOpen}
	if protocol == "vela" {
		interactions.GetMany = interactions.GetScopeTitles
		interactions.PluginTitlesAllowed = a.pluginReceiptTitlesAllowed
	}
	receipts, err := experience.NewReceipts(experience.ReceiptOptions{DB: a.db, VelaTokenKey: a.cfg.DerivedKey("vela-row-receipt-v1"), VelaRowKey: a.cfg.DerivedKey("vela-row-visit-v1"), PolicyLease: a.cfg.AcquirePolicy, Active: a.users.PolicyUser, TTL: 30 * time.Minute, MaxPerDevice: 10000, Prefetch: func(ctx context.Context, keys []core.RatingKey) {
		_, _ = a.cachedOrLocalPersonalGetMany(titleContext(ctx), keys)
	}, PrepareBatch: interactions.PrepareBatch, Allowed: func(ctx context.Context, u *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject) bool {
		return interactions.Allowed(ctx, u, subject)
	}, AllowedAction: func(_ context.Context, _ *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) bool {
		return interactions.AllowedAction(subject, kind)
	}, Record: func(ctx context.Context, u *core.User, _ core.Device, _ core.Protocol, subject experience.ReceiptSubject, kind frontend.RowInteractionKind) error {
		return interactions.Record(ctx, u, subject, kind)
	}})
	if err != nil {
		return nil, err
	}
	// watchedTitles is set once the experience service below exists; row
	// layout runs only on requests, after construction.
	var watchedTitles func(context.Context, *core.User, []core.Title) (map[core.RatingKey]bool, error)
	var rowOffered func(frontend.Row) bool
	if protocol == "vela" {
		rowOffered = func(row frontend.Row) bool {
			return vela.RowOffered(a.cfg.Read().Frontends["vela"].Settings, row.Kind, row.Purpose)
		}
	}
	rows, err := experience.NewRowsService(experience.RowServiceDeps{Source: source, Visibility: rowVis, Receipts: receipts, PrefetchTitles: a.catalog.PreloadStored, PrepareRows: entryPolicy.PrepareRows, RankedSource: true, HomeFallback: func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		if protocol == "plex" {
			return nil, nil
		}
		return a.experienceHomeFallback(titleContext(ctx), req, liveLibraries(), rowVis, protocol == "jellyfin" || protocol == "emby")
	}, Active: func(ctx context.Context, u *core.User) bool {
		v, e := a.users.ActiveUser(ctx, u.ID)
		return e == nil && v != nil
	}, RowOffered: rowOffered, AllowRow: entryPolicy.Row, AllowEntry: entryPolicy.Entry, Layout: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
		sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
		if !ok {
			return nil, errors.New("experience: missing situation")
		}
		var layout core.NeutralHomeLayoutSource = a.personalize
		if req.HomeFallbackOnly {
			layout = neutralLayoutFunc(a.personalize.FinalizeNeutralHomeFill)
		}
		extrasEnabled := a.extras != nil && a.extras.Enabled()
		rows = append([]frontend.Row(nil), rows...)
		for n := range rows {
			if extrasEnabled && (rows[n].Style == "hero" || rows[n].Style == "featured") {
				rows[n].PreviewOnFocus = true
			}
		}
		sit.Protocol = protocol
		sit.TitlesWatched = watchedTitles
		arranged, err := experience.LayoutRows(ctx, layout, liveLibraries(), req, sit, rows)
		if surfaces, ok := ctx.Value(designerSurfaceRowsKey{}).(*[]frontend.Row); ok {
			for _, row := range arranged {
				if experience.IsSurfaceRow(row) {
					*surfaces = append(*surfaces, row)
				}
			}
		}
		if !extrasEnabled {
			for n := range arranged {
				arranged[n].PreviewOnFocus = false
				arranged[n].Layout.PreviewOnFocus = false
			}
		}
		return arranged, err
	}, Situation: func(ctx context.Context, req frontend.RowRequest) (core.HomeSituation, error) {
		v, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
		if !ok {
			return core.HomeSituation{}, errors.New("experience: missing situation")
		}
		return v, nil
	}})
	if err != nil {
		return nil, err
	}
	rowViews, err := a.newRowViews(protocol, rows, receipts, rowVis, libs, liveLibraries)
	if err != nil {
		return nil, err
	}
	deps := experience.ServiceDeps{StoredRootSearchPage: a.catalog.StoredRootSearchPage, StoredSearchReady: a.catalog.StoredSearchReady, ResolveTitleAlias: a.catalog.ResolveTitleAlias, ResolveTitleAliases: a.catalog.ResolveTitleAliases, BuiltinNative: libraryDeps.BuiltinNative, LibraryPresentation: libraryDeps.LibraryPresentation, PluginLibraries: libraryDeps.PluginLibraries, BeginPeopleRead: a.beginPeopleRead, FavoriteKeysPage: func(ctx context.Context, u *core.User, offset, limit int) ([]core.RatingKey, bool, error) {
		return a.favorites.TitleKeysPage(titleContext(ctx), u, offset, limit)
	}, WatchlistPage: a.watchlistPage(vis), WatchlistCount: a.watchlistCount(vis), NotInterestedKeysPage: func(ctx context.Context, u *core.User, offset, limit int) ([]core.RatingKey, bool, error) {
		return a.notInterestedKeysPage(titleContext(ctx), u, offset, limit)
	}, NotInterestedEntry: func(ctx context.Context, u *core.User, key core.RatingKey) (frontend.NotInterestedEntry, error) {
		return a.notInterestedEntry(titleContext(ctx), u, key)
	}, NotInterestedSource: func(ctx context.Context, u *core.User) ([]frontend.NotInterestedEntry, error) {
		entries, _, err := a.notInterested.Snapshot(titleContext(ctx), u)
		if err != nil {
			return nil, err
		}
		out := make([]frontend.NotInterestedEntry, 0, len(entries))
		for _, entry := range entries {
			out = append(out, frontend.NotInterestedEntry{Key: entry.Key, AddedAt: entry.AddedAt})
		}
		return out, nil
	}, ByExternalID: a.catalog.ByExternalID, ResolveEpisode: a.catalog.ResolveEpisode, KeysByProviderID: a.catalog.KeysByProviderID, Active: a.experienceViewer, Libraries: libs, LiveLibraries: liveLibraries, Visibility: vis, ArrChildren: a.catalog.ArrChildren, OwnedEpisodesPage: a.catalog.OwnedEpisodesPage, StepAside: stepAside, State: a.state, Rows: rows, DeliveredRows: a.personalize.RecordDeliveredRows, Protocol: protocol, Browse: a.catalog.Browse, BrowseGeneration: a.catalog.WriteGeneration, BrowseTitleUnion: a.browseTitleUnion, HasBrowsable: a.catalog.HasBrowsable, MatchTitleKeys: a.catalog.MatchTitleKeys, PageExclusions: newLibraryPageExclusionsFor(a, stepAside, protocol), ViewerRules: a.catalog.ViewerRulesJudge, FacetFilter: a.catalog.FacetFilter, FacetPage: a.catalog.FacetPage, StudioByFacetID: a.catalog.StudioByFacetID, HasNamedFacet: a.catalog.HasNamedFacet, PersonByFacetID: a.catalog.PersonByFacetID, CountWatched: a.catalog.CountWatched, WatchedTitles: a.catalog.WatchedTitles, CountBrowsable: a.catalog.CountBrowsable, CountLibraryBrowse: a.catalog.CountLibraryBrowse, CreditItems: a.catalog.CachedCreditItems, PeopleIndex: a.peopleIndex, LibraryPeopleIndex: a.catalog.MatchLibraryPeople, PersonCredits: a.catalog.PersonCreditKeys, PersonCreditsMany: a.catalog.PersonCreditsMany, RankingDetails: a.catalog.RankingDetails, PersonMetadata: a.catalog.PersonMetadata, LibraryMembers: a.libraryRecommendationMembers, PersonCreditForms: a.catalog.PersonCreditForms, PersonFormKeys: a.catalog.PersonFormKeys, AiredEpisodes: a.catalog.CachedAiredEpisodes, AiredEpisodesMany: a.catalog.CachedAiredEpisodesMany, AiredEpisodeTallies: a.catalog.AiredEpisodeTallies, EpisodeVarieties: a.catalog.EpisodeVarieties, EpisodesSettledBefore: func(ctx context.Context) time.Time {
		if a.availability == nil {
			return time.Time{}
		}
		return a.availability.EpisodesSettledBefore(ctx)
	}, StoredEpisodes: experience.StoredEpisodeDeps{ShowReady: a.catalog.ShowEpisodeListReady, Page: a.catalog.StoredEpisodesByKey, Count: a.catalog.CountStoredEpisodes, Unranked: a.catalog.EpisodesUnranked, Searchable: a.catalog.CanSearchStoredChildren, HiddenSpecials: func(ctx context.Context, u *core.User) ([]core.RatingKey, error) {
		if a.episodeorder == nil {
			return nil, nil
		}
		return a.episodeorder.HiddenSpecials(ctx, u)
	}, Customized: func(ctx context.Context, u *core.User) (bool, error) {
		if a.episodeorder == nil {
			return false, nil
		}
		return a.episodeorder.Customized(ctx, u)
	}}, AddedTimes: a.catalog.CachedAddedTimes, PlayedEpisodes: experience.PlayedEpisodeDeps{Page: a.catalog.PlayedEpisodesByLastViewed, Count: a.catalog.CountPlayedEpisodes}, FavoriteEpisodes: heart.episodes(experience.FavoriteEpisodeDeps{Page: a.catalog.FavoriteEpisodesByKey, Count: a.catalog.CountFavoriteEpisodes}), LatestGroupedBrowse: a.catalog.LatestGroupedBrowse, CountUnplayedAired: a.catalog.CountUnplayedAired, SimilarSource: a.catalog.Similar, FilterRecommendations: a.personalize.FilterRecommendations, Collections: a.collections, Franchises: a.catalog, CollectionMemberCounts: a.catalog.CollectionMemberCounts, CollectionMemberPresence: a.catalog.CollectionMemberPresence, Playlists: a.playlists, StoredPlaylistPage: a.catalog.StoredPlaylistPage, Scheduled: a.scheduledEpisodes, ScheduledSeasonBatch: a.catalog.ScheduledSeasonBatch, UpcomingEpisodesEnabled: func() bool { return a.cfg.Read().Catalog.ShowUpcomingEpisodes }, Grouped: a.groupedShows, Search: a.experienceSearch(vis, stepAside), CachedGet: a.catalog.CachedGet, CachedGetMany: a.catalog.CachedGetMany, ArtworkGet: a.catalog.ArtworkTitle, ArtworkGetMany: a.catalog.ArtworkTitles, ArtworkRows: a.studioArtworkRows, VisibilityRows: a.catalog.CachedVisibilityRows, PlaylistVisibilityRows: a.catalog.CachedPlaylistVisibilityRows, ParentTitles: a.catalog.ResolveStoredShowParents, Get: func(ctx context.Context, u *core.User, k core.RatingKey) (*core.Title, error) {
		if a.episodeorder != nil {
			return a.episodeorder.Get(ctx, u, k)
		}
		return a.catalog.Get(ctx, k)
	}, CachedVirtualSeason: func(ctx context.Context, u *core.User, k core.RatingKey) (*core.Title, error) {
		if a.episodeorder == nil {
			return nil, core.ErrNotFound
		}
		return a.episodeorder.CachedVirtualSeason(ctx, u, k)
	}, Children: func(ctx context.Context, u *core.User, k core.RatingKey) ([]core.Title, error) {
		var items []core.Title
		var err error
		if a.episodeorder != nil {
			items, err = a.episodeorder.Children(ctx, u, k)
		} else {
			items, err = a.catalog.Children(ctx, k)
		}
		return a.withoutHiddenSeasons(ctx, items), err
	}, Grandchildren: func(ctx context.Context, u *core.User, k core.RatingKey) ([]core.Title, error) {
		var items []core.Title
		var err error
		if a.episodeorder != nil {
			items, err = a.episodeorder.Grandchildren(ctx, u, k)
		} else {
			items, err = a.catalog.Grandchildren(ctx, k)
		}
		return a.withoutHiddenSeasons(ctx, items), err
	}, SeasonEpisodes: func(ctx context.Context, u *core.User, show core.RatingKey, season, offset, limit int) (core.Page, bool, error) {
		// The raw season page cannot count and page only the episodes protected
		// by live sessions. Let the filtered child paths handle held shows.
		if stepAside.HoldsTitle(&core.Title{Key: show}) {
			return core.Page{}, false, nil
		}
		if a.episodeorder != nil {
			pref, err := a.episodeorder.Preference(ctx, u.ID, show)
			if err != nil {
				return core.Page{}, false, err
			}
			if pref.GroupID != "" {
				return core.Page{}, false, nil
			}
			if season == 0 && pref.Specials == "hidden" {
				return core.Page{Items: []core.Title{}}, true, nil
			}
		}
		page, err := a.catalog.SeasonEpisodePage(ctx, show, season, offset, limit)
		if sets := a.seasonRuleSets(ctx); err == nil && len(sets) > 0 {
			name := ""
			if len(page.Items) > 0 {
				name = page.Items[0].SeasonTitle
			} else if page.Total > 0 {
				// Read one indexed row for the projected season name on an
				// out-of-range page, where only the total is otherwise known.
				first, err := a.catalog.SeasonEpisodePage(ctx, show, season, 0, 1)
				if err != nil {
					return core.Page{}, true, err
				}
				if len(first.Items) > 0 {
					name = first.Items[0].SeasonTitle
				}
			}
			if a.seasonHider(ctx, sets, show)(season, name, false) {
				return core.Page{Items: []core.Title{}}, true, nil
			}
		}
		return page, true, err
	}, Enrich: func(ctx context.Context, u *core.User, req frontend.ItemRequest, title *core.Title) (frontend.ItemDetail, error) {
		device := req.Device
		result := frontend.ItemDetail{Title: *title}
		loadExtras := func() {
			if a.extras == nil {
				return
			}
			extraCtx, cancel := core.WithDetailEnrichment(ctx)
			var opts []extras.ListOption
			if req.IncludeClientYouTube {
				opts = append(opts, extras.IncludeClientYouTube)
			}
			clips, err := a.extras.List(extraCtx, title, device.Language, opts...)
			cancel()
			if err != nil {
				a.log.Debug("extras list", "key", title.Key, "err", err)
			}
			for _, clip := range clips {
				extra := frontendExtra(clip)
				extra.ActivePicture = a.extras.KnownTrailerPicture(clip)
				result.Extras = append(result.Extras, extra)
			}
		}
		if req.ExtrasOnly {
			loadExtras()
			return result, nil
		}
		if title.PosterPath != "" {
			result.Images = append(result.Images, frontend.Image{Kind: "poster", Path: title.PosterPath})
		}
		if title.BackdropPath != "" {
			result.Images = append(result.Images, frontend.Image{Kind: "backdrop", Path: title.BackdropPath})
		}
		var overrides []core.ClientCapabilityOverride
		if a.cfg != nil {
			overrides = a.cfg.Read().Clients.Overrides
		}
		// surfaceExperience.Item replaces this list with the shared artwork
		// selection. That selection is the composited poster when overlays are on.
		var (
			resumedInfo     core.MediaInfo
			resumedRel      core.Release
			resumedSelector string
			hasResumed      bool
			markerEstimated = true
		)
		caps := core.ClientCaps{PreserveEmptyVideoCodecs: policy.NativePlaybackCapabilities, Protocol: protocol, Product: device.Product, Platform: device.Platform, DeviceName: device.DeviceName, ClientID: device.ID, Version: device.Version}
		if !policy.NativePlaybackCapabilities {
			caps = playbackFloor(caps, overrides)
		}
		if a.cfg != nil {
			caps = resolver.ApplyClientRulesForTitle(a.cfg.Read().Quality, caps, u, title, a.membershipFor(ctx, title))
		}
		if a.playback != nil {
			resumedInfo, resumedRel, resumedSelector, hasResumed = a.playback.ResumedVersionForTitle(ctx, u, title, caps)
			if !req.VersionsOnly {
				info := resumedInfo
				if !hasResumed || !core.IsAutoVersionSelector(resumedSelector) {
					info = a.playback.Estimate(ctx, title, caps)
					if u != nil && device.ID != "" && core.ColdDetail(ctx, title.Key) &&
						(protocol == "jellyfin" || protocol == "emby" || protocol == "vela" || protocol == "silo") {
						warmCaps := caps
						warmCaps.ClientID = frontend.PlaybackClientID(protocol, device.ID)
						if warm, ok := a.playback.WarmProbeInfo(u, warmCaps, title.Key); ok {
							info = core.CloneMediaInfo(warm)
						}
					}
				}
				markerSession := func(userID int64, clientID string, key core.RatingKey) (*core.PlaySession, bool) {
					if surf := string(protocol); sessionSurface(surf) != "" {
						if sess, ok := a.playback.SessionForSurfaceClient(surf, userID, clientID, key); ok && sess != nil {
							return sess, true
						}
					}
					return a.playback.SessionFor(userID, clientID, key)
				}
				markerInfo := experience.MarkerMedia(u, device, title.Key, info, markerSession)
				markerEstimated = markerInfo.Estimated
				result.MarkerMedia = markerInfo
				if a.markers != nil {
					result.Markers = experience.ItemMarkers(ctx, a.markers, title.Key, markerInfo)
				} else {
					result.Markers = experience.ItemMarkers(ctx, nil, title.Key, markerInfo)
				}
				if a.subtitles != nil {
					info.Streams = append(info.Streams, (subtitleSurface{app: a}).CachedSidecars(ctx, title, u, info.Streams)...)
				} else if sidecars := a.localSidecars(ctx, title, info.Streams); len(sidecars) > 0 {
					info.Streams = append(info.Streams, sidecars...)
				}
				result.Tracks = info.Streams
				result.TracksEstimated = info.Estimated
				if !info.Estimated {
					result.Chapters = info.Chapters
				}
			}
		}
		if a.resolver != nil {
			if title.Key != req.Key && core.IsTitleTrackDetail(ctx, req.Key) {
				core.RebindDetailPending(ctx, req.Key, title.Key)
				ctx = core.WithTitleTrackDetail(ctx, title.Key)
			}
			menuCaps := caps
			if req.VersionCaps != nil && (protocol == "jellyfin" || protocol == "emby") {
				menuCaps = *req.VersionCaps
			}
			if protocol == "silo" {
				// Silo binds a listed file to a concrete release. Look up the
				// last Auto winner under the same client key as playback.
				menuCaps.ClientID = frontend.PlaybackClientID(protocol, device.ID)
			}
			versions, err := scorecardVariants(ctx, a, u, title, menuCaps)
			if err != nil {
				return frontend.ItemDetail{}, err
			}
			if len(versions) > 0 && u != nil && !req.IntroOnly && !hasResumed &&
				!core.UnattendedIndexerSearch(ctx) && versions[0].Release.GrantedLocalFile() &&
				(versions[0].Info.Estimated || len(versions[0].Info.Streams) == 0) {
				if runner := a.localRunner(); runner != nil {
					runner.ScheduleDetailProbe(u, versions[0].Release, a.resolver.RefreshDetailVariants)
				}
			}
			sidecarsByRelease := a.localVariantSidecars(ctx, versions)
			for _, version := range versions {
				if hasResumed {
					matched := resumedRel.ID != "" && version.Release.ID == resumedRel.ID
					placeholder := version.Release.ID == "" || strings.HasPrefix(version.Release.ID, core.VersionSelectorPrefix)
					if placeholder {
						matched = version.ID == resumedSelector || (version.Auto && core.IsAutoVersionSelector(resumedSelector))
					}
					if matched {
						merged := core.CloneMediaInfo(resumedInfo)
						merged.Estimated = false
						version.Info = merged
						if merged.Size > 0 && version.Release.Size <= 0 {
							version.Release.Size = merged.Size
						}
					}
				}
				if sidecars := filterCoveredLocalSidecars(sidecarsByRelease[version.Release.GUID], version.Info.Streams); len(sidecars) > 0 {
					merged := core.CloneMediaInfo(version.Info)
					merged.Streams = append(merged.Streams, sidecars...)
					version.Info = merged
				}
				projected := frontendVersion(title, version)
				if version.ID == core.MoreVersionsSelector {
					projected.Name = quality.MoreVersionsLabel(device.Language)
					projected.Display.Label = projected.Name
				}
				result.Versions = append(result.Versions, projected)
				if version.Auto && !version.Info.Estimated {
					result.Chapters = version.Info.Chapters
				}
			}
			// When Auto already has real probed tracks (e.g. from the durable
			// content-ID probe cache or vault), surface them as the detail's
			// verified tracks instead of falling back to an estimate.
			if result.TracksEstimated && len(versions) > 0 && !versions[0].Info.Estimated && len(versions[0].Info.Streams) > 0 {
				probed := core.CloneMediaInfo(versions[0].Info)
				if a.subtitles != nil {
					probed.Streams = append(probed.Streams, (subtitleSurface{app: a}).CachedSidecars(ctx, title, u, probed.Streams)...)
				} else if sidecars := a.localSidecars(ctx, title, probed.Streams); len(sidecars) > 0 {
					probed.Streams = append(probed.Streams, sidecars...)
				}
				result.Tracks = probed.Streams
				result.TracksEstimated = false
			}
			var markerSource experience.MarkerSource
			if a.markers != nil {
				markerSource = a.markers
			}
			for n := range result.Versions {
				result.Versions[n].Markers = experience.ItemMarkers(ctx, markerSource, title.Key, result.Versions[n].Media)
			}
			if markerEstimated && len(result.Markers) == 0 && len(result.Versions) > 0 && !result.Versions[0].Media.Estimated {
				result.Markers = result.Versions[0].Markers
				result.MarkerMedia = result.Versions[0].Media
			}
		}
		if !req.MarkersOnly && !req.VersionsOnly {
			loadExtras()
		}
		return result, nil
	}, Favorites: func(ctx context.Context, u *core.User, k core.RatingKey, on bool) (bool, error) {
		ctx = titleContext(ctx)
		if handled, err := heart.set(ctx, u, k, on); handled {
			return on, err
		}
		return a.favorites.Set(ctx, u, favorites.Subject{Kind: favorites.KindTitle, ID: k.String()}, on)
	}, AdmittedTitleFlags: func(ctx context.Context, viewerID int64, key core.RatingKey) (bool, bool, error) {
		ctx = titleContext(ctx)
		var favorite bool
		var err error
		if handled, yes, herr := heart.has(ctx, &core.User{ID: viewerID}, key); handled {
			favorite, err = yes, herr
		} else {
			favorite, err = a.favorites.HasAdmittedTitle(ctx, viewerID, key)
		}
		if err != nil {
			return false, false, err
		}
		notInterested, err := a.notInterested.HasAdmittedTitle(ctx, viewerID, key)
		return favorite, notInterested, err
	}, IsFavorite: func(ctx context.Context, u *core.User, k core.RatingKey) (bool, error) {
		ctx = titleContext(ctx)
		if handled, yes, err := heart.has(ctx, u, k); handled {
			return yes, err
		}
		return a.favorites.Has(ctx, u, favorites.Subject{Kind: favorites.KindTitle, ID: k.String()})
	}, IsFavoriteMany: func(ctx context.Context, u *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		ctx = titleContext(ctx)
		return heart.hasMany(ctx, u, keys, func(keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			return a.favorites.HasTitles(ctx, u, keys)
		})
	}, HistoryPlays: a.historyPlays(), RecordingPreferences: a.recordingPrefs().get, SetRecordingPreference: a.recordingPrefs().set, HiddenRecordingCopies: a.recordingPrefs().hidden, FavoritePage: func(ctx context.Context, u *core.User, role, cursor string, limit int) ([]core.RatingKey, []time.Time, string, int, error) {
		page, err := a.favorites.Page(titleContext(ctx), u, favorites.PageQuery{Role: role, Cursor: cursor, Limit: limit})
		if errors.Is(err, favorites.ErrBadCursor) {
			return nil, nil, "", 0, frontend.ErrBadFavoritesCursor
		}
		if err != nil {
			return nil, nil, "", 0, err
		}
		keys := make([]core.RatingKey, 0, len(page.Entries))
		at := make([]time.Time, 0, len(page.Entries))
		for _, e := range page.Entries {
			if k, err := core.ParseRatingKey(e.Subject.ID); err == nil {
				keys, at = append(keys, k), append(at, e.AddedAt)
			}
		}
		return keys, at, page.Next, page.Total, nil
	}, FavoritesElsewhere: func(ctx context.Context, u *core.User) bool {
		return heart.active(titleContext(ctx), u)
	}, FavoriteTitleKeys: func(ctx context.Context, u *core.User, n int) ([]core.RatingKey, bool, error) {
		ctx = titleContext(ctx)
		return heart.titleKeys(ctx, u, n, func(n int) ([]core.RatingKey, bool, error) {
			return a.favorites.TitleKeys(ctx, u, n)
		})
	}, IsNotInterestedMany: func(ctx context.Context, u *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		return a.notInterested.HasMany(titleContext(ctx), u, keys)
	}, IsWatchlistedMany: func(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		if a.watchlist == nil {
			return map[core.RatingKey]bool{}, nil
		}
		return a.watchlist.ContainsMany(ctx, userID, keys)
	}, FavoriteMembership: func(ctx context.Context, u *core.User, key core.RatingKey) (frontend.Membership, error) {
		ctx = titleContext(ctx)
		if m, handled, err := heart.membership(ctx, u, key); handled {
			return m, err
		}
		return a.favoriteMembership(ctx, u, key)
	}, IsNotInterested: func(ctx context.Context, u *core.User, k core.RatingKey) (bool, error) {
		return a.notInterested.Has(titleContext(ctx), u, k)
	}, SetNotInterestedSource: func(ctx context.Context, u *core.User, k core.RatingKey, on bool) error {
		_, err := a.notInterested.Set(titleContext(ctx), u, k, on)
		return err
	}, IsWatchlisted: func(ctx context.Context, u *core.User, k core.RatingKey) (bool, error) {
		if a.watchlist == nil {
			return false, core.ErrNotAvailable
		}
		return a.watchlist.Contains(ctx, u.ID, k)
	}, WatchlistMembership: a.watchlistMembership, SetWatchlistSource: func(ctx context.Context, u *core.User, k core.RatingKey, on bool) error {
		if a.watchlist == nil {
			return core.ErrNotAvailable
		}
		result, err := a.watchlist.Mutate(ctx, u, k, on, watchlist.MembershipWrite)
		if err == nil {
			a.publishSurfaceWatchlistChange(ctx, protocol, u, k)
		}
		if result.TraktPending {
			return frontend.ErrWatchlistTraktPending
		}
		return err
	}, RemoveContinue: func(ctx context.Context, u *core.User, k core.RatingKey) error {
		if err := a.state.HideContinue(ctx, u.ID, k); err != nil {
			return err
		}
		return a.continueRemoved(ctx, u, k, protocol)
	}, DismissContinue: func(ctx context.Context, u *core.User, k core.RatingKey, card core.ContinueCard) (bool, error) {
		removed, err := a.state.DismissContinue(ctx, u.ID, k, card)
		if err != nil || !removed {
			return false, err
		}
		return true, a.continueRemoved(ctx, u, k, protocol)
	}, CanFavoriteEntity: func(ctx context.Context, u *core.User, r frontend.FavoriteRef) bool {
		return a.favoriteAllowed(titleContext(ctx), u, favorites.Subject{Kind: favorites.Kind(r.Kind), ID: r.ID}, vis)
	}, SetEntityFavoriteSource: func(ctx context.Context, u *core.User, r frontend.FavoriteRef, on bool) error {
		_, err := a.favorites.Set(titleContext(ctx), u, favorites.Subject{Kind: favorites.Kind(r.Kind), ID: r.ID}, on)
		return err
	}, EntityFavoritesSource: func(ctx context.Context, u *core.User, refs []frontend.FavoriteRef) (map[frontend.FavoriteRef]bool, error) {
		out := make(map[frontend.FavoriteRef]bool, len(refs))
		for _, r := range refs {
			yes, err := a.favorites.Has(titleContext(ctx), u, favorites.Subject{Kind: favorites.Kind(r.Kind), ID: r.ID})
			if err != nil {
				return nil, err
			}
			out[r] = yes
		}
		return out, nil
	}}
	if a.recommend != nil {
		deps.Related = a.recommend
	}
	cat := core.Catalog(a.catalog)
	// The surface's availability filter and search sources carry step aside:
	// Plex paths read FilterAvailableFunc and SearchSources directly, so the
	// same filtering applies on both paths.
	if a.availability != nil {
		availableCatalog := &availabilityCatalog{Catalog: a.catalog, availability: a.availability, stepAside: stepAside, app: a, protocol: protocol}
		cat = availableCatalog
		deps.GatedEpisodes = availableCatalog.GatedEpisodes
		deps.FilterAvailable = filter
		deps.JudgedOnFacts = a.availability.JudgedOnFacts
	} else {
		if protocol == "plex" {
			cat = &plexCatalogue{Catalog: a.catalog, app: a}
		}
		if stepAside != nil {
			deps.FilterAvailable = filter
		}
	}
	deps.Catalog = cat
	var discoveryPersonal *personalize.Discovery
	if a.discoveryPersonal != nil {
		personal := *a.discoveryPersonal
		personal.LibraryAllowed = discoveryLibraryAllowed(vis)
		discoveryPersonal = &personal
		deps.Collections = personal.ReviewCollections(a.collections)
	}
	deps.Recommender = a.personalize
	deps.LocalMovieTitles = libraryDeps.LocalMovieTitles
	if protocol == "vela" {
		deps.LocalMovieSearchMemberships = a.catalog.LocalMovieSearchMemberships
	}

	deps.ActivityScopeTitles = libraryDeps.CachedGetMany
	deps.ContinueCandidates = func(ctx context.Context, viewer *core.User) ([]experience.ContinueCandidate, error) {
		return a.experienceContinueCandidates(titleContext(ctx), viewer, liveLibraries(), rowVis)
	}
	deps.VibeSearch = a.collections
	deps.SearchSources = a.searchSourcesFor(stepAside)
	deps.FavoriteShowsFor = func(ctx context.Context, viewer *core.User, shows []core.RatingKey) (map[core.RatingKey]bool, error) {
		return heart.showsFor(ctx, viewer, shows, a.favoriteShowsFor)
	}
	deps.PrioritizeAvailable = func(ctx context.Context, items []core.Title) []core.Title {
		if a.availability == nil {
			return items
		}
		return a.availability.Prioritize(ctx, items)
	}
	deps.EpisodeOrder = a.episodeorder
	if a.discoveryFeatures != nil {
		deps.Discovery = a.discoveryFeatures.Frontend()
		if discoveryPersonal != nil {
			deps.Discovery.Personal = discoveryPersonal
		}
		deps.Discovery.HomeAvailability = a.newlyAvailableHomeHubs
	}
	if a.stats != nil {
		deps.Dashboard = a.stats.Dashboard()
	}
	if a.hostResources != nil {
		deps.Resources = a.hostResources
	}
	// Wire the account metadata provider through the shared library interfaces.
	deps.LibraryGUIDsFunc = func() frontend.LibraryGUIDs {
		a.plexMetaMu.Lock()
		defer a.plexMetaMu.Unlock()
		if a.plexGUID == nil {
			return nil
		}
		return a.plexGUID
	}
	deps.LibraryMetadataFunc = func() frontend.LibraryMetadata {
		a.plexMetaMu.Lock()
		defer a.plexMetaMu.Unlock()
		if a.plexMeta == nil {
			return nil
		}
		return a.plexMeta
	}
	deps.Markers = a.markers
	deps.LibraryTitles = a.libraryTitles
	deps.Layout = a.personalize
	deps.RowOffered = rowOffered
	deps.LocalPersonal = a.newLocalPersonal(protocol)
	if a.playback != nil {
		pb := a.playback
		var kr *adapters.KindResolver
		if a.pluginsRT != nil {
			kr = a.pluginsRT.kindResolver
		}
		deps.PluginProbedMedia = func(ctx context.Context, u *core.User, title core.Title) (core.MediaInfo, bool) {
			if !title.Key.IsPluginKey() {
				return core.MediaInfo{}, false
			}
			var best core.MediaInfo
			var found bool
			if info, ok := pb.CachedItemProbe(title.Key); ok && !info.Estimated {
				best, found = info, true
				if len(best.Chapters) > 0 {
					return best, true
				}
			}
			if kr != nil && u != nil {
				// Strictly cached candidates only (allowResolve=false); never
				// calls the plugin's /resolve endpoint on a detail read.
				if variants, err := kr.KindVersions(ctx, u, title.Key, kindAccept, false); err == nil && len(variants) > 0 {
					enriched := pb.WithCachedVariantInfo(ctx, u, &title, variants)
					for _, v := range enriched {
						if v.Info.Estimated {
							continue
						}
						if len(v.Info.Chapters) > 0 {
							return core.CloneMediaInfo(v.Info), true
						}
						if !found && len(v.Info.Streams) > 0 {
							best, found = core.CloneMediaInfo(v.Info), true
						}
					}
				}
			}
			return best, found
		}
	}
	if a.collections != nil {
		deps.WatchOrderEdge = a.collections.WatchOrderSuccessor
		deps.WatchOrderAvailable = (surfaceEditions{app: a}).Available
	}
	deps.FlatPluginBrowseRules = a.catalog.FlatPluginBrowseRules
	deps.PluginBrowsePolicyEpoch = func(ctx context.Context, u *core.User, library core.LibraryID) (string, error) {
		rev, err := experience.ReadViewerRevision(ctx, a.db, u.ID, a.state.PendingWatchRevision(u.ID))
		if err != nil {
			return "", err
		}
		epoch := fmt.Sprintf("%+v:%d", rev, a.cfg.Generation())
		oldest, upcoming := a.catalog.PluginBrowseReleaseTimes()
		if oldest.IsZero() {
			return epoch, nil
		}
		if a.pluginsRT == nil || a.pluginsRT.pluginitems == nil {
			return "", nil
		}
		home, cinema, err := a.pluginsRT.pluginitems.PluginBrowseReleaseBoundary(ctx, library, oldest, upcoming)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d:%d", epoch, home, cinema), nil
	}
	deps.PluginBrowseExpiry = func(ctx context.Context, lib core.Library) (time.Time, error) {
		oldest, upcoming := a.catalog.PluginBrowseReleaseTimes()
		if oldest.IsZero() {
			return time.Time{}, nil
		}
		if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
			return time.Time{}, core.ErrNotAvailable
		}
		home, cinema, err := a.pluginsRT.kindCatalog.PluginLibraryReleaseBoundary(ctx, lib, oldest, upcoming)
		return catalog.PluginBrowseDeadline(home, cinema), err
	}
	deps.Now = a.fixtureClock()
	deps.Log = a.log.With("component", "frontend")
	if a.db != nil {
		db := a.db
		deps.HomeRevision = func(ctx context.Context, u *core.User) (frontend.HomeRevision, error) {
			pending := a.state.PendingWatchMembershipRevision(u.ID)
			var revision frontend.HomeRevision
			var err error
			if scope := frontend.SectionHubScopeFrom(ctx); protocol == "plex" && (scope.Library > 0 || a.availability != nil) {
				var policy string
				var fallback uint64
				if a.availability != nil {
					policy = a.availability.SectionHubGatePolicy()
					// Seed observations and legacy matchers can change visibility
					// without writing a published gate row.
					fallback = a.availability.SectionHubGateFallback()
				}
				var sources []string
				var collectionID int64
				usesRules := false
				if scope.Library > 0 && a.libraries != nil {
					lib, libErr := a.libraries.Get(ctx, scope.Library)
					if libErr != nil && !errors.Is(libErr, core.ErrNotFound) {
						return frontend.HomeRevision{}, libErr
					}
					usesRules = len(lib.Rules) > 0 || lib.RulesBroken || lib.VisibilityDefault == "hide"
					if lib.Source == core.LibraryCollection {
						collectionID = lib.CollectionID
					} else {
						for _, source := range lib.BrowseSources() {
							sources = append(sources, core.CatalogueSourceStorageKey(source))
						}
					}
				}
				revision, err = experience.ReadPlexHomeRevision(ctx, db, u.ID, pending, policy, sources, collectionID)
				revision.SectionGateFallback, revision.SectionUsesRules = fallback, usesRules
				revision.SharedSectionGate = frontend.PostgresDatabase(db)
			} else if protocol == "vela" {
				revision, err = experience.ReadVelaHomeRevision(ctx, db, u.ID, pending)
			} else {
				var viewerRevision experience.ViewerRevision
				viewerRevision, err = experience.ReadViewerRevision(ctx, db, u.ID, pending)
				revision = viewerRevision.Home()
			}
			if err != nil {
				return frontend.HomeRevision{}, err
			}
			if a.personalize != nil && (protocol != "vela" || revision.Recommendations == 0) {
				revision.Recommendations = a.personalize.RecommendationRevisionContext(ctx, u.ID)
			}
			if protocol == "plex" || protocol == "vela" {
				now := time.Now()
				if clock := a.fixtureClock(); clock != nil {
					now = clock()
				}
				if protocol == "vela" {
					a.personalize.ReadMissingModels(ctx, u.ID)
				}
				ranking := a.personalize.PageListingRevision(u.ID, now)
				rows := a.homeRowsRevision(ctx, u, protocol)
				revision.Listing += "." + rows
				revision.Ranking = ranking
				if protocol == "plex" {
					revision.AvailabilityRows = rows
				} else {
					// Vela serves its Home snapshot until the row membership changes.
					revision.Viewer = revision.Listing
				}
			}
			return revision, err
		}
		deps.NoProviderWait = func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		}
	}
	if protocol == "vela" {
		deps.CollectionLayout = a.personalize
	}
	if protocol == "jellyfin" || protocol == "emby" {
		deps.FacetFilter = a.catalog.MediaBrowserFacetFilter
	}
	service, err := experience.NewService(deps)
	if err != nil {
		return nil, err
	}
	watchedTitles = service.TitlesWatched
	var artworkSource frontend.Artwork
	if len(artwork) > 0 {
		artworkSource = artwork[0]
	}
	detail := detailPersonalization{now: time.Now, ratings: a.ratings}
	if a.personalize != nil {
		detail.micro = a.personalize.MicroReason
	}
	if a.cfg != nil {
		detail.enabled = func() bool { return a.cfg.Read().Personalize.MicroReasons }
	}
	rowPolicyVersion := func(gen int64) int64 {
		if stepAside != nil {
			if heldGen := stepAside.Generation(); heldGen != 0 {
				return int64(uint64(gen)*1099511628211 ^ heldGen)
			}
		}
		return gen
	}
	scoped := &surfaceExperience{pickLibraryTitles: a.addLibraryPicks, rememberHomeArtwork: a.rememberHomeArtwork, background: &a.background, Service: service, receipts: receipts, protocol: protocol, artwork: artworkSource, pluginLibs: deps.PluginLibraries, active: a.users.ActiveUser, rowViews: rowViews, rowCandidates: rows, revealDetail: func(viewer *core.Viewer, device core.Device, key core.RatingKey) {
		if a.playback == nil || viewer == nil {
			return
		}
		a.playback.RevealDetail(&core.User{ID: viewer.ID}, device.ID, key)
	}, openPage: func(viewer *core.Viewer, device core.Device, key core.RatingKey) {
		if a.playback != nil && viewer != nil {
			a.playback.OpenPage(viewer.ID, device.ID, key)
		}
	}, detail: detail, shelfPolicyGeneration: func(ctx context.Context) (int64, error) {
		return viewerpolicy.Read(ctx, a.db)
	}, generation: func(ctx context.Context) (int64, error) {
		gen, err := viewerpolicy.Read(ctx, a.db)
		return rowPolicyVersion(gen), err
	}, rowRevision: func(ctx context.Context, id int64) (int64, experience.WatchRevision, experience.WatchlistRevision, error) {
		policy, watch, list, err := experience.ReadCachedRowRevision(ctx, a.db, id, a.state.PendingWatchMembershipRevision(id))
		return rowPolicyVersion(policy), watch, list, err
	}, layoutGen: func() uint64 {
		if a.personalize == nil {
			return 0
		}
		return a.personalize.LayoutVersion()
	}, recommendationGen: a.recommendationRevision, now: a.fixtureClock(), rowConfigGen: a.homeSettingsName, liveHomeRevision: func(ctx context.Context, viewer *core.User) string {
		rev := a.availabilityHomeRowsRevision(ctx, viewer) + a.upcomingEventsRevision(ctx, viewer, protocol)
		if a.livetv != nil && a.cfg.Read().LiveTV.AppsOffered() {
			liveCtx := core.WithLiveApp(ctx, string(protocol))
			rev += "." + a.livetv.HomeOnNowRevision(liveCtx, viewer) + "." + a.livetv.LiveHomeRevision(liveCtx, viewer)
		}
		return rev
	}, rowGen: func() uint64 {
		if stepAside == nil {
			return 0
		}
		return stepAside.Generation()
	}, posters: func(ctx context.Context, typ core.MediaType, limit int) ([]core.Title, error) {
		if a.catalog == nil {
			return nil, core.ErrNotAvailable
		}
		return a.catalog.LibraryPosters(ctx, typ, limit)
	}, modelReady: func(id int64) bool {
		return a.personalize != nil && a.personalize.ModelReady(id)
	}, publicUsers: a.users.Users, publicEpoch: func() uint64 {
		// The policy epoch: any change to accounts, owner content
		// policy (safety/config), libraries or the catalogue drops cached
		// public artwork verdicts.
		var gen uint64
		if a.users != nil {
			gen = a.users.Generation()
		}
		if a.safety != nil {
			gen = gen*1099511628211 ^ a.safety.Generation()
		}
		if a.cfg != nil {
			gen = gen*1099511628211 ^ a.cfg.Generation()
		}
		if a.catalog != nil {
			gen = gen*1099511628211 ^ a.catalog.WriteGeneration()
		}
		if a.libraries != nil {
			gen = gen*1099511628211 ^ a.libraries.Generation()
		}
		if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
			gen = gen*1099511628211 ^ a.pluginsRT.pluginitems.Generation()
		}
		if stepAside != nil {
			if heldGen := stepAside.Generation(); heldGen != 0 {
				gen = gen*1099511628211 ^ heldGen
			}
		}
		return gen
	}}
	if withPlugin, ok := scoped.artwork.(interface {
		WithPluginItem(func(context.Context, *core.User, core.Device, core.RatingKey) (*core.Title, []frontend.Image, error)) frontend.Artwork
	}); ok {
		scoped.artwork = withPlugin.WithPluginItem(scoped.pluginArtworkItem)
	}
	scoped.preloadArtworkTitles = a.catalog.PreloadStored
	if protocol == "xtream" {
		scoped.prepareExportChildren = func(ctx context.Context, viewer *core.Viewer, roots []core.Title) (context.Context, error) {
			ctx = core.WithCatalogViewer(ctx, viewer)
			shows := make([]core.RatingKey, len(roots))
			for i, root := range roots {
				shows[i] = root.Key
			}
			if a.episodeorder != nil {
				grouped, err := a.episodeorder.Grouped(ctx, viewer, shows)
				if err != nil {
					return ctx, err
				}
				eligible := make([]core.RatingKey, 0, len(shows))
				for _, key := range shows {
					if !grouped[key] {
						eligible = append(eligible, key)
					}
				}
				shows = eligible
			}
			var projection *core.ListRows
			if detail, ok := vis.FactJudge(ctx); ok {
				projection = &core.ListRows{Facts: core.FactHomeRelease | vis.TitleFacts(viewer), Detail: detail}
			}
			prepared, err := a.catalog.PrepareExportChildren(ctx, shows, projection)
			if err != nil {
				return ctx, err
			}
			prepared = frontend.WithExportCompactIDs(prepared, a.catalog.ExportCompactIDs(prepared))
			return scoped.Service.PrepareExportVisibility(prepared, viewer, a.catalog.ExportChildTitles(prepared, roots))
		}
	}
	return scoped, nil
}

type surfaceExperience struct {
	shelfPolicyGeneration func(context.Context) (int64, error)
	pickLibraryTitles     func(context.Context, core.Library, []core.RatingKey) error
	rememberHomeArtwork   func(context.Context, []frontend.Row)
	background            *appWork
	*experience.Service
	preloadArtworkTitles  func(context.Context, []core.RatingKey)
	prepareExportChildren func(context.Context, *core.Viewer, []core.Title) (context.Context, error)
	receipts              *experience.Receipts
	protocol              core.Protocol
	artwork               frontend.Artwork
	pluginLibs            experience.PluginLibraries
	active                func(context.Context, int64) (*core.User, error)
	rowViews              *experience.RowViewService
	rowCandidates         *experience.RowsService
	revealDetail          func(*core.Viewer, core.Device, core.RatingKey)
	openPage              func(*core.Viewer, core.Device, core.RatingKey)
	playability           func(context.Context, frontend.ItemRequest) *bool
	detail                detailPersonalization
	generation            func(context.Context) (int64, error)
	rowGen                func() uint64
	rowConfigGen          func() uint64
	liveHomeRevision      func(context.Context, *core.User) string
	layoutGen             func() uint64
	recommendationGen     func(int64) uint64
	now                   func() time.Time
	rowRevision           func(context.Context, int64) (int64, experience.WatchRevision, experience.WatchlistRevision, error)
	posters               func(context.Context, core.MediaType, int) ([]core.Title, error)
	modelReady            func(int64) bool
	rowMu                 sync.Mutex
	rowCache              map[string]rowCacheSlot
	rowWatchMarks         map[int64]uint64
	collageMu             sync.Mutex
	collage               map[string]collageSlot
	// Public (unauthenticated) title artwork: the active-user snapshot
	// and per-item intersection verdicts, cached per policy epoch.
	publicUsers func(context.Context) ([]core.User, error)
	publicEpoch func() uint64
	publicMu    sync.Mutex
	publicCache publicArtworkCache
}

type pluginArtworkBatchKey struct{}

type pluginArtworkBatch struct {
	viewerID int64
	items    map[core.RatingKey]experience.PluginItemView
}

func (s *surfaceExperience) pluginArtworkItem(ctx context.Context, viewer *core.User, device core.Device, key core.RatingKey) (*core.Title, []frontend.Image, error) {
	if s == nil || viewer == nil || !key.IsPluginKey() || s.pluginLibs == nil {
		return nil, nil, core.ErrNotFound
	}
	if batch, ok := ctx.Value(pluginArtworkBatchKey{}).(pluginArtworkBatch); ok && batch.viewerID == viewer.ID {
		if piv, found := batch.items[key]; found {
			t := piv.Title
			return &t, piv.Images, nil
		}
	}
	if _, err := s.Service.AuthorizeArtwork(ctx, viewer, device, key); err != nil {
		return nil, nil, err
	}
	piv, err := s.pluginLibs.Item(core.WithNoContainerExpand(ctx), key)
	if err != nil {
		return nil, nil, err
	}
	t := piv.Title
	return &t, piv.Images, nil
}

const maxLibraryCollageSlots = 256

type collageSlot struct {
	gen   uint64
	img   frontend.Image
	ready bool
	busy  bool
}

// ShelfAuthorizationRevision returns the epoch used in a retained Plex
// shelf's scope hash. The caller already holds the authenticated viewer.
func (s *surfaceExperience) ShelfAuthorizationRevision(ctx context.Context) (int64, error) {
	if s.shelfPolicyGeneration == nil {
		return 0, core.ErrNotAvailable
	}
	return s.shelfPolicyGeneration(ctx)
}

// PolicyGeneration is the viewer-policy epoch. Personal-view caches drop
// when it changes.
func (s *surfaceExperience) PolicyGeneration(ctx context.Context) (int64, error) {
	if s.generation == nil {
		return 0, nil
	}
	return s.generation(ctx)
}

// stepAsideActive reports whether this surface has step-aside held titles that
// must not be bypassed by an unrestricted (owner) fast-path.
func (s *surfaceExperience) stepAsideActive() bool {
	return s != nil && s.rowGen != nil && s.rowGen() != 0
}

// wrapUnrestricted disables an unrestricted fast-path while step-aside holds
// titles, so owners still run filtered selection instead of bypassing it. It
// mirrors the per-protocol Plex experience wrapper the feature shipped with,
// now that every protocol mounts from the shared surface.
func (s *surfaceExperience) wrapUnrestricted(fn func(*core.User) bool) func(*core.User) bool {
	if !s.stepAsideActive() {
		return fn
	}
	return func(u *core.User) bool {
		if s.stepAsideActive() {
			return false
		}
		if fn == nil {
			return false
		}
		return fn(u)
	}
}

func (s *surfaceExperience) NewRecent(o frontend.RecentOptions) frontend.Recent {
	o.Unrestricted = s.wrapUnrestricted(o.Unrestricted)
	return s.Service.NewRecent(o)
}

func (s *surfaceExperience) NewContinue(o frontend.ContinueOptions) frontend.Continue {
	o.Unrestricted = s.wrapUnrestricted(o.Unrestricted)
	return s.Service.NewContinue(o)
}

func (s *surfaceExperience) NewScopedCollection(o frontend.ScopedCollectionOptions) frontend.ScopedCollection {
	o.Unrestricted = s.wrapUnrestricted(o.Unrestricted)
	return s.Service.NewScopedCollection(o)
}

func (s *surfaceExperience) NewDiscoverySelection(o frontend.DiscoverySelectionOptions) frontend.DiscoverySelection {
	o.Unrestricted = s.wrapUnrestricted(o.Unrestricted)
	return s.Service.NewDiscoverySelection(o)
}

func (s *surfaceExperience) NewHomeSelection(o frontend.HomeSelectionOptions) frontend.HomeSelection {
	if s.stepAsideActive() {
		o.Restricted = true
	}
	return s.Service.NewHomeSelection(o)
}

func (s *surfaceExperience) NewPostPlaySelection(o frontend.PostPlaySelectionOptions) frontend.PostPlaySelection {
	if s.stepAsideActive() {
		o.Unrestricted = false
	}
	return s.Service.NewPostPlaySelection(o)
}

func (s *surfaceExperience) ListRowViews(ctx context.Context, req frontend.RowViewRequest) ([]frontend.RowView, error) {
	if req.Protocol != s.protocol || s.rowViews == nil {
		return nil, core.ErrUnauthorized
	}
	return s.rowViews.ListRowViews(ctx, req)
}

// BeginBootstrapRead is used only by Vela's outer before/after revision fence.
func (s *surfaceExperience) BeginBootstrapRead(ctx context.Context, viewer *frontend.Viewer, revision frontend.HomeRevision) context.Context {
	ctx = catalog.WithFreshPageTitleSnapshots(frontend.WithSearchMemo(ctx))
	return experience.WithBootstrapProof(ctx, viewer.ID, revision.Policy)
}

func (s *surfaceExperience) ResolveRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) ([]frontend.RowViewPage, error) {
	if s.rowViews == nil {
		return nil, core.ErrUnauthorized
	}
	return s.rowViews.ResolveRowViews(ctx, reqs)
}

func (s *surfaceExperience) ValidateRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) error {
	if s.rowViews == nil || (len(reqs) > 0 && reqs[0].Protocol != s.protocol) {
		return core.ErrUnauthorized
	}
	return s.rowViews.ValidateRowViews(ctx, reqs)
}

func (s *surfaceExperience) ResolveRowView(ctx context.Context, req frontend.RowViewPageRequest) (frontend.RowViewPage, error) {
	if req.Protocol != s.protocol || s.rowViews == nil {
		return frontend.RowViewPage{}, core.ErrUnauthorized
	}
	return s.rowViews.ResolveRowView(ctx, req)
}

func (s *surfaceExperience) LibraryCollage(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, viewID string) (frontend.Image, error) {
	if s == nil || s.artwork == nil || viewer == nil || viewID == "" || s.posters == nil {
		return frontend.Image{}, core.ErrNotAvailable
	}
	builder, ok := s.artwork.(interface {
		LibraryCollage(context.Context, *core.Viewer, core.Device, string, []core.Title) (frontend.Image, error)
	})
	if !ok {
		return frontend.Image{}, core.ErrNotAvailable
	}
	typ, ok := s.libraryMediaType(ctx, viewer, viewID)
	if !ok {
		return frontend.Image{}, core.ErrNotFound
	}
	var gen uint64
	if s.publicEpoch != nil {
		gen = s.publicEpoch()
	}
	// Keep the triggering profile and credentials apart even when they share
	// a user ID. Account and content-policy changes invalidate existing slots.
	slotKey := fmt.Sprintf("%s\x00%d:%t:%t:%s:%v", viewID, viewer.ID, viewer.IsOwner,
		viewer.Delegated, viewer.MaxContentRating, viewer.AllowedLibraries)
	if img, ok := s.collageImage(slotKey, gen); ok {
		cache, checksFiles := s.artwork.(interface{ HasLibraryCollage(string) bool })
		if !checksFiles || cache.HasLibraryCollage(img.Path) {
			return img, nil
		}
		if frontend.StoredArtwork(ctx) {
			return frontend.Image{}, core.ErrNotAvailable
		}
		s.collageMu.Lock()
		if slot := s.collage[slotKey]; !slot.busy && slot.img.Path == img.Path {
			delete(s.collage, slotKey)
		}
		s.collageMu.Unlock()
	}
	if !frontend.StoredArtwork(ctx) {
		s.startCollage(slotKey, viewID, gen, typ, *viewer, device, builder)
	}
	return frontend.Image{}, core.ErrNotFound
}

func (s *surfaceExperience) libraryMediaType(ctx context.Context, viewer *frontend.Viewer, viewID string) (core.MediaType, bool) {
	if s == nil || s.Service == nil {
		return "", false
	}
	n, err := ids.ParseGUID(ids.View, viewID)
	if err != nil {
		return "", false
	}
	want := strconv.FormatInt(n, 10)
	views, err := s.Views(ctx, viewer)
	if err != nil {
		return "", false
	}
	for _, view := range views {
		if view.ID == want {
			if view.PluginID != "" {
				return "", false
			}
			return view.Type, true
		}
	}
	return "", false
}

func (s *surfaceExperience) collageImage(slotKey string, gen uint64) (frontend.Image, bool) {
	s.collageMu.Lock()
	defer s.collageMu.Unlock()
	slot, ok := s.collage[slotKey]
	if !ok || !slot.ready || slot.gen != gen {
		return frontend.Image{}, false
	}
	return slot.img, true
}

func (s *surfaceExperience) startCollage(slotKey, viewID string, gen uint64, typ core.MediaType, viewer core.Viewer, device frontend.Device, builder interface {
	LibraryCollage(context.Context, *core.Viewer, core.Device, string, []core.Title) (frontend.Image, error)
}) {
	s.collageMu.Lock()
	if s.collage == nil {
		s.collage = map[string]collageSlot{}
	}
	slot := s.collage[slotKey]
	if slot.busy || (slot.ready && slot.gen == gen) {
		s.collageMu.Unlock()
		return
	}
	if len(s.collage) >= maxLibraryCollageSlots && !slot.ready {
		for key, candidate := range s.collage {
			if !candidate.busy {
				delete(s.collage, key)
				break
			}
		}
		if len(s.collage) >= maxLibraryCollageSlots {
			s.collageMu.Unlock()
			return
		}
	}
	s.collage[slotKey] = collageSlot{busy: true}
	s.collageMu.Unlock()
	if !s.background.Start(func(parent context.Context) {
		var result collageSlot
		defer func() {
			s.collageMu.Lock()
			if result.ready {
				s.collage[slotKey] = result
			} else {
				delete(s.collage, slotKey)
			}
			s.collageMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		titles, err := s.posters(ctx, typ, 16)
		if err != nil {
			return
		}
		img, err := builder.LibraryCollage(ctx, &viewer, device, viewID, titles)
		if err != nil || img.Path == "" {
			return
		}
		img.Subject = viewID
		result = collageSlot{gen: gen, img: img, ready: true}
	}) {
		s.collageMu.Lock()
		delete(s.collage, slotKey)
		s.collageMu.Unlock()
	}
}

func (s *surfaceExperience) ItemArtworkPage(ctx context.Context, viewer *core.Viewer, device core.Device, keys []core.RatingKey) (map[core.RatingKey][]frontend.Image, error) {
	if viewer != nil {
		var playlists []core.RatingKey
		for _, key := range keys {
			if key.Kind() == core.KindPlaylist {
				playlists = append(playlists, key)
			}
		}
		if batch, ok := s.PlaylistsSource().(interface {
			PreparePlaylistArtwork(context.Context, int64, []core.RatingKey) (context.Context, []core.RatingKey, error)
		}); ok && len(playlists) > 0 {
			prepared, candidates, err := batch.PreparePlaylistArtwork(ctx, viewer.ID, playlists)
			if err != nil {
				return nil, err
			}
			ctx = prepared
			// A playlist cover comes from its first members. Read the add-on
			// members among them in one batch, as their own cards are read,
			// instead of one full item view per member and artwork kind.
			var pluginMembers []core.RatingKey
			for _, key := range candidates {
				if key.IsPluginKey() {
					pluginMembers = append(pluginMembers, key)
				}
			}
			if len(pluginMembers) > 0 && s.pluginLibs != nil {
				pivs, err := s.pluginLibs.ItemsMany(core.WithPluginDiscovery(core.WithNoContainerExpand(ctx)), pluginMembers)
				if err == nil {
					titles := make(map[core.RatingKey]*core.Title, len(pluginMembers))
					for _, key := range pluginMembers {
						titles[key] = nil
						if piv, ok := pivs[key]; ok {
							title := piv.Title
							titles[key] = &title
						}
					}
					ctx = withPluginArtworkTitlePage(ctx, titles)
				} else if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
			}
			if s.preloadArtworkTitles != nil {
				for _, key := range candidates {
					parent := key.Parent()
					if key.Kind() == core.KindEpisode {
						parent = parent.Parent()
					}
					if parent.Kind() == core.KindShow {
						candidates = append(candidates, parent)
					}
				}
				s.preloadArtworkTitles(ctx, candidates)
			}
		}
	}
	out := make(map[core.RatingKey][]frontend.Image, len(keys))
	var titleKeys []core.RatingKey
	var franchiseKeys []core.RatingKey
	var smartKeys []core.RatingKey
	seenDirect := map[core.RatingKey]bool{}
	for _, k := range keys {
		switch k.Kind() {
		case core.KindCollection:
			if seenDirect[k] {
				continue
			}
			seenDirect[k] = true
			franchiseKeys = append(franchiseKeys, k)
		case core.KindSmart:
			if seenDirect[k] {
				continue
			}
			seenDirect[k] = true
			smartKeys = append(smartKeys, k)
		case core.KindPlaylist:
			if seenDirect[k] {
				continue
			}
			seenDirect[k] = true
			imgs, ok, err := s.ItemArtwork(ctx, viewer, device, k)
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if ok {
				out[k] = imgs
			}
		default:
			titleKeys = append(titleKeys, k)
		}
	}
	var collections []core.Collection
	if len(smartKeys) > 0 && s.artwork != nil {
		cols, err := s.PageArtworkSmartCollections(ctx, viewer, smartKeys)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
			cols = nil
			err = nil
		}
		if err != nil {
			return nil, err
		}
		for _, k := range smartKeys {
			col, ok := cols[k]
			if !ok {
				continue
			}
			if col.Key == k {
				collections = append(collections, col)
				continue
			}
			// A promoted ephemeral collection can still be addressed
			// by its original key. Keep that key on the artwork request.
			imgs, _, err := s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: k})
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out[k] = imgs
		}
	}
	if len(franchiseKeys) > 0 && s.artwork != nil {
		cols, handled, err := s.PageArtworkCollections(ctx, viewer, franchiseKeys)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
			handled = true
			cols = nil
			err = nil
		}
		if err != nil {
			return nil, err
		}
		if handled {
			for _, k := range franchiseKeys {
				if col, ok := cols[k]; ok {
					collections = append(collections, col)
				}
			}
		} else {
			for _, k := range franchiseKeys {
				imgs, ok, err := s.ItemArtwork(ctx, viewer, device, k)
				if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if ok {
					out[k] = imgs
				}
			}
		}
	}
	if len(collections) > 0 {
		if batch, ok := s.artwork.(interface {
			ListCollectionPage(context.Context, *core.Viewer, core.Device, []core.Collection) (map[core.RatingKey][]frontend.Image, error)
		}); ok {
			listed, err := batch.ListCollectionPage(ctx, viewer, device, collections)
			if err != nil {
				return nil, err
			}
			for key, images := range listed {
				out[key] = images
			}
		} else {
			for i := range collections {
				col := &collections[i]
				listCtx := ctx
				if col.Key.Kind() == core.KindCollection || (!col.Upcoming && col.PosterPath != "") {
					listCtx = frontend.WithArtworkCollection(ctx, col)
				}
				imgs, _, err := s.artwork.List(listCtx, frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: col.Key})
				if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
					continue
				}
				if err != nil {
					return nil, err
				}
				out[col.Key] = imgs
			}
		}
	}
	if len(titleKeys) == 0 {
		return out, nil
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	titles, err := s.PageArtworkTitles(ctx, viewer, titleKeys)
	if err != nil {
		return nil, err
	}
	var pluginKeys []core.RatingKey
	for _, t := range titles {
		if t.Key.IsPluginKey() {
			pluginKeys = append(pluginKeys, t.Key)
		}
	}
	if s.artwork == nil {
		if len(pluginKeys) > 0 && s.pluginLibs != nil {
			pivs, err := s.pluginLibs.ItemsMany(ctx, pluginKeys)
			if err != nil {
				return nil, err
			}
			for _, k := range pluginKeys {
				if piv, ok := pivs[k]; ok {
					out[k] = piv.Images
				}
			}
		}
		return out, nil
	}
	if len(pluginKeys) > 0 && s.pluginLibs != nil && viewer != nil {
		pivs, err := s.pluginLibs.ItemsMany(ctx, pluginKeys)
		if err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, pluginArtworkBatchKey{}, pluginArtworkBatch{viewerID: viewer.ID, items: pivs})
	}
	if len(titles) == 0 {
		return out, nil
	}
	if page, ok := s.artwork.(frontend.PageArtwork); ok {
		listed, err := page.ListPage(ctx, viewer, device, titles)
		if err != nil {
			return nil, err
		}
		for k, imgs := range listed {
			out[k] = imgs
		}
		return out, nil
	}
	for i := range titles {
		images, _, err := s.artwork.List(frontend.WithArtworkTitle(ctx, &titles[i]), frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: titles[i].Key})
		if err != nil {
			return nil, err
		}
		out[titles[i].Key] = images
	}
	return out, nil
}

func (s *surfaceExperience) ItemArtwork(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) ([]frontend.Image, bool, error) {
	active, err := s.Service.AuthorizeArtwork(ctx, viewer, device, key)
	if err != nil {
		return nil, false, err
	}
	if s.artwork == nil {
		if key.IsPluginKey() && s.pluginLibs != nil {
			piv, err := s.pluginLibs.Item(ctx, key)
			if err != nil {
				return nil, false, err
			}
			return piv.Images, true, nil
		}
		return nil, false, core.ErrNotAvailable
	}
	return s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: active, Device: device, Item: key})
}

func (s *surfaceExperience) RelatedArtwork(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) (frontend.RelatedArtwork, error) {
	service, err := experience.NewRelatedArtworkService(experience.RelatedArtworkDeps{Authorize: s.Service.AuthorizeArtwork, StoredItem: s.Service.StoredItem, List: func(ctx context.Context, active *core.Viewer, device core.Device, key core.RatingKey) ([]frontend.Image, bool, error) {
		if s.artwork == nil {
			if key.IsPluginKey() && s.pluginLibs != nil {
				piv, err := s.pluginLibs.Item(ctx, key)
				if err != nil {
					return nil, false, err
				}
				return piv.Images, true, nil
			}
			return nil, false, core.ErrNotAvailable
		}
		return s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: active, Device: device, Item: key})
	}})
	if err != nil {
		return frontend.RelatedArtwork{}, err
	}
	return service.RelatedArtwork(ctx, viewer, device, key)
}

func (s *surfaceExperience) StoredItem(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	if reqmemo.PageSnapshot(ctx) && (s.protocol == "jellyfin" || s.protocol == "emby") {
		ctx = catalog.WithPageTitleSnapshots(ctx)
	}
	return s.Service.StoredItem(ctx, req)
}

func (s *surfaceExperience) Item(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	if reqmemo.PageSnapshot(ctx) && (s.protocol == "jellyfin" || s.protocol == "emby") {
		ctx = catalog.WithPageTitleSnapshots(ctx)
	}
	detail, err := s.Service.Item(ctx, req)
	if err != nil || req.IntroOnly || req.ExtrasOnly || req.MarkersOnly || req.VersionsOnly {
		return detail, err
	}
	if req.Key.Allocated() && detail.Title.Key != 0 && detail.Title.Key != req.Key {
		if core.ColdDetail(ctx, req.Key) {
			ctx = core.WithColdDetail(ctx, detail.Title.Key)
		}
		req.Key = detail.Title.Key
	}
	if s.Service != nil && (s.Service.IsLocalPersonalKey(req.Key) || s.Service.IsLocalPersonalKey(detail.Title.Key)) {
		if s.artwork == nil || req.Viewer == nil {
			return detail, nil
		}
		viewer, uErr := s.active(ctx, req.Viewer.ID)
		if uErr != nil || viewer == nil {
			detail.Images = nil
			detail.ImagesAuthoritative = false
			return detail, nil
		}
		images, complete, aErr := s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: req.Device, Item: detail.Title.Key})
		if aErr == nil {
			detail.Images, detail.ImagesAuthoritative = images, complete
		}
		return detail, nil
	}
	if req.Key.IsPluginKey() || detail.Title.Key.IsPluginKey() {
		if s.pluginLibs != nil {
			if piv, pErr := s.pluginLibs.Item(ctx, detail.Title.Key); pErr == nil {
				isBook := piv.Title.MediaClass == core.MediaClassBook || piv.Title.MBItemType == "Book"
				playable := piv.Playable && !isBook
				detail.CanPlay = &playable
				if isBook {
					readable := piv.Playable && piv.Unavailable == nil
					detail.CanRead = &readable
				}
			}
		}
		if s.artwork == nil || req.Viewer == nil {
			return detail, nil
		}
		viewer, uErr := s.active(ctx, req.Viewer.ID)
		if uErr != nil || viewer == nil {
			detail.Images = nil
			detail.ImagesAuthoritative = false
			return detail, nil
		}
		images, complete, aErr := s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: req.Device, Item: detail.Title.Key})
		if aErr == nil {
			detail.Images, detail.ImagesAuthoritative = images, complete
		}
		return detail, nil
	}
	if s.revealDetail != nil && core.ColdDetail(ctx, req.Key) {
		s.openPage(req.Viewer, req.Device, detail.Title.Key)
		s.revealDetail(req.Viewer, req.Device, detail.Title.Key)
	}
	if detail.Title.Key != 0 && s.playability != nil {
		if detail.Title.Type == core.TypeShow || detail.Title.Type == core.TypeSeason {
			playable := false
			detail.CanPlay = &playable
		} else {
			detail.CanPlay = s.playability(ctx, req)
		}
	}
	if s.artwork == nil {
		return detail, nil
	}
	// The service has already authorized the item. Resolve the active user
	// again before passing it to the artwork policy; do not trust caller fields.
	detail.Images = nil
	detail.ImagesAuthoritative = false
	if req.Viewer == nil {
		return detail, nil
	}
	viewer, err := s.active(ctx, req.Viewer.ID)
	if err != nil || viewer == nil {
		return detail, nil
	}
	images, complete, err := s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: req.Device, Item: req.Key})
	if err == nil {
		detail.Images, detail.ImagesAuthoritative = images, complete
	}
	return detail, nil
}

func (a *App) recommendationRevision(viewerID int64) uint64 {
	if a.personalize == nil {
		return 0
	}
	return a.personalize.RecommendationRevision(viewerID)
}

type rowCacheRevision struct {
	projection      string
	recommendations uint64
	layout          uint64
	policy          int64
	stepAside       uint64
	config          uint64
	liveHome        string
	watchlist       experience.WatchlistRevision
	watch           experience.WatchRevision
	watchMark       uint64
}

type rowCacheSlot struct {
	gen   rowCacheRevision
	at    time.Time
	rows  []frontend.Row
	ready bool
	busy  bool
	// pending rows lack what deferred work had not produced. They stay
	// fresh until some of that work settles, which advances epoch.
	pending bool
	epoch   uint64
}

func (slot rowCacheSlot) current() bool {
	return !slot.pending || slot.epoch == core.HomeWorkEpoch()
}

const homeRowCacheTTL = 15 * time.Second

func (s *surfaceExperience) SetPlayed(ctx context.Context, viewer *core.Viewer, key core.RatingKey) error {
	if err := s.Service.SetPlayed(ctx, viewer, key); err != nil {
		return err
	}
	s.reviseRowsAfterWatchMark(viewer.ID)
	return nil
}

func (s *surfaceExperience) SetUnplayed(ctx context.Context, viewer *core.Viewer, key core.RatingKey) error {
	if err := s.Service.SetUnplayed(ctx, viewer, key); err != nil {
		return err
	}
	s.reviseRowsAfterWatchMark(viewer.ID)
	return nil
}

func (s *surfaceExperience) reviseRowsAfterWatchMark(viewerID int64) {
	// An explicit mark must refresh this viewer's rows even if its timestamp
	// equals an existing watch timestamp and the pending write has drained.
	s.rowMu.Lock()
	defer s.rowMu.Unlock()
	if s.rowWatchMarks == nil {
		s.rowWatchMarks = make(map[int64]uint64)
	}
	s.rowWatchMarks[viewerID]++
}

func (s *surfaceExperience) SnapshotRows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	rows, err := s.cachedRows(ctx, req, false)
	if err == nil && req.Placement == frontend.PlacementHome && s.rememberHomeArtwork != nil {
		s.rememberHomeArtwork(ctx, rows)
	}
	return rows, err
}

func (s *surfaceExperience) Rows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	rows, err := s.cachedRows(ctx, req, true)
	if err == nil && req.Placement == frontend.PlacementHome && s.rememberHomeArtwork != nil {
		s.rememberHomeArtwork(ctx, rows)
	}
	return rows, err
}

func (s *surfaceExperience) cachedRows(ctx context.Context, req frontend.RowRequest, issue bool) ([]frontend.Row, error) {
	// Issued rows mint receipts. A cached success would skip that transaction,
	// so a later bind failure could not roll back and the client would keep
	// handles whose receipts were never written. Snapshots are safe to reuse.
	for attempt := 0; ; attempt++ {
		rows, err := s.readRows(ctx, req, issue, attempt == 2)
		if !errors.Is(err, viewerpolicy.ErrChanged) {
			return rows, err
		}
		// Vela owns the complete visit, including heroes and row views.
		if s.protocol == "vela" || attempt == 2 || ctx.Err() != nil {
			return nil, frontend.ErrRowViewStale
		}
		ctx = frontend.WithFreshRequestMemo(reqmemo.With(ctx))
	}
}

// readRows reads the rows, or returns the ones it has. Finished rows that a change has
// overtaken are not thrown away for that: what the viewer may not see now goes, and the
// next page has the new ones. last says that nobody reads them once more.
func (s *surfaceExperience) readRows(ctx context.Context, req frontend.RowRequest, issue, last bool) ([]frontend.Row, error) {
	if issue || req.HomeFallbackOnly || (req.Placement != frontend.PlacementHome && req.Placement != frontend.PlacementLibrary) {
		return s.loadRows(ctx, req, issue)
	}
	key, stepAside := s.rowCacheKey(req)
	projection, project := frontend.RowSnapshotProjection(ctx)
	if project != nil {
		key += "\nprojected"
	}
	gen := rowCacheRevision{projection: projection, stepAside: stepAside, recommendations: s.rowRecommendationRevision(req)}
	var viewerID int64
	if req.Viewer != nil {
		viewerID = req.Viewer.ID
	}
	s.rowMu.Lock()
	gen.watchMark = s.rowWatchMarks[viewerID]
	s.rowMu.Unlock()
	if s.rowConfigGen != nil {
		gen.config = s.rowConfigGen()
	}
	if s.liveHomeRevision != nil && req.Placement == frontend.PlacementHome && req.Viewer != nil {
		gen.liveHome = s.liveHomeRevision(ctx, req.Viewer)
	}
	if s.layoutGen != nil {
		gen.layout = s.layoutGen()
	}
	if s.rowRevision != nil && req.Viewer != nil {
		policy, watch, list, err := s.rowRevision(ctx, req.Viewer.ID)
		if err != nil {
			return nil, err
		}
		gen.policy, gen.watch, gen.watchlist = policy, watch, list
	} else if s.generation != nil {
		policy, err := s.generation(ctx)
		if err != nil {
			return nil, err
		}
		gen.policy = policy
	}

	s.rowMu.Lock()
	slot := s.rowCache[key]
	fresh := slot.ready && slot.gen == gen && time.Since(slot.at) < homeRowCacheTTL && slot.current()
	if fresh || (slot.ready && slot.gen == gen && slot.busy) {
		rows := cloneHomeRows(slot.rows)
		s.rowMu.Unlock()
		if slot.pending {
			frontend.ReportHomeWorkPending(ctx)
		}
		return rows, nil
	}
	stale := slot.ready && slot.gen == gen
	if stale {
		if slot.pending {
			frontend.ReportHomeWorkPending(ctx)
		}
		slot.busy = true
		s.rowCache[key] = slot
		rows := cloneHomeRows(slot.rows)
		request := ctx
		done := perftrace.BeginBackgroundWork(request)
		if !s.background.Start(func(ctx context.Context) {
			defer done()
			ctx = frontend.CarryQueryStats(ctx, request)
			if project != nil {
				ctx = frontend.WithRowSnapshotProjection(ctx, projection, project)
			}
			s.refreshRows(ctx, key, gen, req, issue)
		}) {
			done()
			slot.busy = false
			s.rowCache[key] = slot
		}
		s.rowMu.Unlock()
		return rows, nil
	}
	s.rowMu.Unlock()
	epoch := core.HomeWorkEpochFor(ctx)
	var pending atomic.Bool
	observed := frontend.WithFullHomeWorkPending(ctx, func() {
		pending.Store(true)
		frontend.ReportHomeWorkPending(ctx)
	})
	rows, err := s.loadRows(observed, req, issue)
	if err != nil {
		return nil, err
	}
	if err := s.checkRowPolicyRevision(ctx, gen); err != nil {
		if errors.Is(err, errRowTitlesChanged) && core.RowsJudgedAgain(ctx) {
			return rows, nil // and not kept
		}
		if s.protocol != "vela" && (errors.Is(err, errRowTitlesChanged) || last && errors.Is(err, errRowLayoutChanged)) {
			seen, e := s.rowsSeenNow(ctx, req, rows)
			if e == nil || errors.Is(e, core.ErrNotFound) {
				return seen, e // nor these
			}
		}
		return nil, err
	}
	// A model can finish while a cold snapshot uses the previous model.
	// Serve this policy-checked response and let the next read use the new model.
	// Rows that lack only deferred work are kept until that work settles;
	// loading them again before then reads the same unfinished inputs.
	if s.rowRecommendationRevision(req) == gen.recommendations {
		s.storeRows(key, viewerID, gen, rows, pending.Load(), epoch)
	}
	return rows, nil
}

func (s *surfaceExperience) rowRecommendationRevision(req frontend.RowRequest) uint64 {
	if s.recommendationGen != nil && req.Viewer != nil && (req.Placement == frontend.PlacementHome || req.Placement == frontend.PlacementLibrary) {
		return s.recommendationGen(req.Viewer.ID)
	}
	return 0
}

func (s *surfaceExperience) checkRowCacheRevision(ctx context.Context, req frontend.RowRequest, gen rowCacheRevision) error {
	if s.rowRecommendationRevision(req) != gen.recommendations {
		return viewerpolicy.ErrChanged
	}
	return s.checkRowPolicyRevision(ctx, gen)
}

func (s *surfaceExperience) checkRowPolicyRevision(ctx context.Context, gen rowCacheRevision) error {
	if s.rowConfigGen != nil && s.rowConfigGen() != gen.config {
		return viewerpolicy.ErrChanged
	}
	if s.layoutGen != nil && s.layoutGen() != gen.layout {
		return errRowLayoutChanged
	}
	if s.generation == nil {
		return nil
	}
	current, err := s.generation(ctx)
	if err != nil {
		return err
	}
	if current != gen.policy {
		return errRowTitlesChanged
	}
	return nil
}

// errRowTitlesChanged is the change that every write to a title anywhere makes,
// and a change of the viewer's own limits. The settings and the page are the same.
var errRowTitlesChanged = fmt.Errorf("%w: titles or limits", viewerpolicy.ErrChanged)

// errRowLayoutChanged is a change of the page by its owner, or of a list placed on it that
// Ether itself has refreshed.
var errRowLayoutChanged = fmt.Errorf("%w: page", viewerpolicy.ErrChanged)

// rowsSeenNow holds finished rows against the viewer's limits of this moment.
func (s *surfaceExperience) rowsSeenNow(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
	ctx = frontend.WithFreshRequestMemo(reqmemo.With(ctx))
	sit := situationFor(req)
	if s.now != nil {
		sit = situationAt(req, s.now())
	}
	return s.Service.RowsSeenNow(rowSnapshotContext(ctx, sit), req, rows)
}

func (s *surfaceExperience) refreshRows(parent context.Context, key string, gen rowCacheRevision, req frontend.RowRequest, issue bool) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	defer func() {
		s.rowMu.Lock()
		if slot := s.rowCache[key]; slot.gen == gen {
			slot.busy = false
			s.rowCache[key] = slot
		}
		s.rowMu.Unlock()
	}()
	if s.rowRecommendationRevision(req) != gen.recommendations {
		return
	}
	epoch := core.HomeWorkEpochFor(ctx)
	var pending atomic.Bool
	rows, err := s.loadRows(frontend.WithFullHomeWorkPending(ctx, func() { pending.Store(true) }), req, issue)
	if err != nil || s.checkRowCacheRevision(ctx, req, gen) != nil {
		return
	}
	var viewerID int64
	if req.Viewer != nil {
		viewerID = req.Viewer.ID
	}
	s.storeRows(key, viewerID, gen, rows, pending.Load(), epoch)
}

func (s *surfaceExperience) storeRows(key string, viewerID int64, gen rowCacheRevision, rows []frontend.Row, pending bool, epoch uint64) {
	s.rowMu.Lock()
	defer s.rowMu.Unlock()
	if s.rowWatchMarks[viewerID] != gen.watchMark {
		return
	}
	if s.rowCache == nil {
		s.rowCache = map[string]rowCacheSlot{}
	}
	s.rowCache[key] = rowCacheSlot{gen: gen, at: time.Now(), rows: cloneHomeRows(rows), ready: true, pending: pending, epoch: epoch}
}

func (s *surfaceExperience) rowCacheKey(req frontend.RowRequest) (string, uint64) {
	viewer := int64(0)
	ready := false
	if req.Viewer != nil {
		viewer = req.Viewer.ID
		if s.modelReady != nil {
			ready = s.modelReady(viewer)
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	key := fmt.Sprintf("%s\n%d\n%q\n%q\n%q\n%s\n%s\n%q\n%s\n%d\n%t", s.protocol, viewer, req.Device.ID, req.Device.Language, situationFor(req).Device, req.Placement, req.ViewID, req.Tab, req.Purpose, limit, ready)
	// Home stays cached for the TTL. Catalogue write generation is not part of
	// the key: a background title refresh bumps it on every provider hydrate
	// and was forcing the next Home to rebuild. Step-aside revision is rare and
	// invalidates immediately when a server finishes syncing or toggles.
	var gen uint64
	if s.rowGen != nil {
		gen = s.rowGen()
	}
	return key, gen
}

func cloneHomeRows(in []frontend.Row) []frontend.Row {
	out := make([]frontend.Row, len(in))
	for i, row := range in {
		out[i] = row
		out[i].Entries = cloneRowEntries(row.Entries)
		if row.Items != nil {
			out[i].Items = append([]core.Title(nil), row.Items...)
		}
	}
	return out
}

func cloneRowEntries(in []frontend.RowEntry) []frontend.RowEntry {
	if in == nil {
		return nil
	}
	out := make([]frontend.RowEntry, len(in))
	for i, entry := range in {
		out[i] = entry
		if entry.Title != nil {
			title := *entry.Title
			out[i].Title = &title
		}
	}
	return out
}

func (s *surfaceExperience) loadRows(ctx context.Context, req frontend.RowRequest, issue bool) ([]frontend.Row, error) {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	sit := situationFor(req)
	if s.now != nil {
		sit = situationAt(req, s.now())
	}
	ctx = rowSnapshotContext(ctx, sit)
	var rows []frontend.Row
	var err error
	if issue {
		rows, err = s.Service.Rows(ctx, req)
	} else {
		rows, err = s.Service.SnapshotRows(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	var active *core.User
	if req.Viewer != nil {
		active, _ = s.active(ctx, req.Viewer.ID)
	}
	channelCtx := core.WithLiveApp(ctx, string(s.protocol))
	channelImages := s.protocol != "stremio" || issue
	prepare, canPrepare := s.artwork.(interface {
		PrepareChannelArtwork(context.Context, *core.Viewer, []string) (context.Context, error)
	})
	batch, canBatch := s.artwork.(interface {
		ListChannelPage(context.Context, *core.Viewer, core.Device, []string) map[string][]frontend.Image
	})
	var channelPage map[string][]frontend.Image
	if active != nil && channelImages && (canPrepare || canBatch) {
		var ids []string
		seen := make(map[string]bool)
		for _, row := range rows {
			for _, entry := range row.Entries {
				if channel := entry.LiveChannel; channel != nil && !seen[channel.ID] {
					seen[channel.ID] = true
					ids = append(ids, channel.ID)
				}
			}
		}
		if canPrepare {
			if prepared, err := prepare.PrepareChannelArtwork(channelCtx, active, ids); err == nil {
				channelCtx = prepared
			}
		}
		if canBatch {
			channelPage = batch.ListChannelPage(channelCtx, active, req.Device, ids)
		}
	}
	for _, row := range rows {
		s.warmArtwork(row.Items, req.Device)
		for _, entry := range row.Entries {
			if entry.Title != nil {
				s.warmArtwork([]core.Title{*entry.Title}, req.Device)
			}
			if channel := entry.LiveChannel; channel != nil {
				// An upstream logo may carry provider credentials. Only return
				// a policy-scoped descriptor to non-Plex front ends.
				channel.Logo = ""
				// Stremio Home snapshots feed title-only catalogues.
				if active != nil && s.artwork != nil && channelImages {
					if canBatch {
						if images, ok := channelPage[channel.ID]; ok {
							channel.Images = slices.Clone(images)
						}
					} else if images, complete, err := s.artwork.List(channelCtx, frontend.ArtworkRequest{Viewer: active, Device: req.Device, Channel: channel.ID}); err == nil && complete {
						channel.Images = images
					}
				}
			}
		}
	}
	return rows, nil
}

func (s *surfaceExperience) warmArtwork(items []core.Title, device core.Device) {
	warmer, ok := s.artwork.(interface{ Warm(core.Title, core.Device) })
	if !ok {
		return
	}
	for _, item := range items {
		if item.Key.IsPluginKey() || (s.Service != nil && s.Service.IsLocalPersonalKey(item.Key)) {
			continue
		}
		warmer.Warm(item, device)
	}
}

func (s *surfaceExperience) PrepareExportChildren(ctx context.Context, viewer *core.Viewer, shows []core.Title) (context.Context, error) {
	if s.prepareExportChildren == nil {
		return ctx, nil
	}
	return s.prepareExportChildren(ctx, viewer, shows)
}

func (s *surfaceExperience) Children(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, query frontend.ItemQuery) (core.Page, error) {
	page, err := s.Service.Children(ctx, viewer, device, key, query)
	if err == nil && !frontend.ExportTitlesOnly(ctx) {
		s.warmArtwork(page.Items, device)
		target := key
		if query.Season != nil && key.Kind() == core.KindShow {
			target = core.SeasonKey(key.TMDB(), *query.Season)
		}
		if s.revealDetail != nil && !target.IsPluginKey() && !(s.Service != nil && s.Service.IsLocalPersonalKey(target)) && core.ColdDetail(ctx, target) {
			s.revealDetail(viewer, device, target)
		}
	}
	return page, err
}

func (s *surfaceExperience) LibraryItems(ctx context.Context, viewer *core.Viewer, device core.Device, viewID string, query frontend.ItemQuery) (core.Page, error) {
	page, err := s.Service.LibraryItems(ctx, viewer, device, viewID, query)
	if err == nil && !frontend.StoredArtwork(ctx) {
		s.warmArtwork(page.Items, device)
	}
	return page, err
}

func (s *surfaceExperience) Search(ctx context.Context, viewer *core.Viewer, device core.Device, query string, options frontend.ItemQuery) (frontend.SearchPage, error) {
	switch s.protocol {
	case "stremio":
		ctx = core.WithSearchSummaryFacts(ctx)
	case "silo":
		ctx = core.WithSearchCardFacts(ctx)
	}
	page, err := s.Service.Search(core.WithViewerSearch(ctx), viewer, device, query, options)
	if err == nil {
		s.warmArtwork(page.Page.Items, device)
	}
	return page, err
}

// SearchTypeAhead is the client's search-as-you-type, a viewer search too.
func (s *surfaceExperience) SearchTypeAhead(ctx context.Context, viewer *core.Viewer, device core.Device, query string, options frontend.ItemQuery) (frontend.TypeAheadPage, error) {
	return s.Service.SearchTypeAhead(core.WithViewerSearch(ctx), viewer, device, query, options)
}

func (s *surfaceExperience) UnifiedSearch(ctx context.Context, viewer *core.Viewer, device core.Device, query string, options frontend.ItemQuery) (frontend.UnifiedSearchPage, error) {
	page, err := s.Service.UnifiedSearch(core.WithViewerSearch(ctx), viewer, device, query, options)
	if err == nil {
		s.warmArtwork(page.Page.Items, device)
	}
	return page, err
}

func (s *surfaceExperience) Similar(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, query frontend.ItemQuery) (frontend.SearchPage, error) {
	page, err := s.Service.Similar(ctx, viewer, device, key, query)
	if err == nil {
		s.warmArtwork(page.Page.Items, device)
	}
	return page, err
}
func (s *surfaceExperience) ReportRowInteraction(ctx context.Context, i frontend.RowInteraction) error {
	if i.Protocol != s.protocol {
		return experience.ErrReceipt
	}
	return s.receipts.Report(ctx, i)
}

// stepAsideVibe drops titles a connected server holds from a
// collection search, which an unrestricted viewer otherwise sees unfiltered.
type stepAsideVibe struct {
	core.VibeSearcher
	stepAside *experience.StepAside
}

func (v stepAsideVibe) VibeCollection(ctx context.Context, user *core.User, query string) (*core.Collection, []core.Title, bool, error) {
	c, items, ok, err := v.VibeSearcher.VibeCollection(ctx, user, query)
	if err != nil || !ok {
		return c, items, ok, err
	}
	return c, v.stepAside.FilterAvailable(core.WithDiscoverabilityRules(core.WithCatalogViewer(ctx, user)), items), ok, nil
}

type neutralLayoutFunc func(context.Context, *core.User, core.HomeSituation, string, []core.NeutralHomeRow) ([]core.NeutralHomeRow, error)

func (f neutralLayoutFunc) FinalizeNeutralHome(ctx context.Context, user *core.User, situation core.HomeSituation, section string, rows []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return f(ctx, user, situation, section, rows)
}

func (v stepAsideVibe) DescriptiveSearchAvailable() bool {
	source, ok := v.VibeSearcher.(core.DescriptiveSearcher)
	return ok && source.DescriptiveSearchAvailable()
}

func (v stepAsideVibe) DescribeSearch(ctx context.Context, user *core.User, query string, wait bool) (core.DescriptiveResult, error) {
	source, ok := v.VibeSearcher.(core.DescriptiveSearcher)
	if !ok {
		return core.DescriptiveResult{State: "unavailable"}, nil
	}
	result, err := source.DescribeSearch(ctx, user, query, wait)
	if err == nil {
		result.Items = v.stepAside.FilterAvailable(core.WithDiscoverabilityRules(core.WithCatalogViewer(ctx, user)), result.Items)
	}
	return result, err
}

func (v stepAsideVibe) DescribeScopedSearch(ctx context.Context, user *core.User, query string, wait bool, mediaType, scope string) (core.DescriptiveResult, error) {
	source, ok := v.VibeSearcher.(core.ScopedDescriptiveSearcher)
	if !ok {
		return v.DescribeSearch(ctx, user, query, wait)
	}
	result, err := source.DescribeScopedSearch(ctx, user, query, wait, mediaType, scope)
	if err == nil {
		result.Items = v.stepAside.FilterAvailable(core.WithDiscoverabilityRules(core.WithCatalogViewer(ctx, user)), result.Items)
	}
	return result, err
}

func (v stepAsideVibe) DescribeCached(user *core.User, query string) bool {
	ctrl, ok := v.VibeSearcher.(core.DescriptiveSearchController)
	return ok && ctrl.DescribeCached(user, query)
}

func (v stepAsideVibe) CancelDescribeSearch(user *core.User, query string) {
	if ctrl, ok := v.VibeSearcher.(core.DescriptiveSearchController); ok {
		ctrl.CancelDescribeSearch(user, query)
	}
}

// awaitingDigitalRelease uses recorded availability, without starting a search.
func (a *App) awaitingDigitalRelease(ctx context.Context, title core.Title) bool {
	return a.availability.AwaitingDigitalRelease(ctx, title)
}

// Pending SQLite watch writes are overlaid in Go. Do not cache a title union
// based solely on the committed listing revision while such writes are queued.
func (a *App) browseTitleUnion(ctx context.Context, q core.BrowseQuery, filters []core.Filter, ranks ...core.TitleBrowseRank) (core.Page, error) {
	if a.state != nil && a.state.HasPendingWatch(core.CatalogViewerID(ctx)) {
		return a.catalog.BrowseTitleUnion(ctx, q, filters, ranks...)
	}
	return a.catalog.BrowseCachedTitleUnion(ctx, q, filters, ranks...)
}

// continueRemoved follows a Continue Watching removal already stored in the
// watch state: discovery forgets the title and the viewer's apps are told.
func (a *App) continueRemoved(ctx context.Context, u *core.User, k core.RatingKey, protocol core.Protocol) error {
	if a.discoveryPersonal != nil && !k.IsPluginKey() && !a.isPersonalLocalKey(k) {
		if err := a.discoveryPersonal.RemoveContinue(ctx, u.ID, k); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	if a.sessionEvents != nil {
		if e := a.sessionEvents.Publish(ctx, frontend.Event{Type: "UserDataChanged", ViewerID: u.ID, Item: k, OriginProtocol: protocol}); e != nil && a.log != nil {
			a.log.Warn("remove continue event publication failed", "err", e)
		}
	}
	return nil
}
