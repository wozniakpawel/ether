package catalog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The names come from TMDB's list in the viewer's language, paired by genre
// id with the names titles are stored with. Nothing waits for them.
func TestGenreNamesComeFromTheViewersList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path + " " + r.URL.Query().Get("language") {
		case "/genre/movie/list pl-PL":
			fmt.Fprint(w, `{"genres":[{"id":12,"name":"Przygodowy"},{"id":878,"name":"Sci-Fi"},{"id":37,"name":null}]}`)
		case "/genre/tv/list pl-PL":
			fmt.Fprint(w, `{"genres":[{"id":10759,"name":"Akcja i Przygoda"}]}`)
		case "/genre/movie/list de-DE": // the server's language
			fmt.Fprint(w, `{"genres":[{"id":12,"name":"Abenteuer"},{"id":878,"name":"Science Fiction"},{"id":37,"name":"Western"}]}`)
		case "/genre/tv/list de-DE":
			fmt.Fprint(w, `{"genres":[{"id":10759,"name":"Action & Adventure"}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := tmdb.New("key", log, tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
	client.UpdateConfig(config.Catalog{TMDBKey: "key", Language: "de-DE", Region: "DE"})
	defer client.Close()
	c, err := New(store.OpenTest(t), client, config.Catalog{Language: "de-DE", Region: "DE"}, log)
	if err != nil {
		t.Fatal(err)
	}
	c.titleText.gap = time.Microsecond

	if c.GenreNames("") != nil {
		t.Error("a viewer who follows the server got translations")
	}
	if got := c.GenreNames("pl-PL"); got != nil {
		t.Fatalf("names before any fetch = %v", got)
	}
	before := c.TitleTextGeneration()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.RunTitleTexts(ctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for c.GenreNames("pl-PL") == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got := c.GenreNames("pl-PL")
	for stored, want := range map[string]string{
		"Abenteuer": "Przygodowy", "Adventure": "Przygodowy", // the server's name and the cold search's
		"Science Fiction": "Sci-Fi", "Action & Adventure": "Akcja i Przygoda",
		"Western": "", // TMDB has no name: the stored one is shown
	} {
		if got[stored] != want {
			t.Errorf("%s = %q, want %q", stored, got[stored], want)
		}
	}
	for c.TitleTextGeneration() == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if c.TitleTextGeneration() == before {
		t.Error("cached pages keep the untranslated genres")
	}
}
