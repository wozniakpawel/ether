package dvr

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLegacyRecordingIdentityDuringUpgrade(t *testing.T) {
	ctx := t.Context()
	old := store.WithMigrationCeiling(ctx, map[string]int{component: 6, recordingIdentityBackfill: 0})
	var db *sql.DB
	var err error
	if url := os.Getenv(store.TestPostgresEnv); url != "" {
		db, err = store.OpenTestPostgres(old, url)
	} else {
		db, err = store.Open(old, t.TempDir())
	}
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db, func() time.Time { return t0 })
	p := Programme{Title: "The Movie", MediaType: "movie", Start: t0, End: t0.Add(time.Hour),
		ReleasedMS: time.Date(1965, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()}
	rec := Recording{ID: "saved", UserID: 7, JobID: "job", Status: JobCompleted, Programme: p, SizeBytes: 500, DurationMS: 3600000}
	if err := s.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	correct := EpisodeKey(p)
	remake := p
	remake.ReleasedMS = time.Date(1995, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	stale := EpisodeKey(remake)
	rec.MatchKey = stale
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE livetv_dvr_recordings SET match_key=?,data=? WHERE id=?`, stale, string(raw), rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM livetv_dvr_projection WHERE id=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{recordingIdentityBackfill: 0}), db); err != nil {
		t.Fatal(err)
	}
	checkLookup := func(s *Store) {
		t.Helper()
		for _, tc := range []struct {
			programme Programme
			want      bool
		}{{p, true}, {remake, false}} {
			got, err := s.HasProgrammeRecording(ctx, rec.UserID, tc.programme)
			if err != nil || got != tc.want {
				t.Fatalf("lookup for %s = %v, %v; want %v", EpisodeKey(tc.programme), got, err, tc.want)
			}
		}
	}
	checkStored := func(db *sql.DB, want string) {
		t.Helper()
		var key string
		if err := db.QueryRowContext(ctx, `SELECT match_key FROM livetv_dvr_recordings WHERE id=?`, rec.ID).Scan(&key); err != nil || key != want {
			t.Fatalf("stored key = %q, %v; want %q", key, err, want)
		}
	}
	checkFinished := func(db *sql.DB) {
		t.Helper()
		checkStored(db, correct)
		s := NewStore(db, nil)
		checkLookup(s)
		projected, err := s.PendingProjection(ctx, "")
		if err != nil || len(projected) != 1 || projected[0].Recording.MatchKey != correct {
			t.Fatalf("refreshed projection = %+v, %v", projected, err)
		}
	}
	checkStored(db, stale)
	checkLookup(s)
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, db, &dump); err != nil {
		t.Fatal(err)
	}
	restored := store.OpenTest(t)
	if err := store.ImportLogical(ctx, restored, &dump); err != nil {
		t.Fatal(err)
	}
	checkFinished(restored)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkFinished(db)
}

// An update queues every finished recording for the libraries once, page by page.
func TestUpdateQueuesFinishedRecordings(t *testing.T) {
	ctx := t.Context()
	old := store.WithMigrationCeiling(ctx, map[string]int{component: 11, recordingRequeue: 0})
	var db *sql.DB
	var err error
	if url := os.Getenv(store.TestPostgresEnv); url != "" {
		db, err = store.OpenTestPostgres(old, url)
	} else {
		db, err = store.Open(old, t.TempDir())
	}
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db, func() time.Time { return t0 })
	const finished = 1201
	for i := range finished + 1 {
		rec := Recording{ID: fmt.Sprintf("r%04d", i), UserID: 7, Status: JobCompleted, Programme: Programme{Title: "Film", MediaType: "movie", Start: t0}, SizeBytes: 5, DurationMS: 6}
		if i == finished {
			rec.Status = JobRecording
		}
		if err := s.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM livetv_dvr_projection`); err != nil {
		t.Fatal(err)
	}
	queued := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_dvr_projection`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{recordingRequeue: 0}), db); err != nil {
		t.Fatal(err)
	}
	if n := queued(); n != 0 {
		t.Fatalf("%d recordings were queued before the server listens", n)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n := queued(); n != finished {
		t.Fatalf("%d recordings queued, want %d", n, finished)
	}
}
