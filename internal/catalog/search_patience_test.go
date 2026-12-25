package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// While an update syncs the catalogue or builds its indexes, a search answers
// with what it has. It waits neither for a place among the running refreshes nor
// for a commit without end, and says that more is on its way.
func TestSearchDoesNotWaitOutTheSync(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const movie = `"id":77,"title":"Lantern Bay","release_date":"2026-10-09","vote_count":100,"popularity":10`
		switch r.URL.Path {
		case "/search/movie":
			_, _ = w.Write([]byte(`{"total_pages":1,"results":[{` + movie + `}]}`))
		case "/movie/77":
			_, _ = w.Write([]byte(`{` + movie + `,"release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":4,"release_date":"2026-11-24T00:00:00Z"}]}]}}`))
		default:
			_, _ = w.Write([]byte(`{"genres":[]}`))
		}
	}))
	t.Cleanup(provider.Close)
	for _, busy := range []string{"every place is taken", "the database is busy"} {
		for _, indexed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, indexed %v", busy, indexed), func(t *testing.T) {
				client := tmdb.New("testkey", nil, tmdb.WithBaseURL(provider.URL))
				t.Cleanup(client.Close)
				db, err := store.Open(t.Context(), t.TempDir()) // with readers of its own
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				c, err := New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(c.Close)
				c.SetNow(func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) })
				if err := c.UpsertTitle(t.Context(), core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Something Else"}, true); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				if busy == "the database is busy" {
					tx, err := db.BeginTx(t.Context(), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					if _, err := tx.ExecContext(t.Context(), "UPDATE catalog_titles SET title=title"); err != nil {
						t.Fatal(err)
					}
				} else {
					for i := range hydrateLimit {
						if c.startHydration(t.Context(), fmt.Sprint("sync:", i), false, false, nil, func(context.Context) (any, error) { <-done; return nil, nil }) == nil {
							t.Fatal("no place for the sync")
						}
					}
				}
				defer close(done)

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				ctx, pending := core.WithSearchPending(core.WithSearchMemo(core.WithExplicitSearch(ctx)))
				if indexed {
					_, _, err = c.StoredRootSearchPage(ctx, "Lantern Bay", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
				} else {
					_, err = c.Search(ctx, "Lantern Bay", []core.MediaType{core.TypeMovie}, 10)
				}
				if err != nil || ctx.Err() != nil {
					t.Fatalf("the search stood until its deadline: %v", err)
				}
				if busy != "the database is busy" && c.refreshing("sync:0") && pending.Pending() {
					t.Error("a lookup that never began is not on its way")
				}
			})
		}
	}
}
