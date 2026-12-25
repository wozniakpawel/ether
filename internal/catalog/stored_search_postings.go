package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// The posting table differs by database (storedSearchPostingTable).
const (
	searchFrequencyColumns = ` (
 gram TEXT PRIMARY KEY,
 documents BIGINT NOT NULL,
 movies BIGINT NOT NULL DEFAULT 0,
 shows BIGINT NOT NULL DEFAULT 0,
 seasons BIGINT NOT NULL DEFAULT 0,
 episodes BIGINT NOT NULL DEFAULT 0,
 undated_movies BIGINT NOT NULL DEFAULT 0,
 undated_shows BIGINT NOT NULL DEFAULT 0
)`
	searchSpellingColumns = ` (
 signature TEXT NOT NULL,
 word TEXT NOT NULL,
 PRIMARY KEY(signature,word)
)`
)

// storedSearchPostingSchema is what is stored beside the postings. On SQLite
// the frequencies and the spellings are their primary key's b-tree: with a
// rowid each was stored twice. A library an earlier release filled keeps the
// tables it has.
func storedSearchPostingSchema(dialect store.Dialect) string {
	end := ";"
	if dialect == store.SQLite {
		end = " WITHOUT ROWID;"
	}
	return `
CREATE TABLE IF NOT EXISTS catalog_search_frequency` + searchFrequencyColumns + end + `
CREATE TABLE IF NOT EXISTS catalog_search_franchise_members (
 key BIGINT PRIMARY KEY,
 collection_id BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS catalog_search_spellings` + searchSpellingColumns + end + `
`
}

// storedSearchPostingTable is the posting table of a new database.
//
// On SQLite the table is clustered in the order a page walks it: a gram's
// postings by tier, then stored rank (highest first), then key. A walk is a
// range of the table itself (renderRankedPostingRanks), and the only other
// index is the unique (key,gram) that writers address a posting by (its
// conflict target, and every delete and rank change of a title).
//
// PostgreSQL keeps a heap with the (gram,key) primary key, the (key,gram)
// index and the rank index (storedSearchPostingRankIndex).
func storedSearchPostingTable(dialect store.Dialect) string {
	if dialect == store.Postgres {
		return postgresSearchPostingTable + storedSearchPostingKeyIndex + storedSearchPostingRankIndex
	}
	return sqliteSearchPostingTable("catalog_search_postings", "catalog_search_postings_entry")
}

func sqliteSearchPostingTable(table, entry string) string {
	return `
CREATE TABLE IF NOT EXISTS ` + table + sqliteSearchPostingColumns + `
CREATE UNIQUE INDEX IF NOT EXISTS ` + entry + ` ON ` + table + `(key,gram);
`
}

const sqliteSearchPostingColumns = ` (
 gram TEXT NOT NULL,
 tier INTEGER NOT NULL,
 impact INTEGER NOT NULL,
 key BIGINT NOT NULL,
 kind TEXT NOT NULL,
 year INTEGER NOT NULL,
 undated INTEGER NOT NULL,
 band INTEGER NOT NULL,
 PRIMARY KEY(gram,tier,impact DESC,key)
) WITHOUT ROWID;`

const postgresSearchPostingTable = `
CREATE TABLE IF NOT EXISTS catalog_search_postings (
 gram TEXT NOT NULL,
 key BIGINT NOT NULL,
 tier INTEGER NOT NULL,
 kind TEXT NOT NULL,
 year INTEGER NOT NULL,
 undated INTEGER NOT NULL,
 band INTEGER NOT NULL,
 impact INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(gram,key)
);
`

const storedSearchPostingKeyIndex = `
CREATE INDEX IF NOT EXISTS catalog_search_postings_key ON catalog_search_postings(key,gram,tier);
`

// storedSearchPostingRankIndex serves the exact page walk on PostgreSQL:
// each tier of a posting list in stored rank order, and keys in order within
// one rank. (A SQLite table is clustered in this order.)
const storedSearchPostingRankIndex = `
CREATE INDEX IF NOT EXISTS catalog_search_postings_rank
 ON catalog_search_postings(gram,tier,impact DESC,key,kind,year);
`

// Spellings are found by signature, and removed by the signatures of the
// word (no index on the word).
const storedSearchPostingIndexes = `
CREATE INDEX IF NOT EXISTS catalog_search_franchise_members_lookup ON catalog_search_franchise_members(collection_id,key);
`

// postgresStoredSearchAdmissionIndexDef covers restricted search admission
// probes on PostgreSQL without touching the catalog_titles heap and without
// indexing popularity (preserving HOT updates on daily popularity exports).
// The CAST(key AS NUMERIC)>0 predicate isolates this index to search
// admission probes so it never competes with catalog_titles_pkey elsewhere.
const postgresStoredSearchAdmissionIndexDef = `catalog_titles(key)
 INCLUDE (type,browsable,release_known,released_ts,release_epoch,last_air_ts,manual_type,manual_library,detail,show_key,season,episode,tvdb,child_count,leaf_count,year,rating,vote_count,runtime_sec,language,content_rating_rank,content_rating,enforcement_rating,collection_id,collection_name,title,season_title,status,added_at,fetched_at)
 WHERE adult=0 AND CAST(key AS NUMERIC)>0`

const storedShortPrefixRunes = 3

// searchImpactBand quantizes the [0.00, 0.10] logarithmic popularity/vote
// prior into 11 coarse bands (0..10, width 0.01). Because popularity itself
// contributes at most 0.02 across [0, inf), routine popularity jitter stays
// inside the same band and performs zero posting updates.
func searchImpactBand(alias string) string {
	return "ether_search_band(CAST(" + alias + ".popularity AS DOUBLE PRECISION)," + alias + ".vote_count)"
}

func quantizeSearchImpactBand(popularity float64, votes int) int64 {
	return int64(math.Floor(100.0*popularityPrior(float64(float32(popularity)), votes) + 1e-9))
}

// Stored search ranking.
//
// A stored posting's score is its tier's base (storedPostingRank) plus its
// title's stored rank divided by 1000. The stored rank is the popularity and
// vote prior ([0, 0.10]) quantized to thousandths: an integer from 0 to 100
// (searchImpactRank). Results are ordered by name rank, then score, then
// catalogue key, so two titles with the same tier and stored rank are in key
// order. The stored rank is the ranking definition, not an estimate of a live
// value: the page is exact against it, and the index on (gram, tier, rank
// DESC, key) serves it in that order (renderStoredPostingRanks).
//
// A posting's stored rank changes only when its title's quantized prior
// does, in the catalogue write that changes the title (the impact queue on
// SQLite, ether_refresh_search_impact on PostgreSQL). Franchise postings
// address a collection and store 0; a franchise member is ranked by its own
// title's rank, computed by the same function (searchImpactRank).
func searchImpactRank(alias string) string {
	return "ether_search_rank(CAST(" + alias + ".popularity AS DOUBLE PRECISION)," + alias + ".vote_count)"
}

func quantizeSearchImpactRank(popularity float64, votes int) int64 {
	return int64(math.Floor(1000.0*popularityPrior(float64(float32(popularity)), votes) + 1e-9))
}

type storedPosting struct {
	Gram string
	Tier int
}

const (
	postingExact = iota
	postingNear
	postingNameStart
	postingWordStart
	postingInfix
	postingCorrection
)

// makeStoredPostings emits the compact lexical posting set for one folded
// name: joined multi-word name keys (n:/a:), short 1..3 rune title-start
// prefixes (h:), whole vocabulary words (v:), short 1..3 rune word/name
// prefixes (w:), and unspaced CJK 1..2 rune grams (u:). Prefixes of 4+ runes
// resolve through the lexicon B-tree at read time.
func makeStoredPostings(words string, franchise bool) []storedPosting {
	terms := strings.Fields(words)
	if len(terms) == 0 {
		return nil
	}
	joined := strings.Join(terms, "")
	short := ""
	if len(terms) > 1 && isSearchArticle(terms[0]) {
		short = strings.Join(terms[1:], "")
	}
	best := make(map[string]int, len(terms)*4+4)
	put := func(namespace, text string, tier int) {
		if text == "" {
			return
		}
		gram := namespace + text
		if franchise {
			gram = "f:" + gram
		}
		if cur, ok := best[gram]; !ok || tier < cur {
			best[gram] = tier
		}
	}
	wordTier := func(text string) int {
		switch {
		case text == joined:
			return postingExact
		case short != "" && text == short:
			return postingNear
		case strings.HasPrefix(joined, text) || (short != "" && strings.HasPrefix(short, text)):
			return postingNameStart
		default:
			return postingWordStart
		}
	}
	shortTitlePrefixes := func(value string) {
		runes := []rune(value)
		limit := min(storedShortPrefixRunes, len(runes))
		for n := 1; n <= limit; n++ {
			pref := string(runes[:n])
			put("h:", pref, postingNameStart)
			if !franchise {
				put("w:", pref, wordTier(pref))
			}
		}
	}
	shortWordPrefixes := func(value string) {
		runes := []rune(value)
		limit := min(storedShortPrefixRunes, len(runes))
		for n := 1; n <= limit; n++ {
			pref := string(runes[:n])
			put("w:", pref, wordTier(pref))
		}
	}
	put("n:", joined, postingExact)
	shortTitlePrefixes(joined)
	if short != "" {
		if franchise {
			put("n:", short, postingNear)
		} else {
			put("a:", short, postingNear)
		}
		shortTitlePrefixes(short)
	}
	if !franchise {
		for _, word := range terms {
			put("v:", word, wordTier(word))
			shortWordPrefixes(word)
			runes := []rune(word)
			for i := range runes {
				for n := 1; n <= 2 && i+n <= len(runes); n++ {
					if slices.ContainsFunc(runes[i:i+n], isUnspacedSearchRune) {
						put("u:", string(runes[i:i+n]), postingInfix)
					}
				}
			}
		}
	}
	out := make([]storedPosting, 0, len(best))
	for gram, tier := range best {
		out = append(out, storedPosting{Gram: gram, Tier: tier})
	}
	slices.SortFunc(out, func(a, b storedPosting) int {
		return strings.Compare(a.Gram, b.Gram)
	})
	return out
}

// One- and two-deletion signatures locate plausible distinct vocabulary words.
// Two-deletion signatures apply only to medium-length words (7..16 runes) so
// long compound tokens stay linear.
func spellingSignatures(word string, edits int) []string {
	runes := []rune(word)
	edits = min(edits, 2)
	if len(runes) < 7 || len(runes) > 16 {
		edits = min(edits, 1)
	}
	seen := map[string]struct{}{word: {}}
	for i := range runes {
		if edits == 0 {
			break
		}
		seen[string(runes[:i])+string(runes[i+1:])] = struct{}{}
		if edits == 1 {
			continue
		}
		for j := i + 1; j < len(runes); j++ {
			seen[string(runes[:i])+string(runes[i+1:j])+string(runes[j+1:])] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for signature := range seen {
		out = append(out, signature)
	}
	slices.Sort(out)
	return out
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_terms", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			words, _ := args[0].(string)
			franchise, _ := args[1].(int64)
			terms := makeStoredPostings(words, franchise != 0)
			if terms == nil {
				return "[]", nil
			}
			data, err := json.Marshal(terms)
			return string(data), err
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_signatures", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			word, _ := args[0].(string)
			data, err := json.Marshal(spellingSignatures(word, 2))
			return string(data), err
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_impact", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			popularity, _ := args[0].(float64)
			votes, _ := args[1].(int64)
			return popularityPrior(float64(float32(popularity)), int(votes)), nil
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_band", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			popularity, _ := args[0].(float64)
			votes, _ := args[1].(int64)
			return quantizeSearchImpactBand(popularity, int(votes)), nil
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_rank", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			popularity, _ := args[0].(float64)
			votes, _ := args[1].(int64)
			return quantizeSearchImpactRank(popularity, int(votes)), nil
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_rank_distance", 3,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			a, _ := args[0].(string)
			b, _ := args[1].(string)
			edits, _ := args[2].(int64)
			var scratch []int
			return int64(editDistance([]rune(a), []rune(b), int(edits), &scratch)), nil
		})
}

func storedPostingsProjectedSQL(keys string, franchise, postgres bool) string {
	return projectStoredPostings(keys, "catalog_search_lexemes n", " JOIN catalog_titles t ON t.key=n.key", franchise, postgres)
}

func (c *Catalog) sqliteBoundedPostingsSQL(keys string, franchise bool) string {
	// The SQLite table has one UNIQUE constraint: (key,field,name).
	// Use its index even before the read-side covering indexes exist.
	return projectStoredPostings(keys, "catalog_search_lexemes n"+c.indexedBy("sqlite_autoindex_catalog_search_lexemes_1"),
		" CROSS JOIN catalog_titles t ON t.key=n.key", franchise, false)
}

func projectStoredPostings(keys, lexemes, join string, franchise, postgres bool) string {
	return projectStoredPostingsOf(keys, lexemes, join, "n.field<4", franchise, postgres)
}

// projectStoredPostingsOf is projectStoredPostings with the predicate that
// selects a title's searched names (fields 0 to 3) given by the caller.
func projectStoredPostingsOf(keys, lexemes, join, titleFields string, franchise, postgres bool) string {
	from := "CROSS JOIN json_each(ether_lexeme_terms(n.words," + fmt.Sprint(flagInt(franchise)) + ")) AS term"
	gram, tier := `term.value->>'Gram'`, `CAST(term.value->>'Tier' AS INTEGER)`
	fields := titleFields + " AND " + searchWithoutAlias("n.key")
	group := ",t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count"
	kind, year, undated, collation := "t.type", "t.year", searchPostingUndated("t"), ""
	if postgres {
		from = "CROSS JOIN LATERAL ether_lexeme_terms(n.words," + fmt.Sprint(franchise) + ") AS term"
		gram, tier = "(term.gram COLLATE \"C\")", "term.tier"
		collation = postgresLexemeCollation
	}
	minTier := "MIN(" + tier + ")"
	band, rank := searchImpactBand("t"), searchImpactRank("t")
	if franchise {
		fields = "n.field=5"
		join, group, kind, year, undated, band, rank = "", "", "''", "0", "0", "0", "0"
	}
	keyFilter := ""
	if keys != "" {
		keyFilter = "n.key" + keys + " AND "
	}
	var wordSource string
	if !franchise {
		wordSource = "SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (" +
			"SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick " +
			"FROM " + lexemes + " WHERE " + keyFilter + fields +
			") named WHERE pick=1) distinct_names WHERE ordinal<=" + fmt.Sprint(searchMaxNames)
	} else {
		wordSource = "SELECT key,CASE WHEN substr(words,length(words)-10)" + collation + "=' collection' THEN substr(words,1,length(words)-11) ELSE words END AS words " +
			"FROM " + lexemes + " WHERE " + keyFilter + fields
	}
	return "SELECT " + gram + " AS gram,n.key AS key," + minTier + " AS tier," + kind + " AS kind," + year + " AS year," + undated + " AS undated," +
		band + " AS band," + rank + " AS impact FROM (" + wordSource + ") n" + join +
		" " + from + " GROUP BY " + gram + ",n.key" + group
}

func storedPostingsRebuildSQL(keys string, franchise, postgres bool) (string, string) {
	return storedPostingsChanges("", keys, storedPostingsProjectedSQL(keys, franchise, postgres), franchise, postgres)
}

func storedPostingsChanges(index, keys, projected string, franchise, postgres bool) (string, string) {
	scope := "substr(gram,1,2)<>'f:'"
	if franchise {
		scope = "substr(gram,1,2)='f:'"
	}
	collation := ""
	if postgres {
		collation = postgresLexemeCollation
	}
	// Keep postings present before and after a rename. Their counters and
	// spelling signatures only change when a document joins or leaves a range.
	deleteSQL := "DELETE FROM catalog_search_postings" + index + " WHERE (key" + keys + ") AND " + scope +
		" AND (key,gram" + collation + ") NOT IN (SELECT next_postings.key,next_postings.gram" + collation + " FROM (" + projected + ") next_postings)"
	insertSQL := "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) " + projected +
		" ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated," +
		"band=excluded.band,impact=excluded.impact WHERE " +
		"(catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact)" +
		" IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact)"
	return deleteSQL, insertSQL
}

// Replace one title's postings after its lexemes have been kept in sync.
// A franchise has its own namespace and is joined to its members on reads.
func rebuildStoredPostings(keys string, franchise, postgres bool) string {
	deleteSQL, insertSQL := storedPostingsRebuildSQL(keys, franchise, postgres)
	return deleteSQL + ";\n" + insertSQL + ";\n"
}

// An undated catalogue row with no manual source is not released by the
// root release predicate. The frequency keeps it under its own key and
// tracks this date status separately from the title's identity.
func searchPostingUndated(alias string) string {
	return "CASE WHEN " + alias + ".released_ts=0 AND " + alias + ".release_epoch<>1 AND " + alias + ".manual_type='' THEN 1 ELSE 0 END"
}

const sqliteStoredPostingTriggers = `
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_insert AFTER INSERT ON catalog_search_postings BEGIN
 INSERT INTO catalog_search_frequency(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 VALUES(NEW.gram,1,CASE WHEN NEW.kind='movie' THEN 1 ELSE 0 END,CASE WHEN NEW.kind='show' THEN 1 ELSE 0 END,
  CASE WHEN NEW.kind='season' THEN 1 ELSE 0 END,CASE WHEN NEW.kind='episode' THEN 1 ELSE 0 END,
  CASE WHEN NEW.kind='movie' THEN NEW.undated ELSE 0 END,CASE WHEN NEW.kind='show' THEN NEW.undated ELSE 0 END)
 ON CONFLICT(gram) DO UPDATE SET documents=catalog_search_frequency.documents+1,
  movies=catalog_search_frequency.movies+excluded.movies,shows=catalog_search_frequency.shows+excluded.shows,
  seasons=catalog_search_frequency.seasons+excluded.seasons,episodes=catalog_search_frequency.episodes+excluded.episodes,
  undated_movies=catalog_search_frequency.undated_movies+excluded.undated_movies,
  undated_shows=catalog_search_frequency.undated_shows+excluded.undated_shows;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_delete AFTER DELETE ON catalog_search_postings BEGIN
 UPDATE catalog_search_frequency SET documents=documents-1,
  movies=movies-CASE WHEN OLD.kind='movie' THEN 1 ELSE 0 END,
  shows=shows-CASE WHEN OLD.kind='show' THEN 1 ELSE 0 END,
  seasons=seasons-CASE WHEN OLD.kind='season' THEN 1 ELSE 0 END,
  episodes=episodes-CASE WHEN OLD.kind='episode' THEN 1 ELSE 0 END,
  undated_movies=undated_movies-CASE WHEN OLD.kind='movie' THEN OLD.undated ELSE 0 END,
  undated_shows=undated_shows-CASE WHEN OLD.kind='show' THEN OLD.undated ELSE 0 END
 WHERE gram=OLD.gram;
 DELETE FROM catalog_search_frequency WHERE gram=OLD.gram AND documents=0;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_change_kind AFTER UPDATE OF kind,undated ON catalog_search_postings
 WHEN OLD.kind<>NEW.kind OR OLD.undated<>NEW.undated BEGIN
 UPDATE catalog_search_frequency SET
  movies=movies+CASE WHEN NEW.kind='movie' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='movie' THEN 1 ELSE 0 END,
  shows=shows+CASE WHEN NEW.kind='show' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='show' THEN 1 ELSE 0 END,
  seasons=seasons+CASE WHEN NEW.kind='season' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='season' THEN 1 ELSE 0 END,
  episodes=episodes+CASE WHEN NEW.kind='episode' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='episode' THEN 1 ELSE 0 END,
  undated_movies=undated_movies+CASE WHEN NEW.kind='movie' THEN NEW.undated ELSE 0 END-CASE WHEN OLD.kind='movie' THEN OLD.undated ELSE 0 END,
  undated_shows=undated_shows+CASE WHEN NEW.kind='show' THEN NEW.undated ELSE 0 END-CASE WHEN OLD.kind='show' THEN OLD.undated ELSE 0 END
 WHERE gram=NEW.gram;
END;
`

// A frequency row is inserted only for the first posting with that gram
// and deleted with the last. Attaching spelling maintenance to those two
// writes avoids both a counter lookup per posting and any ordering
// dependency with the frequency triggers. Both are TEMP triggers: they call
// ether_lexeme_signatures, which only Ether's connections register, so a
// plain SQLite writer never fails on them. A spelling such a writer leaves
// behind names a word without a frequency row, and spelling reads join the
// frequency row, so it is never offered; the word's next insertion keeps it.
const sqliteTempSpellingTrigger = `
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_spellings_insert AFTER INSERT ON main.catalog_search_frequency
WHEN substr(NEW.gram,1,2)='v:' AND length(NEW.gram) BETWEEN 5 AND 22 BEGIN
 INSERT INTO catalog_search_spellings(signature,word)
 SELECT signature.value,substr(NEW.gram,3)
 FROM json_each(ether_lexeme_signatures(substr(NEW.gram,3))) AS signature
 WHERE 1 ON CONFLICT(signature,word) DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_spellings_delete AFTER DELETE ON main.catalog_search_frequency
WHEN substr(OLD.gram,1,2)='v:' AND length(OLD.gram) BETWEEN 5 AND 22 BEGIN
 DELETE FROM catalog_search_spellings WHERE word=substr(OLD.gram,3)
 AND signature IN (SELECT value FROM json_each(ether_lexeme_signatures(substr(OLD.gram,3))));
END;
`

// PostgreSQL plans the body of a set-returning SQL function without its
// arguments, so the generate_series and unnest calls in these two are
// estimated at their default row counts and the plan at 180,000 to 250,000
// cost units, above jit_above_cost (100,000). The function runs once per
// name or word and starts a new executor each time, so a server with JIT on
// (the default wherever PostgreSQL is built with LLVM) compiled the plan
// again for every call: tens of milliseconds for a body that runs in tens of
// microseconds. One title write calls them several times, and a restore
// once per name in the library.
const postgresLexemeFunctionNoJIT = "SET jit = off"

// postgresLexemeFunctionsNoJIT applies it to the functions of a database
// that created them without.
const postgresLexemeFunctionsNoJIT = `
ALTER FUNCTION ether_lexeme_terms(TEXT,BOOLEAN) ` + postgresLexemeFunctionNoJIT + `;
ALTER FUNCTION ether_lexeme_signatures(TEXT) ` + postgresLexemeFunctionNoJIT + `;
`

func postgresStoredPostingFunctions() string {
	shortScripts := ""
	for _, class := range searchSubstringScripts {
		shortScripts += postgresLexemeAlphabet(class)
	}
	return `
CREATE OR REPLACE FUNCTION ether_search_impact(pop DOUBLE PRECISION,votes BIGINT)
RETURNS DOUBLE PRECISION LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT 0.02*least(1,log(1+greatest(0,pop::real::double precision))/2.5)
      + 0.08*least(1,log(1+greatest(0,votes::double precision))/4.6)
$$;
CREATE OR REPLACE FUNCTION ether_search_band(pop DOUBLE PRECISION,votes BIGINT)
RETURNS INTEGER LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CAST(FLOOR(100.0*ether_search_impact(pop,votes)+1e-9) AS INTEGER)
$$;
CREATE OR REPLACE FUNCTION ether_search_rank(pop DOUBLE PRECISION,votes BIGINT)
RETURNS INTEGER LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CAST(FLOOR(1000.0*ether_search_impact(pop,votes)+1e-9) AS INTEGER)
$$;
DO $$
BEGIN
 CREATE DOMAIN ether_search_gram AS TEXT COLLATE "C";
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_lexeme_terms(words TEXT,franchise BOOLEAN) RETURNS TABLE(gram ether_search_gram,tier INTEGER)
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE ` + postgresLexemeFunctionNoJIT + ` AS $$
 WITH parts AS (
  SELECT string_to_array(words COLLATE "C",' ') AS terms,replace(words COLLATE "C",' ','') AS joined
 ), names AS (
  SELECT joined,CASE WHEN terms[1] COLLATE "C" IN ('the','a','an') AND cardinality(terms)>1
   THEN array_to_string(terms[2:],'') COLLATE "C" ELSE '' COLLATE "C" END AS short,terms
  FROM parts WHERE joined COLLATE "C"<>''
 ), postings(gram,tier) AS (
  SELECT ((CASE WHEN franchise THEN 'f:n:' ELSE 'n:' END)||joined) COLLATE "C",0 FROM names
  UNION ALL SELECT ((CASE WHEN franchise THEN 'f:n:' ELSE 'a:' END)||short) COLLATE "C",1 FROM names WHERE short COLLATE "C"<>''
  UNION ALL SELECT ((CASE WHEN franchise THEN 'f:h:' ELSE 'h:' END)||p.pref) COLLATE "C",2
   FROM names
   CROSS JOIN LATERAL (VALUES (joined),(short)) s(name)
   CROSS JOIN LATERAL generate_series(1,least(3,length(s.name))) len(n)
   CROSS JOIN LATERAL (SELECT left(s.name,len.n) COLLATE "C") p(pref)
   WHERE s.name COLLATE "C"<>''
  UNION ALL SELECT ('w:'||p.pref) COLLATE "C",
   CASE WHEN p.pref COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND p.pref COLLATE "C"=short COLLATE "C" THEN 1
        ELSE 2 END
   FROM names
   CROSS JOIN LATERAL (VALUES (joined),(short)) s(name)
   CROSS JOIN LATERAL generate_series(1,least(3,length(s.name))) len(n)
   CROSS JOIN LATERAL (SELECT left(s.name,len.n) COLLATE "C") p(pref)
   WHERE NOT franchise AND s.name COLLATE "C"<>''
  UNION ALL SELECT ('v:'||w.word) COLLATE "C",
   CASE WHEN w.word COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND w.word COLLATE "C"=short COLLATE "C" THEN 1
        WHEN starts_with(joined COLLATE "C",w.word COLLATE "C") OR (short COLLATE "C"<>'' AND starts_with(short COLLATE "C",w.word COLLATE "C")) THEN 2
        ELSE 3 END
   FROM names CROSS JOIN LATERAL unnest(terms) w(word)
   WHERE NOT franchise
  UNION ALL SELECT ('w:'||p.pref) COLLATE "C",
   CASE WHEN p.pref COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND p.pref COLLATE "C"=short COLLATE "C" THEN 1
        WHEN starts_with(joined COLLATE "C",p.pref COLLATE "C") OR (short COLLATE "C"<>'' AND starts_with(short COLLATE "C",p.pref COLLATE "C")) THEN 2
        ELSE 3 END
   FROM names CROSS JOIN LATERAL unnest(terms) w(word)
   CROSS JOIN LATERAL generate_series(1,least(3,length(w.word))) len(n)
   CROSS JOIN LATERAL (SELECT left(w.word,len.n) COLLATE "C") p(pref)
   WHERE NOT franchise
  UNION ALL SELECT ('u:'||substr(w.word,pos.n,len.n)) COLLATE "C",4 FROM names
   CROSS JOIN LATERAL unnest(terms) w(word) CROSS JOIN LATERAL generate_series(1,length(w.word)) pos(n)
   CROSS JOIN LATERAL generate_series(1,least(2,length(w.word)-pos.n+1)) len(n)
   WHERE NOT franchise AND substr(w.word,pos.n,len.n) COLLATE "C" ~ '[` + shortScripts + `]'
 )
 SELECT CAST(postings.gram AS ether_search_gram) COLLATE "C",MIN(postings.tier)
 FROM postings GROUP BY postings.gram
$$;
CREATE OR REPLACE FUNCTION ether_lexeme_signatures(word TEXT) RETURNS SETOF TEXT
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE ` + postgresLexemeFunctionNoJIT + ` AS $$
 SELECT word COLLATE "C"
 UNION SELECT (left(word,i-1)||substr(word,i+1)) COLLATE "C" FROM generate_series(1,length(word)) i
 UNION SELECT (left(word,i-1)||substr(word,i+1,j-i-1)||substr(word,j+1)) COLLATE "C"
  FROM generate_series(1,CASE WHEN length(word) BETWEEN 7 AND 16 THEN length(word) ELSE 0 END) i
  CROSS JOIN LATERAL generate_series(i+1,length(word)) j
$$;
-- Posting statements append per-gram deltas; one deferred trigger folds them
-- into catalog_search_frequency at commit. A catalogue transaction can post
-- the same gram for thousands of titles (every "Pilot", every title starting
-- with "s"). Updating the counter row per row or per statement made each
-- update walk that row's growing chain of versions inside the transaction,
-- so a bulk catalogue write was quadratic.
CREATE TABLE IF NOT EXISTS catalog_search_frequency_delta (
 gram TEXT COLLATE "C" NOT NULL, documents BIGINT NOT NULL, movies BIGINT NOT NULL, shows BIGINT NOT NULL,
 seasons BIGINT NOT NULL, episodes BIGINT NOT NULL, undated_movies BIGINT NOT NULL, undated_shows BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS catalog_search_frequency_fold (xid BIGINT PRIMARY KEY);
CREATE OR REPLACE FUNCTION ether_queue_stored_posting_frequency() RETURNS void LANGUAGE sql AS $$
 INSERT INTO catalog_search_frequency_fold(xid) VALUES (txid_current()) ON CONFLICT (xid) DO NOTHING
$$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_insert() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT gram,COUNT(*),COUNT(*) FILTER (WHERE kind='movie'),COUNT(*) FILTER (WHERE kind='show'),
  COUNT(*) FILTER (WHERE kind='season'),COUNT(*) FILTER (WHERE kind='episode'),
  COALESCE(SUM(undated) FILTER (WHERE kind='movie'),0),COALESCE(SUM(undated) FILTER (WHERE kind='show'),0)
 FROM ether_added_postings GROUP BY gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_delete() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT gram,-COUNT(*),-COUNT(*) FILTER (WHERE kind='movie'),-COUNT(*) FILTER (WHERE kind='show'),
  -COUNT(*) FILTER (WHERE kind='season'),-COUNT(*) FILTER (WHERE kind='episode'),
  -COALESCE(SUM(undated) FILTER (WHERE kind='movie'),0),-COALESCE(SUM(undated) FILTER (WHERE kind='show'),0)
 FROM ether_removed_postings GROUP BY gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_update() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT n.gram,0,
  SUM(CASE WHEN n.kind='movie' THEN 1 ELSE 0 END-CASE WHEN o.kind='movie' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='show' THEN 1 ELSE 0 END-CASE WHEN o.kind='show' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='season' THEN 1 ELSE 0 END-CASE WHEN o.kind='season' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='episode' THEN 1 ELSE 0 END-CASE WHEN o.kind='episode' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='movie' THEN n.undated ELSE 0 END-CASE WHEN o.kind='movie' THEN o.undated ELSE 0 END),
  SUM(CASE WHEN n.kind='show' THEN n.undated ELSE 0 END-CASE WHEN o.kind='show' THEN o.undated ELSE 0 END)
 FROM ether_old_postings o JOIN ether_new_postings n ON n.gram=o.gram AND n.key=o.key
 WHERE o.kind<>n.kind OR o.undated<>n.undated GROUP BY n.gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
-- Runs once per transaction, at commit. Deltas of other open transactions
-- are invisible here; each folds its own.
CREATE OR REPLACE FUNCTION ether_fold_stored_posting_frequency() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE emptied TEXT[];
BEGIN
 DELETE FROM catalog_search_frequency_fold WHERE xid=NEW.xid;
 WITH taken AS (DELETE FROM catalog_search_frequency_delta RETURNING *),
 summed AS (
  SELECT gram,SUM(documents) AS documents,SUM(movies) AS movies,SUM(shows) AS shows,SUM(seasons) AS seasons,
   SUM(episodes) AS episodes,SUM(undated_movies) AS undated_movies,SUM(undated_shows) AS undated_shows
  FROM taken GROUP BY gram
 ), applied AS (
  INSERT INTO catalog_search_frequency AS f(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
  SELECT gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows FROM summed ORDER BY gram
  ON CONFLICT(gram) DO UPDATE SET documents=f.documents+excluded.documents,
   movies=f.movies+excluded.movies,shows=f.shows+excluded.shows,
   seasons=f.seasons+excluded.seasons,episodes=f.episodes+excluded.episodes,
   undated_movies=f.undated_movies+excluded.undated_movies,undated_shows=f.undated_shows+excluded.undated_shows
  RETURNING f.gram,f.documents
 ), born AS (
  -- A gram's first document adds its spelling signatures.
  INSERT INTO catalog_search_spellings(signature,word)
  SELECT signatures.term,substr(applied.gram,3) FROM applied JOIN summed ON summed.gram=applied.gram
  CROSS JOIN LATERAL ether_lexeme_signatures(substr(applied.gram,3)) AS signatures(term)
  WHERE applied.documents>0 AND applied.documents=summed.documents
   AND substr(applied.gram,1,2)='v:' AND length(applied.gram) BETWEEN 5 AND 22
  ON CONFLICT(signature,word) DO NOTHING
 )
 SELECT array_agg(gram) INTO emptied FROM applied WHERE documents=0;
 IF emptied IS NOT NULL THEN
  DELETE FROM catalog_search_spellings s USING (
   SELECT substr(g,3) AS word,signatures.term FROM unnest(emptied) AS g
   CROSS JOIN LATERAL ether_lexeme_signatures(substr(g,3)) AS signatures(term)
   WHERE substr(g,1,2)='v:' AND length(g) BETWEEN 5 AND 22
  ) gone WHERE s.signature=gone.term AND s.word=gone.word;
  DELETE FROM catalog_search_frequency WHERE gram=ANY(emptied) AND documents=0;
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS catalog_search_postings_frequency ON catalog_search_postings;
DROP FUNCTION IF EXISTS ether_sync_stored_posting_frequency();
CREATE OR REPLACE TRIGGER catalog_search_postings_frequency_insert AFTER INSERT ON catalog_search_postings
 REFERENCING NEW TABLE AS ether_added_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_insert();
CREATE OR REPLACE TRIGGER catalog_search_postings_frequency_delete AFTER DELETE ON catalog_search_postings
 REFERENCING OLD TABLE AS ether_removed_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_delete();
CREATE OR REPLACE TRIGGER catalog_search_postings_frequency_update AFTER UPDATE ON catalog_search_postings
 REFERENCING OLD TABLE AS ether_old_postings NEW TABLE AS ether_new_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_update();
DROP TRIGGER IF EXISTS catalog_search_frequency_fold ON catalog_search_frequency_fold;
CREATE CONSTRAINT TRIGGER catalog_search_frequency_fold AFTER INSERT ON catalog_search_frequency_fold
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ether_fold_stored_posting_frequency();
`
}

// postgresSearchFrequencyFoldSQL takes the frequency fold out of the
// writer. The posting statements still append per-gram deltas, and the
// writer's commit wakes the fold through catalog_queue_commit.
//
// Concurrent folds claim disjoint delta rows, and the rows of one gram may
// land in different folds in any order, so a counter can pass through
// zero or below before every delta is moved. Spellings therefore follow the
// sign of the count before and after each fold, and only a row whose count
// is exactly zero is removed. The retired fold table stays, inert, so the
// migration is additive for nodes still on the previous version.
const postgresSearchFrequencyFoldSQL = postgresSearchWriterFoldGone + `
CREATE INDEX IF NOT EXISTS catalog_search_frequency_delta_gram ON catalog_search_frequency_delta(gram);` + postgresSearchFoldFunctions

const postgresSearchWriterFoldGone = `
DROP TRIGGER IF EXISTS catalog_search_frequency_fold ON catalog_search_frequency_fold;
DROP FUNCTION IF EXISTS ether_fold_stored_posting_frequency();`

const postgresSearchFoldFunctions = `
CREATE OR REPLACE FUNCTION ether_queue_stored_posting_frequency() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 PERFORM catalog_queue_commit(current_schema());
END $$;
CREATE OR REPLACE FUNCTION ether_fold_search_frequency(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql
` + postgresLexemeFunctionNoJIT + ` AS $$
DECLARE claimed tid[]; died TEXT[]; emptied TEXT[];
BEGIN
 SELECT ARRAY(SELECT ctid FROM catalog_search_frequency_delta LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM catalog_search_frequency_delta WHERE ctid=ANY(claimed) RETURNING *),
 summed AS (
  SELECT gram,SUM(documents) AS documents,SUM(movies) AS movies,SUM(shows) AS shows,SUM(seasons) AS seasons,
   SUM(episodes) AS episodes,SUM(undated_movies) AS undated_movies,SUM(undated_shows) AS undated_shows
  FROM taken GROUP BY gram
 ), applied AS (
  INSERT INTO catalog_search_frequency AS f(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
  SELECT gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows FROM summed ORDER BY gram
  ON CONFLICT(gram) DO UPDATE SET documents=f.documents+excluded.documents,
   movies=f.movies+excluded.movies,shows=f.shows+excluded.shows,
   seasons=f.seasons+excluded.seasons,episodes=f.episodes+excluded.episodes,
   undated_movies=f.undated_movies+excluded.undated_movies,undated_shows=f.undated_shows+excluded.undated_shows
  RETURNING f.gram,f.documents
 ), moved AS (
  SELECT applied.gram,applied.documents AS after,applied.documents-summed.documents AS before
  FROM applied JOIN summed ON summed.gram=applied.gram
 ), born AS (
  -- A gram that gains its first document adds its spelling signatures.
  INSERT INTO catalog_search_spellings(signature,word)
  SELECT signatures.term,substr(moved.gram,3) FROM moved
  CROSS JOIN LATERAL ether_lexeme_signatures(substr(moved.gram,3)) AS signatures(term)
  WHERE moved.after>0 AND moved.before<=0
   AND substr(moved.gram,1,2)='v:' AND length(moved.gram) BETWEEN 5 AND 22
  ON CONFLICT(signature,word) DO NOTHING
 )
 SELECT array_agg(gram) FILTER (WHERE after<=0 AND before>0),array_agg(gram) FILTER (WHERE after=0)
 INTO died,emptied FROM moved;
 IF died IS NOT NULL THEN
  DELETE FROM catalog_search_spellings WHERE word IN (SELECT substr(g,3) FROM unnest(died) AS g WHERE substr(g,1,2)='v:');
 END IF;
 IF emptied IS NOT NULL THEN
  DELETE FROM catalog_search_frequency WHERE gram=ANY(emptied) AND documents=0;
 END IF;
 RETURN cardinality(claimed);
END $$;
`

// searchFrequencyFoldBatch bounds the delta rows one fold transaction moves.
const searchFrequencyFoldBatch = 4096

func foldSearchFrequency(ctx context.Context, db *sql.DB) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT ether_fold_search_frequency(?)`, searchFrequencyFoldBatch).Scan(&n)
	return n, err
}

// searchFrequencyFrom is the relation a reader takes a gram's counters from,
// with an optional alias. On PostgreSQL it adds the committed deltas the
// fold has not moved, in the reader's snapshot. A filter on gram reaches
// both tables' gram indexes; a join must probe it per gram (a LATERAL
// subquery kept apart with OFFSET 0), never join it whole. SQLite folds in the writer, so its
// statements are unchanged.
func searchFrequencyFrom(dialect store.Dialect, alias string) string {
	if dialect != store.Postgres {
		if alias == "" {
			return "catalog_search_frequency"
		}
		return "catalog_search_frequency " + alias
	}
	if alias == "" {
		alias = "frequency"
	}
	const columns = "gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows"
	sum := func(column string) string { return "CAST(SUM(" + column + ") AS BIGINT) AS " + column }
	return "(SELECT gram," + sum("documents") + "," + sum("movies") + "," + sum("shows") + "," + sum("seasons") + "," +
		sum("episodes") + "," + sum("undated_movies") + "," + sum("undated_shows") +
		" FROM (SELECT " + columns + " FROM catalog_search_frequency UNION ALL SELECT " + columns +
		" FROM catalog_search_frequency_delta) frequency_parts GROUP BY gram) " + alias
}
