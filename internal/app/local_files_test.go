package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPrepareLocalFileRejectsForgedReleaseAndChecksViewer(t *testing.T) {
	db := store.OpenTest(t)
	a := &App{db: db}
	svc := a.localMediaService()
	if svc == nil {
		t.Fatal("localMediaService returned nil")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte("video-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpAdded, Entry: localmedia.Entry{
			RelPath: "movie.mkv", Size: 10, Kind: localmedia.KindVideo,
			Key: localmedia.FileKey{Volume: 1, Index: 1},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "movie.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo",
		Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	files, err := svc.ListFilesInDir(ctx, root.ID, "")
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %+v, %v", files, err)
	}
	guid := files[0].ReleaseGUID()
	validID := localmedia.ReleaseIDFor(guid)

	// Forged release ID or non-direct protocol must fail with ErrNotAvailable.
	for _, bad := range []core.Release{
		{ID: "forged-id", GUID: guid, Protocol: "direct", Size: 10},
		{ID: validID, GUID: guid, Protocol: core.ProtocolUsenet, Size: 10},
		{ID: validID, GUID: guid, Protocol: "direct", Size: 0},
	} {
		if _, err := a.prepareLocalFile(ctx, bad); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("prepareLocalFile(%+v) = %v, want ErrNotAvailable", bad, err)
		}
	}

	valid := core.Release{ID: validID, GUID: guid, Protocol: "direct", Size: 10}

	// Restricted viewer without library 7 fails cleanly.
	restrictedCtx := core.WithCatalogViewer(ctx, &core.User{ID: 2, AllowedLibraries: []core.LibraryID{99}})
	if _, err := a.prepareLocalFile(restrictedCtx, valid); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("restricted prepareLocalFile = %v, want ErrSourceUnavailable", err)
	}

	// Valid granted release for unrestricted viewer returns ETHER-LOCAL payload.
	payload, err := a.prepareLocalFile(ctx, valid)
	if err != nil || !adapters.IsLocalPayload(payload) {
		t.Fatalf("valid prepareLocalFile = %q, %v", string(payload), err)
	}

	// The owner's history says why a file did not open, without its path.
	if err := os.Remove(filepath.Join(dir, "movie.mkv")); err != nil {
		t.Fatal(err)
	}
	const want = "media source temporarily unavailable: file does not exist"
	if _, err := a.prepareLocalFile(ctx, valid); !errors.Is(err, core.ErrSourceUnavailable) || err.Error() != want {
		t.Fatalf("missing file: %v, want %q", err, want)
	}
}

type stubFetchSources struct {
	fetched core.Release
	payload []byte
}

func (s *stubFetchSources) Name() string { return "stub" }
func (s *stubFetchSources) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return nil, nil
}
func (s *stubFetchSources) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	s.fetched = r
	return s.payload, nil
}

type stubArrDownloadSource struct {
	release core.Release
}

func (s stubArrDownloadSource) Prepare(_ context.Context, _ arrdownload.Grab) (arrdownload.Prepared, error) {
	return arrdownload.Prepared{ID: "job-1", Name: s.release.Name, Release: s.release}, nil
}
func (s stubArrDownloadSource) Resolve(_ context.Context, _ string, p arrdownload.Prepared) ([]arrdownload.File, error) {
	return []arrdownload.File{{Name: p.Name, Size: p.Release.Size, Release: p.Release}}, nil
}
func (s stubArrDownloadSource) Pin(_ context.Context, _ string, _ []arrdownload.File) error {
	return nil
}
func (s stubArrDownloadSource) Open(_ context.Context, _ core.Release) (core.MediaSource, error) {
	return nil, core.ErrNotAvailable
}

func TestPrepareLocalFilePlaysSTRMPlainAndArrDownload(t *testing.T) {
	// The fake CDN is reachable only through the test guard's dialer.
	t.Setenv("NO_PROXY", "cdn.example")
	ctx := context.Background()
	db := store.OpenTest(t)

	// Fake CDN for plain HTTP .strm link.
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", "bytes 0-0/104857600")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte{0x1a})
	}))
	defer cdn.Close()

	const publicIP = "203.0.113.10"
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "cdn.example" {
				return []netip.Addr{netip.MustParseAddr(publicIP)}, nil
			}
			return nil, fmt.Errorf("unexpected host %q", host)
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if host != publicIP {
				return nil, fmt.Errorf("blocked dial %q", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, cdn.Listener.Addr().String())
		},
	}
	deb := debrid.NewService(config.Debrid{}, debrid.Options{
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		DirectGuard: guard,
	})
	stubSrc := &stubFetchSources{payload: []byte("GRABBED-NZB-BYTES")}
	completedDir := t.TempDir()
	arrGrab := core.Release{ID: "grab-exact", GUID: "usenet-99", Name: "Film.2020.2160p.mkv", Protocol: core.ProtocolUsenet, Size: 2048}
	arrRow := config.ArrIntegration{
		ID: "radarr-1", Kind: "radarr", Name: "Radarr",
		URL: "http://radarr.test", APIKey: "k",
		Mode: "full",
		DownloadClient: config.ArrDownloadClient{
			EtherURL:      "http://ether.test:32400",
			CompletedPath: completedDir,
		},
	}
	arrSvc := &arrdownload.Service{
		DB:     db,
		Source: stubArrDownloadSource{release: arrGrab},
		Lookup: func(id string) (config.ArrIntegration, bool) {
			return arrRow, id == arrRow.ID
		},
	}

	a := &App{
		db:           db,
		debrid:       deb,
		arrDownloads: arrSvc,
		sources:      debrid.NewIndexer(stubSrc, deb),
	}
	svc := a.localMediaService()
	dir := t.TempDir()

	// 1. Plain HTTP .strm file.
	plainContent := "http://cdn.example/movie.mkv\n"
	if err := os.WriteFile(filepath.Join(dir, "Plain.strm"), []byte(plainContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. Loopback SSRF .strm file must still be blocked by media URL policy.
	ssrfContent := "http://127.0.0.1:8080/secret.mkv\n"
	if err := os.WriteFile(filepath.Join(dir, "Loopback.strm"), []byte(ssrfContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. Arr download-client .strm file minted by arrdownload.Service.Add.
	if _, err := arrSvc.Secret(ctx, arrRow.ID); err != nil {
		t.Fatalf("arrdownload.Secret failed: %v", err)
	}
	conn, ok := arrSvc.Connection(ctx, arrRow.ID)
	if !ok {
		t.Fatal("arrdownload.Connection returned false")
	}
	job, err := arrSvc.Add(ctx, conn, arrdownload.Grab{Protocol: core.ProtocolUsenet, Category: "movies", Name: arrGrab.Name})
	if err != nil {
		t.Fatalf("arrdownload.Add failed: %v", err)
	}
	strmPath := filepath.Join(completedDir, arrRow.ID, job.ID, job.Name, arrGrab.Name+".strm")
	arrContent, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("read minted .strm: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ArrDownload.strm"), arrContent, 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	addAndMatch := func(rel string, size int64, tmdb int64, idx uint64) core.Release {
		t.Helper()
		if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
			Op: localmedia.OpAdded, Entry: localmedia.Entry{
				RelPath: rel, Size: size, Kind: localmedia.KindStrm,
				Key: localmedia.FileKey{Volume: 1, Index: idx},
			},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
			RelPath: rel, Kind: "movie", Confidence: 0.95, Source: "nfo",
			Candidates: []localmedia.Candidate{{TMDB: tmdb, Kind: "movie"}},
		}}); err != nil {
			t.Fatal(err)
		}
		rels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: tmdb}, "movie"), -1, 0)
		if err != nil || len(rels) != 1 {
			t.Fatalf("LocalReleases(%s) = %+v, %v", rel, rels, err)
		}
		return rels[0]
	}

	plainRel := addAndMatch("Plain.strm", int64(len(plainContent)), 603, 1)
	if !plainRel.GrantedLocalFile() || plainRel.Size != 0 {
		t.Fatalf("plain .strm release invalid: %+v", plainRel)
	}
	payload, err := a.prepareLocalFile(ctx, plainRel)
	if err != nil {
		t.Fatalf("prepareLocalFile(Plain.strm) failed: %v", err)
	}
	if !debrid.IsPayload(payload) {
		t.Fatalf("unexpected plain .strm payload: %q", string(payload))
	}
	// Restricted viewer without library 7 cannot prepare the .strm file.
	restrictedCtx := core.WithCatalogViewer(ctx, &core.User{ID: 5, AllowedLibraries: []core.LibraryID{99}})
	if _, err := a.prepareLocalFile(restrictedCtx, plainRel); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("restricted viewer prepared .strm: %v", err)
	}

	ssrfRel := addAndMatch("Loopback.strm", int64(len(ssrfContent)), 604, 2)
	if _, err := a.prepareLocalFile(ctx, ssrfRel); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("loopback .strm was not blocked: %v", err)
	}

	arrRel := addAndMatch("ArrDownload.strm", int64(len(arrContent)), 605, 3)
	gotArr, err := a.prepareLocalFile(ctx, arrRel)
	if err != nil {
		t.Fatalf("prepareLocalFile(ArrDownload.strm) failed: %v", err)
	}
	if string(gotArr) != "GRABBED-NZB-BYTES" || stubSrc.fetched.ID != arrGrab.ID {
		t.Fatalf("arr download .strm resolved wrong payload: %q fetched=%+v", string(gotArr), stubSrc.fetched)
	}
}

func TestExpandLocalAllowedLibrariesCatalogueVsPresented(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	libSvc, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, libraries: libSvc}
	svc := a.localMediaService()
	if svc == nil {
		t.Fatal("localMediaService returned nil")
	}

	moviesLib, err := libSvc.CreateLocalFolders(ctx, "Movies on disk", core.Presentations{}, libraries.WithoutClientPresentations())
	if err != nil {
		t.Fatal(err)
	}
	showsLib, err := libSvc.CreateLocalFolders(ctx, "Shows on disk", core.Presentations{}, libraries.WithoutClientPresentations())
	if err != nil {
		t.Fatal(err)
	}
	presentedLib, err := libSvc.CreateLocalFolders(ctx, "Private Rips", core.Presentations{
		Plex: &core.PlexPresentation{Base: "movie"},
	})
	if err != nil {
		t.Fatal(err)
	}

	addRootAndFiles := func(libID core.LibraryID, files []string, proposals []localmedia.Proposal) map[string]core.Release {
		dir := t.TempDir()
		var changes []localmedia.Change
		for i, name := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("video-data"), 0o600); err != nil {
				t.Fatal(err)
			}
			changes = append(changes, localmedia.Change{
				Op: localmedia.OpAdded,
				Entry: localmedia.Entry{
					RelPath: name, Size: 10, Kind: localmedia.KindVideo,
					Key: localmedia.FileKey{Volume: 1, Index: uint64(i + 1)},
				},
			})
		}
		root, err := svc.CreateRoot(ctx, libID, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyChanges(ctx, root.ID, changes); err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyProposals(ctx, root.ID, proposals); err != nil {
			t.Fatal(err)
		}
		stored, err := svc.ListFilesInDir(ctx, root.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]core.Release, len(stored))
		for _, f := range stored {
			f, err := svc.GetFile(ctx, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			guid := f.ReleaseGUID()
			out[f.RelPath] = core.Release{
				ID: localmedia.ReleaseIDFor(guid), GUID: guid, Name: f.RelPath, Protocol: "direct", Size: f.Size,
			}
		}
		return out
	}

	moviesRels := addRootAndFiles(moviesLib.ID, []string{"movie.mkv", "personal.mkv"}, []localmedia.Proposal{
		{RelPath: "movie.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}}},
		{RelPath: "personal.mkv", Kind: "personal", Source: "parse+search"},
	})
	showsRels := addRootAndFiles(showsLib.ID, []string{"ep.mkv"}, []localmedia.Proposal{
		{RelPath: "ep.mkv", Kind: "episode", Confidence: 0.95, Source: "nfo", Season: 1, Episodes: []int{1}, Candidates: []localmedia.Candidate{{TMDB: 1396, Kind: "episode"}}},
	})
	presentedRels := addRootAndFiles(presentedLib.ID, []string{"private.mkv"}, []localmedia.Proposal{
		{RelPath: "private.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 604, Kind: "movie"}}},
	})

	movieViewer := core.WithCatalogViewer(ctx, &core.User{ID: 10, AllowedLibraries: []core.LibraryID{core.LibraryMovies}})
	showViewer := core.WithCatalogViewer(ctx, &core.User{ID: 11, AllowedLibraries: []core.LibraryID{core.LibraryShows}})

	if payload, err := a.prepareLocalFile(movieViewer, moviesRels["movie.mkv"]); err != nil || !adapters.IsLocalPayload(payload) {
		t.Fatalf("movieViewer prepareLocalFile(movie) = %q, %v", string(payload), err)
	}
	if _, err := a.prepareLocalFile(movieViewer, showsRels["ep.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("movieViewer prepareLocalFile(episode) = %v, want ErrSourceUnavailable", err)
	}
	if _, err := a.prepareLocalFile(movieViewer, moviesRels["personal.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("movieViewer prepareLocalFile(personal) = %v, want ErrSourceUnavailable", err)
	}
	if _, err := a.prepareLocalFile(movieViewer, presentedRels["private.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("movieViewer prepareLocalFile(presented local lib) = %v, want ErrSourceUnavailable", err)
	}

	if payload, err := a.prepareLocalFile(showViewer, showsRels["ep.mkv"]); err != nil || !adapters.IsLocalPayload(payload) {
		t.Fatalf("showViewer prepareLocalFile(episode) = %q, %v", string(payload), err)
	}
	if _, err := a.prepareLocalFile(showViewer, moviesRels["movie.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("showViewer prepareLocalFile(movie) = %v, want ErrSourceUnavailable", err)
	}

	// Hidden unpresented local-folders library must never expand.
	hiddenLocalLib, err := libSvc.CreateLocalFolders(ctx, "Hidden disk", core.Presentations{}, libraries.WithoutClientPresentations())
	if err != nil {
		t.Fatal(err)
	}
	if err := libSvc.SetHidden(ctx, hiddenLocalLib.ID, true); err != nil {
		t.Fatal(err)
	}
	hiddenLocalRels := addRootAndFiles(hiddenLocalLib.ID, []string{"secret.mkv"}, []localmedia.Proposal{
		{RelPath: "secret.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 605, Kind: "movie"}}},
	})
	if _, err := a.prepareLocalFile(movieViewer, hiddenLocalRels["secret.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("movieViewer prepareLocalFile(hidden local lib) = %v, want ErrSourceUnavailable", err)
	}

	// A viewer with only a collection-backed movie library gets unpresented movie files, not episodes or personal items.
	colLib, err := libSvc.CreateCollection(ctx, "Kids Movies", 42, core.TypeMovie, core.Presentations{
		Plex: &core.PlexPresentation{Base: "movie"},
	})
	if err != nil {
		t.Fatal(err)
	}
	colViewer := core.WithCatalogViewer(ctx, &core.User{ID: 12, AllowedLibraries: []core.LibraryID{colLib.ID}})
	if payload, err := a.prepareLocalFile(colViewer, moviesRels["movie.mkv"]); err != nil || !adapters.IsLocalPayload(payload) {
		t.Fatalf("collection movie viewer prepareLocalFile(movie) = %q, %v", string(payload), err)
	}
	if _, err := a.prepareLocalFile(colViewer, showsRels["ep.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("collection movie viewer prepareLocalFile(episode) = %v, want ErrSourceUnavailable", err)
	}
	if _, err := a.prepareLocalFile(colViewer, moviesRels["personal.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("collection movie viewer prepareLocalFile(personal) = %v, want ErrSourceUnavailable", err)
	}

	// Hiding the built-in Movies library revokes expansion even if the viewer's allow-list still carries LibraryMovies.
	if err := libSvc.SetHidden(ctx, core.LibraryMovies, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.prepareLocalFile(movieViewer, moviesRels["movie.mkv"]); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("movieViewer after hiding builtin Movies = %v, want ErrSourceUnavailable", err)
	}
}
