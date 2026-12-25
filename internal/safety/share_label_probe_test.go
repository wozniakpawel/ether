package safety

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteShareLabelProbesIgnoreUnrelatedCollections(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "share-labels.db")
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := writer.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TABLE collections_specs (id INTEGER PRIMARY KEY, owner_user_id INTEGER NOT NULL, builtin INTEGER NOT NULL, spec_json TEXT NOT NULL);
		CREATE INDEX collections_specs_owner ON collections_specs(owner_user_id);
		CREATE TABLE collections_members (spec_id INTEGER NOT NULL, pos INTEGER NOT NULL, key INTEGER NOT NULL, shared INTEGER NOT NULL, PRIMARY KEY (spec_id,pos));
		CREATE INDEX collections_members_title ON collections_members(key);
		CREATE INDEX collections_members_title_match ON collections_members(key);
		CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared);
		CREATE TABLE catalog_owner_tags (key BIGINT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(key,tag));
		CREATE INDEX catalog_owner_tags_value ON catalog_owner_tags(tag,key);
		INSERT INTO collections_specs VALUES
			(1,0,0,'{"name":" FaMiLy "}'),(2,0,0,'{"name":" ÉVASION "}'),(3,0,0,'{"name":"Hidden"}'),
			(4,0,1,'{"name":"Hidden"}'),(5,7,0,'{"name":"Hidden"}'),(6,0,0,'{"name":"Other"}');
		INSERT INTO collections_members VALUES
			(1,0,10,1),(1,1,22,1),(2,0,11,1),(3,0,12,0),(3,1,21,1),(3,2,17,1),
			(4,0,13,1),(5,0,14,1),(6,0,15,1);
		INSERT INTO catalog_owner_tags VALUES
			(19,'family'),(20,'hidden'),(23,'family'),(25,'hidden'),(9007199254740993,'family');`)
	filter := compiledFilter{allowLabels: []string{" FAMILY "}, denyLabels: []string{"hidden", " évasion "}}
	cases := []struct {
		facts labelFacts
		pass  bool
	}{
		{labelFacts{10, 0, "Other"}, true},          // shared owner collection allows a movie
		{labelFacts{11, 0, "Family"}, false},        // a folded non-ASCII owner collection denies
		{labelFacts{12, 0, "Family"}, true},         // unshared membership does not deny
		{labelFacts{13, 0, "Family"}, true},         // builtin collection does not deny
		{labelFacts{14, 0, "Family"}, true},         // another viewer's collection does not deny
		{labelFacts{15, 0, "Other"}, false},         // unrelated owner collection does not allow
		{labelFacts{16, 21, "Family"}, false},       // show membership denies its child
		{labelFacts{17, 22, "Other"}, true},         // show membership allows, child membership is ignored
		{labelFacts{18, 23, ""}, true},              // a show tag allows its child
		{labelFacts{19, 0, ""}, true},               // a title tag allows
		{labelFacts{20, 0, "Family"}, false},        // a title tag can still deny
		{labelFacts{24, 0, ""}, false},              // an empty name doesn't carry the allow label
		{labelFacts{25, 23, ""}, false},             // a direct tag denies even if the show tag allows
		{labelFacts{9007199254740993, 0, ""}, true}, // JSON facts preserve integer keys above float64 precision
	}
	facts := make([]labelFacts, 0, len(cases))
	for _, tc := range cases {
		facts = append(facts, tc.facts)
	}

	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	check := func(memberIndex string) (scalarSteps, batchSteps int64) {
		t.Helper()
		reader, err := store.OpenSQLitePlanReader(path, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		s := Service{db: reader, ownerCollectionLabels: true}
		steps := func(stats *store.QueryStats, assertPlan bool) int64 {
			t.Helper()
			statements := stats.Statements()
			if len(statements) != 1 || statements[0].Count != 1 || len(statements[0].Args) != 1 {
				t.Fatalf("expected one label query with captured arguments, got %+v", statements)
			}
			statement := statements[0]
			if assertPlan && memberIndex != "" {
				rows, err := reader.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statement.SQL, statement.Args[0]...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var plan strings.Builder
				for rows.Next() {
					var id, parent, unused int
					var detail string
					if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
						t.Fatal(err)
					}
					plan.WriteString(detail + "\n")
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				for _, seek := range []string{
					"USING INDEX " + memberIndex + " (key=?)",
					"USING INTEGER PRIMARY KEY (rowid=?)",
					"USING COVERING INDEX sqlite_autoindex_catalog_owner_tags_1 (key=? AND tag=?)",
				} {
					if !strings.Contains(plan.String(), seek) {
						t.Errorf("missing %q in batch plan:\n%s", seek, plan.String())
					}
				}
			}
			n, err := store.SQLiteStatementSteps(ctx, reader, statement.SQL, statement.Args[0])
			if err != nil || n <= 0 {
				t.Fatalf("measure label query: %d steps, %v", n, err)
			}
			return n
		}
		measured, stats := store.WithQueryStats(ctx)
		batch, err := s.queryLabelDecisions(measured, filter, facts)
		if err != nil || len(batch) != len(facts) {
			t.Fatalf("label batch: %v, %v", batch, err)
		}
		batchSteps = steps(stats, true)
		for _, tc := range cases {
			measured, stats := store.WithQueryStats(ctx)
			title := core.Title{Key: tc.facts.key, ShowKey: tc.facts.parent, CollectionName: tc.facts.name}
			point := s.taggedLabelPasses(measured, &title, filter)
			if got := batch[tc.facts]; got != tc.pass || point != tc.pass {
				t.Errorf("%+v: batch = %t, point = %t, want %t", tc.facts, got, point, tc.pass)
			}
			scalarSteps += steps(stats, false)
		}

		return scalarSteps, batchSteps
	}
	checkEmptyName := func() {
		t.Helper()
		reader, err := store.OpenSQLitePlanReader(path, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		s := Service{db: reader, ownerCollectionLabels: true, ownerTags: &titlePolicyTags{}}
		s.SetPlexShare(func(*core.User) PlexShare {
			return PlexShare{FilterMovies: "label=unused,unmapped"}
		})
		viewer := &core.User{ID: 2}
		titles := []core.Title{{Key: 24, Type: core.TypeMovie}}
		assertPolicy := func(want bool) {
			t.Helper()
			request := reqmemo.With(ctx)
			defer reqmemo.End(request)
			prepared := s.PrepareTitlePolicy(request, viewer, titles)
			batch := s.PolicyAllowedContext(prepared, viewer, &titles[0])
			point := s.PolicyAllowedContext(request, viewer, &titles[0])
			if batch != want || point != want {
				t.Fatalf("empty name after tag change: batch %t, point %t, want %t", batch, point, want)
			}
		}
		// Nothing shows that the title carries the label, whether or not
		// another title has it, until the title has it itself.
		assertPolicy(false)
		exec(`INSERT INTO catalog_owner_tags VALUES (26,'unmapped')`)
		assertPolicy(false)
		exec(`INSERT INTO catalog_owner_tags VALUES (24,'unmapped')`)
		assertPolicy(true)
		exec(`DELETE FROM catalog_owner_tags WHERE tag='unmapped'`)
		assertPolicy(false)
	}
	grow := func(first, last int64) {
		t.Helper()
		exec(`WITH RECURSIVE ids(id) AS (SELECT ? UNION ALL SELECT id+1 FROM ids WHERE id<?)
			INSERT INTO collections_specs SELECT id,0,0,'{"name":"Unrelated"}' FROM ids`, first, last)
		exec(`INSERT INTO collections_members
			SELECT id,0,id,1 FROM collections_specs WHERE id BETWEEN ? AND ?
			UNION ALL SELECT 1,id,id+10000,1 FROM collections_specs WHERE id BETWEEN ? AND ?`, first, last, first, last)
		exec(`INSERT INTO catalog_owner_tags
			SELECT key,'hidden' FROM collections_members WHERE spec_id=1 AND pos BETWEEN ? AND ?
			UNION ALL SELECT key,'family' FROM collections_members WHERE spec_id=1 AND pos BETWEEN ? AND ?`, first, last, first, last)
	}
	grow(1000, 1063)
	exec(`ANALYZE`)
	const memberIndex = "collections_members_title"
	smallScalar, smallBatch := check(memberIndex)
	// A large import adds many members of one collection and unrelated keys
	// carrying the very labels we check. First use the pre-import statistics,
	// then check again with statistics reflecting the new skew.
	grow(1064, 26063)
	for _, stats := range []string{"pre-import", "refreshed"} {
		if stats == "refreshed" {
			exec(`ANALYZE`)
		}
		largeScalar, largeBatch := check(memberIndex)
		if largeScalar > smallScalar || largeBatch > smallBatch {
			t.Errorf("%s stats: unrelated growth raised SQLite steps: scalar %d to %d, batch %d to %d",
				stats, smallScalar, largeScalar, smallBatch, largeBatch)
		}
	}

	// Fresh reads see a revocation with the preferred index or during a
	// replacement. If both member indexes and the optional tag-value index
	// are absent, the unhinted predicates still enforce the same policy.
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=1 AND key=10`)
	cases[0].pass = false
	check(memberIndex)
	checkEmptyName()

	// A page of episodes can refer to one show with many shared memberships.
	// Reading those memberships for each episode scales as page size times
	// membership count, even with correctly indexed individual probes.
	siblings := make([]labelFacts, 128)
	for i := range siblings {
		siblings[i] = labelFacts{key: core.RatingKey(70000 + i), parent: 22}
	}
	measureSiblings := func() int64 {
		t.Helper()
		reader, err := store.OpenSQLitePlanReader(path, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		s := Service{db: reader, ownerCollectionLabels: true}
		filter := compiledFilter{denyLabels: []string{"hidden"}}
		verdicts, err := s.queryLabelDecisions(ctx, filter, siblings)
		if err != nil || len(verdicts) != len(siblings) {
			t.Fatalf("sibling label batch returned %d decisions: %v", len(verdicts), err)
		}
		for _, fact := range siblings {
			if !verdicts[fact] {
				t.Fatalf("unrelated membership denied episode %d", fact.key)
			}
		}
		query, args := s.labelBatchQuery(filter, siblings)
		steps, err := store.SQLiteStatementSteps(ctx, reader, query, args)
		if err != nil || steps <= 0 {
			t.Fatalf("measure sibling label batch: %d steps, %v", steps, err)
		}
		return steps
	}
	before := measureSiblings()
	const added = 512
	exec(`INSERT INTO collections_members
		SELECT id,1,22,1 FROM collections_specs WHERE id>=1064 AND id<1064+?`, added)
	after := measureSiblings()
	if after-before > added*64 {
		t.Errorf("shared show membership growth raised batch work from %d to %d steps for %d new memberships", before, after, added)
	}

	exec(`DROP INDEX collections_members_title`)
	check("collections_members_title_match")
	exec(`DROP INDEX collections_members_title_match; DROP INDEX catalog_owner_tags_value`)
	check("")
	checkEmptyName()
}
