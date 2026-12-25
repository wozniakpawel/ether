package catalog

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A library page's total (Plex totalSize, Jellyfin TotalRecordCount) is the
// number of titles its filter admits. Counting them walks every browsable
// title of the type, so a cache miss on a large library cost seconds.
//
// catalog_browse_tally keeps that number instead, per (type, genre, content
// rating rank), for the titles every library listing starts from: movies and
// series that are browsable, not adult and have a known release, and are
// settled: released by the release horizon (tally_pending.go keeps the
// members released after it out of the tally until they are). The empty
// genre row is every title of the type. A total is then a few tally rows,
// corrected over the titles where the listing's predicate and the tally's
// can disagree: the pending members due by now and the settled titles
// released within the hour (the "released by now" cut moves with the
// clock), the gate's evidence window, the availability hidden set and the
// viewer's excluded keys. Each is a short index range: the releases since
// the horizon last moved, the evidence window and the viewer's own sets,
// never the library or its upcoming catalogue.
//
// Writers append signed deltas to catalog_browse_tally_delta from triggers
// rather than update the few tally rows in place: every title write would
// otherwise queue on the same rows (PostgreSQL row locks held to commit),
// as catalog_genre_pairs avoids with per-title witnesses. A read sums the
// tally and the pending deltas in one statement; the catalogue's background
// loop folds deltas into the tally. Reads are exact either way.
//
// The tally depends only on stored rows, never on the viewer or settings:
// the triggers keep it exact in the same transaction as the write, and the
// clock reaches it only through the horizon, which the settle pass moves.
// tallyMemberSQL is a title's tally membership. alias is "NEW." or "OLD."
// in triggers and "t." in queries.
func tallyMemberSQL(a string) string {
	return a + "type IN ('movie','show') AND " + a + "browsable=1 AND " + a + "adult=0 AND " + a + "release_known=1"
}

var tallyBackfill = `
INSERT INTO catalog_browse_tally(type,genre,rating_rank,n)
 SELECT t.type,'',t.content_rating_rank,COUNT(*) FROM catalog_titles t WHERE ` + tallyMemberSQL("t.") + ` GROUP BY t.type,t.content_rating_rank
 UNION ALL
 SELECT t.type,g.genre,t.content_rating_rank,COUNT(*) FROM catalog_genres g JOIN catalog_titles t ON t.key=g.key WHERE g.genre<>'' AND ` + tallyMemberSQL("t.") + ` GROUP BY t.type,g.genre,t.content_rating_rank;`

// Title rows contribute to the total and to one row per stored genre.
func browseTitleDelta(alias, sign string) string {
	return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT ` + alias + `type,'',` + alias + `content_rating_rank,` + sign + ` WHERE ` + tallyMemberSQL(alias) + `;
 INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT ` + alias + `type,genre,` + alias + `content_rating_rank,` + sign + ` FROM catalog_genres WHERE key=` + alias + `key AND genre<>'' AND ` + tallyMemberSQL(alias) + `;`
}

func browseGenreDelta(alias, sign string) string {
	return `INSERT INTO catalog_browse_tally_delta(type,genre,rating_rank,d) SELECT t.type,` + alias + `genre,t.content_rating_rank,` + sign + ` FROM catalog_titles t WHERE t.key=` + alias + `key AND ` + alias + `genre<>'' AND ` + tallyMemberSQL("t.") + `;`
}

func init() {
	changed := `OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.browsable IS NOT NEW.browsable OR OLD.adult IS NOT NEW.adult OR OLD.release_known IS NOT NEW.release_known OR OLD.content_rating_rank IS NOT NEW.content_rating_rank`
	schema := `CREATE TABLE catalog_browse_tally(type TEXT NOT NULL, genre TEXT NOT NULL, rating_rank INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(type,genre,rating_rank));
CREATE TABLE catalog_browse_tally_delta(id INTEGER PRIMARY KEY, type TEXT NOT NULL, genre TEXT NOT NULL, rating_rank INTEGER NOT NULL, d INTEGER NOT NULL);
CREATE INDEX catalog_browse_tally_delta_dims ON catalog_browse_tally_delta(type,genre,rating_rank);` + tallyBackfill
	store.Register("catalog", 44, schema+`
CREATE TRIGGER catalog_browse_tally_title_insert AFTER INSERT ON catalog_titles BEGIN `+browseTitleDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_browse_tally_title_delete AFTER DELETE ON catalog_titles BEGIN `+browseTitleDelta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_browse_tally_title_update AFTER UPDATE OF key,type,browsable,adult,released_ts,content_rating_rank ON catalog_titles
WHEN `+changed+` BEGIN `+browseTitleDelta("OLD.", "-1")+` `+browseTitleDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_browse_tally_genre_insert AFTER INSERT ON catalog_genres BEGIN `+browseGenreDelta("NEW.", "1")+` END;
CREATE TRIGGER catalog_browse_tally_genre_delete AFTER DELETE ON catalog_genres BEGIN `+browseGenreDelta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_browse_tally_genre_update AFTER UPDATE ON catalog_genres BEGIN `+browseGenreDelta("OLD.", "-1")+` `+browseGenreDelta("NEW.", "1")+` END;`)
	// PostgreSQL runs row triggers at the end of the statement under READ
	// COMMITTED, so a genre write and a concurrent write to its title could
	// each miss the other's uncommitted row. A genre trigger first takes a
	// share lock on its title: it waits for a title write in flight and
	// then reads the committed row, and a later title write waits for the
	// genre write's commit before its own trigger reads the genres. The
	// migration excludes old-version writers until the backfill and the
	// triggers are visible together.
	pgChanged := pgDistinct(changed)
	store.RegisterDialect("catalog", 44, store.Postgres, `LOCK TABLE catalog_titles, catalog_genres IN SHARE ROW EXCLUSIVE MODE;
CREATE TABLE catalog_browse_tally(type TEXT NOT NULL, genre TEXT NOT NULL, rating_rank BIGINT NOT NULL, n BIGINT NOT NULL, PRIMARY KEY(type,genre,rating_rank));
CREATE TABLE catalog_browse_tally_delta(id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, type TEXT NOT NULL, genre TEXT NOT NULL, rating_rank BIGINT NOT NULL, d BIGINT NOT NULL);
CREATE INDEX catalog_browse_tally_delta_dims ON catalog_browse_tally_delta(type,genre,rating_rank);`+tallyBackfill+`
CREATE FUNCTION catalog_browse_tally_title() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' THEN `+browseTitleDelta("OLD.", "-1")+` END IF;
IF TG_OP<>'DELETE' THEN `+browseTitleDelta("NEW.", "1")+` END IF;
RETURN NULL; END $$;
CREATE FUNCTION catalog_browse_tally_genre() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF TG_OP<>'INSERT' THEN PERFORM 1 FROM catalog_titles WHERE key=OLD.key FOR SHARE; `+browseGenreDelta("OLD.", "-1")+` END IF;
IF TG_OP<>'DELETE' THEN PERFORM 1 FROM catalog_titles WHERE key=NEW.key FOR SHARE; `+browseGenreDelta("NEW.", "1")+` END IF;
RETURN NULL; END $$;
CREATE TRIGGER catalog_browse_tally_title AFTER INSERT OR DELETE ON catalog_titles FOR EACH ROW EXECUTE FUNCTION catalog_browse_tally_title();
CREATE TRIGGER catalog_browse_tally_title_update AFTER UPDATE OF key,type,browsable,adult,released_ts,content_rating_rank ON catalog_titles
 FOR EACH ROW WHEN (`+pgChanged+`) EXECUTE FUNCTION catalog_browse_tally_title();
CREATE TRIGGER catalog_browse_tally_genre AFTER INSERT OR DELETE OR UPDATE ON catalog_genres FOR EACH ROW EXECUTE FUNCTION catalog_browse_tally_genre();`)
	// A logical restore rebuilds the tally from the restored titles.
	store.RegisterLocalTable("catalog_browse_tally")
	store.RegisterLocalTable("catalog_browse_tally_delta")
	store.RegisterRestore("catalog_browse_tally", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				_, err := tx.ExecContext(ctx, "TRUNCATE catalog_browse_tally, catalog_browse_tally_delta;"+tallyBackfill)
				return err
			}
			return rebuildBrowseTally(ctx, tx)
		}, nil
	}, "catalog_browse_tally", "catalog_browse_tally_delta")
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func rebuildBrowseTally(ctx context.Context, db execer) error {
	for _, q := range []string{`DELETE FROM catalog_browse_tally_delta`, `DELETE FROM catalog_browse_tally`} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	for _, q := range strings.Split(strings.TrimSpace(tallyBackfill), ";") {
		if q = strings.TrimSpace(q); q == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// RebuildLibraryCounts recounts the trigger-kept library totals (the browse
// and dashboard tallies and the series' episode rating histograms) from the
// stored titles and credits, including facet identifiers and people ranks,
// for a bulk load that set the catalogue's triggers aside (the performance
// fixture). now is the catalogue's clock: the members released after it are
// pending, so a fixture on a fixed clock settles against that clock.
func RebuildLibraryCounts(ctx context.Context, db *sql.DB, now time.Time) error {
	return rebuildLibraryCounts(ctx, db, now, true)
}

// RebuildPostgresStagingCounts omits the SQLite-only credit ranking index
// from a staging database whose rows are copied into PostgreSQL.
func RebuildPostgresStagingCounts(ctx context.Context, db *sql.DB, now time.Time) error {
	return rebuildLibraryCounts(ctx, db, now, false)
}

func rebuildLibraryCounts(ctx context.Context, db *sql.DB, now time.Time, includePersonRank bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := clearUnairedOffline(ctx, tx, store.DialectOf(db)); err != nil {
		return err
	}
	if err := rebuildBrowseTally(ctx, tx); err != nil {
		return err
	}
	if err := rebuildBrowsableCount(ctx, tx); err != nil {
		return err
	}
	if err := rebuildOwnerTagCounts(ctx, tx); err != nil {
		return err
	}
	if err := rebuildStatsTally(ctx, tx); err != nil {
		return err
	}
	if err := rebuildFacetTally(ctx, tx); err != nil {
		return err
	}
	for _, q := range []string{`DELETE FROM catalog_show_episode_ratings`, showEpisodeRatingsBackfill} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// The members released after now are pending (tally_pending.go):
	// their rows come back out of the counts just rebuilt.
	if err := stagePendingOffline(ctx, tx, store.DialectOf(db), now.Unix()); err != nil {
		return err
	}
	if err := rebuildEpisodeLibraryCount(ctx, tx); err != nil {
		return err
	}
	if err := rebuildAiredLibraryCounts(ctx, tx, store.DialectOf(db)); err != nil {
		return err
	}
	if err := rebuildFacetIDs(ctx, tx); err != nil {
		return err
	}
	sqlite := store.DialectOf(db) == store.SQLite
	if err := rebuildFranchiseTally(ctx, tx, sqlite, !sqlite); err != nil {
		return err
	}
	if sqlite && includePersonRank {
		if err := rebuildPersonTitleRank(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func rebuildAiredLibraryCounts(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if installed, err := showAiredInstalled(ctx, tx, dialect); err != nil || !installed {
		return err
	}
	if err := rebuildShowAired(ctx, tx); err != nil {
		return err
	}
	return stageUnairedOffline(ctx, tx, dialect)
}

// pgDistinct spells a trigger WHEN clause's null-safe comparisons for
// PostgreSQL.
func pgDistinct(sqlite string) string {
	return strings.ReplaceAll(sqlite, " IS NOT ", " IS DISTINCT FROM ")
}

// One fold transaction moves at most tallyHold's rows, sized by the hold
// measured (write_hold.go), so it never holds the write lock for long after
// a bulk ingestion: a fixed 20,000 held it for seconds on a small host (#804).

// libraryTally is a trigger-kept count table folded by the background
// loop: name holds the counts, name+"_delta" the pending signed deltas, and
// dims is its key.
type libraryTally struct{ name, dims string }

var libraryTallies = []libraryTally{
	{"catalog_browse_tally", "type,genre,rating_rank"},
	{"catalog_stats_tally", "kind,browsable,home,year_pending"},
	{"catalog_facet_tally", "type,facet,value,rating_rank"},
	{"catalog_franchise_counts", "id"},
}

// foldLibraryTallies moves every tally's pending deltas into it, one
// bounded chunk per transaction, and reports how many it moved. A
// concurrent read sees the deltas before or after the fold, never both or
// neither.
func (c *Catalog) foldLibraryTallies(ctx context.Context) (int64, error) {
	var moved int64
	for _, tally := range libraryTallies {
		for ctx.Err() == nil {
			var pending int
			err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+tally.name+`_delta LIMIT 1) p`).Scan(&pending)
			if err != nil {
				return moved, err
			}
			if pending == 0 {
				break
			}
			limit := tallyWriteRows
			var n int64
			err = store.GiveWayToSaves(ctx, c.db, func(ctx context.Context) (err error) {
				n, err = c.foldTallyChunk(ctx, tally, limit)
				return err
			})
			if err != nil {
				return moved, err
			}
			moved += n
			if n < int64(limit) {
				break
			}
		}
	}
	// The franchises' known counts (franchise_known.go).
	for ctx.Err() == nil {
		n, err := c.foldFranchiseKnown(ctx, tallyWriteRows)
		if err != nil {
			return moved, err
		}
		moved += n
		if n < int64(tallyWriteRows) {
			break
		}
	}
	return moved, ctx.Err()
}

func (c *Catalog) foldTallyChunk(ctx context.Context, tally libraryTally, limit int) (n int64, err error) {
	d := store.DialectOf(c.db)
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	table, delta, dims := tally.name, tally.name+"_delta", tally.dims
	if d == store.Postgres {
		// One statement deletes the deltas it adds, so a delta committed
		// meanwhile is either moved whole or left for the next fold. The
		// lock keeps two nodes' folds from crossing on the tally rows.
		if err := store.LockKey(ctx, d, tx, strings.ReplaceAll(table, "_", "-")+"-fold"); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx, `WITH moved AS (DELETE FROM `+delta+` WHERE id IN (SELECT id FROM `+delta+` ORDER BY id LIMIT ?) RETURNING `+dims+`,d),
summed AS (INSERT INTO `+table+`(`+dims+`,n) SELECT `+dims+`,SUM(d) FROM moved GROUP BY `+dims+` ORDER BY `+dims+`
 ON CONFLICT(`+dims+`) DO UPDATE SET n=`+table+`.n+excluded.n)
SELECT COUNT(*) FROM moved`, limit).Scan(&n); err != nil {
			return 0, err
		}
	} else {
		var hi int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM (SELECT id FROM `+delta+` ORDER BY id LIMIT ?) p`, limit).Scan(&hi); err != nil {
			return 0, err
		}
		if hi == 0 {
			return 0, nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+dims+`,n)
 SELECT `+dims+`,SUM(d) FROM `+delta+` WHERE id<=? GROUP BY `+dims+`
 ON CONFLICT(`+dims+`) DO UPDATE SET n=`+table+`.n+excluded.n`, hi); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM `+delta+` WHERE id<=?`, hi)
		if err != nil {
			return 0, err
		}
		n, _ = res.RowsAffected()
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE n=0`); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// foldLibraryTalliesLoop folds the tallies' deltas and names new facet
// values when a catalogue write wakes it (catalogueWriteGeneration.Add),
// and settles the pending set at the next pending release
// (tally_pending.go). There is no ticker: an idle server never polls.
// Deltas a write left unfolded only lengthen reads, which add them.
func (c *Catalog) foldLibraryTalliesLoop(ctx context.Context) {
	// The first pass folds and settles what an earlier process left.
	release := time.NewTimer(0)
	release.Stop()
	defer release.Stop()
	fold := func() int64 {
		c.tallyFoldRuns.Add(1)
		moved, err := c.foldLibraryTallies(ctx)
		if err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: fold library totals", "err", err)
		}
		return moved
	}
	wrote, due := true, true
	for {
		var moved int64
		if wrote {
			moved = fold()
		}
		if due || moved > 0 || wrote && store.DialectOf(c.db) == store.Postgres && c.tallyUnairedLive(ctx) {
			// A fold moved writes, which may have marked titles pending or
			// left stragglers; or a release came due. Settling gives the
			// released titles' rows back as deltas, folded at once.
			settled, next, err := c.settleTallyPending(ctx)
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warn("catalog: settle released titles in library totals", "err", err)
				}
			} else {
				armReleaseTimer(release, c.now(), next)
			}
			if settled > 0 {
				fold()
			}
		}
		if wrote {
			if _, err := c.nameQueuedFacets(ctx); err != nil && ctx.Err() == nil {
				c.log.Warn("catalog: name new studios and people", "err", err)
			}
		}
		if hook := c.tallyFoldPassed; hook != nil {
			hook()
		}
		wrote, due = false, false
		select {
		case <-ctx.Done():
			return
		case <-c.writeGen.folds:
			wrote = true
		case <-release.C:
			due = true
		}
	}
}

// armReleaseTimer sets t to fire at next, the earliest pending release, or
// stops it when nothing is pending. A release already due (a title the last
// pass skipped because a writer held it) is retried by the next fold that
// moves its write, or a minute later.
func armReleaseTimer(t *time.Timer, now time.Time, next int64) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	if next == 0 {
		return
	}
	wait := time.Unix(next, 0).Sub(now)
	if wait <= 0 {
		wait = time.Minute
	}
	t.Reset(wait)
}

// tallyShape is what of a browse filter the tally answers directly.
type tallyShape struct {
	types   []string
	genre   string
	country string // a single country filter, answered by catalog_facet_tally
	// studioNames is one positive studio filter's name vocabulary subquery,
	// answered by catalog_facet_tally's studio rows (summed over the names
	// it returns) rather than counting every matching title.
	studioNames     string
	studioNamesArgs []any
	// years is a year range (yearLo..yearHi, 0 for open), answered by
	// catalog_facet_tally's year rows.
	years          bool
	yearLo, yearHi int
	// yearSet is a list of years (Jellyfin's Years=1984,1999), answered
	// by the same year rows.
	yearSet []int
	// first is a sort-name range on jump-bar bucket edges (Plex
	// firstCharacter, Jellyfin NameStartsWith=B / NameLessThan=A),
	// answered by catalog_facet_tally's 'first' rows for those buckets.
	first  []any
	names  sortNameRange
	ranked bool
	// airedShows is a series scope under the date fallback's "has aired"
	// gate (GateShowAired): outside its exceptions (tallyUnsettled) every
	// tally series passes it.
	airedShows bool
	// unaired: every settled series not aired by H is marked and adds its
	// rows again under 'show_unaired' (tally_unaired.go), which a read
	// subtracts, so only the bounded aired arms are re-checked.
	unaired bool
	lo, hi  int
	// pending: members released after the horizon are kept out of the
	// tally (tally_pending.go), so a title counts as a member only when
	// settled; staged: every such member is pending, so the release
	// correction is the pending rows due by now.
	pending, staged bool
}

// tallyShape reports whether f's predicate, outside the titles tallyTotal
// re-checks, is exactly tally membership plus the shape's dimensions.
// Anything else (owner or viewer rules, blocked genres, share allow lists,
// rare filters, digital-mode movie gating outside the availability paging)
// is counted directly.
func (c *Catalog) tallyShape(f core.Filter) (tallyShape, bool) {
	var s tallyShape
	if f.GateShowAired && f.Type != core.TypeMovie && f.ShowGateCutoff != 0 {
		// An older series passes once catalog_show_aired's instant has
		// passed; the others are re-checked by the predicate itself.
		if ready, err := store.Applied(context.Background(), c.db, showAiredComponent, showAiredVersion); err != nil || !ready {
			return s, false
		}
		s.airedShows = true
	}
	switch f.Type {
	case core.TypeMovie, core.TypeShow:
		s.types = []string{string(f.Type)}
	case "":
		s.types = []string{string(core.TypeMovie), string(core.TypeShow)}
	default:
		return s, false
	}
	moviesOnlyGate := false
	cfg := c.config()
	if cfg.ReleaseMode == config.ModeDigital && !(f.DigitalDiscovery && f.HiddenMovieSeq != 0) {
		moviesOnlyGate = true
	}
	if f.DigitalDiscovery && f.HiddenMovieSeq == 0 {
		moviesOnlyGate = true
	}
	if moviesOnlyGate && f.Type != core.TypeShow {
		// The home-release window gates movies on dates the tally does not
		// keep; series pass it unconditionally.
		return s, false
	}
	switch {
	case len(f.Genres) > 1:
		return s, false
	case len(f.Genres) == 1:
		if f.Genres[0] == "" {
			return s, false
		}
		s.genre = f.Genres[0]
	}
	if f.Kids {
		if s.genre != "" && s.genre != "Kids" {
			return s, false
		}
		s.genre = "Kids"
	}
	switch {
	case len(f.Countries) > 1 || len(f.Countries) == 1 && (f.Countries[0] == "" || s.genre != ""):
		return s, false
	case len(f.Countries) == 1:
		s.country = f.Countries[0]
	}
	// Studio tally rows overlap when a title has more than one selected studio.
	if len(f.Studios) > 0 {
		return s, false
	}
	if f.Studio != "" || len(f.StudioFilters) > 0 {
		// A dense studio filter is the one filter whose direct count walks
		// the whole matching set; its total comes from the studio tally rows
		// instead. Only as the filter's sole dimension, mirroring country.
		if s.genre != "" || s.country != "" {
			return s, false
		}
		names, namesArgs, ok := c.positiveStudioNames(f)
		if !ok {
			return s, false
		}
		s.studioNames, s.studioNamesArgs = names, namesArgs
	}
	if f.YearFrom > 0 || f.YearTo > 0 {
		if s.genre != "" || s.country != "" || s.studioNames != "" {
			return s, false
		}
		s.years, s.yearLo, s.yearHi = true, f.YearFrom, f.YearTo
	}
	if len(f.Years) > 0 {
		if s.genre != "" || s.country != "" || s.studioNames != "" || s.years {
			return s, false
		}
		s.yearSet = slices.Compact(slices.Sorted(slices.Values(f.Years)))
	}
	if names := sortNameRangeOf(f); names.bounded {
		buckets, ok := jumpBuckets(names)
		if !ok || s.genre != "" || s.country != "" || s.studioNames != "" || s.years || s.yearSet != nil {
			return s, false
		}
		s.first, s.names = buckets, names
	}
	s.lo, s.hi = 0, int(^uint(0)>>1)
	s.pending = c.tallyPendingLive(context.Background())
	s.staged = s.pending && c.tallyPendingReady(context.Background())
	s.unaired = s.airedShows && s.staged && c.tallyUnairedReady(context.Background())
	if f.MaxContentRating != "" {
		level := contentrating.EnforceLevelOf(f.MaxContentRating)
		if level == contentrating.Unrated || (f.SaferPlexRating && c.saferRating != nil) {
			return s, false
		}
		s.ranked, s.lo, s.hi = true, max(s.lo, 1), min(s.hi, int(level))
	}
	if f.MinContentRating != "" {
		level := contentrating.EnforceLevelOf(f.MinContentRating)
		if level == contentrating.Unrated {
			return s, false
		}
		s.ranked, s.lo = true, max(s.lo, int(level), 1)
	}
	if !f.CatalogCandidates {
		if policy := c.viewerFilter(f.CatalogViewerID, false); policy != nil {
			if q, _ := policy.SQLHidden(); q != "0=1" {
				return s, false
			}
		}
	}
	if f.IncludeKeys != nil {
		// Even empty: browseWhere matches nothing for an empty list.
		return s, false
	}
	if f.CollectionMembers != 0 {
		// A collection's membership is a semi-join the tally tables do not
		// keep; the count reads the page predicate instead.
		return s, false
	}
	rest := f
	// A full TMDB source makes the source union unrestricted, just as in
	// browseWhere. It must not disable the maintained totals and facets.
	for _, source := range rest.CatalogueSources {
		if source == "tmdb-movies" || source == "tmdb-tv" {
			rest.CatalogueSources = nil
			break
		}
	}
	// A manual-library scope differs only on owner-authored rows. Recheck
	// those alongside the other exceptions to the maintained tally.
	rest.ManualLibraryID = 0
	rest.Type, rest.Genres, rest.Kids, rest.Countries = "", nil, false, nil
	rest.Studio, rest.StudioFilters = "", nil
	rest.YearFrom, rest.YearTo, rest.Years = 0, 0, nil
	rest.FirstCharacter, rest.NameStartsWith, rest.NameStartsWithOrGreater, rest.NameLessThan = "", "", "", ""
	rest.MaxContentRating, rest.MinContentRating, rest.SaferPlexRating = "", "", false
	rest.CatalogCandidates, rest.CatalogViewerID, rest.CatalogRuleRevision = false, 0, 0
	// LocalOnly changes how Browse fetches candidates and plans keyword
	// probes. It adds no membership predicate to browseWhere.
	rest.LocalOnly = false
	rest.DigitalDiscovery, rest.DigitalDateEvidence, rest.HomeReleaseOffsetDays, rest.AvailabilityKeepKeys = false, false, 0, nil
	clearGateFields(&rest)
	rest.HiddenMovieSeq, rest.HiddenShowSeq, rest.HiddenEpisodeSeq = 0, 0, 0
	rest.ExcludeKeys, rest.KnownAddedDate = nil, false
	return s, filterUnset(rest)
}

// filterUnset reports whether every field of f is unset; an empty slice is
// unset, as browseWhere treats every slice but IncludeKeys. A field added to core.Filter later is
// therefore counted directly until tallyShape learns it.
func filterUnset(f core.Filter) bool {
	v := reflect.ValueOf(f)
	for i := range v.NumField() {
		field := v.Field(i)
		switch field.Kind() {
		case reflect.Slice, reflect.Map:
			if field.Len() > 0 {
				return false
			}
		default:
			if !field.IsZero() {
				return false
			}
		}
	}
	return true
}

// tallyTotal answers a browse total from the tally when tallyShape admits
// the filter; where and args are browseWhere(f). ok is false otherwise.
//
// For a title outside U (released by now, not in an availability hidden
// set the filter reads, not excluded by key), browseWhere holds exactly
// when the title is a tally member matching the shape. So
//
//	total = tally(shape) - |U ∩ member(shape)| + |U ∩ where|
//
// U is read from the release, hidden-key, title-key and manual-title indexes.
func (c *Catalog) tallyTotal(ctx context.Context, f core.Filter, where string, args []any) (int, bool, error) {
	if core.BoundedItemTotals(ctx) && (f.Group != nil || len(f.ExtraRules) != 0) {
		// These shapes subtract an exact count of watch or policy matches
		// from the tally. Use the listing's capped count for the final predicate.
		return 0, false, nil
	}
	if g := f.Group; g != nil && unwatchedOnly(*g) {
		// Unwatched titles are the listing's titles less the ones the
		// viewer watched: the tally, less a count over the viewer's own
		// watch rows, never a walk of the library.
		all := f
		all.Group = nil
		allWhere, allArgs, err := c.browseWhere(ctx, all)
		if err != nil {
			return 0, false, err
		}
		total, ok, err := c.tallyTotal(ctx, all, allWhere, allArgs)
		if err != nil || !ok {
			return 0, ok, err
		}
		var watched int
		wSQL, wArgs := c.watchedKeysForTypeSQL(all.Type, g.UserID)
		if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM catalog_titles t WHERE t.key IN (`+wSQL+`) AND `+allWhere, append(wArgs, allArgs...), &watched); err != nil {
			return 0, false, err
		}
		return total - watched, true, nil
	}
	if len(f.ExtraRules) > 0 && (f.ExtraFallback == "" || f.ExtraFallback == "show") {
		base := f
		base.ExtraRules = nil
		base.ExtraFallback = ""
		if _, ok := c.tallyShape(base); ok {
			extra, err := c.compileLibraryRulesModeForViewer(ctx, f.ExtraRules, f.ExtraFallback, false, f.CatalogViewerID)
			if err != nil {
				return 0, false, err
			}
			extra = extra.ForDialect(store.DialectOf(c.db))
			if keySQL, keyArgs, ok := extra.SQLHiddenKeys(f.Type); ok {
				baseWhere, baseArgs, err := c.browseWhere(ctx, base)
				if err != nil {
					return 0, false, err
				}
				baseTotal, tallyOK, err := c.tallyTotal(ctx, base, baseWhere, baseArgs)
				if err != nil || !tallyOK {
					return 0, tallyOK, err
				}
				if extra.Passive() || keySQL == "" {
					return baseTotal, true, nil
				}
				hiddenSQL, hiddenArgs := extra.SQLHidden()
				if f.Type != "" {
					hiddenSQL, hiddenArgs = extra.SQLHiddenForType(f.Type)
				}
				var hidden int
				allArgs := make([]any, 0, len(keyArgs)+len(baseArgs)+len(hiddenArgs))
				allArgs = append(allArgs, keyArgs...)
				allArgs = append(allArgs, baseArgs...)
				allArgs = append(allArgs, hiddenArgs...)
				if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM catalog_titles t WHERE t.key IN (`+keySQL+`) AND (`+baseWhere+`) AND (`+hiddenSQL+`)`, allArgs, &hidden); err != nil {
					return 0, false, err
				}
				return baseTotal - hidden, true, nil
			}
		}
	}
	s, ok := c.tallyShape(f)
	if !ok {
		return 0, false, nil
	}
	table, dims, dimArgs, member, memberArgs := "catalog_browse_tally", "", []any(nil), "", []any(nil)
	switch {
	case s.country != "":
		table = "catalog_facet_tally"
		dims, dimArgs, member, memberArgs = s.facetDims("country", s.country)
	case s.studioNames != "":
		// A positive studio filter: sum the studio tally rows of the name
		// the vocabulary subquery returns, never counting each title. Only
		// when it matches a single name: a title carrying two matching
		// studios would be counted twice across their rows, where the
		// listing counts it once. A substring matching several names is
		// counted directly (rare next to an exact studio name).
		var names int
		if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM (`+s.studioNames+`) AS studio_names`, s.studioNamesArgs, &names); err != nil {
			return 0, false, err
		}
		if names > 1 {
			return 0, false, nil
		}
		table = "catalog_facet_tally"
		dims, dimArgs, member, memberArgs = s.facetDims("studio", "")
		dims += ` AND value IN (` + s.studioNames + `)`
		dimArgs = append(dimArgs, s.studioNamesArgs...)
		member += ` AND EXISTS (SELECT 1 FROM catalog_studios st WHERE st.key=t.key AND st.studio IN (` + s.studioNames + `))`
		memberArgs = append(memberArgs, s.studioNamesArgs...)
	case s.first != nil:
		// An alphabet jump: the jump-bar rows of the buckets it spans.
		table = "catalog_facet_tally"
		dims, dimArgs, member, memberArgs = s.facetDims("first", "")
		dims += ` AND value IN (` + placeholders(len(s.first)) + `)`
		dimArgs = append(dimArgs, s.first...)
		names, namesArgs := s.names.sql("t.sort_title")
		member += ` AND ` + names
		memberArgs = append(memberArgs, namesArgs...)
	case s.years:
		// A year or decade filter: the year rows in the range.
		table = "catalog_facet_tally"
		dims, dimArgs, member, memberArgs = s.facetDims("year", "")
		lo, hi := max(s.yearLo, 1), s.yearHi
		if hi <= 0 {
			hi = int(^uint32(0) >> 1)
		}
		dims += ` AND CAST(value AS INTEGER)>=? AND CAST(value AS INTEGER)<=?`
		dimArgs = append(dimArgs, lo, hi)
		member += ` AND t.year>=? AND t.year<=? AND t.year>0`
		memberArgs = append(memberArgs, lo, hi)
	case s.yearSet != nil:
		table = "catalog_facet_tally"
		dims, dimArgs, member, memberArgs = s.facetDims("year", "")
		dims += ` AND CAST(value AS INTEGER) IN (` + placeholders(len(s.yearSet)) + `)`
		member += ` AND t.year IN (` + placeholders(len(s.yearSet)) + `)`
		for _, y := range s.yearSet {
			dimArgs = append(dimArgs, y)
			memberArgs = append(memberArgs, y)
		}
	default:
		dims, dimArgs, member, memberArgs = s.genreDims()
	}
	unsettled, unsettledArgs := c.tallyUnsettled(s, f)
	keyed := s.unaired && store.DialectOf(c.db) == store.Postgres
	rows, rowArgs := s.tallyRows("", table, dims, dimArgs)
	query := `SELECT (SELECT CAST(COALESCE(SUM(n),0) AS BIGINT) FROM (` + rows + `) tally)
 + (SELECT COUNT(CASE WHEN ` + where + ` THEN 1 END) - COUNT(CASE WHEN ` + member + ` THEN 1 END)` + s.unairedCount(member) + tallyCorrectionFrom(unsettled, "", keyed) + `)`
	all := make([]any, 0, len(rowArgs)+len(args)+2*len(memberArgs)+len(unsettledArgs))
	all = append(append(append(append(all, rowArgs...), args...), memberArgs...), s.unairedArgs(memberArgs)...)
	all = append(all, unsettledArgs...)
	var total int
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), query, all, &total); err != nil {
		return 0, false, err
	}
	return total, true, nil
}

// unwatchedOnly reports whether g is a viewer's "unwatched" state filter
// and nothing else.
func unwatchedOnly(g core.FilterGroup) bool {
	wantUnwatched := (g.Unwatched != nil && *g.Unwatched && g.Watched == nil) ||
		(g.Watched != nil && !*g.Watched && g.Unwatched == nil)
	return wantUnwatched && g.UserID > 0 && g.InProgress == nil && g.History == nil && g.Favorite == nil && g.Watchlist == nil && g.LastViewedAfter == 0 && g.LastViewedBefore == 0 &&
		g.OnWatchlist == nil && g.StateField == "" && !g.ParentOnly && g.Scope == "" && !g.MatchNone && g.Operator == "" && g.Filter == nil && len(g.Children) == 0
}

// watchedOnly reports whether g is a viewer's "watched" state filter and
// nothing else (accepting both Watched=true and Unwatched=false).
func watchedOnly(g core.FilterGroup) bool {
	wantWatched := (g.Watched != nil && *g.Watched && g.Unwatched == nil) ||
		(g.Unwatched != nil && !*g.Unwatched && g.Watched == nil)
	return wantWatched && g.UserID > 0 && g.InProgress == nil && g.History == nil && g.Favorite == nil && g.Watchlist == nil && g.LastViewedAfter == 0 && g.LastViewedBefore == 0 &&
		g.OnWatchlist == nil && g.StateField == "" && !g.ParentOnly && g.Scope == "" && !g.MatchNone && g.Operator == "" && g.Filter == nil && len(g.Children) == 0
}

// genreDims is the browse tally's WHERE for s, and the membership a title
// must meet to be counted in it.
func (s tallyShape) genreDims() (dims string, dimArgs []any, member string, memberArgs []any) {
	dims = `type IN (` + placeholders(len(s.types)) + `) AND genre=?`
	for _, typ := range s.types {
		dimArgs = append(dimArgs, typ)
	}
	dimArgs = append(dimArgs, s.genre)
	member, memberArgs = s.typeMember()
	if s.genre != "" {
		member += ` AND EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=t.key AND g.genre=?)`
		memberArgs = append(memberArgs, s.genre)
	}
	dims, dimArgs, member, memberArgs = s.rankDims(dims, dimArgs, member, memberArgs)
	return
}

// facetDims is catalog_facet_tally's WHERE for one facet of s (value "" for
// every value of it), and the membership a title must meet to be counted.
func (s tallyShape) facetDims(facet, value string) (dims string, dimArgs []any, member string, memberArgs []any) {
	dims = `type IN (` + placeholders(len(s.types)) + `) AND facet=?`
	for _, typ := range s.types {
		dimArgs = append(dimArgs, typ)
	}
	dimArgs = append(dimArgs, facet)
	member, memberArgs = s.typeMember()
	if value != "" {
		dims += ` AND value=?`
		dimArgs = append(dimArgs, value)
		if facet == "country" {
			member += ` AND EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key AND co.country=?)`
			memberArgs = append(memberArgs, value)
		}
	}
	dims, dimArgs, member, memberArgs = s.rankDims(dims, dimArgs, member, memberArgs)
	return
}

func (s tallyShape) typeMember() (string, []any) {
	member := tallyMemberSQL("t.") + ` AND t.type IN (` + placeholders(len(s.types)) + `)`
	if s.pending {
		member += ` AND ` + tallySettledSQL("t.")
	}
	var args []any
	for _, typ := range s.types {
		args = append(args, typ)
	}
	return member, args
}

// tallyRows are the tally's rows and pending deltas for dims (which start
// with s's type list), sel before each count ("value," for a facet), less
// the unaired series' rows when s takes them out (tally_unaired.go). The
// count column is n.
func (s tallyShape) tallyRows(sel, table, dims string, dimArgs []any) (string, []any) {
	q := `SELECT ` + sel + `n FROM ` + table + ` WHERE ` + dims + ` UNION ALL SELECT ` + sel + `d FROM ` + table + `_delta WHERE ` + dims
	args := append(append([]any{}, dimArgs...), dimArgs...)
	if s.unaired {
		udims, uargs := s.unairedDims(dims, dimArgs)
		q += ` UNION ALL SELECT ` + sel + `-n FROM ` + table + ` WHERE ` + udims + ` UNION ALL SELECT ` + sel + `-d FROM ` + table + `_delta WHERE ` + udims
		args = append(append(args, uargs...), uargs...)
	}
	return q, args
}

// unairedDims is dims for the unaired series' rows: the same dimensions
// under the type 'show_unaired'.
func (s tallyShape) unairedDims(dims string, dimArgs []any) (string, []any) {
	prefix := `type IN (` + placeholders(len(s.types)) + `)`
	if !strings.HasPrefix(dims, prefix) {
		panic("catalog: tally dims without the type list: " + dims)
	}
	return `type='` + tallyUnairedType + `'` + dims[len(prefix):], dimArgs[len(s.types):]
}

// unairedCount is the per-title correction's term for the unaired rows,
// " + COUNT(...)" of a title that member matches but for being pending,
// and that is marked (it adds rows the tally subtracts), or "".
func (s tallyShape) unairedCount(member string) string {
	if !s.unaired {
		return ""
	}
	return ` + COUNT(CASE WHEN ` + s.unairedMember(member) + ` THEN 1 END)`
}

// unairedTerm is unairedCount for a correction that sums CASE terms.
func (s tallyShape) unairedTerm(member string) string {
	if !s.unaired {
		return ""
	}
	return ` + (CASE WHEN ` + s.unairedMember(member) + ` THEN 1 ELSE 0 END)`
}

func (s tallyShape) unairedMember(member string) string {
	return strings.Replace(member, ` AND `+tallySettledSQL("t."), "", 1) + ` AND ` + unairedMarkedSQL("t.")
}

// unairedArgs are memberArgs again for unairedCount, or none.
func (s tallyShape) unairedArgs(memberArgs []any) []any {
	if !s.unaired {
		return nil
	}
	return memberArgs
}

func (s tallyShape) rankDims(dims string, dimArgs []any, member string, memberArgs []any) (string, []any, string, []any) {
	if s.ranked {
		dims += ` AND rating_rank>=? AND rating_rank<=?`
		dimArgs = append(dimArgs, s.lo, s.hi)
		member += ` AND t.content_rating_rank>=? AND t.content_rating_rank<=?`
		memberArgs = append(memberArgs, s.lo, s.hi)
	}
	return dims, dimArgs, member, memberArgs
}

// tallyCorrectionFrom starts the PostgreSQL correction from the exception
// keys once the unaired tally is ready. An IN subquery lets the planner
// hash those keys and scan the whole catalogue to find their titles. The
// lateral lookup keeps the title read keyed. DISTINCT preserves IN semantics
// when several arms return the same key.
func tallyCorrectionFrom(unsettled, join string, keyed bool) string {
	if keyed {
		return ` FROM (SELECT DISTINCT key FROM (` + unsettled + `) AS arms) AS u
 CROSS JOIN LATERAL (SELECT * FROM catalog_titles AS title WHERE title.key=u.key OFFSET 0) AS t ` + join + ` WHERE TRUE`
	}
	return ` FROM catalog_titles t ` + join + ` WHERE t.key IN (` + unsettled + `)`
}

// tallyUnsettled is U: the titles of s's types where the listing's predicate
// and the tally's can disagree.
func (c *Catalog) tallyUnsettled(s tallyShape, f core.Filter) (string, []any) {
	var unsettled []string
	var unsettledArgs []any
	// An hour early: browseWhere read the clock a moment ago, and a title
	// released in between must be re-checked rather than taken from the
	// tally. U may hold more titles than needed, never fewer.
	now := c.now()
	baseCutoff := now.Add(-time.Hour).Unix()
	gated := f.GatePolicy != "" && (f.MovieGateCutoff != 0 || f.ShowGateCutoff != 0)
	if s.staged {
		// The release cut: the pending rows due by now and the settled
		// titles released within the hour (tally_pending.go).
		arms, args := c.pendingArms(s.types, c.config().ShowUpcomingMovies)
		unsettled, unsettledArgs = append(unsettled, arms...), append(unsettledArgs, args...)
		if gated {
			// The gate's evidence window: the titles released between
			// its cutoff and now (at most homeReleaseAge for movies, a day
			// for series). Later titles are pending and fail both.
			for _, typ := range s.types {
				cutoff := f.MovieGateCutoff
				if typ == string(core.TypeShow) {
					cutoff = f.ShowGateCutoff
				}
				if cutoff != 0 && cutoff < baseCutoff {
					unsettled = append(unsettled, `SELECT key FROM catalog_titles WHERE type=? AND released_ts>? AND released_ts<=?`)
					unsettledArgs = append(unsettledArgs, typ, cutoff, baseCutoff)
				}
			}
		}
	} else if gated {
		for _, typ := range s.types {
			cutoff := baseCutoff
			if typ == string(core.TypeMovie) && f.MovieGateCutoff != 0 && f.MovieGateCutoff < cutoff {
				cutoff = f.MovieGateCutoff
			}
			if typ == string(core.TypeShow) && f.ShowGateCutoff != 0 && f.ShowGateCutoff < cutoff {
				cutoff = f.ShowGateCutoff
			}
			unsettled = append(unsettled, `SELECT key FROM catalog_titles WHERE type=? AND released_ts>?`)
			unsettledArgs = append(unsettledArgs, typ, cutoff)
		}
	} else {
		unsettled = append(unsettled, `SELECT key FROM catalog_titles WHERE type IN (`+placeholders(len(s.types))+`) AND released_ts>?`)
		for _, typ := range s.types {
			unsettledArgs = append(unsettledArgs, typ)
		}
		unsettledArgs = append(unsettledArgs, baseCutoff)
	}
	if s.airedShows {
		arms, args := c.airedArms(s, f)
		unsettled, unsettledArgs = append(unsettled, arms...), append(unsettledArgs, args...)
	}
	for _, hidden := range []struct {
		kind string
		seq  int64
	}{
		{string(core.TypeMovie), f.HiddenMovieSeq}, {string(core.TypeShow), f.HiddenShowSeq},
	} {
		if hidden.seq != 0 {
			unsettled = append(unsettled, `SELECT rating_key FROM availability_hidden WHERE kind=? AND from_seq<=? AND to_seq>?`)
			unsettledArgs = append(unsettledArgs, hidden.kind, hidden.seq, hidden.seq)
		}
	}
	if len(f.ExcludeKeys) > 0 {
		cond, a := c.keyMembership("key", false, f.ExcludeKeys)
		unsettled = append(unsettled, `SELECT key FROM catalog_titles WHERE `+cond)
		unsettledArgs = append(unsettledArgs, a...)
	}
	if f.ManualLibraryID != 0 {
		unsettled = append(unsettled, `SELECT key FROM catalog_titles WHERE manual_type<>'' AND type IN (`+placeholders(len(s.types))+`) AND manual_library<>?`)
		for _, typ := range s.types {
			unsettledArgs = append(unsettledArgs, typ)
		}
		unsettledArgs = append(unsettledArgs, f.ManualLibraryID)
	}
	// All callers use the result as a membership predicate. IN already
	// handles a key that appears in more than one exception source.
	return strings.Join(unsettled, ` UNION ALL `), unsettledArgs
}
