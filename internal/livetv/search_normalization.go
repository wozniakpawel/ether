package livetv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite"
)

// Keep the case boundaries for channel tokenization, while stripping the
// same combining marks as core.FoldSearchText.
func stripSearchMarks(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(s))
}

const (
	pgProgrammeSearchText = `livetv_programme_search_text(p.data)`
	pgVirtualSearchText   = `livetv_strip_search_marks(body)`
)

// PostgreSQL translate deletes the characters in its second argument. Use
// the same Unicode character class as the Go search folder.
func postgresSearchMarks() string {
	var marks strings.Builder
	for _, r := range unicode.Mn.R16 {
		for c := uint32(r.Lo); c <= uint32(r.Hi); c += uint32(r.Stride) {
			marks.WriteRune(rune(c))
		}
	}
	for _, r := range unicode.Mn.R32 {
		for c := r.Lo; c <= r.Hi; c += r.Stride {
			marks.WriteRune(rune(c))
		}
	}
	return marks.String()
}

const virtualSearchFoldBackfill = "livetv_search_virtual_fold_backfill"

func init() {
	arg := func(args []driver.Value, i int) string {
		s, _ := args[i].(string)
		return s
	}
	sqlite.MustRegisterDeterministicScalarFunction("livetv_search_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return core.FoldSearchText(arg(args, 0)), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("livetv_search_compact", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return compactSearchText(arg(args, 0)), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("livetv_search_channel_body", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return channelSearchBody(arg(args, 0), arg(args, 1), arg(args, 2)), nil
	})

	const channelKey = `(SELECT docid FROM livetv_search_channel_keys WHERE id=new.id)`
	const insertChannel = `
 INSERT INTO livetv_search_channel_keys(id) VALUES(new.id) ON CONFLICT DO NOTHING;
 INSERT OR REPLACE INTO livetv_search_channels(rowid,id,body) VALUES(` + channelKey + `,new.id,
  livetv_search_channel_body(json_extract(new.data,'$.name'),json_extract(new.data,'$.number'),json_extract(new.data,'$.guideId')));
 INSERT OR REPLACE INTO livetv_search_channels_compact(rowid,id,body) VALUES(` + channelKey + `,new.id,
  livetv_search_compact(json_extract(new.data,'$.name')) || ' ' || livetv_search_compact(json_extract(new.data,'$.number')));
 `
	const programmeKey = `(SELECT docid FROM livetv_search_programme_keys WHERE source=new.source_id AND channel=new.channel_id AND start=new.start_ms)`
	const insertProgramme = `
 INSERT INTO livetv_search_programme_keys(source,channel,start) VALUES(new.source_id,new.channel_id,new.start_ms) ON CONFLICT DO NOTHING;
 INSERT OR REPLACE INTO livetv_search_programmes(rowid,source,channel,start,body)
 VALUES(` + programmeKey + `,new.source_id,new.channel_id,new.start_ms,
  livetv_search_fold(coalesce(json_extract(new.data,'$.item.title'),'') || ' ' || coalesce(json_extract(new.data,'$.item.episodeTitle'),'') || ' ' || coalesce(json_extract(new.data,'$.item.summary'),'')));
 `
	// Reuse the existing demand-driven backfill for imported guide rows.
	// Virtual rows already have a stored search body, so rebuild their FTS
	// entries directly without regenerating any schedules.
	sqliteNormalization := `
 DROP TRIGGER livetv_search_channels_insert;
 DROP TRIGGER livetv_search_channels_update;
 CREATE TRIGGER livetv_search_channels_insert AFTER INSERT ON livetv_channels
 WHEN (SELECT active FROM livetv_search_state WHERE id=1)=1 BEGIN ` + insertChannel + ` END;
 CREATE TRIGGER livetv_search_channels_update AFTER UPDATE ON livetv_channels
 WHEN (SELECT active FROM livetv_search_state WHERE id=1)=1 BEGIN
  DELETE FROM livetv_search_channels WHERE rowid=(SELECT docid FROM livetv_search_channel_keys WHERE id=old.id);
  DELETE FROM livetv_search_channels_compact WHERE rowid=(SELECT docid FROM livetv_search_channel_keys WHERE id=old.id);
  DELETE FROM livetv_search_channel_keys WHERE id=old.id;
  ` + insertChannel + ` END;
 DROP TRIGGER livetv_search_programmes_insert;
 DROP TRIGGER livetv_search_programmes_update;
 CREATE TRIGGER livetv_search_programmes_insert AFTER INSERT ON livetv_programmes
 WHEN (SELECT active FROM livetv_search_state WHERE id=1)=1 BEGIN ` + insertProgramme + ` END;
 CREATE TRIGGER livetv_search_programmes_update AFTER UPDATE ON livetv_programmes
 WHEN (SELECT active FROM livetv_search_state WHERE id=1)=1 BEGIN
  DELETE FROM livetv_search_programmes WHERE rowid=(SELECT docid FROM livetv_search_programme_keys WHERE source=old.source_id AND channel=old.channel_id AND start=old.start_ms);
  DELETE FROM livetv_search_programme_keys WHERE source=old.source_id AND channel=old.channel_id AND start=old.start_ms;
  ` + insertProgramme + ` END;
 DROP TRIGGER livetv_search_virtual_insert;
 DROP TRIGGER livetv_search_virtual_update;
 CREATE TRIGGER livetv_search_virtual_insert AFTER INSERT ON livetv_search_virtual BEGIN
  INSERT OR REPLACE INTO livetv_search_virtual_fts(rowid,body) VALUES(new.rowid,livetv_search_fold(new.body)); END;
 CREATE TRIGGER livetv_search_virtual_update AFTER UPDATE ON livetv_search_virtual BEGIN
  DELETE FROM livetv_search_virtual_fts WHERE rowid=old.rowid;
  INSERT OR REPLACE INTO livetv_search_virtual_fts(rowid,body) VALUES(new.rowid,livetv_search_fold(new.body)); END;
 UPDATE livetv_search_state SET ready=0 WHERE id=1;
 ` + store.BackfillPending(virtualSearchFoldBackfill)
	postgresNormalization := `
 CREATE FUNCTION livetv_strip_search_marks(value text) RETURNS text
 LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT translate(normalize(coalesce(value,''), NFD), '` + postgresSearchMarks() + `', '')
 $$;
 DROP INDEX livetv_search_channels;
 ALTER FUNCTION livetv_channel_search_text(text,text,text) RENAME TO livetv_channel_search_tokens;
 ` + pgChannelSearchText("CREATE") + `
 CREATE INDEX livetv_search_channels ON livetv_channels USING gin(to_tsvector('simple', livetv_channel_search_text(data::jsonb->>'name', data::jsonb->>'number', data::jsonb->>'guideId')));
 ` + pgProgrammeSearchTextFunction("CREATE") + `
 DROP INDEX livetv_search_programmes;
 CREATE INDEX livetv_search_programmes ON livetv_programmes USING gin(to_tsvector('simple',livetv_programme_search_text(data)));
 DROP INDEX livetv_search_virtual_text;
 CREATE INDEX livetv_search_virtual_text ON livetv_search_virtual USING gin(to_tsvector('simple', ` + pgVirtualSearchText + `));
 `

	store.Register("livetv", 34, sqliteNormalization)
	store.RegisterDialect("livetv", 34, store.Postgres, postgresNormalization)
	// Folding the stored virtual bodies reads every row, so it runs after
	// the server listens; a row keeps its unfolded entry until then.
	store.RegisterRangeBackfill(virtualSearchFoldBackfill, "livetv", 34, "livetv_search_virtual", "rowid", 2000,
		[]string{`INSERT OR REPLACE INTO livetv_search_virtual_fts(rowid,body)
 SELECT rowid,livetv_search_fold(body) FROM livetv_search_virtual WHERE $range`}, []string{})

	// Beta assigned version 34 to the archive index. Reconcile the schema
	// from either branch even when version 34 is already recorded.
	const sqliteArchiveIndex = `CREATE INDEX IF NOT EXISTS livetv_archive_channels ON livetv_channels(id) WHERE ` + sqliteArchiveChannel
	const postgresArchiveIndex = `CREATE INDEX IF NOT EXISTS livetv_archive_channels ON livetv_channels(id) WHERE ` + postgresArchiveChannel
	store.Register("livetv", 35, sqliteArchiveIndex)
	store.RegisterDialect("livetv", 35, store.Postgres, postgresArchiveIndex)
	store.RegisterSQLiteApply("livetv", 35, reconcileSearchSchema(store.SQLite,
		`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='livetv_search_programmes_insert' AND instr(sql,'livetv_search_fold')>0)`,
		sqliteNormalization, sqliteArchiveIndex,
	))
	store.RegisterPostgresApply("livetv", 35, reconcileSearchSchema(store.Postgres,
		`SELECT to_regprocedure('livetv_programme_search_text(text)') IS NOT NULL`,
		postgresNormalization, postgresArchiveIndex,
	))
	// Databases normalized before the functions named their schema cannot
	// rebuild or analyze these indexes on PostgreSQL 17 and later. The
	// results are unchanged, so the indexes stay valid.
	store.Register("livetv", 40, "SELECT 1;")
	store.RegisterDialect("livetv", 40, store.Postgres, pgChannelSearchText("CREATE OR REPLACE")+"\n"+pgProgrammeSearchTextFunction("CREATE OR REPLACE"))
}

// pgSchemaQualified runs createFunction with %1$I standing for the current
// schema. These functions sit in index expressions. Since PostgreSQL 17,
// CREATE INDEX, REINDEX, ANALYZE and VACUUM evaluate index expressions with
// search_path set to pg_catalog, pg_temp, so a call to another Ether function
// inside the body must name its schema. A SET search_path clause would do
// the same but stop PostgreSQL inlining the function into queries.
func pgSchemaQualified(createFunction string) string {
	if strings.Contains(strings.ReplaceAll(createFunction, "%1$I", ""), "%") || strings.Contains(createFunction, "$fn$") {
		panic("livetv: function text cannot be passed to format")
	}
	return "DO $qualify$ BEGIN EXECUTE format($fn$" + createFunction + "$fn$, current_schema()); END $qualify$;"
}

func pgChannelSearchText(create string) string {
	return pgSchemaQualified(create + ` FUNCTION livetv_channel_search_text(name text, num text, guide_id text) RETURNS text
 LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT %1$I.livetv_channel_search_tokens(%1$I.livetv_strip_search_marks(name), %1$I.livetv_strip_search_marks(num), %1$I.livetv_strip_search_marks(guide_id))
 $$`)
}

func pgProgrammeSearchTextFunction(create string) string {
	return pgSchemaQualified(create + ` FUNCTION livetv_programme_search_text(value text) RETURNS text
 LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT %1$I.livetv_strip_search_marks(coalesce(value::jsonb->'item'->>'title','') || ' ' || coalesce(value::jsonb->'item'->>'episodeTitle','') || ' ' || coalesce(value::jsonb->'item'->>'summary',''))
 $$`)
}

func reconcileSearchSchema(d store.Dialect, probe, normalize, archiveIndex string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		var normalized bool
		if err := tx.QueryRowContext(ctx, probe).Scan(&normalized); err != nil {
			return err
		}
		if !normalized {
			if _, err := tx.ExecContext(ctx, store.WithoutRetired(d, normalize)); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, archiveIndex)
		return err
	}
}
