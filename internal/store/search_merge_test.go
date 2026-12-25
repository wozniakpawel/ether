package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// searchMergeFixture is a database with one search table, whose pages are counted.
type searchMergeFixture struct {
	t    *testing.T
	db   *sql.DB
	path string
	rnd  *rand.Rand
	rows int
}

func newSearchMergeFixture(t *testing.T, options string) *searchMergeFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "search.db")
	t.Cleanup(AccountSQLiteWork(path))
	db, err := OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &searchMergeFixture{t: t, db: db, path: path, rnd: rand.New(rand.NewSource(1))}
	f.exec(`CREATE VIRTUAL TABLE words USING fts5(body` + options + `)`)
	return f
}

func (f *searchMergeFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(query, err)
	}
}

// save writes rows in one transaction and returns the pages that took.
func (f *searchMergeFixture) save(rows int) int64 {
	f.t.Helper()
	return f.pages(func() {
		tx, err := f.db.BeginTx(f.t.Context(), nil)
		if err != nil {
			f.t.Fatal(err)
		}
		defer tx.Rollback()
		for range rows {
			f.rows++
			if _, err := tx.Exec(`INSERT INTO words(rowid,body) VALUES(?,?)`, f.rows, fmt.Sprintf("title%d w%x w%x w%x", f.rows%50, f.rnd.Int31(), f.rnd.Int31(), f.rnd.Int31())); err != nil {
				f.t.Fatal(err)
			}
		}
		// A commit writes the piece, and so does a savepoint, whose pages count.
		if _, err := tx.Exec(`SAVEPOINT written`); err != nil {
			f.t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			f.t.Fatal(err)
		}
	})
}

func (f *searchMergeFixture) pages(do func()) (n int64) {
	count := func() (n int64) {
		for _, work := range SQLiteWork(f.path) {
			n += work.Pages
		}
		return n
	}
	before := count()
	do()
	return count() - before
}

func (f *searchMergeFixture) pieces() (pieces searchPieces, due bool) {
	f.t.Helper()
	var structure []byte
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT block FROM words_data WHERE id=10`).Scan(&structure); err != nil {
		f.t.Fatal(err)
	}
	return piecesToMerge(structure)
}

func (f *searchMergeFixture) found(word string) (n int) {
	f.t.Helper()
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT COUNT(*) FROM words WHERE words MATCH ?`, word).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// Without the settings the write that finds sixteen pieces merges them all.
func TestSearchTableSaveDoesNotMergeEverything(t *testing.T) {
	for _, set := range []bool{false, true} {
		f := newSearchMergeFixture(t, "")
		if set {
			if err := (&searchMerger{db: f.db}).look(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		f.exec(`INSERT INTO words(words,rank) VALUES('automerge',0)`) // only the crisis is asked about
		for range 14 {
			f.save(1000)
		}
		fifteenth, sixteenth := f.save(1), f.save(1)
		if small := sixteenth <= fifteenth+fifteenth/4; small != set {
			t.Errorf("settings %t: the 15th save took %d pages, the 16th %d", set, fifteenth, sixteenth)
		}
	}
}

// Merging goes on in turns whose pages don't grow with the table, and loses nothing.
func TestSearchPiecesAreMergedInSmallTurns(t *testing.T) {
	longest := func(rows int) int64 {
		f := newSearchMergeFixture(t, "")
		m := &searchMerger{db: f.db}
		if err := m.look(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 20 {
			f.save(rows)
		}
		if pieces, due := f.pieces(); !due || pieces.most != 20 {
			t.Fatalf("%d pieces, want one a save", pieces.most)
		}
		var most int64
		for turns := 0; ; turns++ {
			if err := m.look(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(m.due) == 0 {
				break
			}
			m.pace = chunkPace{rows: map[string]int{"": 16}}
			var some bool
			var err error
			if n := f.pages(func() { some, err = m.merge(t.Context(), m.due[0]) }); err != nil || !some {
				t.Fatalf("turn %d of %d pages: %t, %v", turns, n, some, err)
			} else {
				most = max(most, n)
			}
		}
		if pieces, due := f.pieces(); due || pieces.most >= searchPiecesMerged {
			t.Errorf("%d pieces are left", pieces.most)
		}
		f.exec(`INSERT INTO words(words) VALUES('integrity-check')`)
		if got := f.found("title7"); got != f.rows/50 {
			t.Errorf("%d of %d rows found", got, f.rows/50)
		}
		return most
	}
	few, many := longest(500), longest(3000)
	if many > 2*few {
		t.Errorf("a turn took up to %d pages, and %d on a table six times as large", few, many)
	}
}

// A table that marks deleted entries is cleaned in the same turns.
func TestSearchMarksAreMergedAway(t *testing.T) {
	f := newSearchMergeFixture(t, `, content='', contentless_delete=1`)
	f.save(2000)
	f.exec(`DELETE FROM words WHERE rowid<=1000`)
	m := &searchMerger{db: f.db}
	if err := m.mergeAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.look(t.Context()); err != nil || len(m.due) != 0 {
		t.Fatalf("still to merge: %v, %v", m.due, err)
	}
	var automerge, crisis int
	if err := f.db.QueryRowContext(t.Context(), `SELECT (SELECT v FROM words_config WHERE k='automerge'),(SELECT v FROM words_config WHERE k='crisismerge')`).Scan(&automerge, &crisis); err != nil || automerge != 0 || crisis != searchPiecesCrisis {
		t.Errorf("settings %d and %d, %v", automerge, crisis, err)
	}
	if got := f.found("title7"); got != 20 {
		t.Errorf("%d rows found, want 20", got)
	}
}

// A test that holds the time still ends although the merging runs in it.
func TestSearchMergingRestsInHeldTime(t *testing.T) {
	f := newSearchMergeFixture(t, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			KeepSearchMerged(ctx, f.db, nil)
		}()
		synctest.Wait()
		for range 6 {
			f.save(20)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if pieces, due := f.pieces(); due {
			t.Errorf("%d pieces are left a minute after the last save", pieces.most)
		}
		stop()
		<-ended
	})
}
