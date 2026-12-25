package app

import (
	"context"
	"strconv"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

func (a *App) newRowViews(protocol core.Protocol, rows *experience.RowsService, receipts *experience.Receipts, visibility experience.Visibility, libraries []experience.Library, live ...func() []experience.Library) (*experience.RowViewService, error) {
	var liveFn func() []experience.Library
	if len(live) > 0 {
		liveFn = live[0]
	}
	d := experience.RuntimeRowViews{DB: a.db, PendingWatch: a.state.PendingWatchMembershipRevision, Protocol: protocol, Receipts: receipts, Visibility: visibility, Libraries: libraries, LiveLibraries: liveFn, Active: a.users.PolicyUser, CachedGet: func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		return a.cachedOrLocalPersonalGet(core.WithLiveApp(ctx, string(protocol)), key)
	}, CachedGetMany: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return a.cachedOrLocalPersonalGetMany(core.WithLiveApp(ctx, string(protocol)), keys)
	}, Playlists: a.playlists, Situation: situationFor, ScopeLibrary: a.withArrLibraryScope,
		Snapshot: func(ctx context.Context, request frontend.RowRequest, situation core.HomeSituation) ([]frontend.Row, error) {
			result, err := snapshotRowCandidates(ctx, rows, request, situation, protocol)
			if err == nil && request.Placement == frontend.PlacementHome {
				a.rememberHomeArtwork(ctx, result)
			}
			return result, err
		}}
	if a.collections != nil {
		d.Collections = a.collections
	}
	if a.availability != nil {
		d.CurrentAvailable = func(ctx context.Context, items []core.Title) []core.Title {
			return a.availability.FilterDiscoveryCurrent(frontend.WithPublishedAvailability(ctx), items)
		}
	}
	if a.episodeorder != nil {
		d.CachedVirtualSeason = a.episodeorder.CachedVirtualSeason
	}
	if a.livetv != nil {
		d.Live = liveForApp{svc: a.livetv, app: string(protocol), offered: func() bool { return a.cfg.Read().LiveTV.AppsOffered() }}
	}
	if protocol == "vela" {
		d.HomeRowsRevision = a.velaHomeRowsRevision
		d.ListingRevision = func(ctx context.Context, viewer *core.User, now time.Time) (string, error) {
			revision, err := a.personalize.PreparePageListing(ctx, viewer, now)
			if err != nil {
				return "", err
			}
			if a.collections != nil {
				collectionRevision, err := a.collections.EtherRowRevision(ctx)
				if err != nil {
					return "", err
				}
				revision += "." + collectionRevision
			}
			offers := a.cfg.Read().Frontends["vela"].CapabilitiesRevision
			return revision + "." + strconv.FormatUint(offers, 10), nil
		}
		if now := a.fixtureClock(); now != nil {
			d.Situation = func(req frontend.RowRequest) core.HomeSituation {
				return situationAt(req, now())
			}
		}
	}
	return experience.NewRuntimeRowViews(d)
}

func snapshotRowCandidates(ctx context.Context, rows *experience.RowsService, req frontend.RowRequest, situation core.HomeSituation, protocol core.Protocol) ([]frontend.Row, error) {
	return rows.SnapshotRows(rowSnapshotContext(ctx, situation), req, protocol)
}

func rowSnapshotContext(ctx context.Context, situation core.HomeSituation) context.Context {
	ctx = frontend.WithPublishedAvailability(ctx)
	ctx = catalog.WithPageTitleSnapshots(ctx)
	return availability.WithDiscoveryMemo(livetv.WithChannelMemo(context.WithValue(ctx, experienceSituationKey{}, situation)))
}

func (a *App) velaHomeRowsRevision(ctx context.Context, viewer *core.User) string {
	return a.homeRowsRevision(ctx, viewer, "vela")
}

func (a *App) homeRowsRevision(ctx context.Context, viewer *core.User, protocol core.Protocol) string {
	if frontend.OmitHomeRowsRevision(ctx) {
		return ""
	}
	rev := a.availabilityHomeRowsRevision(ctx, viewer)
	if protocol == "vela" && a.livetv != nil && a.cfg.Read().LiveTV.AppsOffered() {
		liveCtx := core.WithLiveApp(ctx, "vela")
		rev += "." + a.livetv.HomeOnNowRevision(liveCtx, viewer) + "." + a.livetv.LiveHomeRevision(liveCtx, viewer)
	}
	return rev
}

func (a *App) availabilityHomeRowsRevision(ctx context.Context, viewer *core.User) string {
	if a.availability == nil {
		return ""
	}
	return a.availability.HomeRowsRevision(ctx, func() []availability.HomeWindow {
		return a.homeAvailabilityWindows(ctx, viewer)
	})
}

type rowViewCollectionSource = experience.RowViewCollectionSource

func rowViewCollectionMembers(ctx context.Context, source rowViewCollectionSource, user *core.User, collection core.RatingKey, refs []core.NeutralEntryRef) bool {
	return experience.RowViewCollectionMembers(ctx, source, user, collection, refs)
}

// liveForApp applies the owner's per-app channel visibility to Home rows.
// The descriptor builders use only the already-authorized guide records.
type liveRowArtwork struct{}

func (liveRowArtwork) ChannelImage(u *core.User, c livetv.Channel) frontend.Image {
	return (artworkservice.Source{}).ChannelImage(u, c)
}
func (liveRowArtwork) ProgrammeImages(u *core.User, p livetv.Programme) []frontend.Image {
	return (artworkservice.Source{}).ProgrammeImages(u, p)
}

func (liveRowArtwork) ProgrammeCard(u *core.User, p livetv.Programme) frontend.Image {
	return (artworkservice.Source{}).ProgrammeCard(u, p)
}

type liveForApp struct {
	liveRowArtwork
	svc     *livetv.Service
	app     string
	offered func() bool
}

func (l liveForApp) AllowedChannels(ctx context.Context, u *core.User) ([]livetv.Channel, error) {
	if l.offered != nil && !l.offered() {
		return nil, nil
	}
	return l.svc.AllowedChannels(core.WithLiveApp(ctx, l.app), u)
}

func (l liveForApp) OnNowForIDs(ctx context.Context, u *core.User, now, until time.Time, ids []string) ([]livetv.Channel, []livetv.Programme, error) {
	if l.offered != nil && !l.offered() {
		return nil, nil, nil
	}
	return l.svc.OnNowForIDs(core.WithLiveApp(ctx, l.app), u, now, until, ids)
}

func (a *App) withArrLibraryScope(ctx context.Context, viewer *core.User, viewID string) context.Context {
	if a == nil || a.libraries == nil || viewID == "" {
		return ctx
	}
	id, err := strconv.Atoi(viewID)
	if err != nil || (viewer != nil && !experience.SectionAllowed(viewer, id)) {
		return ctx
	}
	lib, err := a.libraries.Get(ctx, core.LibraryID(id))
	if err != nil || lib.Hidden || (!lib.ArrBacked() && !lib.FolderOnly()) {
		return ctx
	}
	sources := lib.Sources
	if lib.FolderOnly() {
		sources = []string{core.LocalCatalogueSource(lib.ID)}
	}
	return core.WithLibraryVisibilityScope(ctx, core.Filter{Type: lib.MediaType, CatalogueSources: sources})
}
