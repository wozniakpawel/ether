package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/store"
)

// The TV guide is the largest thing a server with Live TV stores, so an airing
// is stored lean. It names its channel by a number instead of repeating the
// source and the channel in its row and in every index, its JSON leaves out
// what the row's columns say, the search index holds no second copy of the
// texts, and only what a genre row of Home reads has an entry of its own.
//
// livetv_airing_channels.longest_ms is at least the length of the channel's
// longest airing. An airing on now started at most that long ago, so one index
// on (channel,start_ms) answers what is on, what comes next and a window.
//
// Only a channel somebody can watch has its whole guide stored, see
// wholeGuides. livetv_airing_channels.whole says which have.
//
// livetv_programmes and what belongs to it is the form before that. The guide
// a server holds is copied a page at a time once it listens
// (livetv_airings/2). Until the last page every read uses the old form and an
// import writes both; livetv_programmes_retired then empties the old one.
const (
	airingsComponent = "livetv_airings"
	// airingsCopied is the version that says the copy is complete.
	airingsCopied     = 2
	programmesRetired = "livetv_programmes_retired"
	airingCopyRows    = 500
	// removedAirings begins the source of a deleted source's channels on
	// SQLite, which guideCleanupLoop empties.
	removedAirings = "removed:"
)

const airingsSchema = `
CREATE TABLE livetv_airing_channels (
 id INTEGER PRIMARY KEY, source_id TEXT NOT NULL, guide_id TEXT NOT NULL, longest_ms BIGINT NOT NULL,
 whole INTEGER NOT NULL DEFAULT 1,
 UNIQUE(source_id,guide_id)
);
CREATE TABLE livetv_airings (
 id INTEGER PRIMARY KEY, channel BIGINT NOT NULL, start_ms BIGINT NOT NULL, end_ms BIGINT NOT NULL,
 title_key BLOB NOT NULL, data TEXT NOT NULL
);
CREATE UNIQUE INDEX livetv_airings_channel ON livetv_airings(channel,start_ms);
CREATE INDEX livetv_airings_start ON livetv_airings(start_ms);
CREATE INDEX livetv_airings_title ON livetv_airings(title_key,start_ms);
CREATE VIEW livetv_active_airings AS
 SELECT k.source_id, k.guide_id AS channel_id, p.start_ms, p.end_ms, ` + airingData + ` AS data, p.title_key
 FROM livetv_airings p JOIN livetv_airing_channels k ON k.id=p.channel
 WHERE k.source_id NOT LIKE 'removed:%';
`

// airingData is an airing's JSON with the times its columns hold, as
// decodeAiring reads it.
const airingData = `('{"t":['||p.start_ms||','||p.end_ms||'],'||substr(p.data,2))`

func airingSearchText(row string) string {
	return `livetv_search_fold(coalesce(json_extract(` + row + `.data,'$.item.title'),'') || ' ' || coalesce(json_extract(` + row + `.data,'$.item.episodeTitle'),'') || ' ' || coalesce(json_extract(` + row + `.data,'$.item.summary'),''))`
}

// airingBuckets selects what Home's rows by category and genre find an airing
// by: every value one of the parts returns, for the row's data.
func airingBuckets(row string) string {
	media := "json_extract(" + row + ".data,'$.item.mediaType')"
	genres := "json_each(" + row + ".data,'$.item.genres') g"
	return `SELECT 'category:'||CASE WHEN ` + media + `='episode' THEN 'series' ELSE 'movie' END AS bucket WHERE ` + media + ` IN ('episode','movie')
 UNION SELECT 'genre:'||` + guideGenreFold + ` FROM ` + genres + ` WHERE LENGTH(TRIM(g.value)) BETWEEN 1 AND 256
 UNION SELECT 'category:'||(` + guideGenreCategory + `) FROM ` + genres + ` WHERE (` + guideGenreCategory + `) IS NOT NULL`
}

func airingsSQLite() string {
	add := `
 INSERT INTO livetv_airing_buckets(bucket,start_ms,airing) SELECT bucket,new.start_ms,new.id FROM (` + airingBuckets("new") + `);
 INSERT INTO livetv_airing_search(rowid,body) VALUES(new.id,` + airingSearchText("new") + `);`
	remove := `
 DELETE FROM livetv_airing_buckets WHERE start_ms=old.start_ms AND airing=old.id AND bucket IN (` + airingBuckets("old") + `);
 DELETE FROM livetv_airing_search WHERE rowid=old.id;`
	return airingsSchema + `
CREATE TABLE livetv_airing_buckets (bucket TEXT NOT NULL, start_ms BIGINT NOT NULL, airing INTEGER NOT NULL, PRIMARY KEY(bucket,start_ms,airing)) WITHOUT ROWID;
CREATE VIRTUAL TABLE livetv_airing_search USING fts5(body, content='', contentless_delete=1, tokenize='unicode61');
CREATE TRIGGER livetv_airings_insert AFTER INSERT ON livetv_airings BEGIN` + add + ` END;
CREATE TRIGGER livetv_airings_delete AFTER DELETE ON livetv_airings BEGIN` + remove + ` END;
CREATE TRIGGER livetv_airings_update AFTER UPDATE OF data ON livetv_airings WHEN old.data<>new.data BEGIN` + remove + add + ` END;
`
}

func airingsPostgres() string {
	genres := `jsonb_array_elements_text(CASE WHEN jsonb_typeof(data::jsonb->'item'->'genres')='array' THEN data::jsonb->'item'->'genres' ELSE '[]'::jsonb END) g`
	return store.TranslateDDL(airingsSchema) + `
CREATE FUNCTION livetv_airing_buckets(data TEXT) RETURNS TEXT[] LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS $$
 SELECT ARRAY(
  SELECT 'category:'||CASE data::jsonb->'item'->>'mediaType' WHEN 'episode' THEN 'series' ELSE 'movie' END
   WHERE data::jsonb->'item'->>'mediaType' IN ('episode','movie')
  UNION SELECT 'genre:'||` + guideGenreFold + ` FROM ` + genres + ` WHERE LENGTH(TRIM(g.value)) BETWEEN 1 AND 256
  UNION SELECT 'category:'||(` + guideGenreCategory + `) FROM ` + genres + ` WHERE (` + guideGenreCategory + `) IS NOT NULL)
$$;
CREATE INDEX livetv_airings_buckets ON livetv_airings USING gin(livetv_airing_buckets(data));
` + pgAiringSearchText + `
CREATE INDEX livetv_airings_search ON livetv_airings USING gin(to_tsvector('simple',livetv_airing_search_text(data)));
`
}

// Working out the words of an airing costs PostgreSQL about a third of a
// millisecond. It takes that for next to nothing when it can look into the
// function, and then reads every airing in the order of time rather than use
// the text index. PL/pgSQL keeps the function closed, and its cost counts.
var pgAiringSearchText = pgSchemaQualified(`CREATE FUNCTION livetv_airing_search_text(value text) RETURNS text
 LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE COST 10000 AS $$
 BEGIN RETURN %1$I.livetv_programme_search_text(value); END $$`)

func init() {
	store.RegisterAfterVersion(airingsComponent, 1, "livetv", 43)
	store.RegisterAfterVersion(airingsComponent, airingsCopied, "livetv", 43)
	// SQLite's triggers fill both from the airings a restore inserts.
	store.RegisterLocalTable("livetv_airing_buckets")
	store.Register(airingsComponent, 1, airingsSQLite())
	store.RegisterDialect(airingsComponent, 1, store.Postgres, airingsPostgres())
	store.Register(airingsComponent, airingsCopied, "")
	store.RegisterSQLiteChunks(airingsComponent, airingsCopied, copyAirings(store.SQLite))
	store.RegisterPostgresChunks(airingsComponent, airingsCopied, copyAirings(store.Postgres))
	store.RegisterRestore(airingsComponent, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		copied := store.RestoreSourceVersion(ctx, airingsComponent) >= airingsCopied
		return func(ctx context.Context, tx *sql.Tx) error {
			// A dump from before the copy was complete brings the old form.
			copyPage := copyAirings(store.RestoreDialect(ctx))
			for cursor, done := "{}", copied; !done; {
				var err error
				if cursor, done, err = copyPage(ctx, tx, cursor); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM livetv_programmes`)
			return err
		}, nil
	}, "livetv_airing_search")

	// What reads or fills the old form must be done with it first.
	store.RegisterAfterVersion(programmesRetired, 1, airingsComponent, airingsCopied)
	store.RegisterAfter(programmesRetired, homeGuideComponent, "livetv_home_guide_indexes",
		catchUpRatingsComponent, catchUpRatingsBackfill, "viewer_policy")
	store.Register(programmesRetired, 1, "")
	store.RegisterSQLiteChunks(programmesRetired, 1, retireProgrammesSQLite)
	store.RegisterPostgresChunks(programmesRetired, 1, retireProgrammesPostgres)
	// Dropping an index reads all of it while it holds the writer, so they go
	// when the table is empty.
	store.RegisterAfterVersion(emptyGuideSearch, 2, programmesRetired, 1)
	store.RetireIndexes(emptyGuideSearch, 2,
		store.RetiredIndex{Name: "livetv_programmes_window"}, store.RetiredIndex{Name: "livetv_programmes_guide_end"},
		store.RetiredIndex{Name: "livetv_programmes_duration"}, store.RetiredIndex{Name: "livetv_programmes_title"},
		store.RetiredIndex{Name: "livetv_programmes_time"}, store.RetiredIndex{Name: "livetv_home_bucket_time", Only: store.SQLite},
		store.RetiredIndex{Name: "livetv_search_programmes", Only: store.Postgres}, store.RetiredIndex{Name: "livetv_home_programme_categories", Only: store.Postgres})
	for _, table := range []string{"livetv_guide_buckets", "livetv_search_programmes", "livetv_search_programme_keys"} {
		store.RegisterRetiredTable(table)
	}
}

// guideForm is the form the guide is read in.
type guideForm struct{ lean bool }

// guideForm asks the database, not this server's memory, until the answer is
// the lean form: another node may finish the copy.
func (s *Service) guideForm(ctx context.Context) (guideForm, error) {
	lean, err := store.Applied(ctx, s.o.DB, airingsComponent, airingsCopied)
	return guideForm{lean}, err
}

// rows names an airing p of one guide channel, up to a WHERE that further
// conditions follow. source and guide are SQL
// expressions that can be repeated: a parameter is a numbered one.
func (f guideForm) rows(source, guide string) string {
	if f.lean {
		return `livetv_airing_channels k CROSS JOIN livetv_airings p WHERE k.source_id=` + source + ` AND k.guide_id=` + guide + ` AND p.channel=k.id`
	}
	return `livetv_programmes p WHERE p.source_id=` + guideStorageFor(source) + ` AND p.channel_id=` + guide
}

// join is rows as a join with a condition that further ones follow.
func (f guideForm) join(source, guide string) string {
	if f.lean {
		return `livetv_airing_channels k ON k.source_id=` + source + ` AND k.guide_id=` + guide + ` JOIN livetv_airings p ON p.channel=k.id`
	}
	return `livetv_programmes p ON p.source_id=` + guideStorageFor(source) + ` AND p.channel_id=` + guide
}

// sourceRows is rows for every channel of the source ?.
func (f guideForm) sourceRows() string {
	if f.lean {
		return `livetv_airing_channels k CROSS JOIN livetv_airings p WHERE k.source_id=? AND p.channel=k.id`
	}
	return `livetv_programmes p WHERE p.source_id=` + guideStorageParam()
}

// endsAfter is the condition that p ends after at, a parameter that can be
// repeated. It bounds the start as well, so nothing older is read.
func (f guideForm) endsAfter(at string) string {
	if f.lean {
		return `p.end_ms>` + at + ` AND p.start_ms>CAST(` + at + ` AS BIGINT)-k.longest_ms`
	}
	return `p.end_ms>` + at
}

// lastEnd selects when the guide of a channel ends.
func (f guideForm) lastEnd(source, guide string) string {
	if f.lean {
		return `(SELECT MAX(p.end_ms) FROM ` + f.rows(source, guide) + `
			AND p.start_ms>=(SELECT MAX(l.start_ms) FROM livetv_airings l WHERE l.channel=k.id)-k.longest_ms)`
	}
	return `(SELECT MAX(p.end_ms) FROM ` + f.rows(source, guide) + `)`
}

// data is what decodeAiring reads of p.
func (f guideForm) data() string {
	if f.lean {
		return airingData
	}
	return "p.data"
}

// guide is the guide channel of p.
func (f guideForm) guide() string {
	if f.lean {
		return "k.guide_id"
	}
	return "p.channel_id"
}

// view is every airing on show with its source and guide channel.
func (f guideForm) view() string {
	if f.lean {
		return "livetv_active_airings"
	}
	return "livetv_active_programmes"
}

// titleKey is a title key as title_key holds it.
func (f guideForm) titleKey(key string) any {
	if f.lean {
		return airingTitleKey(key)
	}
	return key
}

// storedTitleKey is titleKey as it is read back.
func (f guideForm) storedTitleKey(key string) []byte {
	if f.lean {
		return airingTitleKey(key)
	}
	return []byte(key)
}

func airingTitleKey(key string) []byte {
	b, _ := hex.DecodeString(key)
	return b
}

// searched joins the airings a full-text query finds with their channels c,
// up to a WHERE that takes the query's text. storage tells airings that begin
// together apart.
func (f guideForm) searched(pg bool) (from, storage string) {
	if f.lean {
		source, storage := "", "k.source_id,k.guide_id"
		if pg {
			source = `livetv_airings p JOIN livetv_airing_channels k ON k.id=p.channel
				JOIN livetv_channels c ON coalesce(nullif(c.data::jsonb->>'guideSourceId',''),c.data::jsonb->>'sourceId')=k.source_id AND (c.data::jsonb->>'guideId')=k.guide_id
				WHERE to_tsvector('simple', livetv_airing_search_text(p.data)) @@ to_tsquery('simple',?)`
			return source, storage
		}
		return `livetv_airing_search f CROSS JOIN livetv_airings p ON p.id=f.rowid
			CROSS JOIN livetv_airing_channels k ON k.id=p.channel
			JOIN livetv_channels c ON coalesce(nullif(json_extract(c.data,'$.guideSourceId'),''),json_extract(c.data,'$.sourceId'))=+k.source_id AND json_extract(c.data,'$.guideId')=+k.guide_id
			WHERE livetv_airing_search MATCH ?`, storage
	}
	current := ` AND p.source_id=` + guideStorageFor("COALESCE(g.source_id,p.source_id)")
	if pg {
		return `livetv_programmes p LEFT JOIN livetv_guide_generations g ON g.storage_id=p.source_id
			JOIN livetv_channels c ON coalesce(nullif(c.data::jsonb->>'guideSourceId',''),c.data::jsonb->>'sourceId')=COALESCE(g.source_id,p.source_id) AND (c.data::jsonb->>'guideId')=p.channel_id
			WHERE to_tsvector('simple', ` + pgProgrammeSearchText + `) @@ to_tsquery('simple',?)` + current, "p.source_id,p.channel_id"
	}
	return `livetv_search_programmes f CROSS JOIN livetv_programmes p
		ON p.source_id=f.source AND p.channel_id=f.channel AND p.start_ms=f.start
		LEFT JOIN livetv_guide_generations g ON g.storage_id=p.source_id
		JOIN livetv_channels c ON coalesce(nullif(json_extract(c.data,'$.guideSourceId'),''),json_extract(c.data,'$.sourceId'))=+COALESCE(g.source_id,p.source_id) AND json_extract(c.data,'$.guideId')=+p.channel_id
		WHERE livetv_search_programmes MATCH ?` + current, "p.source_id,p.channel_id"
}

// catchUpSearch reads the newest airings that a full-text query finds, each with its
// channel. Its arguments are the query's text, now, the earliest start, the channels as
// a JSON array and how many.
func (f guideForm) catchUpSearch(pg bool) string {
	const newest = ` ORDER BY p.start_ms DESC,c.id LIMIT ?`
	if !pg {
		from, _ := f.searched(false)
		return `SELECT c.id,` + f.data() + ` FROM ` + from + ` AND p.end_ms<=? AND p.start_ms>=? AND c.id IN (SELECT value FROM json_each(?))` + newest
	}
	if !f.lean {
		from, _ := f.searched(true)
		return `SELECT c.id,` + f.data() + ` FROM ` + from + ` AND p.end_ms<=? AND p.start_ms>=? AND c.id IN (SELECT json_array_elements_text(CAST(? AS json)))` + newest
	}
	// The hits come first, as in SearchLiveTV.
	return `WITH hits AS MATERIALIZED (
		SELECT p.id,p.channel,p.start_ms FROM livetv_airings p
		WHERE to_tsvector('simple', livetv_airing_search_text(p.data)) @@ to_tsquery('simple',?)
		AND p.end_ms<=? AND p.start_ms>=?
	), channel_guides AS MATERIALIZED (
		SELECT c.id, k.id AS channel
		FROM livetv_channels c
		JOIN livetv_airing_channels k ON k.source_id=COALESCE(NULLIF(c.data::jsonb->>'guideSourceId',''),c.data::jsonb->>'sourceId')
			AND k.guide_id=c.data::jsonb->>'guideId'
		WHERE c.id IN (SELECT json_array_elements_text(CAST(? AS json)))
	), newest AS (
		SELECT c.id,h.id AS airing,h.start_ms FROM hits h JOIN channel_guides c ON c.channel=h.channel
		ORDER BY h.start_ms DESC,c.id LIMIT ?
	)
	SELECT f.id,` + f.data() + ` FROM newest f JOIN livetv_airings p ON p.id=f.airing ORDER BY f.start_ms DESC,f.id`
}

// Fields declared here win over the ones they hide.
type (
	plainProgramme Programme
	plainItem      Item
	leanItem       struct {
		Key        core.RatingKey `json:"key,omitempty"`
		DurationMS *int64         `json:"durationMs,omitempty"`
		plainItem
	}
	leanProgramme struct {
		ID        string     `json:"id,omitempty"`
		ChannelID string     `json:"channelId,omitempty"`
		Start     *time.Time `json:"start,omitempty"`
		End       *time.Time `json:"end,omitempty"`
		Item      leanItem   `json:"item"`
		plainProgramme
	}
)

// encodeAiring is an airing as livetv_airings.data holds it: without its
// channel, its times, and its length where that is the time between them.
func encodeAiring(p Programme) ([]byte, error) {
	lean := leanProgramme{Item: leanItem{Key: p.Item.Key, plainItem: plainItem(p.Item)}, plainProgramme: plainProgramme(p)}
	if p.Item.DurationMS != p.End.UnixMilli()-p.Start.UnixMilli() {
		lean.Item.DurationMS = &p.Item.DurationMS
	}
	return json.Marshal(lean)
}

// decodeAiring reads an airing in either form (guideForm.data).
func decodeAiring(raw []byte, p *Programme) error {
	rest, lean := bytes.CutPrefix(raw, []byte(`{"t":[`))
	if !lean {
		return json.Unmarshal(raw, p)
	}
	times, _, ok := bytes.Cut(rest, []byte("]"))
	from, until, both := bytes.Cut(times, []byte(","))
	start, err := strconv.ParseInt(string(bytes.TrimSpace(from)), 10, 64)
	end, endErr := strconv.ParseInt(string(bytes.TrimSpace(until)), 10, 64)
	if !ok || !both || err != nil || endErr != nil {
		return errors.New("livetv: a guide row has no times")
	}
	p.Item.DurationMS = end - start
	if err := json.Unmarshal(raw, p); err != nil {
		return err
	}
	p.Start, p.End = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
	return nil
}

// decodeAirings reads a JSON array of what guideForm.data returns.
func decodeAirings(raw []byte) ([]Programme, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]Programme, len(rows))
	for i, row := range rows {
		if err := decodeAiring(row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// airingRow is an airing to store.
type airingRow struct {
	programmeKey
	end   int64
	data  []byte
	title []byte
}

func newAiringRow(p Programme) (airingRow, error) {
	data, err := encodeAiring(p)
	return airingRow{guideProgrammeKey(p), p.End.UnixMilli(), data, airingTitleKey(programmeTitleKey(p.Item.Title))}, err
}

// writeAirings stores and removes airings of a source. longest holds, for a
// channel whose last change this is, the length of its longest airing. With
// missing only airings that are not stored yet are added.
func writeAirings(ctx context.Context, tx *sql.Tx, source string, write []airingRow, remove []programmeKey, longest map[string]int64, missing bool) error {
	want := map[string]int64{}
	for _, k := range remove {
		want[k.channel] = 0
	}
	for _, r := range write {
		want[r.channel] = max(want[r.channel], r.end-r.start)
	}
	if len(want) == 0 {
		return nil
	}
	args := []any{source}
	for guide := range want {
		args = append(args, guide)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,guide_id,longest_ms FROM livetv_airing_channels WHERE source_id=? AND guide_id IN (`+batchValues("?", len(want))+`)`, args...)
	if err != nil {
		return err
	}
	ids, held := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		var id, ms int64
		var guide string
		if err := rows.Scan(&id, &guide, &ms); err != nil {
			rows.Close()
			return err
		}
		ids[guide], held[guide] = id, ms
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, guide := range slices.Sorted(maps.Keys(want)) {
		ms := want[guide]
		id, stored := ids[guide]
		if !stored {
			if err := tx.QueryRowContext(ctx, `INSERT INTO livetv_airing_channels(source_id,guide_id,longest_ms) VALUES(?,?,?) RETURNING id`, source, guide, ms).Scan(&id); err != nil {
				return err
			}
			ids[guide] = id
			continue
		}
		ms = max(ms, held[guide])
		if exact, last := longest[guide]; last {
			ms = exact
		}
		if ms != held[guide] {
			if _, err := tx.ExecContext(ctx, `UPDATE livetv_airing_channels SET longest_ms=? WHERE id=?`, ms, id); err != nil {
				return err
			}
		}
	}
	if len(remove) > 0 {
		args = args[:0]
		for _, k := range remove {
			args = append(args, ids[k.channel], k.start)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_airings WHERE (channel,start_ms) IN (`+batchValues("(?,?)", len(remove))+`)`, args...); err != nil {
			return err
		}
	}
	if len(write) == 0 {
		return nil
	}
	args = args[:0]
	for _, r := range write {
		args = append(args, ids[r.channel], r.start, r.end, r.title, string(r.data))
	}
	conflict := `DO UPDATE SET end_ms=excluded.end_ms,title_key=excluded.title_key,data=excluded.data`
	if missing {
		conflict = `DO NOTHING`
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO livetv_airings(channel,start_ms,end_ms,title_key,data) VALUES `+batchValues("(?,?,?,?,?)", len(write))+`
		ON CONFLICT(channel,start_ms) `+conflict, args...)
	return err
}

// guideForms reports, in tx, which forms of the guide an import writes.
func guideForms(ctx context.Context, tx *sql.Tx) (old, lean bool, err error) {
	var version sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations WHERE component=?`, airingsComponent).Scan(&version)
	return version.Int64 < airingsCopied, version.Int64 >= 1, err
}

// copyAirings copies the next page of the guide on show, of one source after
// another and in the order of the old primary key.
func copyAirings(d store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		return copyAiringPage(ctx, tx, d, cursor)
	}
}

func copyAiringPage(ctx context.Context, tx *sql.Tx, d store.Dialect, cursor string) (string, bool, error) {
	if cursor == "" {
		return "{}", false, nil // before the server listens
	}
	var at struct {
		Source, Channel string
		Start           int64
		// Freed counts the turns that made room first.
		Freed int64 `json:",omitempty"`
	}
	if err := json.Unmarshal([]byte(cursor), &at); err != nil {
		return cursor, false, err
	}
	next := func() (string, bool, error) {
		b, err := json.Marshal(at)
		return string(b), false, err
	}
	if d == store.SQLite {
		if freed, err := makeAiringRoom(ctx, tx); err != nil {
			return cursor, false, err
		} else if freed {
			at.Freed++
			return next()
		}
	}
	if at.Source != "" {
		// An import that writes meanwhile writes both forms, whole batches at
		// a time: SQLite has one writer, PostgreSQL this lock.
		if err := store.LockKey(ctx, d, tx, channelWriterLockKey); err != nil {
			return cursor, false, err
		}
		limit := store.ChunkRows(ctx, airingCopyRows)
		rows, err := tx.QueryContext(ctx, `SELECT channel_id,start_ms,end_ms,data FROM livetv_programmes
			WHERE source_id=`+guideStorageParam()+` AND (channel_id,start_ms)>(?,?) ORDER BY channel_id,start_ms LIMIT ?`, at.Source, at.Channel, at.Start, limit)
		if err != nil {
			return cursor, false, err
		}
		read := 0
		var page []airingRow
		for rows.Next() {
			var end int64
			var raw []byte
			if err = rows.Scan(&at.Channel, &at.Start, &end, &raw); err != nil {
				break
			}
			read++
			var p Programme
			if json.Unmarshal(raw, &p) != nil {
				continue // no reader could read it either
			}
			p.ChannelID, p.Start, p.End = at.Channel, time.UnixMilli(at.Start), time.UnixMilli(end)
			var row airingRow
			if row, err = newAiringRow(p); err != nil {
				break
			}
			page = append(page, row)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return cursor, false, err
		}
		if err := writeAirings(ctx, tx, at.Source, page, nil, nil, true); err != nil {
			return cursor, false, err
		}
		if read == limit {
			return next()
		}
	}
	var source sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM livetv_sources WHERE id>?`, at.Source).Scan(&source); err != nil || !source.Valid {
		return cursor, err == nil, err
	}
	at.Source, at.Channel, at.Start = source.String, "", math.MinInt64
	return next()
}

// The copy wants this much room on the disk: for the write-ahead log and for a
// kilobyte an airing, more than one takes, but never more than the ceiling.
const (
	airingCopyLog     = 128 << 20
	airingCopyBytes   = 1 << 10
	airingCopyCeiling = 1 << 30
)

// airingDiskFree is the free space of the volume that holds a file.
var airingDiskFree = func(file string) (int64, error) {
	_, free, err := datafs.Usage(filepath.Dir(file))
	return free, err
}

// makeAiringRoom keeps the copy from filling a disk that has little space left.
// It then removes old guides first, a page of rows a turn: the copy uses the
// pages they leave in the file. With none left it is an error, and the upgrade
// tries again until there is space.
func makeAiringRoom(ctx context.Context, tx *sql.Tx) (freed bool, err error) {
	var file string
	var inside, most int64
	// The span of the row numbers is at least the number of airings, and two
	// seeks instead of a count.
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT file FROM pragma_database_list WHERE name='main'),
		(SELECT freelist_count FROM pragma_freelist_count)*(SELECT page_size FROM pragma_page_size),
		COALESCE((SELECT MAX(rowid) FROM livetv_programmes)-(SELECT MIN(rowid) FROM livetv_programmes)+1,0)`).Scan(&file, &inside, &most); err != nil || file == "" {
		return false, err
	}
	need := min(airingCopyCeiling, airingCopyLog+most*airingCopyBytes)
	free, err := airingDiskFree(file)
	if err != nil || free+inside >= need {
		return false, nil // a volume that can't be measured is tried
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM livetv_programmes WHERE rowid IN (SELECT rowid FROM livetv_programmes
		WHERE source_id IN (SELECT storage_id FROM livetv_guide_generations WHERE active=0) LIMIT ?)`, store.ChunkPhaseRows(ctx, "room", airingCopyRows))
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	return false, fmt.Errorf("the disk has %d MB free: moving the TV guide to its smaller form goes on when it has %d MB", free>>20, need>>20)
}

// The old form's triggers go first: what empties the tables then writes nothing
// beside them. The empty livetv_programmes stays, for a backup from before to be
// restored into.
var programmeTriggerDrops = []string{
	"DROP TRIGGER IF EXISTS livetv_home_bucket_insert", "DROP TRIGGER IF EXISTS livetv_home_bucket_update",
	"DROP TRIGGER IF EXISTS livetv_search_programmes_insert", "DROP TRIGGER IF EXISTS livetv_search_programmes_delete", "DROP TRIGGER IF EXISTS livetv_search_programmes_update",
}

// Emptied a page of rows at a time, then dropped. The full-text index is
// emptied through its own tables: as rows of the index each would be looked up
// in all of it.
var programmeTables = []struct{ name, drop string }{
	{"livetv_guide_buckets", "livetv_guide_buckets"},
	{"livetv_search_programmes_content", ""},
	{"livetv_search_programmes_docsize", ""},
	{"livetv_search_programmes_data", "livetv_search_programmes"},
	{"livetv_search_programme_keys", "livetv_search_programme_keys"},
	{"livetv_programmes", ""},
}

func retireProgrammesSQLite(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		return "0 0", false, nil // before the server listens
	}
	// The step, and how many turns emptying a table has taken: a cursor that
	// stays the same is an error to the upgrade.
	var step, turn int
	if _, err := fmt.Sscan(cursor, &step, &turn); err != nil {
		return cursor, false, err
	}
	at := func(step, turn int) string { return fmt.Sprint(step, " ", turn) }
	if step < len(programmeTriggerDrops) {
		began := time.Now()
		for ; step < len(programmeTriggerDrops) && time.Since(began) < guideImportHoldTarget; step++ {
			if _, err := tx.ExecContext(ctx, programmeTriggerDrops[step]); err != nil {
				return cursor, false, err
			}
		}
		return at(step, 0), false, nil
	}
	i := step - len(programmeTriggerDrops)
	if i == len(programmeTables) {
		return cursor, true, nil
	}
	table := programmeTables[i]
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table.name).Scan(&exists); err != nil {
		return cursor, false, err
	}
	if exists {
		// A few rows at a time, so that a turn that comes to a cold part of a
		// slow disk ends soon.
		began, empty := time.Now(), false
		for left := store.ChunkRows(ctx, 2000); left > 0 && !empty && time.Since(began) < guideImportHoldTarget; {
			n := min(left, 50)
			res, err := tx.ExecContext(ctx, `DELETE FROM `+table.name+` WHERE rowid IN (SELECT rowid FROM `+table.name+` ORDER BY rowid LIMIT ?)`, n)
			if err != nil {
				return cursor, false, fmt.Errorf("empty %s: %w", table.name, err)
			}
			gone, err := res.RowsAffected()
			if err != nil {
				return cursor, false, err
			}
			empty, left = gone < int64(n), left-n
		}
		if !empty {
			return at(step, turn+1), false, nil
		}
	}
	if table.drop != "" {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+table.drop); err != nil {
			return cursor, false, err
		}
	}
	return at(step+1, 0), false, nil
}

// programmesRetiredAfter is how many seconds PostgreSQL keeps the old form.
var programmesRetiredAfter = 60

func retireProgrammesPostgres(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	// A read that asked for the form just before the last page was copied would
	// find an empty guide. It has a minute, by the clock: how long a turn takes
	// with the rest after it depends on what else the server does.
	if cursor == "" {
		return "0 0", false, nil
	}
	var began, turn, now int64
	if n, _ := fmt.Sscan(cursor, &began, &turn); n < 2 {
		began, turn = 0, 0 // a counter of an earlier build
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_programmes),EXTRACT(EPOCH FROM clock_timestamp())::bigint`).Scan(&held, &now); err != nil {
		return cursor, false, err
	}
	if began == 0 {
		began = now
	}
	if held && now-began < int64(programmesRetiredAfter) {
		_, err := tx.ExecContext(ctx, `SELECT pg_sleep(1)`)
		return fmt.Sprint(began, " ", turn+1), false, err
	}
	_, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='2s'; TRUNCATE livetv_programmes;`)
	return cursor, err == nil, err
}
