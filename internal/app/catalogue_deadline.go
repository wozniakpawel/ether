package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

// Only buffer finite catalogue responses. Playback, exports and event streams
// need to keep writing as data arrives and have their own deadlines.
func catalogueDeadline(surface string, next http.Handler, admission, sqliteBulkAdmission, sqliteBulkRender *semaphore.Weighted, sqliteReadGate *store.CatalogueReadGate, reserves ...*semaphore.Weighted) http.Handler {
	budget := 15 * time.Second
	if surface == "console" {
		// The preview may wait for the viewer's first personalization model.
		budget = 45 * time.Second
	}
	serve := func(gate, render *semaphore.Weighted) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gate != nil {
				release := sync.OnceFunc(func() { gate.Release(1) })
				// Early returns and timed-out handlers still release on exit.
				defer release()
				if render != nil {
					ctx := r.Context()
					rendering := false
					defer func() {
						if rendering {
							render.Release(1)
						}
					}()
					begin := sync.OnceValue(func() error {
						release()
						perftrace.CataloguePhase(ctx, "page_assembly_wait")
						if err := render.Acquire(ctx, 1); err != nil {
							return err
						}
						rendering = true
						perftrace.CataloguePhase(ctx, "page_assembly")
						return nil
					})
					r = r.WithContext(frontend.WithCataloguePageAssembly(ctx, begin))
				}
			}
			ctx := r.Context()
			if sqliteReadGate != nil && surface == "jellyfin" && jellyfinReadLeaseRoute(r.URL.Path) && !store.BulkCatalogueRead(ctx) {
				ctx, finish := sqliteReadGate.LeaseContext(ctx)
				defer finish()
				r = r.WithContext(frontend.WithCatalogueReadsFinish(ctx, finish))
			}
			perftrace.CataloguePhase(r.Context(), "handler")
			next.ServeHTTP(w, r)
		})
	}
	withDeadline := func(gate, render *semaphore.Weighted) http.Handler {
		return http.TimeoutHandler(serve(gate, render), budget, http.StatusText(http.StatusGatewayTimeout))
	}
	regular := withDeadline(admission, nil)
	authenticated := withDeadline(nil, nil)
	bulk := withDeadline(sqliteBulkAdmission, sqliteBulkRender)
	smallHost := (surface == "plex" || surface == "jellyfin" || surface == "emby") && smallCatalogueHost()
	small := withDeadline(smallHostReads, nil)
	var reserve *semaphore.Weighted
	if len(reserves) != 0 {
		reserve = reserves[0]
	}
	withReader := func(ctx context.Context) context.Context {
		if sqliteReadGate != nil {
			ctx = sqliteReadGate.ReaderContext(sqliteReadGate.Context(ctx))
		}
		return store.WithCatalogueRead(ctx)
	}
	// Keep listing and home capacity separate for each authenticated viewer.
	var homeViewers, listingViewers catalogueViewerSlots
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if surface == "plex" && plex.MetadataPublicationRead(r) {
			ctx := r.Context()
			if sqliteReadGate != nil {
				release := sqliteReadGate.ClientRequest()
				defer func() { release() }()
				ctx = core.WithPublicationWaitScope(ctx, func(wait func() error) error {
					release()
					defer func() { release = sqliteReadGate.ClientRequest() }()
					return wait()
				})
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if sqliteReadGate != nil && (r.Method != http.MethodGet && r.Method != http.MethodHead || catalogueDeadlineRoute(surface, r) || mediaBrowserProgrammeList(surface, r) || (surface == "plex" && plexEnrichmentReadRoute(r))) {
			defer sqliteReadGate.ClientRequest()()
		}
		if mediaBrowserProgrammeList(surface, r) {
			ctx := withReader(store.WithBulkCatalogueRead(r.Context()))
			// These are read-only even on POST. Share the listing budget
			// without replacing the guide handler's existing deadlines.
			if admission != nil {
				ctx = frontend.WithCatalogueViewerAdmission(ctx, func(ctx context.Context, _ int64) (func(), error) {
					wait, cancel := context.WithTimeout(ctx, budget)
					defer cancel()
					return acquireCatalogueAdmission(wait, admission, reserve, false)
				})
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		hubOverview := plexHubOverview(surface, r)
		floorHome := smallHost && smallHostHomeRoute(surface, r)
		if !hubOverview && !floorHome && !catalogueDeadlineRoute(surface, r) {
			// Direct metadata and queue responses render viewer state outside
			// the catalogue listing middleware's deadline and admission.
			if surface == "plex" && plexEnrichmentReadRoute(r) {
				ctx := store.WithCatalogueRead(r.Context())
				if sqliteReadGate != nil {
					ctx = sqliteReadGate.ReaderContext(sqliteReadGate.Context(ctx))
				}
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		home := hubOverview || floorHome || catalogueHomeRoute(surface, r.URL.Path)
		hasViewerAdmission := surface == "plex" || surface == "jellyfin" || surface == "emby"
		if hasViewerAdmission {
			viewers, limit := &listingViewers, int64(2)
			if home {
				viewers, limit = &homeViewers, 3
			}
			ctx = frontend.WithCatalogueViewerAdmission(ctx, func(ctx context.Context, id int64) (func(), error) {
				perftrace.CataloguePhase(ctx, "admission")
				releaseViewer, err := viewers.acquire(ctx, id, limit)
				if err != nil {
					return nil, err
				}
				if admission == nil {
					return releaseViewer, nil
				}
				releaseDB, err := acquireCatalogueAdmission(ctx, admission, reserve, home)
				if err != nil {
					releaseViewer()
					return nil, err
				}
				return func() {
					releaseDB()
					releaseViewer()
				}, nil
			})
		}
		handler, gate := regular, admission
		if hasViewerAdmission && admission != nil {
			handler, gate = authenticated, nil
		}
		admissionBudget := budget
		if surface != "console" && !home {
			ctx = store.WithBulkCatalogueRead(ctx)
		}
		if sqliteReadGate != nil && sqliteBulkAdmission != nil && surface == "jellyfin" && mediaBrowserCataloguePath(surface, r.URL.Path) == "items" {
			handler, gate = bulk, sqliteBulkAdmission
			admissionBudget = 2 * budget
		}
		if surface != "console" {
			ctx = withReader(ctx)
		} else if sqliteReadGate != nil {
			ctx = sqliteReadGate.ReaderContext(sqliteReadGate.Context(ctx))
		}
		if hubOverview {
			// Plex assembles multiple shelves in phases. Pin their title and
			// airing facts to this screen so concurrent Home fills cannot
			// change which batches it reads or the evidence used by a row.
			ctx = catalog.WithPageTitleSnapshots(ctx)
		} else if catalogueRowSnapshotRoute(surface, r.URL.Path) {
			ctx = catalog.WithPageTitleSnapshots(ctx)
			ctx = availability.WithDiscoveryMemo(frontend.WithPublishedAvailability(ctx))
		}
		if hubOverview && smallHost || floorHome {
			ctx = frontend.WithSmallHostHomeRead(ctx)
		}
		if floorHome && !hubOverview {
			handler, gate = small, smallHostReads
		}

		if gate != nil {
			perftrace.CataloguePhase(ctx, "admission")
			wait, cancel := context.WithTimeout(ctx, admissionBudget)
			defer cancel()
			err := gate.Acquire(wait, 1)
			if err != nil {
				perftrace.CataloguePhase(ctx, "admission_timeout")
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}
			if gate == sqliteBulkAdmission {
				// The listing and assembly share the remaining overall time.
				// A root request may wait past the ordinary execution budget.
				ctx = wait
			}
		}
		// Start the catalogue work budget after admission. The parent request
		// still bounds both stages if the client cancels or sets a deadline.
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
		if outcome, ok := ctx.Value(catalogueOutcomeKey{}).(*catalogueOutcome); ok {
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				outcome.reason = "catalogue_deadline"
			case errors.Is(ctx.Err(), context.Canceled):
				outcome.reason = "request_canceled"
			}
		}
	})
}

func plexEnrichmentReadRoute(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return r.URL.Path == "/playQueues"
	}
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(strings.HasPrefix(r.URL.Path, "/library/metadata/") || strings.HasPrefix(r.URL.Path, "/playQueues/"))
}

func mediaBrowserProgrammeList(surface string, r *http.Request) bool {
	if surface != "jellyfin" && surface != "emby" {
		return false
	}
	path := mediaBrowserCataloguePath(surface, r.URL.Path)
	if r.Method == http.MethodPost {
		return path == "livetv/programs"
	}
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(path == "livetv/programs" || path == "livetv/programs/recommended")
}

func catalogueDeadlineRoute(surface string, r *http.Request) bool {
	path := r.URL.Path
	if surface == "console" {
		return r.Method == http.MethodPost && strings.HasPrefix(path, "/ether/api/pages/") && strings.HasSuffix(path, "/preview")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch surface {
	case "plex":
		return path == "/library/sections" || strings.HasPrefix(path, "/library/sections/") ||
			path == "/hubs" || strings.HasPrefix(path, "/hubs/") ||
			path == "/library/search" || path == "/search" ||
			(strings.HasPrefix(path, "/library/metadata/") && (strings.HasSuffix(path, "/children") || strings.HasSuffix(path, "/allLeaves")))
	case "jellyfin", "emby":
		path = mediaBrowserCataloguePath(surface, path)
		return path == "userviews" || path == "items" || path == "items/latest" || path == "search/hints" ||
			path == "items/resume" || path == "useritems/resume" || path == "shows/nextup" ||
			(strings.HasPrefix(path, "items/") && strings.HasSuffix(path, "/similar")) ||
			(strings.HasPrefix(path, "shows/") && (strings.HasSuffix(path, "/seasons") || strings.HasSuffix(path, "/episodes"))) ||
			(strings.HasPrefix(path, "users/") && (strings.HasSuffix(path, "/items") || strings.HasSuffix(path, "/views") ||
				strings.HasSuffix(path, "/items/latest") || strings.HasSuffix(path, "/items/resume")))
	case "silo":
		path = strings.TrimPrefix(path, "/silo")
		return path == "/api/v2/catalog" || path == "/api/v2/user/libraries" ||
			path == "/api/v2/home/sections" || strings.HasPrefix(path, "/api/v2/home/sections/") ||
			strings.HasPrefix(path, "/api/v2/library/") || strings.HasPrefix(path, "/api/v2/catalog/series/")
	case "vela":
		path = strings.TrimPrefix(path, "/vela/v0")
		return path == "/bootstrap" || path == "/libraries" || strings.HasPrefix(path, "/libraries/") ||
			path == "/rows" || strings.HasPrefix(path, "/rows/") ||
			(strings.HasPrefix(path, "/titles/") && strings.HasSuffix(path, "/children"))
	case "stremio":
		// The first component after the mount is the credential.
		_, resource, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, "/stremio/"), "/"), "/")
		return strings.HasPrefix(resource, "catalog/")
	case "xtream":
		return strings.TrimPrefix(path, "/xtream") == "/player_api.php"
	}
	return false
}

func mediaBrowserCataloguePath(surface, path string) string {
	path = strings.TrimPrefix(strings.ToLower(path), "/"+surface+"/")
	return strings.TrimPrefix(path, "/")
}

func jellyfinReadLeaseRoute(path string) bool {
	path = mediaBrowserCataloguePath("jellyfin", path)
	return mediaBrowserLatestPath(path) || strings.HasPrefix(path, "users/") && strings.HasSuffix(path, "/items")
}

func mediaBrowserLatestPath(path string) bool {
	return path == "items/latest" || strings.HasPrefix(path, "users/") && strings.HasSuffix(path, "/items/latest")
}

// Keep row assembly, admission and artwork on the same title set.
func catalogueRowSnapshotRoute(surface, path string) bool {
	switch surface {
	case "silo":
		path = strings.TrimPrefix(path, "/silo")
		return strings.HasPrefix(path, "/api/v2/home/sections") ||
			strings.HasPrefix(path, "/api/v2/library/") && strings.Contains(path, "/sections")
	case "vela":
		path = strings.TrimPrefix(path, "/vela/v0")
		return path == "/bootstrap" || path == "/rows" || strings.HasPrefix(path, "/rows/") ||
			strings.HasPrefix(path, "/libraries/") && strings.HasSuffix(path, "/rows")
	case "stremio":
		parts := strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(path, "/stremio/"), "/"), "/", 5)
		return len(parts) >= 4 && parts[1] == "catalog" && strings.TrimSuffix(parts[3], ".json") == "ether-continue"
	}
	return false
}

// Catalogue home reads can use the capacity reserved from long listings.
func catalogueHomeRoute(surface, path string) bool {
	switch surface {
	case "plex":
		// Search is interactive typing, not a bulk listing: it must use
		// the reserved reader capacity and count as client activity so
		// post-upgrade index builds yield to it. /library/search and
		// /search previously matched no route here and queued on the
		// shared read/write pool behind maintenance work.
		return path == "/hubs" || strings.HasPrefix(path, "/hubs/") ||
			path == "/library/search" || path == "/search" ||
			strings.HasPrefix(path, "/library/sections/") && (strings.HasSuffix(path, "/search") || strings.HasSuffix(path, "/autocomplete"))
	case "jellyfin", "emby":
		path = mediaBrowserCataloguePath(surface, path)
		return mediaBrowserLatestPath(path) || path == "userviews" || path == "search/hints" ||
			strings.HasSuffix(path, "/views") || strings.HasSuffix(path, "/resume") || path == "shows/nextup"
	case "vela":
		path = strings.TrimPrefix(path, "/vela/v0")
		return path == "/bootstrap" || path == "/rows" || strings.HasPrefix(path, "/rows/")
	case "silo":
		return strings.HasPrefix(strings.TrimPrefix(path, "/silo"), "/api/v2/home/")
	default:
		return false
	}
}

type catalogueViewerSlots struct {
	mu   sync.Mutex
	byID map[int64]*catalogueViewerSlot
}

type catalogueViewerSlot struct {
	gate *semaphore.Weighted
	refs int
}

func (s *catalogueViewerSlots) acquire(ctx context.Context, id, limit int64) (func(), error) {
	s.mu.Lock()
	if s.byID == nil {
		s.byID = make(map[int64]*catalogueViewerSlot)
	}
	slot := s.byID[id]
	if slot == nil {
		slot = &catalogueViewerSlot{gate: semaphore.NewWeighted(limit)}
		s.byID[id] = slot
	}
	slot.refs++
	s.mu.Unlock()

	drop := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		slot.refs--
		if slot.refs == 0 {
			delete(s.byID, id)
		}
	}
	if err := slot.gate.Acquire(ctx, 1); err != nil {
		drop()
		return nil, err
	}
	return func() {
		slot.gate.Release(1)
		drop()
	}, nil
}

func acquireCatalogueAdmission(ctx context.Context, gate, reserve *semaphore.Weighted, home bool) (func(), error) {
	holdsReserve := reserve != nil && !home
	if holdsReserve {
		if err := reserve.Acquire(ctx, 1); err != nil {
			return nil, err
		}
	}
	if err := gate.Acquire(ctx, 1); err != nil {
		if holdsReserve {
			reserve.Release(1)
		}
		return nil, err
	}
	return func() {
		gate.Release(1)
		if holdsReserve {
			reserve.Release(1)
		}
	}, nil
}
