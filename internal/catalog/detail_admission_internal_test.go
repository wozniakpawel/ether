package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func admissionCatalog(t *testing.T) *Catalog {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Fail after copying rows but before advancing the cursor. The original
// catalogue and prior progress must survive, and the same batch must resume.
func TestTierCopyFailureKeepsCanonicalAndResumes(t *testing.T) {
	c := admissionCatalog(t)
	ctx := context.Background()
	item := upsertItem{t: core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "touched"}, o: upsertOpts{detail: false}}
	if err := c.upsertItems(ctx, []upsertItem{item}); err != nil {
		t.Fatal(err)
	}
	if err := c.tierPrepareCopy(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := existingTables(ctx, c.db, store.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := titleColumns(ctx, c.db, "catalog_titles")
	if err != nil {
		t.Fatal(err)
	}
	before := c.getMeta(ctx, tierMetaCursor)
	if _, err := c.db.Exec(`CREATE TRIGGER fail_copy_cursor BEFORE UPDATE ON catalog_meta WHEN NEW.k='` + tierMetaCursor + `' BEGIN SELECT RAISE(ABORT,'injected copy failure'); END`); err != nil {
		t.Fatal(err)
	}
	p := TierMigration{}
	touched := newTierTouched()
	touched.add(item.t.Key)
	if _, _, err := c.tierCopyBatch(ctx, tables, cols, 10, touched, &p); err == nil {
		t.Fatal("expected rollback")
	}
	var old, kept int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles_keep`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if old != 1 || kept != 0 || c.getMeta(ctx, tierMetaCursor) != before || p.Removed != 0 {
		t.Fatalf("rollback old=%d keep=%d cursor=%s progress=%+v", old, kept, c.getMeta(ctx, tierMetaCursor), p)
	}
	if _, err := c.db.Exec(`DROP TRIGGER fail_copy_cursor`); err != nil {
		t.Fatal(err)
	}
	if n, more, err := c.tierCopyBatch(ctx, tables, cols, 10, touched, &p); err != nil || n != 1 || !more {
		t.Fatalf("resume n=%d more=%v err=%v", n, more, err)
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles_keep WHERE key=?`, int64(item.t.Key)).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatal(errors.New("successful touch lost on resume"))
	}
}

func TestPausedSQLiteTierStagingRefusesMove(t *testing.T) {
	c := admissionCatalog(t)
	ctx := t.Context()
	key := core.MovieKey(1)
	if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "Still serving"}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.setMeta(ctx, tierMetaArmed, "1"); err != nil {
		t.Fatal(err)
	}
	if err := c.tierPrepareCopy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTierMigrationPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	start, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := store.OpenOnlineMove(start, store.OnlineMoveOptions{Source: c.db, TargetURL: "invalid"}); !errors.Is(err, store.ErrMoveTierStaged) || !errors.Is(err, store.ErrMoveUpgradePending) {
		t.Fatalf("staged, paused tier migration should stop the move before opening the destination: %v", err)
	}
	if made, err := store.MoveCaptureInstalled(ctx, c.db); err != nil || made || c.getMeta(ctx, tierMetaPhase) != "copy" || !c.TierMigrationStatus(ctx).Paused {
		t.Fatalf("refusal changed the source or its pause: capture=%v err=%v status=%+v", made, err, c.TierMigrationStatus(ctx))
	}
	var title string
	if err := c.db.QueryRowContext(ctx, `SELECT title FROM catalog_titles WHERE key=?`, key).Scan(&title); err != nil || title != "Still serving" {
		t.Fatalf("refusal changed the live catalogue: %q, %v", title, err)
	}
}

func TestSQLiteTierYieldsToAnActiveMove(t *testing.T) {
	target, ok := store.NewTestPostgresTarget(t)
	if !ok {
		t.Skip(store.TestPostgresEnv + " is not set")
	}
	c := admissionCatalog(t)
	ctx := t.Context()
	if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Copied while paused"}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.setMeta(ctx, tierMetaArmed, "1"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTierMigrationPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	m, err := store.OpenOnlineMove(ctx, store.OnlineMoveOptions{Source: c.db, TargetURL: target})
	if err != nil {
		t.Fatalf("owner pause without staging should allow the move: %v", err)
	}
	t.Cleanup(m.Close)
	if err := c.SetTierMigrationPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := c.migrateTiers(ctx); !errors.Is(err, store.ErrMoveTableRebuildDeferred) {
		t.Fatalf("tier migration should yield after the owner resumes it: %v", err)
	}
	if err := c.tierPrepareCopy(ctx); !errors.Is(err, store.ErrMoveTableRebuildDeferred) {
		t.Fatalf("preparation should leave the catalogue alone: %v", err)
	}
	if _, _, err := c.tierCopyBatch(ctx, nil, nil, 1, nil, nil); !errors.Is(err, store.ErrMoveTableRebuildDeferred) {
		t.Fatalf("copy batch should leave the catalogue alone: %v", err)
	}
	if err := c.tierSwap(ctx, &TierMigration{}); !errors.Is(err, store.ErrMoveTableRebuildDeferred) {
		t.Fatalf("exchange should leave the catalogue alone: %v", err)
	}
	if c.getMeta(ctx, tierMetaPhase) != "" || c.getMeta(ctx, tierMetaCursor) != "" || c.getMeta(ctx, tierMetaIndex) != "" {
		t.Fatal("tier work changed SQLite-only progress during the move")
	}
	if err := m.Run(ctx); err != nil {
		t.Fatalf("the move should complete its copy and verification: %v", err)
	}
	if err := m.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.tierPrepareCopy(ctx); err != nil || c.getMeta(ctx, tierMetaPhase) != "copy" {
		t.Fatalf("the tier migration could not resume after capture was removed: %v", err)
	}
}

// A long transaction that does not give way (the catalogue's own writes do,
// store.GiveWayToSaves) blocks a queued viewer even though the viewer only needs a
// single short write.
func TestDetailUnbudgetedTransactionRejectsViewer(t *testing.T) {
	c := admissionCatalog(t)
	viewer, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if _, err := viewer.ExecContext(context.Background(), "PRAGMA busy_timeout=50"); err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- store.RunBackgroundTx(context.Background(), c.db, func(*sql.Tx) error {
			close(started)
			<-release
			return errors.New("rollback controlled hold")
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	tx, err := viewer.BeginTx(ctx, nil)
	if err == nil {
		_ = tx.Rollback()
	}
	cancel()
	close(release)
	if holdErr := <-finished; holdErr == nil {
		t.Fatal("expected held transaction rollback")
	}
	if !store.IsWriteContention(err) {
		t.Fatalf("expected viewer admission timeout, got %v", err)
	}
}

// Exercise the real SQLite gate and the admission policy fence. Delay the
// last statement of a fixed chunk. The foreground waits for its commit.
func TestSummaryUpsertYieldsToPlaybackWrites(t *testing.T) {
	c := admissionCatalog(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	users, err := auth.New(ctx, c.db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(users.Close)
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Authenticate(ctx, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := safety.New(ctx, c.db)
	if err != nil {
		t.Fatal(err)
	}
	watch := state.New(c.db, state.Options{})
	t.Cleanup(func() { _ = watch.Close(context.Background()) })
	if _, err := c.db.ExecContext(ctx, "CREATE TABLE admission_probe (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	const batchSize = summaryWriteRows
	items := make([]upsertItem, batchSize)
	for i := range items {
		items[i] = upsertItem{t: core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: "catalogue title"}}
	}
	started, finished := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	begun := sync.OnceFunc(func() { close(started) }) // the write runs again when it gave way
	var upsertErr error
	go func() {
		defer close(finished)
		upsertErr = c.upsertSummaryChunks(ctx, items, func(work context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(work, "INSERT INTO admission_probe VALUES (1)"); err != nil {
				return err
			}
			begun()
			select {
			case <-release:
				return nil
			case <-work.Done():
				return work.Err()
			}
		})
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-started:
	case <-finished:
		t.Fatalf("upsert exited before the slow write: %v", upsertErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	viewerCtx, cancelViewer := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancelViewer()
	results := make(chan error, 2)
	go func() {
		_, err := policy.ConfirmAdmission(viewerCtx, owner, false, time.Now())
		results <- err
	}()
	go func() {
		results <- watch.ApplyWatchMutation(viewerCtx, owner.ID, items[0].t.Key, frontend.WatchMutation{
			Kind: "resume", Offset: 2 * time.Minute, Duration: time.Hour, ReportedState: "playing",
		})
	}()
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("playback write missed its budget: %v", err)
		}
	}
	if t.Failed() {
		return
	}
	<-finished
	if upsertErr != nil {
		t.Fatal(upsertErr)
	}
	var titles, writes int
	if err := c.db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM catalog_titles), (SELECT COUNT(*) FROM admission_probe)").Scan(&titles, &writes); err != nil {
		t.Fatal(err)
	}
	if titles != batchSize || writes != 1 {
		t.Fatalf("committed titles=%d, final writes=%d", titles, writes)
	}
	got, err := watch.Get(ctx, owner.ID, items[0].t.Key)
	if err != nil || got.ViewOffset != 2*time.Minute {
		t.Fatalf("resume offset=%s, err=%v", got.ViewOffset, err)
	}
}
