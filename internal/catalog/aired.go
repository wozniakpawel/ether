package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Adult is non-null. The extra predicate reserves this index for the
	// tally instead of changing the planner's other episode queries.
	store.Register("catalog_aired_counts", 1, `CREATE INDEX IF NOT EXISTS catalog_titles_episode_counts
		ON catalog_titles(show_key, season, release_known, released_ts, adult) WHERE type='episode' AND adult IS NOT NULL;`)
}

type deferAiredCountsKey struct{}
type searchShowCountsKey struct{}

type airedSeasonID struct {
	show   core.RatingKey
	season int
}

type showAired struct{ seasons, episodes int }

type airedResult struct {
	seasons map[airedSeasonID]seasonAired
	shows   map[core.RatingKey]showAired
}

type airedShowSnapshot struct {
	total    showAired
	found    bool
	bySeason map[int]seasonAired
}

type airedMemo struct {
	now     time.Time
	mu      sync.Mutex
	loaded  map[core.RatingKey]bool
	seasons map[airedSeasonID]seasonAired
	shows   map[core.RatingKey]showAired
}

type seasonAired struct {
	date           sql.NullInt64
	added          sql.NullInt64
	eligible       int
	mirrorComplete bool
}

// applyAiredCounts replaces the child and leaf counts of shows and seasons,
// which TMDB reports including announced but unaired episodes, with the
// episodes viewers can actually list and play. It is applied when titles are
// read rather than stored, so an episode moves into the counts the moment
// its air date passes, without waiting for a refresh. A show the mirror
// holds no seasons for keeps its stored counts.
func applyAiredCounts(ctx context.Context, db *sql.DB, now time.Time, items []*core.Title, c *Catalog, generation uint64) error {
	if deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool); deferred {
		return nil
	}
	var showKeys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, t := range items {
		var show core.RatingKey
		switch t.Type {
		case core.TypeShow:
			show = t.Key
		case core.TypeSeason:
			show = t.ShowKey
			if show == 0 && !t.Key.Allocated() {
				show = core.ShowKey(t.Key.TMDB())
			}
		default:
			continue
		}
		if show.Kind() == core.KindShow && !seen[show] {
			seen[show] = true
			showKeys = append(showKeys, show)
		}
	}
	if len(showKeys) == 0 {
		return nil
	}
	sort.Slice(showKeys, func(i, j int) bool { return showKeys[i] < showKeys[j] })
	load := func(now time.Time, keys []core.RatingKey) (airedResult, error) {
		if c == nil {
			return queryAiredCounts(ctx, db, store.CatalogueReader(ctx, db), now, keys, nil)
		}
		return c.loadAiredCounts(ctx, now, keys)
	}

	// The same show is hydrated through several rows on home, queue and postplay
	// requests with overlapping subsets of shows. Share tallies per show for
	// this short-lived request read so subsets never repeat the season/episode scans.
	if reqmemo.Active(ctx) {
		memo, err := reqmemo.Snapshot(ctx, fmt.Sprintf("catalog:aired-memo:%p:%v", db, generation), func() (*airedMemo, error) {
			return &airedMemo{
				now:     now,
				loaded:  map[core.RatingKey]bool{},
				seasons: map[airedSeasonID]seasonAired{},
				shows:   map[core.RatingKey]showAired{},
			}, nil
		})
		if err != nil {
			return err
		}
		var missing []core.RatingKey
		memo.mu.Lock()
		defer memo.mu.Unlock()
		for _, k := range showKeys {
			if !memo.loaded[k] {
				missing = append(missing, k)
			}
		}
		var res airedResult
		if len(missing) > 0 {
			res, err = load(memo.now, missing)
			if err != nil {
				return err
			}
		}
		for _, k := range missing {
			memo.loaded[k] = true
		}
		for id, s := range res.seasons {
			memo.seasons[id] = s
		}
		for k, sh := range res.shows {
			memo.shows[k] = sh
		}
		applyAiredResult(items, memo.seasons, memo.shows)
		return nil
	}

	res, err := load(now, showKeys)
	if err != nil {
		return err
	}
	applyAiredResult(items, res.seasons, res.shows)
	return nil
}

// loadAiredCounts shares the counts of a show among pages and viewers
// (showEpisodeFacts).
func (c *Catalog) loadAiredCounts(ctx context.Context, now time.Time, keys []core.RatingKey) (airedResult, error) {
	facts, err := c.showEpisodeFacts(ctx, now, keys)
	if err != nil {
		return airedResult{}, err
	}
	if facts == nil {
		return c.queryAiredCounts(ctx, c.metadataReader(ctx), now, keys)
	}
	res := airedResult{seasons: make(map[airedSeasonID]seasonAired), shows: make(map[core.RatingKey]showAired)}
	for show, e := range facts {
		if e.counts.found {
			res.shows[show] = e.counts.total
		}
		for season, counts := range e.counts.bySeason {
			res.seasons[airedSeasonID{show, season}] = counts
		}
	}
	return res, nil
}

// queryAiredCounts names an index for each part even while an upgrade is still
// building the ones of this release: without statistics SQLite would otherwise
// read every season of the catalogue for a few shows, and each Home waits for it.
func (c *Catalog) queryAiredCounts(ctx context.Context, reader *sql.DB, now time.Time, showKeys []core.RatingKey) (airedResult, error) {
	return c.queryAiredCountsBy(ctx, reader, now, showKeys, c.oldIndexedBy)
}

// queryAiredCountsBy asks once more without hints when one cannot be used: the
// upgrade can drop an index at any time after its name was chosen, and nothing
// but the error says so.
func (c *Catalog) queryAiredCountsBy(ctx context.Context, reader *sql.DB, now time.Time, showKeys []core.RatingKey, indexedBy func(string) string) (airedResult, error) {
	result, err := queryAiredCounts(ctx, c.db, reader, now, showKeys, indexedBy)
	if store.DialectOf(c.db) == store.SQLite && hintUnusable(err) {
		return queryAiredCounts(ctx, c.db, reader, now, showKeys, nil)
	}
	return result, err
}

func queryAiredCounts(ctx context.Context, db, reader *sql.DB, now time.Time, showKeys []core.RatingKey, indexedBy func(string) string) (airedResult, error) {
	showFilter := "s.show_key IN (" + jsonIntegerRows(db) + ")"
	showArgs := []any{ratingKeyJSON(showKeys)}
	var seasonHint, episodeHint, airedHint string
	if indexedBy != nil {
		// A date-leading SQLite index can walk almost the entire catalogue
		// for each season with few or no matching episodes. Seek each show
		// and season first, just as the PostgreSQL branch does below.
		seasonHint = indexedBy("catalog_titles_show_seasons")
		episodeHint = indexedBy("catalog_titles_show")
		airedHint = indexedBy("catalog_titles_episode_counts")
	}
	// Without an index to name, at least keep SQLite from seeking by type.
	seasonType := "s.type"
	if seasonHint == "" && store.DialectOf(db) != store.Postgres {
		seasonType = "+s.type"
	}
	// The canonical mirror shares catalog_titles with the cached provider
	// orders. Keep manual seasons and episodes, which also have allocated keys.
	const header = "(s.key<3900000000000000 OR s.manual_type='season')"
	const episodes = " AND (air_ep.key<5000000000000000 OR (s.manual_type='season' AND air_ep.manual_type='episode'))"
	dates := seasonDates("s", now.Unix(), episodeHint, airedHint, episodes)
	// A legacy season can still have detail=0 after every advertised episode
	// has been stored. Compare against all mirrored episodes, including unaired
	// ones, so a provider summary cannot override that season's aired count.
	mirrorComplete := "CASE WHEN s.detail=0 AND s.child_count>0 THEN CASE WHEN (SELECT COUNT(*)" +
		seasonEpisodeRows("s", episodeHint) + " AND air_ep.key<5000000000000000)>=s.child_count THEN 1 ELSE 0 END ELSE 0 END"
	seasonSQL := "SELECT s.show_key,s.season," + dates.premiere + " AS premiere," + dates.added + " AS added," + dates.eligible + " AS eligible" +
		"," + mirrorComplete + " AS mirror_complete" +
		" FROM catalog_titles s" + seasonHint + " WHERE " + seasonType + "='season' AND " + header + " AND " + showFilter
	if store.DialectOf(db) == store.Postgres {
		// Aggregate counts avoid walking each aired episode. The date
		// projections still use the indexed first and last episode ranges.
		// Stored totals include allocated episodes. Probe the ancestry index
		// first and count the canonical range only for affected seasons.
		eligible := `CASE WHEN s.key<3900000000000000 AND EXISTS (
			SELECT 1 FROM catalog_allocated_child a WHERE a.show_key=s.show_key AND a.kind=4 AND a.season=s.season
			LIMIT 1 OFFSET 0) THEN ` + dates.eligible + `
			WHEN s.release_known=1 AND s.released_ts>? THEN 0
			WHEN counts.total IS NULL OR counts.total=0 THEN CASE WHEN s.release_known=1 THEN s.child_count ELSE 0 END
			WHEN counts.known=0 THEN 0
			ELSE counts.known-(SELECT COUNT(*) FROM catalog_titles upcoming
				WHERE upcoming.show_key=s.show_key AND upcoming.season=s.season
				AND upcoming.type='episode' AND upcoming.adult=0 AND upcoming.release_known=1 AND upcoming.released_ts>?) END`
		seasonSQL = "SELECT s.show_key,s.season," + dates.premiere + " AS premiere," + dates.added + " AS added," + eligible + " AS eligible" +
			// The aggregate also serves allocated seasons. Use its total as
			// a precheck, then count only canonical keys for mirror completion.
			",CASE WHEN counts.total>=s.child_count THEN " + mirrorComplete + " ELSE 0 END AS mirror_complete" +
			" FROM " + pgKeySource + ` CROSS JOIN LATERAL (
				SELECT s.key,s.show_key,s.season,s.release_known,s.released_ts,s.child_count,s.detail,s.manual_type FROM catalog_titles s
				WHERE s.type='season' AND s.show_key=keys.key AND ` + header + ` OFFSET 0
			) s LEFT JOIN LATERAL (
				SELECT total,known FROM catalog_season_episode_counts
				WHERE show_key=s.show_key AND season=s.season OFFSET 0
			) counts ON TRUE`
		showArgs = []any{now.Unix(), now.Unix(), ratingKeyJSON(showKeys)}
	}
	seasons := map[airedSeasonID]seasonAired{}
	shows := map[core.RatingKey]showAired{}
	add := func(show core.RatingKey, season int, value seasonAired) {
		if !episodeKeyFits(season, 0) {
			return
		}
		seasons[airedSeasonID{show, season}] = value
		sh := shows[show]
		// TMDB show totals count regular seasons only.
		if value.eligible > 0 && season > 0 {
			sh.seasons++
			sh.episodes += value.eligible
		}
		shows[show] = sh
	}
	// Older mirrors can have episode rows before any season summaries. Include
	// that fallback in the same query, restricted to the requested shows.
	fallbackKeys := "SELECT value AS key FROM json_each(?)"
	if store.DialectOf(db) == store.Postgres {
		fallbackKeys = "SELECT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))"
	}
	typeCol := "e.type"
	if airedHint == "" && store.DialectOf(db) != store.Postgres {
		typeCol = "+e.type"
	}
	fallbackFrom := "missing CROSS JOIN catalog_titles e" + airedHint
	fallbackMembership := "e.show_key=missing.key"
	if airedHint != "" && store.DialectOf(db) == store.SQLite {
		// The fallback groups old episode-only mirrors by the leading
		// columns of the count index. Drive its ranges with the requested
		// show keys so SQLite can stream season groups in index order.
		fallbackFrom = "catalog_titles e" + airedHint
		fallbackMembership = "e.show_key IN (SELECT key FROM missing)"
	}
	query := `WITH seasons AS MATERIALIZED (` + seasonSQL + `),
		missing AS MATERIALIZED (
			SELECT wanted.key FROM (` + fallbackKeys + `) wanted
			WHERE NOT EXISTS (SELECT 1 FROM seasons s WHERE s.show_key=wanted.key)
		)
		SELECT show_key,season,premiere,added,eligible,mirror_complete FROM seasons
		UNION ALL
		SELECT e.show_key,e.season,MIN(e.released_ts),MAX(e.released_ts),COUNT(*),0
		FROM ` + fallbackFrom + `
		WHERE ` + typeCol + `='episode' AND e.adult IS NOT NULL AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?
			AND (e.key<5000000000000000 OR e.manual_type='episode')
			AND ` + fallbackMembership + `
		GROUP BY e.show_key,e.season`
	args := append(showArgs, ratingKeyJSON(showKeys), now.Unix())
	rows, err := store.QueryRead(ctx, reader, query, args...)
	if err != nil {
		return airedResult{}, err
	}
	for rows.Next() {
		var show core.RatingKey
		var season int
		var value seasonAired
		if err := rows.Scan(&show, &season, &value.date, &value.added, &value.eligible, &value.mirrorComplete); err != nil {
			rows.Close()
			return airedResult{}, err
		}
		add(show, season, value)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return airedResult{}, err
	}

	return airedResult{seasons: seasons, shows: shows}, nil
}

func applyAiredResult(items []*core.Title, seasons map[airedSeasonID]seasonAired, shows map[core.RatingKey]showAired) {
	for _, t := range items {
		switch t.Type {
		case core.TypeShow:
			if sh, ok := shows[t.Key]; ok {
				t.ChildCount, t.LeafCount = sh.seasons, sh.episodes
			}
		case core.TypeSeason:
			show, season := t.ShowKey, t.Season
			if show == 0 && !t.Key.Allocated() {
				show, season = core.ShowKey(t.Key.TMDB()), t.Key.Season()
			}
			if s, ok := seasons[airedSeasonID{show, season}]; ok {
				t.ChildCount = s.eligible
				if s.mirrorComplete {
					t.SeasonSummaryOnly = false
					t.SeasonSummaryEpisodeCount = 0
				}
				if s.added.Valid {
					t.AddedAt = time.Unix(s.added.Int64, 0).UTC()
				}
				if t.Released.IsZero() && s.date.Valid {
					t.Released = time.Unix(s.date.Int64, 0).UTC()
				}
			}
		}
	}
}

// airedCounts is applyAiredCounts for a slice of catalogue titles.
func (c *Catalog) airedCounts(ctx context.Context, items []core.Title) error {
	searchShows, _ := ctx.Value(searchShowCountsKey{}).(map[core.RatingKey]bool)
	ptrs := make([]*core.Title, 0, len(items))
	for i := range items {
		if searchShows != nil && items[i].Type == core.TypeShow {
			searchShows[items[i].Key] = true
			continue
		}
		if items[i].Type == core.TypeShow || items[i].Type == core.TypeSeason {
			ptrs = append(ptrs, &items[i])
		}
	}
	if len(ptrs) == 0 {
		return nil
	}
	now, generation := c.snapshotTimeAndGeneration(ctx)
	return applyAiredCounts(ctx, c.db, now, ptrs, c, generation)
}

// DeferSearchShowCounts postpones show counts while the search combines its
// list projections. Seasons still need their own counts for admission.
func (c *Catalog) DeferSearchShowCounts(ctx context.Context) (context.Context, func([]core.Title) error) {
	shows := make(map[core.RatingKey]bool)
	return context.WithValue(ctx, searchShowCountsKey{}, shows), func(items []core.Title) error {
		var pending []*core.Title
		for i := range items {
			if items[i].Type == core.TypeShow && shows[items[i].Key] {
				pending = append(pending, &items[i])
			}
		}
		now, generation := c.snapshotTimeAndGeneration(ctx)
		return applyAiredCounts(ctx, c.db, now, pending, c, generation)
	}
}

// listableSeason reports whether a season belongs in listings and navigation:
// its own air date has passed and at least one of its episodes has aired.
// t must carry aired counts (applyAiredCounts).
func listableSeason(t *core.Title, now time.Time) bool {
	return t.IsReleased(now) && (t.ChildCount > 0 || t.ManualType == "season")
}

// SQLite's type-leading indexes can walk every episode in the library to
// tally one show. Disqualify that leading term so the show/season index
// supplies the bounded lookup. PostgreSQL retains its ordinary predicate.
func airedTypeColumn(db *sql.DB) string {
	if store.DialectOf(db) == store.Postgres {
		return "type"
	}
	return "+type"
}
