package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/updater"
)

// The local-files wiring map:
//
//	owner API (localmedia.Handler) --Scanner/Identifier--> localmedia.Runner
//	Runner --scan.Scanner--> filesystem (watch on local disks, poll else)
//	Runner --identify + localTMDBSearch--> TMDB search + season data
//	Runner --ArrForRoot--> stored Arr snapshots, via the path mapping
//	Runner --MaterializeCommitted--> catalogue records by TMDB key (title, show, season)
//
// Playback reads the store through localMediaService (see
// extend_sources.go); scanning pauses behind playback through the
// gate below.

// localRunner builds the shared Runner on first use, like the
// service beside it, so partial Apps in tests simply have no scans.
func (a *App) localRunner() *localmedia.Runner {
	if a == nil || a.db == nil {
		return nil
	}
	a.localRunnerMu.Lock()
	defer a.localRunnerMu.Unlock()
	if a.localRunnerClosed {
		return nil
	}
	if a.localFilesRunner != nil {
		return a.localFilesRunner
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil
	}
	search := newLocalTMDBSearch(a.tmdb)
	r := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:                  search,
		EpisodeChecker:            search.EpisodeExists,
		BeginIdentify:             beginLocalSearchScope,
		ResolveEpisodeCoordinates: a.resolveLocalEpisodeCoordinates,
		ArrScanIndex:              a.buildLocalArrIndex,
		ArrScanRevision:           a.localArrRevision,
		ArrMedia:                  localArrIndexedMedia,
		ArrManagesRoot:            a.arrManagesLocalRoot,
		QuietTime:                 func() bool { return updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates) },
		ArrForPreview:             a.localArrForPreview,
		ResolveNFO:                a.resolveLocalNFO,
		MaterializeCommitted:      a.materializeCommittedLocalTitles,
		Gate:                      &localPlaybackGate{app: a},
		ProbeFile:                 a.probeLocalFile,
		ExpectedRuntime:           search.ExpectedRuntime,
		OnScanFinished:            a.maybeMigrateArrFileReleases,
		OnPlayed:                  a.warmLocalMarkers,
		Logger:                    a.log,
	})
	a.localFilesRunner = r
	return r
}

func (a *App) closeLocalRunner() {
	a.localRunnerMu.Lock()
	a.localRunnerClosed = true
	runner := a.localFilesRunner
	a.localRunnerMu.Unlock()
	if runner != nil {
		runner.Close()
	}
}

var (
	localFFprobeMu   sync.Mutex
	localFFprobePath string
	localFFprobeErr  error
)

// probeLocalFile is the Runner's media prober: Ether's own ffprobe
// pass (the pinned ffmpeg's sibling ffprobe) over one file, bounded
// by a per-file timeout. The Runner owns device concurrency.
func (a *App) probeLocalFile(ctx context.Context, absPath string) (localmedia.Probe, error) {
	localFFprobeMu.Lock()
	if localFFprobePath == "" && localFFprobeErr == nil {
		var configured, ffmpeg string
		if a.cfg != nil {
			cfg := a.cfg.Read()
			configured, ffmpeg = cfg.Transcode.FFprobePath, cfg.Transcode.FFmpegPath
		}
		localFFprobePath, localFFprobeErr = transcode.FindFFprobe(configured, ffmpeg)
	}
	ffprobe, err := localFFprobePath, localFFprobeErr
	localFFprobeMu.Unlock()
	if err != nil {
		return localmedia.Probe{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	info, err := transcode.ProbeFile(ctx, ffprobe, absPath)
	if err != nil {
		return localmedia.Probe{}, err
	}
	return localmedia.NewProbe(*info), nil
}

// startLocalFiles runs the Runner for the lifetime of ctx (called
// from Run's background group).
func (a *App) startLocalFiles(ctx context.Context) {
	r := a.localRunner()
	if r == nil {
		return
	}
	a.importLocalFoldersPlugin(ctx)
	if err := r.Start(ctx); err != nil {
		if a.log != nil {
			a.log.Warn("local folders could not start", "err", err)
		}
		return
	}
	<-ctx.Done()
	r.Close()
}

func (a *App) materializeLocalTitles(ctx context.Context, titles []localmedia.MatchedTitle) {
	a.materializeCommittedLocalTitles(ctx, titles)
}

// A show with local episodes needs both the show and the assigned season
// in the mirror before the scan can acknowledge the match.
func (a *App) materializeCommittedLocalTitles(ctx context.Context, titles []localmedia.MatchedTitle) []localmedia.MatchedTitle {
	if a.catalog == nil {
		return nil
	}
	results := map[core.RatingKey]bool{}
	ensure := func(key core.RatingKey) bool {
		if ok, seen := results[key]; seen {
			return ok
		}
		if key == 0 || ctx.Err() != nil {
			return false
		}
		err := a.catalog.EnsureLocalMatchStored(ctx, key)
		results[key] = err == nil
		if err != nil && a.log != nil {
			a.log.DebugContext(ctx, "local title could not be added to the catalogue yet", "key", key, "err", err)
		}
		return err == nil
	}
	var done []localmedia.MatchedTitle
	for _, t := range titles {
		switch t.Kind {
		case "movie":
			if ensure(core.MovieKey(t.TMDB)) {
				done = append(done, t)
			}
		case "episode":
			showOK := ensure(core.ShowKey(t.TMDB))
			seasonOK := t.Season < 0 || ensure(core.SeasonKey(t.TMDB, t.Season))
			if showOK && seasonOK {
				done = append(done, t)
			}
		}
	}
	return done
}

// Keep one show's reverse lookup in the scan scope. Layouts are read on
// demand for files that need them and can be retried on the next scan.
type localEpisodeLookup struct {
	id         int64
	byAbsolute map[int]catalog.EpisodeCoordinate
	byDate     map[string]catalog.EpisodeCoordinate
}

func (a *App) resolveLocalEpisodeCoordinates(ctx context.Context, ids identify.IDs, absolute []int, date string) []localmedia.EpisodeRef {
	if a.catalog == nil {
		return nil
	}
	if ids.TMDB <= 0 {
		ids.TMDB = a.resolveLocalNFO(ctx, ids, "episode")
		if ids.TMDB <= 0 {
			return nil
		}
	}
	scope, _ := ctx.Value(localSearchScopeKey{}).(*localSearchScope)
	lookup := localEpisodeLookup{}
	if scope != nil {
		lookup = scope.layout
	}
	if lookup.id != ids.TMDB {
		lookup = a.loadLocalEpisodeLookup(tmdb.Background(ctx), ids.TMDB)
		if scope != nil {
			scope.layout = lookup
		}
	}
	if len(absolute) == 0 {
		ep := lookup.byDate[date]
		if ep.Key == 0 {
			return nil
		}
		return []localmedia.EpisodeRef{{Season: ep.Season, Episode: ep.Episode, Absolute: ep.Absolute}}
	}
	refs := make([]localmedia.EpisodeRef, 0, len(absolute))
	for _, n := range absolute {
		ep := lookup.byAbsolute[n]
		if ep.Key == 0 {
			return nil
		}
		refs = append(refs, localmedia.EpisodeRef{Season: ep.Season, Episode: ep.Episode, Absolute: n})
	}
	return refs
}

func (a *App) loadLocalEpisodeLookup(ctx context.Context, id int64) localEpisodeLookup {
	lookup := localEpisodeLookup{id: id}
	show, err := a.catalog.Get(ctx, core.ShowKey(id))
	if err != nil {
		return lookup
	}
	layout, err := a.catalog.HydrateEpisodeLayout(ctx, show.Key)
	if err != nil {
		return lookup
	}
	for season := range layout.Seasons {
		if season > 0 && !layout.Complete[season] {
			return lookup
		}
	}
	lookup.byAbsolute = make(map[int]catalog.EpisodeCoordinate)
	lookup.byDate = make(map[string]catalog.EpisodeCoordinate)
	for _, ep := range layout.Episodes {
		if ep.Absolute > 0 {
			if _, duplicate := lookup.byAbsolute[ep.Absolute]; duplicate {
				lookup.byAbsolute[ep.Absolute] = catalog.EpisodeCoordinate{}
			} else {
				lookup.byAbsolute[ep.Absolute] = ep
			}
		}
		if !ep.AirDate.IsZero() {
			day := ep.AirDate.Format(time.DateOnly)
			if _, duplicate := lookup.byDate[day]; duplicate {
				lookup.byDate[day] = catalog.EpisodeCoordinate{}
			} else {
				lookup.byDate[day] = ep
			}
		}
	}
	return lookup
}

// resolveLocalNFO uses the same type-specific provider lookup as the old
// plugin when an NFO has an IMDb or TVDB ID but no TMDB ID for browsing.
func (a *App) resolveLocalNFO(ctx context.Context, ids identify.IDs, kind string) int64 {
	if a.catalog == nil {
		return 0
	}
	typ := core.TypeMovie
	if kind == "episode" {
		typ = core.TypeShow
	}
	ctx = tmdb.Background(ctx)
	for _, id := range []localNFOID{
		{provider: "imdb", id: ids.IMDB},
		{provider: "tvdb", id: strconv.FormatInt(ids.TVDB, 10)},
	} {
		if id.id == "" || id.id == "0" {
			continue
		}
		if title, err := a.catalog.ByExternalIDForType(ctx, id.provider, id.id, typ); err == nil &&
			title != nil && title.IDs.TMDB > 0 && !title.Adult && title.ManualType == "" {
			return title.IDs.TMDB
		}
	}
	return 0
}

func (a *App) arrManagesLocalRoot(ctx context.Context, root localmedia.Root) bool {
	return a.localFolderManagers(ctx, []localmedia.Root{root})[root.ID] != ""
}

// localArrForRoot returns Arr-asserted identities for the files an
// Arr manages under one local root, keyed by path relative to the
// root. It reads the stored Arr snapshots (no Arr round trips) and
// translates paths with the connection's mappings: the owner's
// manual mapping first, then the ones discovery worked out from
// real files on this node. With no Arr configured, or no
// mapping, every file takes Ether's own matching path.
func (a *App) localArrForRoot(ctx context.Context, root localmedia.Root) (map[string]identify.ArrInfo, error) {
	return a.localArrForScan(ctx, root, nil)
}

func (a *App) localArrForScan(ctx context.Context, root localmedia.Root, skipLink func(string, string, error)) (map[string]identify.ArrInfo, error) {
	return a.localArrLookup(ctx, root, nil, false, skipLink)
}

func (a *App) localArrForPreview(ctx context.Context, root localmedia.Root, entries []localmedia.Entry) (map[string]identify.ArrInfo, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	return a.localArrLookup(ctx, root, entries, false, nil)
}

func (a *App) localArrLookup(ctx context.Context, root localmedia.Root, preview []localmedia.Entry, listingOnly bool, skipLink func(string, string, error)) (map[string]identify.ArrInfo, error) {
	out := map[string]identify.ArrInfo{}
	var wanted map[string]bool
	if preview != nil {
		wanted = make(map[string]bool, len(preview))
		for _, entry := range preview {
			wanted[entry.RelPath] = true
		}
	}
	err := a.visitLocalArrFiles(ctx, root, preview, listingOnly, skipLink, localmedia.ArrScanWriter{}, func(rel string, mapped localArrMapped) error {
		if wanted != nil && !wanted[rel] {
			return nil
		}
		if listingOnly {
			out[rel] = mapped.Identity
		} else {
			out[rel] = mapped.full()
		}
		return nil
	})
	if len(out) == 0 {
		return nil, err
	}
	return out, err
}

type localArrMapped struct {
	Identity        identify.ArrInfo
	Connection, URL string
	Source          collections.ArrFile
	Runtime         int
	PreviousPath    string
}

func (m localArrMapped) full() identify.ArrInfo {
	info := m.Identity
	info.File = localArrFile(m.Connection, m.URL, m.Source, m.Runtime)
	info.File.DiskRelPath, info.File.PreviousPath = m.Source.Path, m.PreviousPath
	return info
}

func (a *App) visitLocalArrFiles(ctx context.Context, root localmedia.Root, preview []localmedia.Entry, listingOnly bool, skipLink func(string, string, error), writer localmedia.ArrScanWriter, visit func(string, localArrMapped) error) error {
	if a.cfg == nil || a.db == nil || strings.TrimSpace(root.Path) == "" {
		return nil
	}
	var linkPaths scan.LinkPaths
	var paths *localArrScanPaths
	relative := func(name string) (string, bool) { return canonicalFolderRel(root.Path, name) }
	if !listingOnly {
		if svc := a.localMediaService(); svc != nil {
			linkPaths = svc.RootLinkPaths(ctx, root)
		} else {
			linkPaths = a.localLinkPaths(ctx, root.Path)
		}
		paths = newLocalArrScanPaths(root.Path, linkPaths)
		paths.observeDir, paths.observeShared = writer.ObserveDir, writer.ObserveShared
		paths.addAlias, paths.aliases = writer.AddAlias, writer.Aliases
		paths.observeCommon(root.Path)
		for _, mount := range linkPaths.Mounts {
			paths.observeCommon(mount)
		}
		relative = paths.relative
	}
	managedLookup := !listingOnly && preview == nil && a.arrManagesLocalRoot(ctx, root)
	if managedLookup && linkPaths.Translate != nil {
		if svc := a.localMediaService(); svc != nil {
			paths.visitKnown = func(visit func(localmedia.Entry) error) error {
				return svc.VisitRecordedFilePaths(ctx, root.ID, visit)
			}
		}
	}
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled {
			continue
		}
		mappings, prefixes := a.localArrRootMappings(ctx, root.Path, row, linkPaths)
		if len(prefixes) == 0 {
			continue
		}
		source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
		err := a.visitLocalArrTitles(ctx, source, row.URL, prefixes, writer.Title, func(key int64, data string) error {
			var item collections.ArrItem
			if json.Unmarshal([]byte(data), &item) != nil {
				return nil
			}
			ids := identify.IDs{TMDB: item.TMDB, IMDB: strings.TrimSpace(item.IMDB), TVDB: item.TVDB}
			if tmdb := core.RatingKey(key).TMDB(); ids.TMDB == 0 {
				ids.TMDB = tmdb
			}
			localPaths := func(raw string, current bool) []string {
				if raw == "" {
					return nil
				}
				var aliases []string
				// Use the most specific approved mount pair that holds the Arr path.
				best := -1
				for _, pair := range row.MountPairs {
					if linkPaths.Translate == nil || !slices.Contains(linkPaths.Mounts, pair.EtherPath) {
						continue
					}
					rel, ok := relativeArrPath(pair.ArrPath, raw)
					if !ok || len(normalizeArrPath(pair.ArrPath)) <= best {
						continue
					}
					best = len(normalizeArrPath(pair.ArrPath))
					aliases = paths.mountAliases(ctx, filepath.Join(pair.EtherPath, filepath.FromSlash(rel)), preview, managedLookup)
				}
				for _, m := range mappings {
					rel, ok := relativeArrPath(m.ArrRoot, raw)
					if !ok {
						continue
					}
					etherAbs := filepath.Join(m.EtherRoot, filepath.FromSlash(rel))
					var rootRel string
					if current && skipLink != nil && paths != nil {
						rootRel, ok = paths.relativeForScan(etherAbs, skipLink)
					} else {
						rootRel, ok = relative(etherAbs)
					}
					if !ok || rootRel == "" {
						continue
					}
					normalized, err := localmedia.NormalizeRelPath(filepath.ToSlash(rootRel))
					if err == nil {
						if !slices.Contains(aliases, normalized) {
							return append([]string{rootRel}, aliases...)
						}
						break
					}
				}
				return aliases
			}
			mapPreviousPath := func(raw string) string {
				if paths := localPaths(raw, false); len(paths) == 1 {
					rel, _ := localmedia.NormalizeRelPath(paths[0])
					return rel
				}
				return ""
			}
			if row.Kind == "sonarr" {
				byPath := map[string]localArrMapped{}
				for _, ep := range item.EpisodePaths {
					for _, p := range localPaths(ep.Path, true) {
						rel, err := localmedia.NormalizeRelPath(p)
						if err != nil {
							continue
						}
						info, ok := byPath[rel]
						if !ok {
							file := collections.ArrFile{ID: ep.FileID, Path: p, Size: ep.Size, Languages: ep.Languages, Quality: ep.Quality, MediaInfo: ep.MediaInfo}
							info = localArrMapped{Identity: identify.ArrInfo{IDs: ids, Kind: "episode"},
								Connection: row.ID, URL: row.URL, Source: file, PreviousPath: mapPreviousPath(ep.PreviousPath)}
						}
						info.Identity.Coordinates = append(info.Identity.Coordinates, identify.EpisodeCoordinate{Season: ep.Season, Episode: ep.Episode})
						info.Runtime += ep.Runtime
						byPath[rel] = info
					}
				}
				for p, info := range byPath {
					if err := visit(p, info); err != nil {
						return err
					}
				}
				return nil
			}
			for _, p := range localPaths(arrPlaybackPath(item, 0, 0), true) {
				rel, err := localmedia.NormalizeRelPath(p)
				if err != nil {
					continue
				}
				file := item.MovieFile
				file.Path = p
				if err := visit(rel, localArrMapped{Identity: identify.ArrInfo{IDs: ids, Kind: "movie"},
					Connection: row.ID, URL: row.URL, Source: file, Runtime: item.Runtime,
					PreviousPath: mapPreviousPath(file.PreviousPath)}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if paths != nil && paths.observeErr != nil {
		return paths.observeErr
	}
	return ctx.Err()
}

// localPlaybackGate pauses scanning on a device while a local file
// from that device is playing. A session counts when its resolved
// release is a native local file whose root sits on the device the
// scanner asked about.
type localPlaybackGate struct {
	app *App
}

func (g *localPlaybackGate) Busy(device string) bool {
	if device == "" || g.app == nil || g.app.playback == nil {
		return false
	}
	svc := g.app.localMediaService()
	if svc == nil {
		return false
	}
	for _, s := range g.app.playback.Sessions() {
		if s == nil || s.Resolution == nil {
			continue
		}
		fileID, ok := localmedia.ParseGUID(s.Resolution.Release.GUID)
		if !ok {
			continue
		}
		if g.deviceOf(svc, fileID) == device {
			return true
		}
	}
	return false
}

func (g *localPlaybackGate) deviceOf(svc *localmedia.Service, fileID int64) string {
	return svc.PlaybackDevice(context.Background(), fileID)
}
