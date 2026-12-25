package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"

	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

// showEpisodes is what the episodes of one series add up to: every card of a
// series shows some of it, and working it out reads all of its episodes. It
// depends on them and on the date alone, so all viewers and pages share it. It
// holds while the series keeps its version (show_version.go), for any moment
// between the last release and the next one.
type showEpisodes struct {
	table, version int64
	from, until    int64
	counts         airedShowSnapshot
	// tally counts the aired episodes by season, in the catalogue's own order,
	// and first and last are the keys they lie between (AiredEpisodeTallies).
	tally       map[int]int
	first, last int64
	latest      int64 // the last release of an episode, 0 without one
}

func newShowEpisodesCache() *lru.Cache[core.RatingKey, *showEpisodes] {
	return lru.New(lru.Options[core.RatingKey, *showEpisodes]{
		MaxEntries: 4096,
		MaxCost:    8 << 20,
		Cost: func(_ core.RatingKey, e *showEpisodes) int64 {
			return 256 + int64(len(e.counts.bySeason))*80 + int64(len(e.tally))*32
		},
	})
}

// showEpisodeFacts returns the facts of shows at now. It returns nil on a
// database that has no versions yet: callers read the episodes themselves.
func (c *Catalog) showEpisodeFacts(ctx context.Context, now time.Time, shows []core.RatingKey) (map[core.RatingKey]*showEpisodes, error) {
	if c.showEpisodes == nil || len(shows) == 0 {
		return nil, nil
	}
	c.cacheMu.Lock()
	absent := !c.showVersionsAbsent.IsZero() && time.Since(c.showVersionsAbsent) < time.Minute
	c.cacheMu.Unlock()
	if absent {
		return nil, nil
	}
	reader := c.metadataReader(ctx)
	// The versions come first: a write that commits after them leaves the facts
	// newer than their version, and they are read once more.
	versions, ok, err := showVersions(ctx, reader, shows)
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	if err != nil || !ok {
		c.cacheMu.Lock()
		c.showVersionsAbsent = time.Now()
		c.cacheMu.Unlock()
		return nil, nil
	}
	second := now.Unix()
	facts := make(map[core.RatingKey]*showEpisodes, len(shows))
	var missing []core.RatingKey
	c.cacheMu.Lock()
	for _, show := range shows {
		if _, seen := facts[show]; seen {
			continue
		}
		e, ok := c.showEpisodes.Get(show)
		if !ok || e.table != versions[0] || e.version != versions[show] || second < e.from || second >= e.until {
			e = nil
			missing = append(missing, show)
		}
		facts[show] = e
	}
	c.cacheMu.Unlock()
	if len(missing) == 0 {
		return facts, nil
	}
	counts, err := c.queryAiredCounts(ctx, reader, now, missing)
	if err != nil {
		return nil, err
	}
	for _, show := range missing {
		total, found := counts.shows[show]
		facts[show] = &showEpisodes{
			table: versions[0], version: versions[show], from: math.MinInt64, until: math.MaxInt64,
			counts: airedShowSnapshot{total: total, found: found, bySeason: map[int]seasonAired{}}, tally: map[int]int{},
		}
	}
	for id, season := range counts.seasons {
		if e := facts[id.show]; e != nil {
			e.counts.bySeason[id.season] = season
		}
	}
	if err := c.readShowTallies(ctx, reader, second, missing, facts); err != nil {
		return nil, err
	}
	c.cacheMu.Lock()
	for _, show := range missing {
		c.showEpisodes.Add(show, facts[show])
	}
	c.cacheMu.Unlock()
	return facts, nil
}

// ownSeason marks the show's own row among its seasons.
const ownSeason = -1

func (c *Catalog) readShowTallies(ctx context.Context, reader *sql.DB, second int64, shows []core.RatingKey, facts map[core.RatingKey]*showEpisodes) error {
	const canonical = "e.type='episode' AND e.key<5000000000000000"
	query := func(hint string) (*store.ReadRows, error) {
		return store.QueryRead(ctx, reader, `SELECT e.show_key,e.season,
 COALESCE(SUM(CASE WHEN `+canonical+` AND e.adult=0 AND e.released_ts<>0 AND e.released_ts<=? THEN 1 ELSE 0 END),0),
 COALESCE(MIN(CASE WHEN `+canonical+` THEN e.key END),0),COALESCE(MAX(CASE WHEN `+canonical+` THEN e.key END),0),
 COALESCE(MAX(CASE WHEN e.type='episode' AND e.release_known=1 AND e.released_ts<=? THEN e.released_ts END),0),
 MAX(CASE WHEN e.released_ts<=? THEN e.released_ts END),MIN(CASE WHEN e.released_ts>? THEN e.released_ts END)
 FROM catalog_titles e`+hint+` WHERE e.show_key IN (`+jsonIntegerRows(c.db)+`) AND (e.type='episode' OR e.type='season')
 GROUP BY e.show_key,e.season
 UNION ALL SELECT key,`+strconv.Itoa(ownSeason)+`,0,0,0,0,NULL,NULL FROM catalog_titles WHERE key IN (`+jsonIntegerRows(c.db)+`)`, second, second, second, second, ratingKeyJSON(shows), ratingKeyJSON(shows))
	}
	rows, err := query(c.indexedBy(titleChildrenIndex))
	if hintUnusable(err) {
		rows, err = query("")
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	stored := make(map[core.RatingKey]bool, len(shows))
	for rows.Next() {
		var show, first, last, latest int64
		var season, aired int
		var from, until sql.NullInt64
		if err := rows.Scan(&show, &season, &aired, &first, &last, &latest, &from, &until); err != nil {
			return err
		}
		if season == ownSeason {
			stored[core.RatingKey(show)] = true
			continue
		}
		e := facts[core.RatingKey(show)]
		if e == nil {
			continue
		}
		if aired > 0 {
			e.tally[season] = aired
		}
		if first != 0 && (e.first == 0 || first < e.first) {
			e.first = first
		}
		e.last, e.latest = max(e.last, last), max(e.latest, latest)
		if from.Valid {
			e.from = max(e.from, from.Int64)
		}
		if until.Valid {
			e.until = min(e.until, until.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Without a row of its own a show has no date, though its episodes have.
	for _, show := range shows {
		if !stored[show] {
			facts[show].latest = 0
		}
	}
	return nil
}

// playedEpisodes counts how many aired episodes of each show userID has played,
// by season. It reads what the viewer played, not the episodes of the show.
func (c *Catalog) playedEpisodes(ctx context.Context, userID, asOf int64, shows []core.RatingKey, facts map[core.RatingKey]*showEpisodes) (map[airedSeasonID]int, error) {
	var ranges [][3]int64
	for _, show := range shows {
		if e := facts[show]; e != nil && e.last != 0 {
			ranges = append(ranges, [3]int64{int64(show), e.first, e.last})
		}
	}
	played := map[airedSeasonID]int{}
	if len(ranges) == 0 {
		return played, nil
	}
	encoded, err := json.Marshal(ranges)
	if err != nil {
		return nil, err
	}
	selected := `SELECT json_extract(value,'$[0]') AS show_key,json_extract(value,'$[1]') AS first,json_extract(value,'$[2]') AS last FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		selected = `SELECT CAST(value->>0 AS BIGINT) AS show_key,CAST(value->>1 AS BIGINT) AS first,CAST(value->>2 AS BIGINT) AS last FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH wanted AS (`+selected+`)
 SELECT e.show_key,e.season,COUNT(*) FROM wanted CROSS JOIN state_watch w CROSS JOIN catalog_titles e
 WHERE w.user_id=? AND w.view_count>0 AND w.rating_key>=wanted.first AND w.rating_key<=wanted.last
 AND e.key=w.rating_key AND e.show_key=wanted.show_key AND e.type='episode' AND e.key<5000000000000000
 AND e.adult=0 AND e.released_ts<>0 AND e.released_ts<=? GROUP BY e.show_key,e.season`, string(encoded), userID, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var show int64
		var season, n int
		if err := rows.Scan(&show, &season, &n); err != nil {
			return nil, err
		}
		played[airedSeasonID{core.RatingKey(show), season}] = n
	}
	return played, rows.Err()
}
