package store

import (
	"context"
	"testing"
	"time"
)

// heldByTheDisk holds the writer of db with a catalogue write that ends its
// first run only when it is told to.
func heldByTheDisk(t *testing.T, rank func(context.Context) context.Context) (runs int, background int64) {
	t.Helper()
	dir, gate := holdLibrary(t)
	ctx := t.Context()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	holding, saved := make(chan struct{}), make(chan error, 1)
	go func() {
		<-holding
		_, err := db.ExecContext(ctx, `INSERT INTO hold_rows(id,v) VALUES (100,'save')`)
		saved <- err
	}()
	if err := GiveWayToSaves(rank(ctx), db, func(ctx context.Context) error {
		runs++
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `INSERT INTO hold_rows(id,v) SELECT 200+COUNT(*),'catalogue' FROM hold_rows WHERE id=100`); err != nil {
			return err
		}
		if runs == 1 {
			close(holding)
			<-ctx.Done() // the disk
			return ctx.Err()
		}
		return tx.Commit()
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT group_concat(id) FROM hold_rows WHERE v='catalogue'`).Scan(&background); err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.giving != nil {
		t.Fatal("the gate still holds a run that ended")
	}
	return runs, background
}

// A write of the catalogue holds the writer on a disk that does not come to an
// end. Somebody who saves meanwhile goes first, and the write is made afterwards.
// That holds for a sync, for the refresh a page waits for and for a request's own.
func TestCatalogueWriteGivesWayToASave(t *testing.T) {
	for name, rank := range map[string]func(context.Context) context.Context{
		"sync":              WithBackgroundDB,
		"a page's refresh":  WithSQLiteWriterTurn,
		"a request's write": func(ctx context.Context) context.Context { ctx, _ = WithQueryStats(ctx); return ctx },
	} {
		t.Run(name, func(t *testing.T) {
			if runs, row := heldByTheDisk(t, rank); runs != 2 || row != 201 {
				t.Fatalf("%d runs, row %d; want the second run to find the save", runs, row)
			}
		})
	}
}

// Two writes that both give way do not throw each other out.
func TestCatalogueWritesDoNotInterruptEachOther(t *testing.T) {
	dir, gate := holdLibrary(t)
	ctx := t.Context()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insert := func(first func()) (runs int, err error) {
		err = GiveWayToSaves(WithSQLiteWriterTurn(ctx), db, func(ctx context.Context) error {
			runs++
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if first != nil {
				first()
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO hold_rows(v) VALUES ('x')`); err != nil {
				return err
			}
			return tx.Commit()
		})
		return runs, err
	}
	second := make(chan error, 1)
	runs, err := insert(func() {
		go func() {
			_, err := insert(nil)
			second <- err
		}()
		for {
			gate.mu.Lock()
			waiting, watched := gate.foreground.Len(), gate.giving != nil && gate.giving.timer != nil
			gate.mu.Unlock()
			if watched {
				t.Error("the first is watched because the second waits")
				return
			}
			if waiting > 0 {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	if err != nil || runs != 1 {
		t.Fatalf("%d runs, %v", runs, err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}

// Somebody always saves. The write still ends.
func TestCatalogueWriteEndsWhereSomebodyAlwaysSaves(t *testing.T) {
	dir, _ := holdLibrary(t)
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runs := 0
	if err := GiveWayToSaves(t.Context(), db, func(ctx context.Context) error {
		runs++
		turn, _ := ctx.Value(givingTurnKey{}).(*givingTurn)
		if turn == nil {
			return nil // the run that may take as long as it needs
		}
		if turn.patience > writerPatienceMost {
			t.Errorf("run %d keeps a save waiting for %v", runs, turn.patience)
		}
		turn.cancel(errGaveWay)
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if runs != writerGiveWays+1 {
		t.Fatalf("%d runs", runs)
	}
}
