package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A folder added in the console of a running server shows and plays its files
// at once: the first one, a second one in the same library, and no longer once
// a folder is removed. The title page and Play are asked before every step, so
// an answer remembered from before cannot pass.
func TestLocalFolderAddedToRunningServer(t *testing.T) {
	ctx := context.Background()
	remote := newLocalClientsRemoteMedia()
	clear(remote.releases) // only the folders have the films
	a := setupTestAppConfigured(t, true, Options{
		FixtureMedia:      remote,
		FixtureTranscoder: &noRequestProbeTranscoder{operabilityTranscoder: operabilityTranscoder{max: 4}},
	}, func(c *config.Config) {
		c.Server.MaxStreams, c.Server.DefaultStreamLimit = 8, 8
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
	})
	a.catalog.SetTMDB(localClientsTMDB{})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}

	const localKbps = 12345 // tells a local file on the title page
	old := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	type film struct {
		key  core.RatingKey
		dir  string
		body []byte
	}
	films := []film{
		{key: core.MovieKey(603), dir: t.TempDir(), body: append([]byte("LOCAL-MATRIX-"), bytes.Repeat([]byte("M"), 6<<20)...)},
		{key: core.MovieKey(550), dir: t.TempDir(), body: append([]byte("LOCAL-FIGHT-CLUB-"), bytes.Repeat([]byte("F"), 6<<20)...)},
	}
	writeTimedFixtureFile(t, films[0].dir, "The Matrix (1999)/The Matrix (1999).mp4", films[0].body, old)
	writeTimedFixtureFile(t, films[1].dir, "Fight Club (1999)/Fight Club (1999).mp4", films[1].body, old)
	for i, title := range []string{"The Matrix", "Fight Club"} {
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: films[i].key, Type: core.TypeMovie, Title: title, Year: 1999, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)}, true); err != nil {
			t.Fatal(err)
		}
	}

	searcher := localClientsSearcher{}
	finished := make(chan int64, 64) // folders whose scan has ended, probing included
	a.localRunnerMu.Lock()
	a.localFilesRunner = localmedia.NewRunner(a.localMediaService(), localmedia.RunnerOptions{
		Searcher: searcher, EpisodeChecker: searcher.EpisodeExists,
		MaterializeCommitted: a.materializeCommittedLocalTitles, SettleAge: time.Millisecond,
		OnScanFinished: func(ctx context.Context, root localmedia.Root) {
			select {
			case finished <- root.ID:
			case <-ctx.Done():
			}
		},
		ProbeFile: func(_ context.Context, path string) (localmedia.Probe, error) {
			return localmedia.NewProbe(core.MediaInfo{Container: "mp4", Duration: 2 * time.Hour, BitrateKbps: localKbps, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "High", Width: 1920, Height: 1080, BitDepth: 8, Default: true},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			}}), nil
		},
	})
	a.localRunnerMu.Unlock()

	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)
	plays := 0 // every Play comes from a new device, which has no failed start to remember
	get := func(path string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "folder-test-" + strconv.Itoa(plays), "X-Plex-Product": "Plex Web", "Accept": "application/json"} {
			req.Header.Set(k, v)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, raw
	}
	type media struct {
		MediaContainer struct {
			Metadata []struct {
				Media []struct {
					Bitrate int
					Part    []struct{ Key string }
				}
			}
		}
	}
	// listed reports whether the title page shows the local file.
	listed := func(f film) bool {
		t.Helper()
		var doc media
		code, raw := get("/library/metadata/" + f.key.String())
		if code != http.StatusOK || json.Unmarshal(raw, &doc) != nil {
			t.Fatalf("title page: %d %s", code, raw)
		}
		for _, m := range doc.MediaContainer.Metadata {
			for _, v := range m.Media {
				if v.Bitrate == localKbps {
					return true
				}
			}
		}
		return false
	}
	// played presses Play on Auto and reports whether the local file comes.
	played := func(f film) bool {
		t.Helper()
		plays++
		var doc media
		code, raw := get("/video/:/transcode/universal/decision?path=" + url.QueryEscape("/library/metadata/"+f.key.String()) + "&session=play-" + strconv.Itoa(plays) + "&directPlay=1&directStream=1")
		if bytes.Contains(raw, []byte("allowed folders")) {
			t.Fatalf("the app is told why a file did not open: %s", raw)
		}
		if code != http.StatusOK || json.Unmarshal(raw, &doc) != nil || len(doc.MediaContainer.Metadata) == 0 ||
			len(doc.MediaContainer.Metadata[0].Media) == 0 || len(doc.MediaContainer.Metadata[0].Media[0].Part) == 0 {
			return false
		}
		code, raw = get(doc.MediaContainer.Metadata[0].Media[0].Part[0].Key)
		return code == http.StatusOK && bytes.Equal(raw, f.body)
	}
	expect := func(when string, f film, want bool) {
		t.Helper()
		if page, play := listed(f), played(f); page != want || play != want {
			t.Fatalf("%s: title page lists the file %v, Play sends it %v; want %v", when, page, play, want)
		}
	}
	console := func(method, path, body string, want int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		(&librariesConsole{app: a}).handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	local := a.localMediaService()
	// scanned waits for the scan the console started for the newest folder.
	scanned := func(library core.LibraryID, folders int) localmedia.Root {
		t.Helper()
		roots, err := local.ListRoots(ctx, library)
		if err != nil {
			t.Fatal(err)
		}
		if len(roots) != folders {
			t.Fatalf("%d folders, want %d", len(roots), folders)
		}
		for <-finished != roots[folders-1].ID {
		}
		return roots[folders-1]
	}

	expect("without a folder", films[0], false)
	expect("without a folder", films[1], false)

	var lib libraryDTO
	if err := json.Unmarshal(console(http.MethodPost, "/", fmt.Sprintf(`{"name":"Films","mediaType":"movie","folderPaths":[%q]}`, films[0].dir), http.StatusCreated), &lib); err != nil {
		t.Fatal(err)
	}
	scanned(lib.ID, 1)
	expect("first folder", films[0], true)
	expect("first folder", films[1], false)

	addSecond := func() localmedia.Root {
		console(http.MethodPatch, fmt.Sprintf("/%d", lib.ID), fmt.Sprintf(`{"sources":[],"folderPaths":[%q]}`, films[1].dir), http.StatusOK)
		return scanned(lib.ID, 2)
	}
	second := addSecond()
	if !listed(films[1]) {
		t.Fatal("second folder: the title page does not list its file")
	}
	expect("second folder", films[0], true)
	if err := local.RemoveRoot(ctx, second.ID, true); err != nil {
		t.Fatal(err)
	}
	expect("second folder removed", films[1], false)
	expect("second folder removed", films[0], true)
	second = addSecond()
	expect("second folder back", films[1], true)

	// The file moves away and a link takes its place, into a folder the owner
	// allows for this library.
	mount := t.TempDir()
	file := filepath.Join(films[1].dir, "Fight Club (1999)", "Fight Club (1999).mp4")
	if err := os.Rename(file, filepath.Join(mount, "blob")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "blob"), file); err != nil {
		t.Skipf("no links here: %v", err)
	}
	if err := local.SetLinkMount(ctx, second.ID, mount); err != nil {
		t.Fatal(err)
	}
	if _, err := a.localRunner().ScanRoot(ctx, strconv.FormatInt(second.ID, 10)); err != nil {
		t.Fatal(err)
	}
	expect("link into the allowed folder", films[1], true)
	if err := local.SetLinkMount(ctx, second.ID, ""); err != nil {
		t.Fatal(err)
	}
	for _, session := range a.playback.Sessions() { // they keep the file open
		a.playback.Stop(session.ID)
	}
	if played(films[1]) {
		t.Fatal("Play follows the link after the permission is taken back")
	}
}
