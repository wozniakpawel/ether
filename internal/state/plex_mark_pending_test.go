package state

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A mark from Plex is accepted while something holds SQLite's only writer, and
// it is shown at once. What is written later is what a free writer gets, also
// when the server stops first.
func TestPlexMarksOutliveAHeldWriter(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(7)
	first, _ := core.AllocatedKey(core.KindEpisode, 41)
	second, _ := core.AllocatedKey(core.KindEpisode, 42)
	season, _ := core.AllocatedKey(core.KindSeason, 43)
	show, _ := core.AllocatedKey(core.KindShow, 44)
	episodes := []core.RatingKey{first, second}
	everything := []core.RatingKey{film, first, second, season, show}
	for name, marks := range map[string]func(*State) error{
		"film":    func(s *State) error { return s.ScrobbleTree(ctx, 1, film, []core.RatingKey{film}, true) },
		"episode": func(s *State) error { return s.ScrobbleTree(ctx, 1, first, []core.RatingKey{first}, true) },
		"season":  func(s *State) error { return s.ScrobbleTree(ctx, 1, season, episodes, true) },
		"show":    func(s *State) error { return s.ScrobbleTree(ctx, 1, show, episodes, true) },
		"unwatched": func(s *State) error {
			if err := s.ScrobbleTree(ctx, 1, show, episodes, true); err != nil {
				return err
			}
			return s.ScrobbleTree(ctx, 1, show, episodes, false)
		},
		"watched again": func(s *State) error {
			if err := s.ScrobbleTree(ctx, 1, show, episodes, false); err != nil {
				return err
			}
			return s.ScrobbleTree(ctx, 1, show, episodes, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(held, stop bool) (shown map[core.RatingKey]int, rows []string) {
				path := filepath.Join(t.TempDir(), "watch.db")
				db, err := store.OpenPath(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				s := New(db, Options{PendingSQLite: true})
				s.ancestry = func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]Ancestry, error) {
					out := map[core.RatingKey]Ancestry{}
					for _, key := range keys {
						out[key] = Ancestry{ShowKey: show, ParentKey: season}
					}
					return out, nil
				}
				release := func() {}
				if held {
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					release = func() { _ = tx.Rollback() }
				}
				if err := marks(s); err != nil {
					t.Fatalf("held %v: %v", held, err)
				}
				status, err := s.GetMany(ctx, 1, everything)
				if err != nil {
					t.Fatal(err)
				}
				shown = map[core.RatingKey]int{}
				for key, ws := range status {
					if ws.ViewCount != 0 {
						shown[key] = ws.ViewCount
					}
				}
				release()
				if !stop {
					if idle := s.WatchWritesIdle(); idle != nil {
						<-idle
					}
				}
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
				for _, query := range []string{
					`SELECT 'watch '||rating_key||' '||view_count||' '||counted||' '||(last_viewed_at<>0) FROM state_watch ORDER BY rating_key`,
					`SELECT 'history '||rating_key||' '||completed FROM state_history ORDER BY rating_key`,
				} {
					found, err := db.QueryContext(ctx, query)
					if err != nil {
						t.Fatal(err)
					}
					for found.Next() {
						var row string
						if err := found.Scan(&row); err != nil {
							t.Fatal(err)
						}
						rows = append(rows, row)
					}
					found.Close()
				}
				return shown, rows
			}
			shown, rows := run(false, false)
			for _, stop := range []bool{false, true} {
				heldShown, heldRows := run(true, stop)
				if fmt.Sprint(heldShown) != fmt.Sprint(shown) {
					t.Errorf("shown while held: %v, with a free writer %v", heldShown, shown)
				}
				if !reflect.DeepEqual(heldRows, rows) {
					t.Errorf("server stops first %v: written\n%q\nwith a free writer\n%q", stop, heldRows, rows)
				}
			}
		})
	}
}
