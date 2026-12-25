package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

// Native local files (0.4): the localmedia service is built lazily over
// the app database, like other late-bound services, so unit tests that
// construct a partial App simply have no local files.

var localMediaMu sync.Mutex

func (a *App) localMediaService() *localmedia.Service {
	if a == nil || a.db == nil {
		return nil
	}
	localMediaMu.Lock()
	defer localMediaMu.Unlock()
	if a.localMedia != nil {
		return a.localMedia
	}
	svc, err := localmedia.New(a.db, localmedia.Options{
		Logger:  a.log,
		DataDir: a.opts.DataDir,
		NodeID:  a.clusterNodeID(),
		Bus:     a.clusterNode(),
		OnAvailabilityChanged: func(core.LibraryID) {
			if a.resolver != nil {
				a.resolver.InvalidateDetailVariants()
			}
		},
		ExpandAllowedLibraries: a.expandLocalAllowedLibraries,
		LinkPaths:              a.localLinkPaths,
		OnMembershipChanged: func(id core.LibraryID) {
			if a.libraries != nil {
				a.libraries.ContentsChanged()
			}
			if a.catalog != nil {
				a.catalog.QueueLibraryMembershipRefresh(core.LocalCatalogueSource(id))
			}
			if a.resolver != nil {
				a.resolver.InvalidateDetailVariants()
			}
		},
	})
	if err != nil {
		if a.log != nil {
			a.log.Warn("local files unavailable", "err", err)
		}
		return nil
	}
	a.localMedia = svc
	// Local sidecar subtitles are served through the subtitle
	// service's ExternalURL space, read from beside the video.
	subtitles.SetLocalSidecarOpener(func(ref string) ([]byte, string, string, error) {
		fileID, id, ok := localmedia.ParseSidecarRef(ref)
		if !ok {
			return nil, "", "", core.ErrNotFound
		}
		return svc.OpenSidecarWithLanguage(context.Background(), fileID, id)
	})
	return svc
}

func isUnpresented(p core.Presentations) bool {
	return !p.AdapterOnly &&
		p.Vela == nil &&
		p.Plex == nil &&
		p.MediaBrowser == nil &&
		p.Stremio == nil &&
		p.Xtream == nil &&
		p.Silo == nil
}

// expandLocalAllowedLibraries extends a restricted viewer's library access
// to unpresented local-folders backing libraries for matched movies or episodes
// when the viewer already has access to a catalogue library of that media type.
func (a *App) expandLocalAllowedLibraries(ctx context.Context, allowed []core.LibraryID, matchKind string) []core.LibraryID {
	if a == nil || a.libraries == nil || len(allowed) == 0 {
		return nil
	}
	var wantType core.MediaType
	switch matchKind {
	case "movie":
		wantType = core.TypeMovie
	case "episode":
		wantType = core.TypeShow
	default:
		return nil
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return nil
	}
	hasCatalogue := false
	for _, lib := range libs {
		if lib.Hidden || !slices.Contains(allowed, lib.ID) {
			continue
		}
		switch lib.Source {
		case core.LibraryBuiltin:
			mt := lib.MediaType
			if mt == "" {
				switch lib.ID {
				case core.LibraryMovies:
					mt = core.TypeMovie
				case core.LibraryShows:
					mt = core.TypeShow
				}
			}
			if mt == wantType {
				hasCatalogue = true
			}
		case core.LibraryCatalog, core.LibraryCollection:
			if lib.MediaType == wantType {
				hasCatalogue = true
			}
		}
		if hasCatalogue {
			break
		}
	}
	if !hasCatalogue {
		return nil
	}
	var extra []core.LibraryID
	for _, lib := range libs {
		if lib.FolderOnly() && !lib.Hidden && isUnpresented(lib.Present) && !slices.Contains(allowed, lib.ID) {
			extra = append(extra, lib.ID)
		}
	}
	return extra
}

func episodeSidecarTarget(t *core.Title) localmedia.EpisodeSidecarTarget {
	ids := t.ShowIDs
	if ids.TMDB == 0 && ids.IMDB == "" && ids.TVDB == 0 {
		ids.TMDB = t.ShowKey.TMDB()
	}
	return localmedia.EpisodeSidecarTarget{
		Identity: localmedia.IdentityFromIDs(ids, "episode"),
		Season:   t.Season, Episode: t.Episode,
	}
}

type episodeSidecarPageKey struct{}

// localSidecars lists a title's local-file sidecar subtitles for
// every frontend's sidecar catalog, skipping languages the embedded
// streams already cover (a forced local track stays: forced tracks
// are a distinct offer).
func (a *App) localSidecars(ctx context.Context, t *core.Title, embedded []core.StreamInfo) []core.StreamInfo {
	return filterCoveredLocalSidecars(a.titleLocalSidecars(ctx, t), embedded)
}

func (a *App) titleLocalSidecars(ctx context.Context, t *core.Title) []core.StreamInfo {
	svc := a.localMediaService()
	if svc == nil || t == nil {
		return nil
	}
	var (
		streams []core.StreamInfo
		err     error
	)
	if fileID, ok := t.Key.LocalFileID(); ok && a.spikeLibrary == nil {
		streams, err = svc.SidecarStreams(ctx, fileID)
	} else {
		var id localmedia.TitleIdentity
		season, episode := -1, 0
		switch t.Type {
		case core.TypeMovie:
			id = localmedia.IdentityFromIDs(t.IDs, "movie")
		case core.TypeEpisode:
			target := episodeSidecarTarget(t)
			if page, ok := ctx.Value(episodeSidecarPageKey{}).(map[localmedia.EpisodeSidecarTarget][]core.StreamInfo); ok {
				if cached, found := page[target]; found {
					return cached
				}
			}
			id, season, episode = target.Identity, target.Season, target.Episode
		default:
			return nil
		}
		streams, err = svc.TitleSidecarStreams(ctx, id, season, episode)
	}
	if err != nil || len(streams) == 0 {
		return nil
	}
	return streams
}

// attachLocalReleaseSidecars attaches sidecar subtitles stored beside an
// opened local-file release onto a playback generation's MediaInfo.
func (a *App) attachLocalReleaseSidecars(ctx context.Context, res *core.Resolution, info *core.MediaInfo) {
	if res != nil && info != nil {
		info.Streams = append(info.Streams, filterCoveredLocalSidecars(a.localReleaseSidecars(ctx, res.Release.GUID), info.Streams)...)
	}
}

func (a *App) localReleaseSidecars(ctx context.Context, guid string) []core.StreamInfo {
	fileID, ok := localmedia.ParseGUID(guid)
	if !ok {
		return nil
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil
	}
	streams, err := svc.SidecarStreams(ctx, fileID)
	if err != nil {
		return nil
	}
	return streams
}

func (a *App) localVariantSidecars(ctx context.Context, variants []core.ReleaseVariant) map[string][]core.StreamInfo {
	byGUID := make(map[string]int64)
	var ids []int64
	for _, version := range variants {
		guid := version.Release.GUID
		if id, ok := localmedia.ParseGUID(guid); ok {
			byGUID[guid] = id
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil
	}
	tracks, err := svc.SidecarStreamsMany(ctx, ids)
	if err != nil {
		return nil
	}
	out := make(map[string][]core.StreamInfo, len(byGUID))
	for guid, id := range byGUID {
		out[guid] = tracks[id]
	}
	return out
}

func filterCoveredLocalSidecars(streams, existing []core.StreamInfo) []core.StreamInfo {
	return core.MergeSidecars(existing, uncoveredLocalSidecars(streams, existing))
}

func uncoveredLocalSidecars(streams, existing []core.StreamInfo) []core.StreamInfo {
	if len(streams) == 0 {
		return nil
	}
	var embedded []trackmatch.EffectiveTrack
	for _, st := range existing {
		if st.Type == "subtitle" && !st.External && core.IsTextSubtitle(st.Codec) {
			embedded = append(embedded, trackmatch.Describe(st))
		}
	}
	var out []core.StreamInfo
	for _, st := range streams {
		local := trackmatch.Describe(st)
		covered := false
		for _, candidate := range embedded {
			if !local.Partial && !candidate.Partial && local.SDH == candidate.SDH &&
				langtag.MatchTier(local.Language(), candidate.Language()) >= 2 {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, st)
		}
	}
	return out
}

func (a *App) hasOfflineLocalFile(ctx context.Context, req core.SearchRequest, reprobe bool) (offline, recovered bool) {
	svc := a.localMediaService()
	if svc == nil || !svc.HasOfflineFileForSearch(ctx, req) || svc.HasLocalFileForSearch(ctx, req) {
		return false, false
	}
	if reprobe && svc.RecheckOfflineFileForSearch(ctx, req) {
		return false, true
	}
	return true, false
}

// prepareLocalFile verifies the release is a granted local-file release whose
// ID matches its GUID, checks that the file still opens under the viewer's
// permissions, and returns the direct-file playback payload, the same
// ETHER-LOCAL shape Arr files use.
func (a *App) prepareLocalFile(ctx context.Context, release core.Release) ([]byte, error) {
	if !release.GrantedLocalFile() || release.ID != localmedia.ReleaseIDFor(release.GUID) {
		return nil, core.ErrNotAvailable
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, core.ErrNotAvailable
	}
	fileID, ok := localmedia.ParseGUID(release.GUID)
	if !ok {
		return nil, core.ErrSourceUnavailable
	}
	file, err := svc.GetFile(ctx, fileID)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	if file.ArrManaged() {
		if file.Kind == localmedia.KindStrm && !core.ExplicitPlay(ctx) && !core.IsPlaybackDelivery(ctx) {
			return nil, core.ErrForegroundOnly
		}
		if file.Kind != localmedia.KindStrm {
			if err := svc.CheckIndexedRelease(ctx, release.GUID, release.ID); errors.Is(err, localmedia.ErrRootOffline) {
				return nil, core.ErrLocalRootOffline
			} else if err != nil {
				return nil, a.localFileFailure(file.ID, err)
			}
			if core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx) {
				if runner := a.localRunner(); runner != nil {
					runner.NotifyPlayedForEpisode(file.ID, release.LocalEpisode)
				}
			}
			return (adapters.LocalPayload{LocalRef: release.GUID, ReleaseID: release.ID}).Encode(), nil
		}
	}
	if file.Kind == localmedia.KindStrm {
		f, err := svc.OpenSTRMGUID(ctx, release.GUID)
		if errors.Is(err, localmedia.ErrRootOffline) {
			return nil, core.ErrLocalRootOffline
		}
		if err != nil {
			return nil, a.localFileFailure(file.ID, err)
		}
		link, linkErr := readArrSTRM(f)
		_ = f.Close()
		if linkErr != nil {
			return nil, core.ErrSourceUnavailable
		}
		data, err := a.prepareArrSTRM(ctx, strmConnectionID(link), link, release)
		if err != nil {
			return nil, core.ErrSourceUnavailable
		}
		return data, nil
	}
	src, err := svc.OpenSourceGUID(ctx, release.GUID, release.ID)
	if errors.Is(err, localmedia.ErrRootOffline) {
		return nil, core.ErrLocalRootOffline
	}
	if err != nil {
		return nil, a.localFileFailure(file.ID, err)
	}
	_ = src.Close()
	if runner := a.localRunner(); runner != nil {
		runner.NotifyPlayedForEpisode(file.ID, release.LocalEpisode)
	}
	return (adapters.LocalPayload{LocalRef: release.GUID, ReleaseID: release.ID}).Encode(), nil
}

// localFileFailure is core.ErrSourceUnavailable with the reason a local file
// did not open, for the owner's history and log. It never holds a path.
func (a *App) localFileFailure(fileID int64, err error) error {
	why := localmedia.OpenFailure(err)
	if a.log != nil {
		a.log.Info("local file did not open", "file", fileID, "reason", cmp.Or(why, logredact.ErrorKind(err)))
	}
	if why == "" {
		return core.ErrSourceUnavailable
	}
	return fmt.Errorf("%w: %s", core.ErrSourceUnavailable, why)
}

func (a *App) probeDeferredLocal(ctx context.Context, rel core.Release, played bool) (core.MediaInfo, bool) {
	if runner := a.localRunner(); runner != nil {
		info, ok, err := runner.ProbeDeferredRelease(ctx, rel, played)
		if err != nil && ctx.Err() == nil && a.log != nil {
			a.log.DebugContext(ctx, "local file media facts unavailable", "release", rel.ID, "err", err)
		}
		return info, ok
	}
	return core.MediaInfo{}, false
}

// warmLocalMarkers is the Runner's OnPlayed hook: the only
// analysis a played local file starts beyond the session's own
// trickplay and loudness (spec item 6). It warms intro and credits
// markers for the played title from the import probe; the Runner
// separately probes the next episode. Nothing sweeps the library.
func (a *App) warmLocalMarkers(ctx context.Context, file localmedia.File, episode core.EpisodeNumber) {
	key := localMarkerKey(file, episode)
	if a.markers == nil || key == 0 || len(file.Episodes) > 1 {
		return
	}
	probe, ok := localmedia.ParseProbe(file.Probe)
	if !ok {
		return
	}
	info := probe.ClientMediaInfo(file.Size)
	a.markers.Warm(key, info)
	if len(info.Chapters) > 0 {
		if _, err := a.markers.CachedMarkers(ctx, key, info); err != nil && a.log != nil {
			a.log.DebugContext(ctx, "local file markers unavailable", "err", err)
		}
	}
}

func localMarkerKey(file localmedia.File, episode core.EpisodeNumber) core.RatingKey {
	if file.MatchKind != "episode" {
		return file.TitleKey
	}
	for _, ref := range file.Episodes {
		if file.TMDB > 0 && ref.Season == episode.Season && ref.Episode == episode.Episode {
			return core.EpisodeKey(file.TMDB, episode.Season, episode.Episode)
		}
	}
	return 0
}

// localFoldersHandler is the owner API extension for Local folders. It
// returns localmedia.Handler (*http.ServeMux) directly so route identities
// are preserved without per-request mux allocation; the service and the
// scan/match Runner are resolved lazily per call.
func (a *App) localFoldersHandler() http.Handler {
	lazy := lazyLocalRunner{app: a}
	return localmedia.Handler(localmedia.HandlerDeps{
		ServiceFunc:    a.localMediaService,
		Scanner:        lazy,
		Identifier:     lazy,
		FolderLibrary:  a.validateFolderLibrary,
		FolderManagers: a.localFolderManagers,
	})
}

// lazyLocalRunner forwards to the app's Runner, created on first use, so
// the owner API can be mounted before Local folders are configured.
type lazyLocalRunner struct{ app *App }

func (l lazyLocalRunner) runner() (*localmedia.Runner, error) {
	if r := l.app.localRunner(); r != nil {
		return r, nil
	}
	return nil, core.ErrNotAvailable
}

func (l lazyLocalRunner) ScanProgress(rootID int64) *localmedia.ScanProgress {
	if r, err := l.runner(); err == nil {
		return r.ScanProgress(rootID)
	}
	return nil
}

func (l lazyLocalRunner) AddRoot(ref localmedia.RootRef) {
	if r, err := l.runner(); err == nil {
		r.AddRoot(ref)
	}
}

func (l lazyLocalRunner) Kick(rootID string) {
	if r, err := l.runner(); err == nil {
		r.Kick(rootID)
	}
}

func (l lazyLocalRunner) ScanRoot(ctx context.Context, rootID string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.ScanRoot(ctx, rootID)
}

func (l lazyLocalRunner) Rescan(ctx context.Context, rootID, dirRel string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.Rescan(ctx, rootID, dirRel)
}

func (l lazyLocalRunner) PollOnce(ctx context.Context, rootID string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.PollOnce(ctx, rootID)
}

func (l lazyLocalRunner) Propose(ctx context.Context, rootPath, relDir string, entries []localmedia.Entry) ([]localmedia.Proposal, error) {
	r, err := l.runner()
	if err != nil {
		return nil, err
	}
	return r.Propose(ctx, rootPath, relDir, entries)
}

func (a *App) validateFolderLibrary(ctx context.Context, id core.LibraryID) error {
	lib, err := a.libraries.Get(ctx, id)
	if err != nil {
		return localmedia.ErrNotFound
	}
	if lib.Source != core.LibraryCatalog && lib.Source != core.LibraryBuiltin {
		return localmedia.ErrInvalid
	}
	return nil
}

// kickLocalRoots schedules the initial scan after the source transaction commits.
func (a *App) kickLocalRoots(ctx context.Context, ids []int64) {
	if len(ids) == 0 {
		return
	}
	local := a.localMediaService()
	runner := lazyLocalRunner{app: a}
	for _, id := range ids {
		root, err := local.GetRoot(ctx, id)
		if err != nil {
			continue
		}
		key := strconv.FormatInt(id, 10)
		runner.AddRoot(localmedia.RootRef{ID: key, Path: root.Path})
		runner.Kick(key)
	}
}
