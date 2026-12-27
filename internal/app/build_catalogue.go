package app

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
	"github.com/braedonsaunders/ether/internal/viewerlang"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
	"golang.org/x/sync/semaphore"
)

func (a *App) loadLibraryPolicies(ctx context.Context) catalog.LibraryPolicies {
	var pol catalog.LibraryPolicies
	if a == nil || a.libraries == nil {
		return pol
	}
	if movies, err := a.libraries.Get(ctx, core.LibraryMovies); err == nil {
		pol.MovieRules = movies.Rules
		pol.MovieDefault = movies.VisibilityDefault
	}
	if shows, err := a.libraries.Get(ctx, core.LibraryShows); err == nil {
		pol.ShowRules = shows.Rules
		pol.ShowDefault = shows.VisibilityDefault
	}
	return pol
}

func (a *App) refreshLibraryPolicies(ctx context.Context) error {
	if a == nil || a.catalog == nil {
		return nil
	}
	// Before the rules are read: a mark that comes later belongs to a later change.
	var owed []string
	if a.db != nil {
		var err error
		if owed, err = viewerpolicy.OwedConfig(ctx, a.db); err != nil {
			a.log.Warn("libraries: read the notes owed", "err", err)
		}
	}
	if err := a.catalog.SetLibraryPolicies(ctx, a.loadLibraryPolicies(ctx)); err != nil {
		return err
	}
	if a.db != nil {
		a.publishLibraryRules(owed)
	}
	a.publishDashboard()
	return nil
}

func (a *App) buildCatalogue(ctx context.Context, cfg config.Config) error {
	log := a.log
	var err error
	// Catalogue.
	var tmdbOpts []tmdb.Option
	if a.opts.DataDir != "" {
		tmdbOpts = append(tmdbOpts, tmdb.WithCacheDir(filepath.Join(a.opts.DataDir, "cache", "tmdb")))
	}
	tmdbOpts = append(tmdbOpts, parityTMDBOptions()...)
	a.tmdb = tmdb.NewFromConfig(cfg.Catalog, log.With("component", "tmdb"), tmdbOpts...)
	parityConfigureTMDB(a.tmdb)
	a.closers = append(a.closers, a.tmdb.Close)
	opts := append(a.catalogOptions(),
		catalog.WithStartupContext(ctx),
		catalog.WithLocalMediaNode(a.clusterNodeID()),
		catalog.WithLibraryPolicies(a.loadLibraryPolicies(ctx)),
		catalog.WithTMDBDemand(a.tmdbLibraryDemand),
	)
	opts = append(opts, parityCatalogueOptions()...)
	if a.sqliteMonitor != nil {
		path := filepath.Join(a.opts.DataDir, "ether.db")
		reader, err := store.OpenSQLiteReader(path, 8)
		if err != nil {
			return fmt.Errorf("open catalogue readers: %w", err)
		}
		a.closers = append(a.closers, func() { _ = reader.Close() })
		// WAL allows concurrent readers. Size the interactive pool for
		// bursts without letting a large host open unbounded connections.
		sqliteBrowseCapacity := min(16, runtime.GOMAXPROCS(0))
		browseReader, err := store.OpenSQLiteReader(path, sqliteBrowseCapacity)
		if err != nil {
			return fmt.Errorf("open interactive catalogue readers: %w", err)
		}
		a.closers = append(a.closers, func() { _ = browseReader.Close() })
		// Read the schema on a small set of foreground connections before
		// startup workers start competing for disk I/O.
		if err := store.PrimeSQLiteReaders(ctx, browseReader, min(4, sqliteBrowseCapacity)); err != nil {
			log.Warn("catalogue reader initialization", "err", err)
		}
		// So is what people press served, however busy the disk is then.
		store.KeepForSaves(ctx, a.db, 10*time.Second)
		a.keepReaders = func(ctx context.Context) {
			if hoststat.SmallMemoryHost() {
				store.KeepSQLiteReaders(ctx, browseReader, 1)
				return
			}
			var both sync.WaitGroup
			both.Go(func() { store.KeepSQLiteReaders(ctx, browseReader, 2) })
			both.Go(func() { store.KeepSQLiteReaders(ctx, reader, 1) })
			both.Wait()
		}
		a.sqliteReadGate = store.NewCatalogueReadGate(a.db, browseReader)
		a.sqliteBulkAdmission = semaphore.NewWeighted(int64(sqliteBrowseCapacity))
		a.sqliteBulkRender = semaphore.NewWeighted(int64(max(1, sqliteBrowseCapacity/2)))
		opts = append(opts, catalog.WithMetadataReader(reader), catalog.WithCatalogueReader(browseReader))
		if a.perf != nil {
			a.perf.catalogueReadDB = browseReader
		}
	}
	if len(parityTMDBOptions()) == 0 {
		// The daily ID exports are the title list; fixture builds point
		// TMDB at a fake and walk its /discover instead.
		dir := filepath.Join(a.opts.DataDir, "tmdb-exports")
		opts = append(opts, catalog.WithExports(tmdb.NewExports(dir, log.With("component", "tmdb-exports"))),
			// Built and kept only where RunTail runs (nodes that serve search).
			catalog.WithTailIndex(dir, admin.DiskFree))
	}
	a.closers = append(a.closers, store.CountPeople(a.db, a.somebodyWaits))
	opts = append(opts, catalog.WithContinueTables(state.ContinueTables), catalog.WithClientBusy(a.somebodyWaits))
	if !a.opts.searchInMemory {
		opts = append(opts, catalog.WithSearchFile(a.opts.DataDir, a.clusterNodeID()))
	}
	if a.catalog, err = catalog.New(a.db, a.tmdb, cfg.Catalog, log.With("component", "catalog"), opts...); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	a.catalog.OpenSearchFile()
	a.catalog.OnLibraryMembershipRefreshed(a.libraries.ContentsChanged)
	a.viewerLanguages = viewerlang.New(a.db, func() string { return a.cfg.Read().Catalog.Language })
	a.viewerLanguages.OnChange(a.catalog.WakeTitleTexts)
	a.catalog.SetViewerLanguages(a.viewerLanguages.Languages)
	a.catalog.SetViewerLanguagesRead(a.viewerLanguages.ReadLanguages)
	a.catalog.SetViewerLanguage(func(ctx context.Context) string {
		return a.viewerLanguages.Language(ctx, core.CatalogViewerID(ctx))
	})
	a.catalog.SetTitleTextYield(a.somebodyWatches)
	a.catalog.SetTallyPendingHealth(func(problem string) {
		if problem == "" {
			a.observeSystemHealth("library_totals", "ok", "library totals are up to date with releases")
			return
		}
		a.log.Warn("catalog: "+problem, "component", "library_totals")
		a.observeSystemHealth("library_totals", "degraded", problem)
	})
	if a.opts.front != nil {
		// A server refreshes no metadata before it listens; nowListening
		// lifts the hold. Reads meanwhile are served from what is stored.
		a.catalog.HoldHydration()
	}

	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		a.closers = append(a.closers, a.catalog.FollowCatalogueChanges(pg, pg.BusConnected))
	} else if store.DialectOf(a.db) == store.Postgres {
		a.closers = append(a.closers, a.catalog.FollowCatalogueChanges(nil, nil))
	}
	var stopJobs context.CancelFunc
	a.catalogJobs, stopJobs = context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, a.shutdownCloser("media catalogue", "catalogue", func() {
		stopJobs()
		a.catalog.Close()
	}))
	a.metadataSources = a.catalog.MetadataSources() // Catalog registers the TMDB adapter.
	a.metadataSources.Register(tvdb.NewCatalogSource(filepath.Join(a.opts.DataDir, "cache", "tvdb"), func() config.Catalog {
		return a.cfg.Read().Catalog
	}))
	a.metadataSources.Register(fanart.NewCatalogSource(func() config.Catalog {
		return a.cfg.Read().Catalog
	}))
	a.catalog.SetEpisodeOrderDefault(a.libraryEpisodeOrder)
	a.catalog.SetEpisodeOrderBatchDefault(a.libraryEpisodeOrders)
	a.catalog.SetMetadataSourceDefault(a.libraryMetadataSource)
	a.catalog.SetSourceIdentityRekey(func(ctx context.Context, tx *sql.Tx, old, next *core.Title, ranges []core.TitleKeyRange) (func(), error) {
		return a.rekeyTitleBindings(ctx, tx, old, next, ranges, false)
	})

	return nil
}

// tmdbLibraryDemand reports which media types have a live library drawing on
// the TMDB catalogue. Background TMDB work follows it, so deleting the last
// Movies library stops movie indexing and adding one back starts it again.
func (a *App) tmdbLibraryDemand() catalog.TMDBDemand {
	if a.libraries == nil {
		return catalog.TMDBDemand{Movies: true, Shows: true}
	}
	movies, shows := a.libraries.TMDBDemand(perftrace.WithOrigin(context.Background(), "tmdb library demand"))
	return catalog.TMDBDemand{Movies: movies, Shows: shows}
}
