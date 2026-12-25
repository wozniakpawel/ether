package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const homeGuideComponent = "livetv_home_guide"

// A guide genre as its bucket names it, and the category a genre stands for.
const (
	guideGenreFold     = "LOWER(TRIM(g.value))"
	guideGenreCategory = `CASE WHEN ` + guideGenreFold + ` IN ('movie','movies','film','films') THEN 'movie'
 WHEN ` + guideGenreFold + ` IN ('series','tv series','show') THEN 'series'
 WHEN ` + guideGenreFold + ` IN ('sports','sport') THEN 'sports' WHEN ` + guideGenreFold + `='news' THEN 'news'
 WHEN ` + guideGenreFold + ` IN ('kids','children','children''s','children’s') THEN 'kids' END`
)

// guideBucketMember is the condition that bucket, an SQL expression, names
// one of the buckets the migration below writes for a programme row.
func guideBucketMember(row, bucket string) string {
	media := "json_extract(" + row + ".data,'$.item.mediaType')"
	return "(" + bucket + "='all'" +
		" OR ((" + media + ") IN ('episode','movie') AND " + bucket + "='category:'||CASE WHEN (" + media + ")='episode' THEN 'series' ELSE 'movie' END)" +
		" OR EXISTS (SELECT 1 FROM json_each(" + row + ".data,'$.item.genres') g" +
		" WHERE (LENGTH(TRIM(g.value)) BETWEEN 1 AND 256 AND " + bucket + "='genre:'||" + guideGenreFold + ")" +
		" OR " + bucket + "='category:'||(" + guideGenreCategory + ")))"
}

func init() {
	const component = homeGuideComponent
	store.RegisterAfter(component, "livetv")
	// SQLite rebuilds these buckets from restored programmes through its insert
	// trigger. PostgreSQL indexes the programme rows directly.
	store.RegisterLocalTable("livetv_guide_buckets")
	const schema = `
CREATE TABLE livetv_guide_buckets (
 source_id TEXT NOT NULL,channel_id TEXT NOT NULL,start_ms BIGINT NOT NULL,end_ms BIGINT NOT NULL,bucket TEXT NOT NULL,
 PRIMARY KEY(source_id,channel_id,start_ms,bucket),
 FOREIGN KEY(source_id,channel_id,start_ms) REFERENCES livetv_programmes(source_id,channel_id,start_ms) ON DELETE CASCADE
);
CREATE INDEX livetv_home_bucket_time ON livetv_guide_buckets(bucket,start_ms,source_id,channel_id,end_ms);
`
	const genre, category = guideGenreFold, guideGenreCategory
	extract := func(row, from string) string {
		prefix := row + ".source_id," + row + ".channel_id," + row + ".start_ms," + row + ".end_ms,"
		media := "json_extract(" + row + ".data,'$.item.mediaType')"
		genres := "json_each(" + row + ".data,'$.item.genres')"
		fromClause, genreFrom := "", " FROM "+genres+" g"
		if from != "" {
			fromClause = " FROM " + from
			genreFrom = fromClause + " CROSS JOIN " + genres + " g"
		}
		return "SELECT " + prefix + "'all'" + fromClause +
			" UNION ALL SELECT " + prefix + "'category:'||CASE WHEN (" + media + ")='episode' THEN 'series' ELSE 'movie' END" + fromClause +
			" WHERE (" + media + ") IN ('episode','movie')" +
			" UNION ALL SELECT " + prefix + "'genre:'||" + genre + genreFrom + " WHERE LENGTH(TRIM(g.value)) BETWEEN 1 AND 256" +
			" UNION ALL SELECT " + prefix + "'category:'||(" + category + ")" + genreFrom + " WHERE (" + category + ") IS NOT NULL"
	}
	const insert = "INSERT INTO livetv_guide_buckets "
	const clear = "DELETE FROM livetv_guide_buckets WHERE source_id=OLD.source_id AND channel_id=OLD.channel_id AND start_ms=OLD.start_ms;"
	write := insert + extract("NEW", "") + " ON CONFLICT DO NOTHING;"
	triggers := "CREATE TRIGGER livetv_home_bucket_insert AFTER INSERT ON livetv_programmes BEGIN " + write + " END;" +
		"CREATE TRIGGER livetv_home_bucket_update AFTER UPDATE OF data,end_ms ON livetv_programmes BEGIN " + clear + write + " END;"
	store.RegisterDialect(component, 1, store.SQLite, schema+triggers)
	// The table, its index and its triggers are created at once, while the
	// table is empty. The programmes a server already holds are sorted into
	// buckets a page at a time after it listens, so an upgrade starts in the
	// same time whatever the size of the guide. A programme's buckets depend
	// on that programme alone and a trigger writes them for every programme
	// that arrives or changes, so a page only adds what is missing. Until
	// the last page GuideShelf reads the programmes themselves.
	store.RegisterSQLiteChunks(component, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			_, err := tx.ExecContext(ctx, store.WithoutRetired(store.SQLite, schema)+triggers)
			return "0", false, err
		}
		after, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return cursor, false, err
		}
		last, more, err := guideUpgradePageEnd(ctx, tx, after)
		if err != nil {
			return cursor, false, err
		}
		// The page appears in each of the four parts of the statement.
		page, bounds := "(SELECT source_id,channel_id,start_ms,end_ms,data FROM livetv_programmes WHERE rowid>?) p", []any{after}
		if more {
			page, bounds = "(SELECT source_id,channel_id,start_ms,end_ms,data FROM livetv_programmes WHERE rowid>? AND rowid<=?) p", []any{after, last}
		}
		var args []any
		for range 4 {
			args = append(args, bounds...)
		}
		if _, err := tx.ExecContext(ctx, insert+extract("p", page)+" ON CONFLICT DO NOTHING", args...); err != nil {
			return cursor, false, err
		}
		return strconv.FormatInt(last, 10), !more, nil
	})
	store.RegisterDialect(component, 1, store.Postgres, `
CREATE OR REPLACE FUNCTION livetv_home_buckets(data TEXT) RETURNS TEXT[] LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS $$
 SELECT ARRAY(
  SELECT 'all'
  UNION ALL SELECT 'category:'||CASE data::jsonb->'item'->>'mediaType' WHEN 'episode' THEN 'series' ELSE 'movie' END
   WHERE data::jsonb->'item'->>'mediaType' IN ('episode','movie')
  UNION ALL SELECT 'genre:'||LOWER(TRIM(g.value)) FROM jsonb_array_elements_text(
   CASE WHEN jsonb_typeof(data::jsonb->'item'->'genres')='array' THEN data::jsonb->'item'->'genres' ELSE '[]'::jsonb END) g
   WHERE LENGTH(TRIM(g.value)) BETWEEN 1 AND 256
  UNION ALL SELECT 'category:'||(`+category+`) FROM jsonb_array_elements_text(
   CASE WHEN jsonb_typeof(data::jsonb->'item'->'genres')='array' THEN data::jsonb->'item'->'genres' ELSE '[]'::jsonb END) g
   WHERE (`+category+`) IS NOT NULL)
$$;`)
	const indexComponent = "livetv_home_guide_indexes"
	store.RegisterAfter(indexComponent, component)
	const virtual = "CREATE INDEX IF NOT EXISTS livetv_home_virtual_time ON livetv_search_virtual(viewer_id,start_ms,channel_id,end_ms);"
	store.RegisterDialect(indexComponent, 1, store.SQLite, virtual)
	store.RegisterDialect(indexComponent, 1, store.Postgres, virtual+
		"CREATE INDEX IF NOT EXISTS livetv_home_programme_categories ON livetv_programmes USING GIN (livetv_home_buckets(data));")
}

type shelfChannel struct {
	ID, Source, Guide string
	Earliest          int64
}

func shelfChannelRows(dialect store.Dialect) string {
	if dialect == store.Postgres {
		return `SELECT value->>'ID',value->>'Source',value->>'Guide',CAST(value->>'Earliest' AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
	}
	return `SELECT json_extract(value,'$.ID'),json_extract(value,'$.Source'),json_extract(value,'$.Guide'),json_extract(value,'$.Earliest') FROM json_each(?)`
}

func guideBucketName(id string) string {
	switch id {
	case "movie", "series", "sports", "news", "kids":
		return "category:" + id
	case "tonight":
		return "all"
	default:
		return "genre:" + strings.ToLower(strings.TrimSpace(id))
	}
}

// GuideShelf reads a bounded programme category from the committed guide.
func (s *Service) GuideShelf(ctx context.Context, u *core.User, from, until time.Time, category string, limit int) ([]Channel, []Programme, error) {
	channels, err := s.AllowedChannels(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]shelfChannel, 0, len(channels))
	for _, ch := range channels {
		if ch.GuideID == "" {
			continue
		}
		keys = append(keys, shelfChannel{ID: ch.ID, Source: guideSource(ch), Guide: ch.GuideID})
	}
	body, err := json.Marshal(keys)
	if err != nil {
		return nil, nil, err
	}
	args := []any{string(body), guideBucketName(category), from.Add(-24 * time.Hour).UnixMilli(), until.UnixMilli(), from.UnixMilli(), min(max(1, limit)*4+1, 801)}
	dialect := store.DialectOf(s.o.DB)
	form, err := s.guideForm(ctx)
	if err != nil {
		return nil, nil, err
	}
	query := `WITH channels(id,source,guide,unused) AS (` + shelfChannelRows(dialect) + `),
 chosen AS (
 SELECT c.id,b.source_id,b.channel_id,b.start_ms FROM livetv_guide_buckets b
 JOIN channels c ON b.source_id=` + guideStorageFor("c.source") + ` AND b.channel_id=c.guide
 WHERE b.bucket=? AND b.start_ms>=? AND b.start_ms<? AND b.end_ms>?
 ORDER BY b.start_ms,b.source_id,b.channel_id LIMIT ?
 ) SELECT c.id,p.data FROM chosen c JOIN livetv_programmes p
 ON p.source_id=c.source_id AND p.channel_id=c.channel_id AND p.start_ms=c.start_ms
 ORDER BY c.start_ms,c.id,c.source_id,c.channel_id`
	if form.lean {
		// Everything on now or later is "all"; a category or genre has rows of
		// its own on SQLite and an index over the airing on PostgreSQL.
		airings, in := `livetv_airings p`, `?2='all'`
		if bucket := guideBucketName(category); bucket != "all" {
			airings, in = `livetv_airing_buckets b CROSS JOIN livetv_airings p ON p.id=b.airing`, `b.bucket=?2 AND b.start_ms>=?3 AND b.start_ms<?4`
			if dialect == store.Postgres {
				airings, in = `livetv_airings p`, `livetv_airing_buckets(p.data) @> ARRAY[CAST(?2 AS TEXT)]`
			}
		}
		// As many as are read for the page, in the order of their start.
		query = `WITH channels(id,source,guide,unused) AS (` + shelfChannelRows(dialect) + `)
		SELECT c.id,` + form.data() + ` FROM ` + airings + `
		JOIN livetv_airing_channels k ON k.id=p.channel JOIN channels c ON c.source=k.source_id AND c.guide=k.guide_id
		WHERE ` + in + ` AND p.start_ms>=?3 AND p.start_ms<?4 AND p.end_ms>?5
		ORDER BY p.start_ms,k.source_id,k.guide_id,c.id LIMIT ?6`
	} else if dialect == store.Postgres {
		query = `WITH channels(id,source,guide,unused) AS (` + shelfChannelRows(dialect) + `)
		SELECT c.id,p.data FROM livetv_programmes p JOIN channels c
		    ON p.source_id=` + guideStorageFor("c.source") + ` AND p.channel_id=c.guide
		WHERE livetv_home_buckets(p.data) @> ARRAY[CAST(? AS TEXT)]
		    AND p.start_ms>=? AND p.start_ms<? AND p.end_ms>?
		ORDER BY p.start_ms,p.source_id,p.channel_id,c.id LIMIT ?`
	} else if sorted, err := store.Applied(ctx, s.o.DB, homeGuideComponent, 1); err != nil {
		return nil, nil, err
	} else if !sorted {
		// An upgraded server is still sorting the guide it already held
		// into buckets. Until it has finished, the buckets of a programme
		// are worked out as its channel's programmes in the window are
		// read, so the shelf holds the same programmes all along.
		query = `WITH channels(id,source,guide,unused) AS (` + shelfChannelRows(dialect) + `),
 wanted(bucket) AS (SELECT CAST(? AS TEXT)),
 chosen AS (
 SELECT c.id,b.source_id,b.channel_id,b.start_ms FROM channels c
 CROSS JOIN livetv_programmes b ON b.source_id=` + guideStorageFor("c.source") + ` AND b.channel_id=c.guide
 WHERE b.start_ms>=? AND b.start_ms<? AND b.end_ms>? AND ` + guideBucketMember("b", "(SELECT bucket FROM wanted)") + `
 ORDER BY b.start_ms,b.source_id,b.channel_id LIMIT ?
 ) SELECT c.id,p.data FROM chosen c JOIN livetv_programmes p
 ON p.source_id=c.source_id AND p.channel_id=c.channel_id AND p.start_ms=c.start_ms
 ORDER BY c.start_ms,c.id,c.source_id,c.channel_id`
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var programmes []Programme
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, nil, err
		}
		var p Programme
		if err := decodeAiring(raw, &p); err != nil {
			return nil, nil, err
		}
		p.ID = fmt.Sprintf("%s-%d", id, p.Start.UnixMilli())
		p.ChannelID = id
		programmes = append(programmes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	var virtual []shelfChannel
	var personal []Channel
	for _, ch := range channels {
		if ch.Kind != "virtual" {
			continue
		}
		if ch.Personal != nil {
			personal = append(personal, ch)
		} else {
			virtual = append(virtual, shelfChannel{ID: ch.ID})
		}
	}
	candidateLimit := min(max(1, limit)*4+1, 801)
	appendVirtual := func(p Programme) {
		if category == "tonight" || frontend.LiveCategory(p.Item.Genres, category, p.Item.MediaType) {
			programmes = append(programmes, p)
			return
		}
		for _, genre := range p.Item.Genres {
			if strings.EqualFold(strings.TrimSpace(genre), category) {
				programmes = append(programmes, p)
				return
			}
		}
	}
	if len(virtual) > 0 {
		s.searchDemanded.Store(true)
		ids, err := json.Marshal(virtual)
		if err != nil {
			return nil, nil, err
		}
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), `
WITH allowed(id,source,guide,unused) AS (`+shelfChannelRows(dialect)+`)
SELECT v.data FROM livetv_search_virtual v JOIN allowed a ON a.id=v.channel_id
WHERE v.viewer_id=0 AND v.start_ms>=? AND v.start_ms<? AND v.end_ms>?
ORDER BY v.start_ms,v.channel_id LIMIT ?`, string(ids), from.Add(-24*time.Hour).UnixMilli(), until.UnixMilli(), from.UnixMilli(), candidateLimit)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return nil, nil, err
			}
			var p Programme
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, nil, err
			}
			appendVirtual(p)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		rows.Close()
	}
	personalRows, err := s.guideShelfPersonal(ctx, u, personal, from, until, candidateLimit)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range personalRows {
		appendVirtual(p)
	}
	sort.SliceStable(programmes, func(i, j int) bool {
		a, b := programmes[i], programmes[j]
		return a.Start.Before(b.Start) || a.Start.Equal(b.Start) && a.ChannelID < b.ChannelID
	})
	return channels, programmes, nil
}

// guideShelfPersonal reads the latest saved lineup and overlapping airings
// for all admitted personal channels in one statement. A live local clock
// overrides the saved cursor exactly as it does for the normal guide.
func (s *Service) guideShelfPersonal(ctx context.Context, u *core.User, channels []Channel, from, until time.Time, limit int) ([]Programme, error) {
	if u == nil || u.ID <= 0 || s.o.Picker == nil || len(channels) == 0 {
		return nil, nil
	}
	var windows [][3]any
	now := s.o.Now()
	s.personalMu.Lock()
	for _, ch := range channels {
		var shift int64
		var useSaved int
		if ch.Personal.PauseWhenAway {
			if clock := s.personalClocks[personalKey{u.ID, ch.ID}]; clock != nil {
				at, position := now, clock.cursor
				if clock.active {
					if at.Before(clock.welcomeUntil) {
						at = clock.welcomeUntil
					}
					if at.After(clock.welcomeUntil) {
						start := clock.at
						if clock.welcomeUntil.After(start) {
							start = clock.welcomeUntil
						}
						position += at.UnixMilli() - start.UnixMilli()
					}
				}
				shift = at.UnixMilli() - position
			} else {
				shift, useSaved = now.UnixMilli(), 1
			}
		}
		windows = append(windows, [3]any{ch.ID, shift, useSaved})
	}
	s.personalMu.Unlock()
	body, err := json.Marshal(windows)
	if err != nil {
		return nil, err
	}
	d := store.DialectOf(s.o.DB)
	set := "SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]') FROM json_each(?)"
	if d == store.Postgres {
		set = "SELECT value->>0,CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT) FROM json_array_elements(CAST(? AS json))"
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), `
WITH requested(channel_id,clock_ms,use_saved) AS (`+set+`),
latest AS (
 SELECT p.viewer_id,p.channel_id,p.day,r.clock_ms-r.use_saved*p.cursor_ms AS shift_ms
 FROM requested r JOIN livetv_personal p ON p.viewer_id=? AND p.channel_id=r.channel_id AND p.day=(
  SELECT recent.day FROM livetv_personal recent WHERE recent.viewer_id=p.viewer_id AND recent.channel_id=r.channel_id
  ORDER BY recent.built_at DESC LIMIT 1)
), windows AS (
 SELECT latest.*,CAST(? AS BIGINT)-shift_ms AS lo,CAST(? AS BIGINT)-shift_ms AS hi FROM latest
)
SELECT w.channel_id,w.shift_ms,p.data
FROM windows w JOIN livetv_personal_programmes p ON p.viewer_id=w.viewer_id AND p.channel_id=w.channel_id AND p.day=w.day
WHERE p.start_ms>=COALESCE((SELECT MAX(prior.start_ms) FROM livetv_personal_programmes prior
 WHERE prior.viewer_id=w.viewer_id AND prior.channel_id=w.channel_id AND prior.day=w.day AND prior.start_ms<=w.lo),w.lo)
AND p.start_ms<w.hi AND p.end_ms>w.lo
ORDER BY p.start_ms+w.shift_ms,w.channel_id LIMIT ?`, string(body), u.ID, from.UnixMilli(), until.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Programme
	for rows.Next() {
		var id string
		var shift int64
		var data []byte
		if err := rows.Scan(&id, &shift, &data); err != nil {
			return nil, err
		}
		p, err := decodePersonalProgramme(data, id, u.ID, time.Duration(shift)*time.Millisecond)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}
