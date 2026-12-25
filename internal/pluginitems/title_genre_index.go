package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

var titleGenreAliases = []string{"genre", "genres", "tag", "tags"}

const projectedTextBackfill = "plugin_projected_text_backfill"

// titleGenreBackfill indexes the genres of the items a server held when it
// installed plugin_title_genres.
const titleGenreBackfill = "plugin_title_genres_backfill"
const projectedTextSeek = "plugin_projected_text_seek"

func extraTitleGenreFields(decl plugins.MediaKindMeta) []string {
	return slices.DeleteFunc(projectedGenreFields(decl), func(field string) bool {
		return slices.Contains(titleGenreAliases, field)
	})
}

func init() {
	const version = 74
	const tables = "CREATE TABLE plugin_title_genres (item_ref TEXT NOT NULL, genre TEXT NOT NULL);\n" +
		"CREATE INDEX plugin_title_genres_ref ON plugin_title_genres(item_ref);\n"
	const changedItem = "(SELECT NEW.item_ref AS item_ref, NEW.fields AS fields) i"
	sqliteInsert := insertTitleGenreIndex(false, changedItem)
	pending := store.BackfillPending(titleGenreBackfill)
	store.Register("pluginitems", version, tables+
		"CREATE INDEX plugin_title_genres_ascii ON plugin_title_genres(lower(genre),item_ref);\n"+pending+`
CREATE TRIGGER plugin_title_genres_insert AFTER INSERT ON plugin_items BEGIN
`+sqliteInsert+` END;
CREATE TRIGGER plugin_title_genres_update AFTER UPDATE OF fields,item_ref ON plugin_items
WHEN OLD.fields IS NOT NEW.fields OR OLD.item_ref IS NOT NEW.item_ref BEGIN
DELETE FROM plugin_title_genres WHERE item_ref=OLD.item_ref;
`+sqliteInsert+` END;
CREATE TRIGGER plugin_title_genres_delete AFTER DELETE ON plugin_items BEGIN
DELETE FROM plugin_title_genres WHERE item_ref=OLD.item_ref;
END;`)
	store.RegisterDialect("pluginitems", version, store.Postgres, tables+
		"CREATE INDEX plugin_title_genres_fold ON plugin_title_genres(md5(lower(genre)),item_ref);\n"+pending+`
CREATE FUNCTION plugin_sync_title_genres() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
IF TG_OP='UPDATE' THEN
	IF OLD.fields=NEW.fields AND OLD.item_ref=NEW.item_ref THEN
		RETURN NULL;
	END IF;
END IF;
IF TG_OP<>'INSERT' THEN
	DELETE FROM plugin_title_genres WHERE item_ref=OLD.item_ref;
END IF;
IF TG_OP<>'DELETE' THEN
	`+insertTitleGenreIndex(true, changedItem)+`
END IF;
RETURN NULL;
END;
$$;
CREATE TRIGGER plugin_title_genres_sync AFTER INSERT OR UPDATE OF fields,item_ref OR DELETE ON plugin_items
FOR EACH ROW EXECUTE FUNCTION plugin_sync_title_genres();`)
	// The genres of the items already there are indexed after the server
	// listens, a range of items at a time; readers list an item's genres
	// from its fields until then (TitleRankPolicy.TitleGenresIndexed).
	const rangeItems = "(SELECT item_ref,fields FROM plugin_items WHERE $range) i"
	const clear = "DELETE FROM plugin_title_genres WHERE item_ref IN (SELECT item_ref FROM plugin_items WHERE $range)"
	store.RegisterRangeBackfill(titleGenreBackfill, "pluginitems", version, "plugin_items", "item_ref", 2000,
		[]string{clear, insertTitleGenreIndex(false, rangeItems)},
		// The range's items are held still while the chunk indexes them:
		// a write already made commits first (each statement reads
		// afresh), and one made after waits and re-indexes its item. An
		// item added meanwhile is indexed by its own trigger; one that
		// commits between the two statements already has its rows, so the
		// chunk leaves it alone.
		[]string{"SELECT 1 FROM plugin_items WHERE $range ORDER BY item_ref FOR SHARE", clear,
			insertTitleGenreIndex(true, "(SELECT item_ref,fields FROM plugin_items WHERE $range AND NOT EXISTS"+
				" (SELECT 1 FROM plugin_title_genres g WHERE g.item_ref=plugin_items.item_ref)) i")})

	// A persisted expression index using unicode_lower makes even a stock
	// SQLite integrity_check fail. Index stored folds instead; clients
	// without the TEMP projection can write NULL and use the read fallback.
	const foldMigration = "plugin_title_genre_fold"
	const nonASCII = "genre GLOB '" + store.SQLiteNonASCIIGlob + "'"
	store.RegisterAfterVersion(foldMigration, 1, "pluginitems", version)
	store.Register(foldMigration, 1, "")
	// The column and its trigger are added at once. The stored folds and the
	// two indexes over the existing genres follow in pages after the server
	// listens; until then a reader folds an unfolded genre itself
	// (store.FoldShadowInSQL), so it matches the same rows throughout.
	store.RegisterSQLiteSchemaChanges(foldMigration, 1, `
CREATE INDEX IF NOT EXISTS plugin_title_genres_folded ON plugin_title_genres(genre_fold,item_ref) WHERE genre_fold IS NOT NULL;
CREATE INDEX IF NOT EXISTS plugin_title_genres_unfolded ON plugin_title_genres(item_ref,genre) WHERE genre_fold IS NULL AND `+nonASCII+`;
DROP INDEX IF EXISTS plugin_title_genres_unicode;`)
	store.RegisterSQLiteChunks(foldMigration, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		const built = "indexes"
		switch cursor {
		case "":
			_, err := tx.ExecContext(ctx, `
ALTER TABLE plugin_title_genres ADD COLUMN genre_fold TEXT;
CREATE TRIGGER plugin_title_genres_invalidate_fold AFTER UPDATE OF genre ON plugin_title_genres
WHEN OLD.genre IS NOT NEW.genre AND NEW.genre_fold IS NOT NULL BEGIN
 UPDATE plugin_title_genres SET genre_fold=NULL WHERE rowid=NEW.rowid;
END;`)
			return "0", false, err
		case built:
			for _, index := range []store.SQLiteIndex{
				{Name: "plugin_title_genres_folded", DDL: "CREATE INDEX IF NOT EXISTS plugin_title_genres_folded ON plugin_title_genres(genre_fold,item_ref) WHERE genre_fold IS NOT NULL"},
				{Name: "plugin_title_genres_unfolded", DDL: "CREATE INDEX IF NOT EXISTS plugin_title_genres_unfolded ON plugin_title_genres(item_ref,genre) WHERE genre_fold IS NULL AND " + nonASCII},
			} {
				if err := store.BuildSQLiteMigrationIndex(ctx, tx, index); err != nil {
					return cursor, false, err
				}
			}
			_, err := tx.ExecContext(ctx, "DROP INDEX IF EXISTS plugin_title_genres_unicode")
			return cursor, err == nil, err
		}
		after, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return cursor, false, err
		}
		// A chunk folds at most rows genres and reads at most eight times
		// as many: where unfolded genres are dense the first bound ends it,
		// where they are sparse the second.
		rows := store.ChunkRows(ctx, 512)
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `WITH w AS (SELECT rowid,genre,genre_fold FROM plugin_title_genres WHERE rowid>? ORDER BY rowid LIMIT ?)
SELECT COALESCE((SELECT rowid FROM w WHERE genre_fold IS NULL AND `+nonASCII+` ORDER BY rowid LIMIT 1 OFFSET ?),(SELECT MAX(rowid) FROM w))`,
			after, 8*rows, rows-1).Scan(&last); err != nil {
			return cursor, false, err
		}
		if !last.Valid {
			return built, false, nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE plugin_title_genres SET genre_fold=unicode_lower(genre) WHERE rowid>? AND rowid<=? AND genre_fold IS NULL AND "+nonASCII,
			after, last.Int64)
		return strconv.FormatInt(last.Int64, 10), false, err
	})
	store.RegisterSQLiteSessionSetup(func(ctx context.Context, session store.SQLiteSession) (bool, error) {
		ready, err := session.QueryBoolContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pragma_table_info('plugin_title_genres','main') WHERE name='genre_fold')`)
		if err != nil || !ready {
			return ready, err
		}
		err = session.ExecContext(ctx, `
CREATE TEMP TRIGGER IF NOT EXISTS plugin_title_genres_fold_insert AFTER INSERT ON main.plugin_title_genres
WHEN NEW.genre GLOB '`+store.SQLiteNonASCIIGlob+`' BEGIN
 UPDATE plugin_title_genres SET genre_fold=unicode_lower(NEW.genre) WHERE rowid=NEW.rowid;
END;`)
		return err == nil, err
	})
	store.RegisterLocalTable("plugin_title_genres")
	store.RegisterRestore("pluginitems_title_genres", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_title_genres;"+insertTitleGenreIndex(store.RestoreDialect(ctx) == store.Postgres, "plugin_items i"))
			return err
		}, nil
	}, "plugin_title_genres")
}

func insertTitleGenreIndex(pg bool, from string) string {
	const keys = "('genre','genres','tag','tags')"
	value := "trim(v.value)"
	source := " CROSS JOIN json_each(CASE WHEN json_valid(i.fields) THEN i.fields ELSE '{}' END) f CROSS JOIN json_each(CASE f.type WHEN 'array' THEN f.value WHEN 'text' THEN json_array(f.value) ELSE '[]' END) v"
	predicate := "v.type='text'"
	if pg {
		value = "trim(v#>>'{}')"
		source = " CROSS JOIN LATERAL jsonb_each(i.fields::jsonb) f CROSS JOIN LATERAL jsonb_array_elements(CASE jsonb_typeof(f.value) WHEN 'array' THEN f.value WHEN 'string' THEN jsonb_build_array(f.value) ELSE '[]'::jsonb END) vals(v)"
		predicate = "jsonb_typeof(v)='string'"
	}
	return "INSERT INTO plugin_title_genres(item_ref,genre) SELECT DISTINCT i.item_ref," + value + " FROM " + from + source +
		" WHERE f.key IN " + keys + " AND " + predicate + " AND " + value + "<>'';\n"
}

// maxAncestors is how far up a list looks. A title that is opened is compared
// with everything above it (BlockedByAncestor).
const maxAncestors = 4

// orAncestor extends a condition on an item (alias i) to the show, season or
// album above it: a genre usually stands only there.
func orAncestor(match string, args []any, decl plugins.MediaKindMeta) (string, []any) {
	above := ""
	all := args
	for n := min(len(decl.Levels)-1, maxAncestors); n > 0; n-- {
		up, below := "up"+strconv.Itoa(n), "i"
		if n > 1 {
			below = "up" + strconv.Itoa(n-1)
		}
		cond := strings.NewReplacer("i.item_ref", up+".item_ref", "i.fields", up+".fields").Replace(match)
		if above != "" {
			cond += " OR " + above
		}
		above = "EXISTS (SELECT 1 FROM plugin_items " + up + " WHERE " + up + ".item_ref=" + below + ".parent_ref AND (" + cond + "))"
		all = append(slices.Clone(args), all...)
	}
	if above == "" {
		return match, args
	}
	return "(" + match + " OR " + above + ")", all
}

// itemSeqs is the items these keys belong to, a part or chapter to its own.
func itemSeqs(keys []core.RatingKey) (map[int64][]core.RatingKey, []int64) {
	items := map[int64][]core.RatingKey{}
	var seqs []int64
	for _, key := range keys {
		seq := key.PluginSeq()
		if parent, _, ok := key.PluginPart(); ok {
			seq = parent.PluginSeq()
		} else if parent, _, ok := key.PluginChapter(); ok {
			seq = parent.PluginSeq()
		}
		if seq > 0 {
			if items[seq] == nil {
				seqs = append(seqs, seq)
			}
			items[seq] = append(items[seq], key)
		}
	}
	return items, seqs
}

// unknownGenres returns the keys that belong to titles of unknown genres.
func (s *Service) unknownGenres(ctx context.Context, keys []core.RatingKey, unknown UnknownGenres) ([]core.RatingKey, error) {
	items, seqs := itemSeqs(keys)
	if len(seqs) == 0 {
		return nil, nil
	}
	wanted, arg := store.IntegerKeyRows(store.DialectOf(s.db), seqs)
	rows, err := s.db.QueryContext(ctx, `WITH wanted(seq) AS (`+wanted+`) SELECT i.seq FROM wanted JOIN plugin_items i ON i.seq=wanted.seq WHERE `+unknown.where(), arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		out = append(out, items[seq]...)
	}
	return out, rows.Err()
}

// BlockedByAncestor reports which of these items stand below one that carries a
// blocked genre. An item's own genres are on its title.
func (s *Service) BlockedByAncestor(ctx context.Context, keys []core.RatingKey, genres []string) (map[core.RatingKey]bool, error) {
	items, seqs := itemSeqs(keys)
	if len(seqs) == 0 || len(genres) == 0 {
		return nil, nil
	}
	wanted, arg := store.IntegerKeyRows(store.DialectOf(s.db), seqs)
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE wanted(seq) AS (`+wanted+`), line(seq,ref,depth) AS (
		SELECT i.seq,i.parent_ref,1 FROM wanted JOIN plugin_items i ON i.seq=wanted.seq WHERE i.parent_ref<>''
		UNION ALL SELECT line.seq,i.parent_ref,line.depth+1 FROM line JOIN plugin_items i ON i.item_ref=line.ref WHERE i.parent_ref<>'' AND line.depth<8)
		SELECT line.seq,i.plugin_id,i.kind_key,i.fields FROM line JOIN plugin_items i ON i.item_ref=line.ref`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type ancestor struct {
		seq          int64
		plugin, kind string
		fields       []byte
	}
	var above []ancestor
	for rows.Next() {
		var a ancestor
		if err := rows.Scan(&a.seq, &a.plugin, &a.kind, &a.fields); err != nil {
			return nil, err
		}
		above = append(above, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	names := map[[2]string][]string{}
	blocked := map[core.RatingKey]bool{}
	for _, a := range above {
		kind := [2]string{a.plugin, a.kind}
		if names[kind] == nil {
			rec, err := s.GetKind(ctx, a.plugin, a.kind)
			if err != nil {
				return nil, err
			}
			names[kind] = projectedGenreFields(rec.Decl)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(a.fields, &fields); err != nil {
			return nil, err
		}
		for _, own := range extractStringsFromFields(fields, names[kind]...) {
			if slices.ContainsFunc(genres, func(genre string) bool { return strings.EqualFold(strings.TrimSpace(genre), own) }) {
				for _, key := range items[a.seq] {
					blocked[key] = true
				}
			}
		}
	}
	if unknown := s.genresUnknownIn(ctx, ""); unknown.Plugin != "" {
		unknown, err := s.unknownGenres(ctx, keys, unknown)
		if err != nil {
			return nil, err
		}
		for _, key := range unknown {
			blocked[key] = true
		}
	}
	return blocked, nil
}

// UnknownGenres are titles of a plugin whose genres are not known yet. A viewer
// with a blocked genre sees none of them.
type UnknownGenres struct {
	Plugin string         // "" for none
	Tops   []core.ItemRef // the titles, each with all that stands below it
	All    bool           // every title of the plugin
}

// SetGenresUnknown installs the source of the unknown genres of one kind of
// titles, "" for any kind.
func (s *Service) SetGenresUnknown(source func(ctx context.Context, kind string) UnknownGenres) {
	s.genresUnknown = source
}

func (s *Service) genresUnknownIn(ctx context.Context, kind string) UnknownGenres {
	if s.genresUnknown == nil {
		return UnknownGenres{}
	}
	return s.genresUnknown(ctx, kind)
}

// where is the condition for these titles (alias i): the top, a season or album
// below it, and what stands below that.
func (u UnknownGenres) where() string {
	of := "i.plugin_id=" + sqlString(u.Plugin)
	if u.All {
		return of
	}
	if len(u.Tops) == 0 {
		return "0=1"
	}
	refs := make([]string, len(u.Tops))
	for n, ref := range u.Tops {
		refs[n] = sqlString(string(ref))
	}
	tops := "(" + strings.Join(refs, ",") + ")"
	return "(" + of + " AND (i.item_ref IN " + tops + " OR i.parent_ref IN " + tops +
		" OR i.parent_ref IN (SELECT mid.item_ref FROM plugin_items mid WHERE mid.parent_ref IN " + tops + ")))"
}

// or extends a condition for blocked genres (alias i) to these titles.
func (u UnknownGenres) or(match string) string {
	if u.Plugin == "" {
		return match
	}
	return "(" + match + " OR " + u.where() + ")"
}

// HideGenres leaves out the titles that carry one of a viewer's blocked genres,
// written in any case, under whatever name the plugin keeps them, and what
// stands below such a title.
func (s *Service) HideGenres(ctx context.Context, q *BrowseQuery, decl plugins.MediaKindMeta, genres []string) {
	if len(genres) == 0 {
		return
	}
	d, indexed, extra := store.DialectOf(s.db), s.titleGenresIndexed(ctx), extraTitleGenreFields(decl)
	match, args := titleGenrePredicate(d, indexed, extra, genres, true)
	match, args = orAncestor(match, args, decl)
	unknown := s.genresUnknownIn(ctx, decl.Key)
	match = unknown.or(match)
	where, before := "NOT "+match, ""
	if q.ProjectedVisibility != "" {
		before = "(" + q.ProjectedVisibility + ") AND "
	}
	q.projectedCount = ""
	if indexed && len(extra) == 0 {
		// A page looks at its few items one by one. A total looks at all of
		// them and compares with the blocked titles as a set. The arguments
		// are the same ones in the same order.
		set, _ := titleGenrePredicate(d, true, nil, genres)
		blocked := strings.TrimPrefix(set, "i.item_ref IN ")
		all := []string{set}
		for n := min(len(decl.Levels)-1, maxAncestors); n > 0; n-- {
			all = append(all, "i.parent_ref IN "+blocked)
			blocked = "(SELECT up.item_ref FROM plugin_items up WHERE up.parent_ref IN " + blocked + ")"
		}
		q.projectedCount = before + "NOT (" + unknown.or(strings.Join(all, " OR ")) + ")"
	}
	q.ProjectedVisibility, q.ProjectedVisibilityArgs = before+where, append(slices.Clone(q.ProjectedVisibilityArgs), args...)
}

// indexed says plugin_title_genres holds every item's genres
// (titleGenreBackfill); until it does, the genres are read from the fields.
func titleGenrePredicate(d store.Dialect, indexed bool, extraFields, genres []string, byItem ...bool) (string, []any) {
	values := foldProjectionValues(genres)
	if !indexed {
		match, args := store.FoldInSQL(d, "g.value", values)
		fields := append(append([]string(nil), titleGenreAliases...), extraFields...)
		return "EXISTS (SELECT 1 FROM (" + projectedTextValues(d, fields) + ") g WHERE " + match + ")", args
	}
	match, bind := store.FoldShadowInSQL(d, "g.genre", "g.genre_fold", values)
	if d == store.Postgres {
		// The hash keeps long labels outside PostgreSQL's btree tuple.
		// The original text predicate still resolves hash collisions.
		hashes := "md5(CAST(? AS TEXT))" + strings.Repeat(",md5(CAST(? AS TEXT))", len(values)-1)
		match = "md5(lower(g.genre)) IN (" + hashes + ") AND " + match
		bind = append(append([]any(nil), bind...), bind...)
	}
	sql := "i.item_ref IN (SELECT g.item_ref FROM plugin_title_genres g WHERE " + match + ")"
	if len(byItem) != 0 && byItem[0] {
		sql = "EXISTS (SELECT 1 FROM plugin_title_genres g WHERE g.item_ref=i.item_ref AND " + match + " LIMIT 1 OFFSET 0)"
	}
	if len(extraFields) > 0 {
		match, args := store.FoldInSQL(d, "g.value", values)
		sql = "(" + sql + " OR EXISTS (SELECT 1 FROM (" + projectedTextValues(d, extraFields) + ") g WHERE " + match + "))"
		bind = append(bind, args...)
	}
	return sql, bind
}

// Projected genre facts may come from manifest facets, even when those
// fields have no browse index. Index the raw text by item and field so a
// manifest change can choose a different projection without rewriting items.
func init() {
	const version = 87
	const table = "plugin_projected_text_facts"
	const ddl = "CREATE TABLE " + table + " (item_ref TEXT NOT NULL, field TEXT NOT NULL, value TEXT NOT NULL);\n" +
		"CREATE INDEX plugin_projected_text_facts_item_field ON " + table + "(item_ref,field);\n"
	const changed = "(SELECT NEW.item_ref AS item_ref, NEW.fields AS fields) i"
	sqliteInsert := insertProjectedTextFacts(false, changed)
	// SQLite fills the facts after the server listens (the chunks below).
	store.Register("pluginitems", version, ddl+`
CREATE TRIGGER plugin_projected_text_insert AFTER INSERT ON plugin_items BEGIN
`+sqliteInsert+` END;
CREATE TRIGGER plugin_projected_text_update AFTER UPDATE OF fields,item_ref ON plugin_items
WHEN OLD.fields IS NOT NEW.fields OR OLD.item_ref IS NOT NEW.item_ref BEGIN
DELETE FROM plugin_projected_text_facts WHERE item_ref=OLD.item_ref;
`+sqliteInsert+` END;
CREATE TRIGGER plugin_projected_text_delete AFTER DELETE ON plugin_items BEGIN
DELETE FROM plugin_projected_text_facts WHERE item_ref=OLD.item_ref;
END;`)
	store.RegisterDialect("pluginitems", version, store.Postgres, `
CREATE TABLE IF NOT EXISTS plugin_projected_text_facts (
 item_ref TEXT COLLATE "C" NOT NULL, field TEXT COLLATE "C" NOT NULL, value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS plugin_projected_text_written (seq BIGINT PRIMARY KEY);
`+projectedTextPostgresTrigger(true))
	store.Register(projectedTextBackfill, 1, "")
	store.RegisterAfterVersion(projectedTextBackfill, 1, "pluginitems", version)
	store.RegisterPostgresChunks(projectedTextBackfill, 1, backfillProjectedTextChunk)
	// An item's facts are a function of its fields alone, so replacing a
	// page of them is exact whatever the triggers wrote first.
	store.RegisterSQLiteChunks(projectedTextBackfill, 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		last, err := shelfProjectionRefPage(ctx, tx, "plugin_items", cursor)
		if err != nil || last == "" {
			return cursor, err == nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE item_ref>? AND item_ref<=?", cursor, last); err != nil {
			return cursor, false, err
		}
		_, err = tx.ExecContext(ctx, insertProjectedTextFacts(false, "(SELECT item_ref,fields FROM plugin_items WHERE item_ref>? AND item_ref<=?) i"), cursor, last)
		return last, false, err
	})
	store.RegisterAfterVersion(projectedTextSeek, 1, projectedTextBackfill, 1)
	store.Register(projectedTextSeek, 1, "")
	store.RegisterDialect(projectedTextSeek, 1, store.Postgres,
		`CREATE INDEX IF NOT EXISTS plugin_projected_text_facts_item_field ON plugin_projected_text_facts(item_ref,field);`)
	store.RegisterLocalTable(table)
	store.RegisterRestore("pluginitems_projected_text", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM "+table+";"+insertProjectedTextFacts(store.RestoreDialect(ctx) == store.Postgres, "plugin_items i"))
			return err
		}, nil
	}, table)
}

func projectedTextPostgresTrigger(backfill bool) string {
	const changed = "(SELECT NEW.item_ref AS item_ref, NEW.fields AS fields) i"
	track := ""
	if backfill {
		// A write after the migration starts supplies its own complete
		// projection, so the backfill can skip it without duplicating facts.
		track = "INSERT INTO plugin_projected_text_written(seq) VALUES(NEW.seq) ON CONFLICT DO NOTHING;"
	}
	return `
CREATE OR REPLACE FUNCTION plugin_sync_projected_text() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
IF TG_OP='UPDATE' THEN
	IF OLD.fields=NEW.fields AND OLD.item_ref=NEW.item_ref THEN
		RETURN NULL;
	END IF;
END IF;
IF TG_OP<>'INSERT' THEN
	DELETE FROM plugin_projected_text_facts WHERE item_ref=OLD.item_ref;
END IF;
IF TG_OP<>'DELETE' THEN
	` + insertProjectedTextFacts(true, changed) + `
` + track + `
END IF;
RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_projected_text_sync ON plugin_items;
CREATE TRIGGER plugin_projected_text_sync AFTER INSERT OR UPDATE OF fields,item_ref OR DELETE ON plugin_items
FOR EACH ROW EXECUTE FUNCTION plugin_sync_projected_text();`
}

func backfillProjectedTextChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	const finish = "finish"
	if cursor == finish {
		// The finish cursor survives interruption between installing the
		// final trigger and publishing the schema migration receipt.
		_, err := tx.ExecContext(ctx, projectedTextPostgresTrigger(false)+`
DROP TABLE IF EXISTS plugin_projected_text_written;`)
		return cursor, err == nil, err
	}
	var after int64
	if cursor != "" {
		var err error
		after, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return cursor, false, err
		}
	}
	// The indexed seq walk locks this batch until its facts and checkpoint
	// commit. Read the write markers in a fresh statement after locking.
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
SELECT MAX(seq) FROM (
 SELECT seq FROM plugin_items WHERE seq>? ORDER BY seq LIMIT ? FOR SHARE
) batch`, after, store.ChunkRows(ctx, 512)).Scan(&last); err != nil {
		return cursor, false, err
	}
	if !last.Valid {
		return finish, false, nil
	}
	const source = `(SELECT p.item_ref,p.fields FROM plugin_items p WHERE p.seq>? AND p.seq<=?
 AND NOT EXISTS (SELECT 1 FROM plugin_projected_text_written w WHERE w.seq=p.seq)) i`
	if _, err := tx.ExecContext(ctx, insertProjectedTextFacts(true, source), after, last.Int64); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last.Int64, 10), false, nil
}

func insertProjectedTextFacts(pg bool, from string) string {
	const whitespace = "'\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'"
	value := "trim(v.value," + whitespace + ")"
	source := " CROSS JOIN json_each(CASE WHEN json_valid(i.fields) THEN i.fields ELSE '{}' END) f CROSS JOIN json_each(CASE f.type WHEN 'array' THEN f.value WHEN 'text' THEN json_array(f.value) ELSE '[]' END) v"
	predicate := "v.type='text'"
	if pg {
		value = "btrim(v#>>'{}'," + whitespace + ")"
		source = " CROSS JOIN LATERAL jsonb_each(i.fields::jsonb) f CROSS JOIN LATERAL jsonb_array_elements(CASE jsonb_typeof(f.value) WHEN 'array' THEN f.value WHEN 'string' THEN jsonb_build_array(f.value) ELSE '[]'::jsonb END) vals(v)"
		predicate = "jsonb_typeof(v)='string'"
	}
	return "INSERT INTO plugin_projected_text_facts(item_ref,field,value) SELECT DISTINCT i.item_ref,f.key," + value +
		" FROM " + from + source + " WHERE " + predicate + " AND " + value + "<>'';\n"
}

// titleGenresIndexed says plugin_title_genres holds every item's genres.
func (s *Service) titleGenresIndexed(ctx context.Context) bool {
	indexed, err := s.catalogueApplied(ctx, titleGenreBackfill, 1)
	return err == nil && indexed
}
