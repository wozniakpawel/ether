package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

type orderFetchKey struct {
	show   core.RatingKey
	order  core.EpisodeOrder
	season int // -1 is the manifest
}

// A negative fetched stamp means the provider season changed and its
// replacement must bypass the provider cache. Zero means never fetched.
type orderSeason struct {
	artwork int
	core.SeasonSummary
	key     core.RatingKey
	fetched int64
}

func (c *Catalog) providerShow(ctx context.Context, show *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	var id int64
	switch source.ID() {
	case core.MetadataTMDB:
		id = show.IDs.TMDB
	case core.MetadataTVDB, core.MetadataFanart:
		id = show.IDs.TVDB
	}
	if id > 0 {
		return core.ProviderRef{Source: source.ID(), ID: strconv.FormatInt(id, 10), Type: core.TypeShow}, nil
	}
	ref := core.ProviderRef{Source: source.ID(), Type: core.TypeShow}
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM catalog_identity WHERE key=? AND provider=? AND kind=? ORDER BY seq LIMIT 1`, show.Key, source.ID(), core.KindShow).Scan(&ref.ID)
	if err == nil {
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	refs, err := source.FindByExternal(ctx, show.IDs, core.TypeShow)
	if err != nil {
		return ref, err
	}
	if len(refs) != 1 || refs[0].ID == "" || refs[0].Source != source.ID() || refs[0].Type != core.TypeShow {
		return ref, core.ErrNotFound
	}
	candidate, err := source.Lookup(ctx, refs[0])
	if err != nil {
		return ref, err
	}
	if candidate == nil || candidate.Type != core.TypeShow {
		return ref, core.ErrNotFound
	}
	ids, err := sourceReferenceIDs(refs[0], candidate.IDs)
	if err != nil || !matchIdentity(show.IDs, ids).compatible() {
		return ref, core.ErrMetadataIdentity
	}

	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return ref, err
	}
	defer tx.Rollback()
	if _, _, err := lockTitleRow(ctx, tx, show.Key, store.DialectOf(c.db) == store.Postgres); err != nil {
		return ref, err
	}
	_, match, err := titleIdentityAt(ctx, tx, show.Key, core.TypeShow, ids)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	if !match.compatible() {
		return ref, core.ErrMetadataIdentity
	}
	key, err := putSourceIdentity(ctx, tx, core.KindShow, source.ID(), refs[0].ID, show.Key, c.now().Unix())
	if err != nil {
		return ref, err
	}
	if key != show.Key {
		return ref, core.ErrNotFound
	}
	return refs[0], tx.Commit()
}

func (c *Catalog) orderManifest(ctx context.Context, show core.RatingKey, order core.EpisodeOrder) ([]orderSeason, int64, error) {
	return readOrderManifest(ctx, c.metadataReader(ctx), show, order)
}

func readOrderManifest(ctx context.Context, db identityQueryDB, show core.RatingKey, order core.EpisodeOrder) ([]orderSeason, int64, error) {
	var fetched int64
	err := store.ScanRead(ctx, db, `SELECT fetched_at FROM catalog_order_manifest WHERE show_key=? AND provider=? AND order_kind=?`, []any{show, order.Source, order.Kind}, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	rows, err := store.QueryRead(ctx, db, `SELECT s.season,s.season_key,s.title,s.summary,s.poster,s.air_date,s.episode_count,s.fetched_at,s.provider_id,COALESCE(t.manual_artwork,0) FROM catalog_order_seasons s LEFT JOIN catalog_titles t ON t.key=s.season_key WHERE s.show_key=? AND s.provider=? AND s.order_kind=? ORDER BY s.season`, show, order.Source, order.Kind)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	seasons := []orderSeason{}
	for rows.Next() {
		var row orderSeason
		if err := rows.Scan(&row.Season, &row.key, &row.Title, &row.Summary, &row.PosterPath, &row.AirDate, &row.EpisodeCount, &row.fetched, &row.Ref.ID, &row.artwork); err != nil {
			return nil, 0, err
		}
		row.Ref.Source, row.Ref.Type = order.Source, core.TypeSeason
		seasons = append(seasons, row)
	}
	return seasons, fetched, rows.Err()
}

func (c *Catalog) orderFresh(fetched int64) bool {
	return fetched > 0 && c.now().Sub(time.Unix(fetched, 0)) < c.staleAfter
}

type detachedOrderPublicationKey struct{}

// WithDetachedOrderPublication makes frontend reads publish missing order
// metadata on catalogue workers.
func WithDetachedOrderPublication(ctx context.Context) context.Context {
	return context.WithValue(ctx, detachedOrderPublicationKey{}, true)
}

func (c *Catalog) ensureOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder) ([]orderSeason, error) {
	seasons, stamp, err := c.orderManifest(ctx, show.Key, order)
	if err != nil || c.orderFresh(stamp) {
		return seasons, err
	}
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return seasons, nil
	}
	refreshKey := fmt.Sprintf("order-manifest:%d:%s:%s", show.Key, order.Source, order.Kind)
	if stamp == 0 && !scheduleRefresh(ctx) && core.ColdDetail(ctx, show.Key) {
		storedShow := cloneTitle(*show)
		err = c.waitForPublication(ctx, refreshKey, func(bg context.Context) error {
			return c.refreshOrderManifest(bg, &storedShow, order, source)
		})
	} else if !scheduleRefresh(ctx) && (ctx.Value(detachedOrderPublicationKey{}) == true || core.ColdDetail(ctx, show.Key) ||
		(noReadWait(ctx) && core.PublishedAvailability(ctx))) {
		// An interactive stored read can serve a stale manifest while the
		// refresh runs. A list keeps its short cold allowance.
		wait := time.Duration(0)
		if stamp == 0 {
			wait = hydrateWait
			ctx = WithReadWaitBudget(ctx, wait)
		}
		storedShow := cloneTitle(*show)
		err = c.hydrate(ctx, refreshKey, wait, func(ctx context.Context) error {
			return c.refreshOrderManifest(ctx, &storedShow, order, source)
		})
	} else {
		err = c.refreshOrderManifest(ctx, show, order, source)
	}
	if err != nil {
		if stamp != 0 && !scheduleRefresh(ctx) {
			return seasons, nil
		}
		return nil, err
	}
	seasons, _, err = c.orderManifest(ctx, show.Key, order)
	return seasons, err
}

func (c *Catalog) refreshOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder, source core.MetadataSource) error {
	_, err := c.orderFlights.Do(ctx, orderFetchKey{show.Key, order, -1}, func(ctx context.Context) (struct{}, error) {
		_, current, err := readOrderManifest(ctx, c.db, show.Key, order)
		if err != nil || c.orderFresh(current) {
			return struct{}{}, err
		}
		ref, err := c.providerShow(ctx, show, source)
		if err != nil {
			return struct{}{}, err
		}
		rows, err := source.Seasons(ctx, ref, order)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.storeOrderManifest(ctx, show, order, rows)
	})
	return err
}

func (c *Catalog) beginOrderWrite(ctx context.Context, show core.RatingKey) (*sql.Tx, error) {
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// SQLite starts an immediate transaction. PostgreSQL takes the same
	// parent lock as canonical writes before changing the order projections.
	if store.DialectOf(c.db) == store.Postgres {
		var locked int64
		locked, err = store.LockCatalogueShows(ctx, tx, []int64{int64(show)}, nil)
		if err == nil && locked == 0 {
			err = core.ErrNotFound
		}
	} else {
		var key core.RatingKey
		err = tx.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE key=? AND type='show'`, show).Scan(&key)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}

	if err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (c *Catalog) storeOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder, rows []core.SeasonSummary) error {
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeOrderManifest(ctx, tx, show, order, rows, c.now().Unix(), store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	c.hasEpisodeLayouts.Store(true)
	return nil
}

// A forced tree refresh publishes the manifest and all validated memberships
// together, so incomplete provider reads leave the last complete order intact.
func (c *Catalog) storeOrderTree(ctx context.Context, show *core.Title, order core.EpisodeOrder, summaries []core.SeasonSummary, episodes map[int][]core.EpisodeDetail) error {
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeOrderManifest(ctx, tx, show, order, summaries, c.now().Unix(), store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	seasons, _, err := readOrderManifest(ctx, tx, show.Key, order)
	if err != nil {
		return err
	}
	batch := make([]orderSeasonEpisodes, 0, len(seasons))
	for _, season := range seasons {
		batch = append(batch, orderSeasonEpisodes{season, episodes[season.Season]})
	}
	if err := c.writeOrderSeasons(ctx, tx, show, order, batch); err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	c.hasEpisodeLayouts.Store(true)
	return nil
}

func writeOrderManifest(ctx context.Context, tx *sql.Tx, show *core.Title, order core.EpisodeOrder, rows []core.SeasonSummary, now int64, postgres bool) error {
	seen := map[int]bool{}
	for _, row := range rows {
		if row.Season < 0 || seen[row.Season] {
			return fmt.Errorf("catalog: duplicate or invalid season in order")
		}
		seen[row.Season] = true
		var key core.RatingKey
		var previousID string
		err := tx.QueryRowContext(ctx, `SELECT season_key,provider_id FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, row.Season).Scan(&key, &previousID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if key != 0 && previousID != row.Ref.ID {
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND season=?`,
				show.Key, order.Source, order.Kind, row.Season); err != nil {
				return err
			}
			if order.Source == core.MetadataTVDB {
				// These values are observations from the season-number cache.
				row.AirDate, row.EpisodeCount = "", 0
			}
		}
		if key == 0 {
			if order.Kind == core.OrderAired && row.Season < 1000 && show.IDs.TMDB > 0 && !show.Key.Allocated() {
				key = core.SeasonKey(show.IDs.TMDB, row.Season)
			} else {
				id := fmt.Sprintf("%s:%s:%d", show.Key, order.Kind, row.Season)
				if row.Ref.ID != "" {
					id = fmt.Sprintf("%s:%s:%s", show.Key, order.Kind, row.Ref.ID)
				}
				key, err = putSourceIdentity(ctx, tx, core.KindSeason, order.Source, id, 0, now)
				if err != nil {
					return err
				}
			}
		}
		t := orderedSeasonTitle(show, order, orderSeason{SeasonSummary: row, key: key})
		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, key).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			if err = upsertOne(ctx, tx, t, upsertOpts{detail: true, postgres: postgres}, now); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if key.Allocated() {
			if err := saveAllocatedAncestry(ctx, tx, key, show.Key, show.Key, row.Season, 0); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,provider_id)
 VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(show_key,provider,order_kind,season) DO UPDATE SET
 season_key=excluded.season_key,title=excluded.title,summary=excluded.summary,poster=excluded.poster,
 air_date=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id OR (catalog_order_seasons.fetched_at<>-1 AND excluded.air_date<>'') THEN excluded.air_date ELSE catalog_order_seasons.air_date END,
 fetched_at=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id THEN -1 WHEN catalog_order_seasons.fetched_at=-1 THEN -1 WHEN excluded.episode_count>=0 AND catalog_order_seasons.episode_count<>excluded.episode_count THEN 0 ELSE catalog_order_seasons.fetched_at END,
 episode_count=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id OR (catalog_order_seasons.fetched_at<>-1 AND excluded.episode_count>=0) THEN excluded.episode_count ELSE catalog_order_seasons.episode_count END,provider_id=excluded.provider_id`,
			show.Key, order.Source, order.Kind, row.Season, key, row.Title, row.Summary, row.PosterPath, row.AirDate, row.EpisodeCount, row.Ref.ID)
		if err != nil {
			return err
		}
	}
	existing, err := tx.QueryContext(ctx, `SELECT season FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=?`, show.Key, order.Source, order.Kind)
	if err != nil {
		return err
	}
	var removed []int
	for existing.Next() {
		var n int
		if err := existing.Scan(&n); err != nil {
			existing.Close()
			return err
		}
		if !seen[n] {
			removed = append(removed, n)
		}
	}
	err = existing.Err()
	existing.Close()
	if err != nil {
		return err
	}
	for _, n := range removed {
		for _, table := range []string{"catalog_order_seasons", "catalog_order_episodes"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, n); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at) VALUES (?,?,?,?)
 ON CONFLICT(show_key,provider,order_kind) DO UPDATE SET fetched_at=excluded.fetched_at`, show.Key, order.Source, order.Kind, now)
	return err
}

func (c *Catalog) commitOrderWrite(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	c.writeGen.Add(1)
	return nil
}

func (c *Catalog) loadOrderedSeasonsLater(ctx context.Context, show *core.Title, order core.EpisodeOrder, seasons []orderSeason) error {
	pending := c.pendingOrderedSeasons(order, seasons)
	if len(pending) == 0 {
		return nil
	}
	job := c.startOrderedSeasonLoad(ctx, show, order, pending)
	for _, season := range pending {
		if season.fetched <= 0 {
			if job == nil {
				return core.ErrNotAvailable
			}
			select {
			case <-job.done:
				return job.err
			default:
				core.ReportPendingEpisodeList(ctx, show.Key)
				return nil
			}
		}
	}
	return nil
}

func (c *Catalog) pendingOrderedSeasons(order core.EpisodeOrder, seasons []orderSeason) []orderSeason {
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return nil
	}
	var pending []orderSeason
	for _, season := range seasons {
		if d := metadataDate(season.AirDate); !d.IsZero() && d.After(c.now()) {
			continue
		}
		if !c.orderFresh(season.fetched) {
			pending = append(pending, season)
		}
	}
	return pending
}

func (c *Catalog) startOrderedSeasonLoad(ctx context.Context, show *core.Title, order core.EpisodeOrder, pending []orderSeason) *hydration {
	needed := slices.ContainsFunc(pending, func(season orderSeason) bool { return season.fetched <= 0 })
	key := orderFetchKey{show.Key, order, -1}
	places := newSeasonPlaces(ctx)
	defer places.stop()
	c.hydrateMu.Lock()
	for {
		if job := c.orderedSeasonLoads[key]; job != nil {
			c.hydrateMu.Unlock()
			return job
		}
		if len(c.orderedSeasonLoads) < seasonLoadLimit || !needed {
			break
		}
		if err := places.waitLocked(ctx, c); err != nil {
			c.hydrateMu.Unlock()
			return nil
		}
	}
	if len(c.orderedSeasonLoads) >= seasonLoadLimit || ctx.Err() != nil || !c.beginBackground() {
		c.hydrateMu.Unlock()
		return nil
	}
	if c.orderedSeasonLoads == nil {
		c.orderedSeasonLoads = make(map[orderFetchKey]*hydration)
	}
	job := &hydration{done: make(chan struct{})}
	c.orderedSeasonLoads[key] = job
	c.hydrateMu.Unlock()
	storedShow := cloneTitle(*show)
	if needed {
		ctx = store.WithSQLiteWriterTurn(ctx)
	} else {
		// Every season is there already, only older than it should be.
		ctx = store.WithSQLiteBackgroundWriter(ctx)
	}
	bg, cancel := c.publicationContext(ctx)
	go func() {
		defer c.background.Done()
		defer cancel()
		defer func() {
			c.hydrateMu.Lock()
			delete(c.orderedSeasonLoads, key)
			close(job.done)
			c.signalHydrationChangeLocked()
			c.hydrateMu.Unlock()
		}()
		// The orchestrator owns a bounded background slot and joins each
		// order flight directly, without taking a global hydration slot.
		worker := core.WithColdDetail(bg, 0)
		for _, season := range pending {
			if worker.Err() != nil {
				job.err = worker.Err()
				return
			}
			job.err = errors.Join(job.err, c.ensureOrderSeason(worker, &storedShow, order, season))
		}
		if err := worker.Err(); err != nil {
			job.err = err
		}
	}()
	return job
}

func (c *Catalog) waitOrderedSeasons(ctx context.Context, show *core.Title, order core.EpisodeOrder, seasons []orderSeason) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := c.pendingOrderedSeasons(order, seasons)
	if len(pending) == 0 {
		return nil
	}
	job := c.startOrderedSeasonLoad(ctx, show, order, pending)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, season := range pending {
		if season.fetched <= 0 {
			if job == nil {
				return core.ErrNotAvailable
			}
			return waitSeasonLoad(ctx, job)
		}
	}
	return nil
}

func (c *Catalog) ensureOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason) error {
	if c.orderFresh(season.fetched) {
		return nil
	}
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return nil
	}
	ownedShow := cloneTitle(*show)
	load := func(ctx context.Context) error {
		show := &ownedShow
		_, err := c.orderFlights.Do(ctx, orderFetchKey{show.Key, order, season.Season}, func(ctx context.Context) (struct{}, error) {
			if err := c.db.QueryRowContext(ctx, `SELECT season_key,provider_id,fetched_at FROM catalog_order_seasons
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, season.Season).
				Scan(&season.key, &season.Ref.ID, &season.fetched); err != nil {
				return struct{}{}, err
			}
			if c.orderFresh(season.fetched) {
				return struct{}{}, nil
			}
			ref, err := c.providerShow(ctx, show, source)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, c.refreshOrderSeason(ctx, show, order, season, source, ref)
		})
		return err
	}
	var err error
	cold := core.ColdDetail(ctx, season.key) || core.ColdDetail(ctx, show.Key)
	if season.fetched <= 0 && !scheduleRefresh(ctx) && cold &&
		ctx.Value(hydrationPublicationKey{}) == nil {
		refresh := fmt.Sprintf("order-season:%d:%s:%s:%d", show.Key, order.Source, order.Kind, season.Season)
		err = c.waitForPublication(ctx, refresh, load)
	} else if !scheduleRefresh(ctx) && (ctx.Value(detachedOrderPublicationKey{}) == true || cold) {
		wait := time.Duration(0)
		if season.fetched <= 0 {
			wait = hydrateWait
			ctx = WithReadWaitBudget(ctx, wait)
		}
		refresh := fmt.Sprintf("order-season:%d:%s:%s:%d", show.Key, order.Source, order.Kind, season.Season)
		err = c.hydrate(ctx, refresh, wait, load)
	} else {
		err = load(ctx)
	}
	if err != nil && !scheduleRefresh(ctx) {
		var stamp int64
		if readErr := c.db.QueryRowContext(ctx, `SELECT fetched_at FROM catalog_order_seasons
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, season.Season).Scan(&stamp); readErr == nil && stamp > 0 {
			return nil
		}
	}
	return err
}

type orderSeasonEpisodes struct {
	season orderSeason
	rows   []core.EpisodeDetail
}

type orderMoves struct{ seasons map[int]bool }

func (*orderMoves) Error() string { return "Provider episodes changed seasons" }

func (c *Catalog) refreshOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason, source core.MetadataSource, ref core.ProviderRef) error {
	fetchCtx := ctx
	if season.fetched < 0 {
		fetchCtx = core.WithMetadataRefresh(ctx)
	}
	rows, err := source.Episodes(fetchCtx, ref, order, season.Season)
	if err != nil {
		return err
	}
	batch := []orderSeasonEpisodes{{season, rows}}
	err = c.storeOrderSeason(ctx, show, order, season, rows)
	var moves *orderMoves
	for errors.As(err, &moves) {
		// Re-read the requested season too, so all sides of a move come
		// from a fresh provider read (the usual request may use its cache).
		if len(batch) == 1 {
			fetchCtx = core.WithMetadataRefresh(ctx)
			batch[0].rows, err = source.Episodes(fetchCtx, ref, order, season.Season)
			if err != nil {
				return err
			}
		}
		seasons, _, readErr := c.orderManifest(ctx, show.Key, order)
		if readErr != nil {
			return readErr
		}
		for _, current := range seasons {
			if !moves.seasons[current.Season] {
				continue
			}
			rows, err := source.Episodes(fetchCtx, ref, order, current.Season)
			if err != nil {
				return err
			}
			batch = append(batch, orderSeasonEpisodes{current, rows})
			delete(moves.seasons, current.Season)
		}
		if len(moves.seasons) != 0 {
			return core.ErrNotFound
		}
		err = c.storeOrderSeasons(ctx, show, order, batch)
	}
	if err == nil {
		c.cacheReleaseCrosswalk(ctx, show, order)
	}
	return err
}

type matchEpisode struct {
	key        core.RatingKey
	ids        core.IDs
	number     core.EpisodeNumber
	name, date string
}

func (c *Catalog) storeOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason, rows []core.EpisodeDetail) error {
	return c.storeOrderSeasons(ctx, show, order, []orderSeasonEpisodes{{season, rows}})
}

func (c *Catalog) storeOrderSeasons(ctx context.Context, show *core.Title, order core.EpisodeOrder, batch []orderSeasonEpisodes) error {
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.writeOrderSeasons(ctx, tx, show, order, batch); err != nil {
		return err
	}
	return c.commitOrderWrite(tx)
}

func (c *Catalog) writeOrderSeasons(ctx context.Context, tx *sql.Tx, show *core.Title, order core.EpisodeOrder, batch []orderSeasonEpisodes) error {
	seasons := make(map[int]orderSeason, len(batch))
	firstAir := make(map[int]string, len(batch))
	refs := map[string]bool{}
	var rows []core.EpisodeDetail
	for _, item := range batch {
		season := item.season
		if _, exists := seasons[season.Season]; exists {
			return core.ErrNotAvailable
		}
		var key core.RatingKey
		var providerID string
		err := tx.QueryRowContext(ctx, `SELECT season_key,provider_id FROM catalog_order_seasons
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, season.Season).Scan(&key, &providerID)
		if err != nil {
			return err
		}
		if key != season.key || providerID != season.Ref.ID {
			return core.ErrNotAvailable
		}
		seasons[season.Season] = season
		seen := map[int]bool{}
		for _, row := range item.rows {
			if row.Season != season.Season || row.Episode < 0 || seen[row.Episode] || refs[row.Ref.ID] || row.Ref.ID == "" || row.Ref.Source != order.Source {
				return fmt.Errorf("catalog: invalid or duplicate provider episode")
			}
			seen[row.Episode], refs[row.Ref.ID] = true, true
			if date := firstAir[season.Season]; !metadataDate(row.AirDate).IsZero() && (date == "" || row.AirDate < date) {
				firstAir[season.Season] = row.AirDate
			}
		}
		rows = append(rows, item.rows...)
	}
	existing, err := tx.QueryContext(ctx, `SELECT key,tmdb_id,tvdb,imdb,season,episode,title,released_ts FROM catalog_titles WHERE show_key=? AND type='episode'`, show.Key)
	if err != nil {
		return err
	}
	var episodes []matchEpisode
	for existing.Next() {
		var row matchEpisode
		var released int64
		if err := existing.Scan(&row.key, &row.ids.TMDB, &row.ids.TVDB, &row.ids.IMDB, &row.number.Season, &row.number.Episode, &row.name, &released); err != nil {
			existing.Close()
			return err
		}
		if released != 0 {
			row.date = time.Unix(released, 0).UTC().Format(time.DateOnly)
		}
		episodes = append(episodes, row)
	}
	err = existing.Err()
	existing.Close()
	if err != nil {
		return err
	}
	// Lock in exact identities before considering any heuristic match.
	assigned := make([]core.RatingKey, len(rows))
	providerKeys := make([]core.RatingKey, len(rows))
	used := map[core.RatingKey]bool{}
	occupied := map[core.RatingKey]int{}
	taken, err := tx.QueryContext(ctx, `SELECT episode_key,season FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=?`, show.Key, order.Source, order.Kind)
	if err != nil {
		return err
	}
	for taken.Next() {
		var key core.RatingKey
		var number int
		if err := taken.Scan(&key, &number); err != nil {
			taken.Close()
			return err
		}
		if _, replacing := seasons[number]; !replacing {
			occupied[key], used[key] = number, true
		}
	}
	err = taken.Err()
	taken.Close()
	if err != nil {
		return err
	}
	facts := map[episodeMatchFact][]int{}
	pos := map[core.EpisodeNumber][]int{}
	for i, ep := range episodes {
		for _, item := range episodeFacts(ep.ids, ep.date, ep.name) {
			facts[item] = append(facts[item], i)
		}
		pos[ep.number] = append(pos[ep.number], i)
	}
	match := func(i int, candidates []int) {
		if assigned[i] != 0 {
			return
		}
		var key core.RatingKey
		for _, j := range candidates {
			e := episodes[j]
			if used[e.key] || !compatibleEpisodeIDs(e.ids, rows[i].IDs) {
				continue
			}
			if key != 0 {
				return
			}
			key = e.key
		}
		if key != 0 {
			assigned[i], used[key] = key, true
		}
	}
	moves := &orderMoves{seasons: map[int]bool{}}
	for i, row := range rows {
		key, err := sourceIdentity(ctx, tx, core.KindEpisode, order.Source, row.Ref.ID)
		if err == nil {
			if number, exists := occupied[key]; exists {
				moves.seasons[number] = true
				continue
			}
			if used[key] {
				return fmt.Errorf("catalog: episode repeated across provider season coordinates")
			}
			assigned[i], used[key] = key, true
			providerKeys[i] = key
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if len(moves.seasons) != 0 {
		return moves
	}
	for i, row := range rows {
		for _, item := range episodeFacts(row.IDs, "", "") {
			match(i, facts[item])
		}
	}
	for i, row := range rows {
		for _, item := range episodeFacts(core.IDs{}, row.AirDate, row.Title) {
			match(i, facts[item])
		}
	}
	for i, row := range rows {
		air := row.Aired
		if air == nil && order.Kind == core.OrderAired {
			air = &core.EpisodeNumber{Season: row.Season, Episode: row.Episode}
		}
		if air != nil {
			match(i, pos[*air])
		}
	}
	now := c.now().Unix()
	episodeByKey := make(map[core.RatingKey]matchEpisode, len(episodes))
	for _, e := range episodes {
		episodeByKey[e.key] = e
	}
	keys := make([]core.RatingKey, len(rows))
	mapped := make(map[core.RatingKey]bool, len(rows))
	for i, row := range rows {
		preferred := assigned[i]
		if preferred == 0 && order.Source == core.MetadataTMDB && row.Aired != nil && !show.Key.Allocated() &&
			show.IDs.TMDB > 0 && show.IDs.TMDB < 100_000_000 && episodeKeyFits(row.Aired.Season, row.Aired.Episode) {
			packed := core.EpisodeKey(show.IDs.TMDB, row.Aired.Season, row.Aired.Episode)
			if !used[packed] && !mapped[packed] {
				if previous, exists := episodeByKey[packed]; !exists || compatibleEpisodeIDs(previous.ids, row.IDs) {
					preferred = packed
				}
			}
		}
		key := providerKeys[i]
		if key == 0 {
			key, err = putSourceIdentity(ctx, tx, core.KindEpisode, order.Source, row.Ref.ID, preferred, now)
			if err != nil {
				return err
			}
		}
		if _, exists := occupied[key]; exists || mapped[key] {
			return fmt.Errorf("catalog: episode repeated across provider season coordinates")
		}
		keys[i], mapped[key] = key, true
	}
	for _, item := range batch {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, item.season.Season); err != nil {
			return err
		}
	}
	for i, row := range rows {
		season, key := seasons[row.Season], keys[i]
		if previous, ok := episodeByKey[key]; ok {
			ids := mergeSourceIDs(previous.ids, row.IDs)
			if ids != previous.ids {
				_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET tmdb_id=?,tvdb=?,imdb=? WHERE key=?`, ids.TMDB, ids.TVDB, ids.IMDB, key)
				if err != nil {
					return err
				}
			}
		} else {
			sn, en := row.Season, row.Episode
			if row.Aired != nil {
				sn, en = row.Aired.Season, row.Aired.Episode
			}
			t := core.Title{Key: key, Type: core.TypeEpisode, IDs: row.IDs, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title, ShowEpisodeCount: show.LeafCount, SeasonTitle: season.Title,
				Season: sn, Episode: en, Title: row.Title, Summary: row.Summary, StillPath: row.StillPath, Released: metadataDate(row.AirDate), Runtime: time.Duration(row.RuntimeMinutes) * time.Minute}
			if err := upsertOne(ctx, tx, t, upsertOpts{detail: true, postgres: store.DialectOf(c.db) == store.Postgres}, now); err != nil {
				return err
			}
		}
		if key.Allocated() {
			sn, en := row.Season, row.Episode
			if row.Aired != nil {
				sn, en = row.Aired.Season, row.Aired.Episode
			}
			if err := saveAllocatedAncestry(ctx, tx, key, show.Key, season.key, sn, en); err != nil {
				return err
			}
		}

		if err := insertOrderEpisode(ctx, tx, show.Key, order, key, row); err != nil {
			return err
		}
	}
	for _, item := range batch {
		n := item.season.Season
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_order_seasons SET fetched_at=?,episode_count=?,air_date=?
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, now, len(item.rows), firstAir[n], show.Key, order.Source, order.Kind, n); err != nil {
			return err
		}
	}
	return nil
}

func insertOrderEpisode(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder, key core.RatingKey, row core.EpisodeDetail) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date,title,summary,still,runtime_min) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		show, order.Source, order.Kind, row.Season, row.Episode, key, row.Absolute, row.AirDate, row.Title, row.Summary, row.StillPath, row.RuntimeMinutes)
	return err
}

type episodeMatchFact struct {
	kind  int
	value string
}

func episodeFacts(ids core.IDs, date, name string) []episodeMatchFact {
	var facts []episodeMatchFact
	if ids.TMDB > 0 {
		facts = append(facts, episodeMatchFact{1, strconv.FormatInt(ids.TMDB, 10)})
	}
	if ids.TVDB > 0 {
		facts = append(facts, episodeMatchFact{2, strconv.FormatInt(ids.TVDB, 10)})
	}
	if ids.IMDB != "" {
		facts = append(facts, episodeMatchFact{3, ids.IMDB})
	}
	if normalized := releaseparse.NormalizeTitle(name); date != "" && normalized != "" {
		facts = append(facts, episodeMatchFact{4, date + " " + normalized})
	}
	return facts
}

func compatibleEpisodeIDs(a, b core.IDs) bool {
	return (a.TMDB == 0 || b.TMDB == 0 || a.TMDB == b.TMDB) &&
		(a.TVDB == 0 || b.TVDB == 0 || a.TVDB == b.TVDB) &&
		(a.IMDB == "" || b.IMDB == "" || a.IMDB == b.IMDB)
}

func orderedSeasonTitle(show *core.Title, order core.EpisodeOrder, row orderSeason) core.Title {
	date := metadataDate(row.AirDate)
	t := core.Title{Key: row.key, Type: core.TypeSeason, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title, ParentKey: show.Key,
		ManualArtwork: row.artwork, Season: row.Season, Title: row.Title, SeasonTitle: row.Title, Summary: row.Summary, PosterPath: row.PosterPath, Released: date, ChildCount: max(row.EpisodeCount, 0), LeafCount: max(row.EpisodeCount, 0), EpisodeOrder: order}
	if row.fetched <= 0 {
		t.SeasonSummaryOnly = true
		t.SeasonSummaryEpisodeCount = t.ChildCount
	}
	id, _ := strconv.ParseInt(row.Ref.ID, 10, 64)
	switch order.Source {
	case core.MetadataTMDB:
		t.IDs.TMDB = id
	case core.MetadataTVDB:
		t.IDs.TVDB = id
	}

	if !date.IsZero() {
		t.Year = date.Year()
	}
	t.ContentRating, t.ContentRatingSource, t.Rating = show.ContentRating, show.ContentRatingSource, show.Rating
	t.Adult, t.ContentRatings, t.EnforcementRating = show.Adult, show.ContentRatings, show.EnforcementRating
	t.ShowYear, t.ShowOriginalTitle, t.BackdropPath = show.Year, show.OriginalTitle, show.BackdropPath
	t.Genres, t.Studios, t.Countries = show.Genres, show.Studios, show.Countries
	return t
}

func orderedSeason(seasons []orderSeason, n int) (orderSeason, bool) {
	i := sort.Search(len(seasons), func(i int) bool { return seasons[i].Season >= n })
	if i < len(seasons) && seasons[i].Season == n {
		return seasons[i], true
	}
	return orderSeason{}, false
}

// The first established ancestry remains available after coordinate changes.
// Effective numbering is read separately from the selected layout.
func saveAllocatedAncestry(ctx context.Context, tx *sql.Tx, key, show, parent core.RatingKey, season, episode int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode)
 VALUES (?,?,?,?,?,?) ON CONFLICT(key) DO NOTHING`, key, show, parent, key.Kind(), season, episode)
	return err
}
