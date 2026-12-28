package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// streamSource stands in for a debrid stream read through the playback
// lease: it records every ranged read.
type streamSource struct {
	mu    sync.Mutex
	data  []byte
	reads [][2]int64 // offset, length
	hang  bool
	delay time.Duration
}

func newStreamSource(size int) *streamSource {
	data := make([]byte, size)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	return &streamSource{data: data}
}

func (s *streamSource) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	s.mu.Lock()
	s.reads = append(s.reads, [2]int64{off, int64(len(p))})
	hang, delay := s.hang, s.delay
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *streamSource) readLog() [][2]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reads)
}

func (s *streamSource) automatic(fps float64) *AutomaticSource {
	return &AutomaticSource{Revision: "rev-1", Size: int64(len(s.data)), FPS: fps, ReadAt: s.ReadAt}
}

// polishFake answers like Napisy24 (public title search and download)
// and NapiProjekt, with hand-made fixtures shaped like the answers
// documented by open-source clients.
type polishFake struct {
	mu      sync.Mutex
	asked   []string
	listing string            // webapi.php body
	n24Zips map[string][]byte // napisId -> zip
	napi    map[string][]byte // md5 -> subtitle
	stall   time.Duration
}

func (f *polishFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stall
	f.mu.Unlock()
	if stall > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(stall):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
		f.asked = append(f.asked, "unexpected "+r.Method+" "+r.URL.Path)
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	switch r.URL.Path {
	case napisy24SearchPath:
		f.asked = append(f.asked, "n24-search "+r.URL.RawQuery)
		if f.listing == "" {
			_, _ = io.WriteString(w, napisy24NoResults)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, f.listing)
	case napisy24DownloadPath:
		f.asked = append(f.asked, "n24-download "+q.Get("napisId")+" "+q.Get("typ"))
		if z, ok := f.n24Zips[q.Get("napisId")]; ok {
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(z)
			return
		}
		http.NotFound(w, r)
	case napiprojektPath:
		if q.Get("nick") != "" || q.Get("pass") != "" {
			f.asked = append(f.asked, "unexpected NapiProjekt credentials")
			http.NotFound(w, r)
			return
		}
		f.asked = append(f.asked, "napi "+q.Get("f"))
		if body, ok := f.napi[q.Get("f")]; ok {
			_, _ = w.Write(body)
			return
		}
		_, _ = io.WriteString(w, napiNotFound)
	default:
		f.asked = append(f.asked, "unexpected "+r.URL.Path)
		http.NotFound(w, r)
	}
}

func (f *polishFake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

type polishProviders struct{ napisy24, napiprojekt bool }

func polishService(t *testing.T, f *polishFake, on polishProviders) *Service {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return New(Options{
		Napisy24:       config.Napisy24{Enabled: on.napisy24},
		NapiProjekt:    config.NapiProjekt{Enabled: on.napiprojekt},
		CacheDir:       t.TempDir(),
		Napisy24URL:    srv.URL,
		NapiProjektURL: srv.URL,
		HTTPClient:     srv.Client(),
	})
}

const polishRelease = "Film.2026.1080p.WEB-DL.DDP5.1.H.264-GRP"

var polishTitle = &core.Title{Key: core.MovieKey(1368337), Type: core.TypeMovie, Title: "Film", Year: 2026, IDs: core.IDs{IMDB: "tt1234567"}}

func polishPlayback(langs ...string) AutomaticPlayback {
	return AutomaticPlayback{Title: polishTitle, Viewer: 5, Playing: true, Languages: langs, Preferences: Preferences{Mode: "always", Style: "normal"}, Release: polishRelease}
}

func runPolishAutomatic(t *testing.T, ctx context.Context, svc *Service, p AutomaticPlayback, src *AutomaticSource) (core.StreamInfo, error) {
	t.Helper()
	var attached core.StreamInfo
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			attached = st
			return nil
		},
		Source: src,
	}
	err := svc.RunAutomatic(ctx, NewAutomaticBudget(store.OpenTest(t)), target)
	return attached, err
}

func readSRT(t *testing.T, svc *Service, st core.StreamInfo) string {
	t.Helper()
	rc, _, err := svc.OpenFormat(st.ExternalURL, "srt")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	raw, _ := io.ReadAll(rc)
	return string(raw)
}

func TestAutomaticNapiProjektHashIsOneReadAndCached(t *testing.T) {
	stream := newStreamSource(12 << 20)
	napi, _ := NapiHash(bytes.NewReader(stream.data), int64(len(stream.data)))
	// Untimed MicroDVD: the probed frame rate of the played file times it.
	f := &polishFake{napi: map[string][]byte{napi: []byte("{25}{50}Tekst z NapiProjektu\r\n")}}
	svc := polishService(t, f, polishProviders{napiprojekt: true})
	ctx := context.Background()

	st, err := runPolishAutomatic(t, ctx, svc, polishPlayback("pl"), stream.automatic(25))
	if err != nil || st.Language != "pl" {
		t.Fatalf("attached %+v, %v", st, err)
	}
	if got := stream.readLog(); !slices.Equal(got, [][2]int64{{0, napiHashBytes}}) {
		t.Fatalf("reads %v, want one 10 MiB read from the start", got)
	}
	if got := f.requests(); !slices.Equal(got, []string{"napi " + napi}) {
		t.Fatalf("requests %v", got)
	}
	if srt := readSRT(t, svc, st); !strings.Contains(srt, "00:00:01,000 --> 00:00:02,000") || !strings.Contains(srt, "Tekst z NapiProjektu") {
		t.Fatalf("subtitle not timed by the probed 25 fps:\n%s", srt)
	}
	for _, key := range []string{polishRelease, "rev-1"} {
		if svc.lookupNapiHash(polishTitle, key) != napi {
			t.Fatalf("napi hash not cached under %q", key)
		}
	}
	// A later lookup of the same file uses the cached hash and kept answer.
	sctx := withAutomaticSource(ctx, stream.automatic(25))
	if c, err := svc.searchNapiProjekt(sctx, polishTitle, "pl", polishRelease); err != nil || len(c) != 1 {
		t.Fatalf("search again: %+v %v", c, err)
	}
	if len(stream.readLog()) != 1 || len(f.requests()) != 1 {
		t.Fatalf("hash recomputed or asked again: %v %v", stream.readLog(), f.requests())
	}
}

func TestAutomaticNapiHashSharedByConcurrentViewers(t *testing.T) {
	stream := newStreamSource(11 << 20)
	stream.delay = 50 * time.Millisecond
	svc := polishService(t, &polishFake{}, polishProviders{napiprojekt: true})
	ctx := withAutomaticSource(context.Background(), stream.automatic(0))
	var wg sync.WaitGroup
	hashes := make([]string, 4)
	for i := range hashes {
		wg.Go(func() { hashes[i] = svc.automaticNapiHash(ctx, polishTitle, polishRelease) })
	}
	wg.Wait()
	if hashes[0] == "" || slices.ContainsFunc(hashes, func(h string) bool { return h != hashes[0] }) {
		t.Fatalf("hashes %v", hashes)
	}
	if n := len(stream.readLog()); n != 1 {
		t.Fatalf("%d reads of the first 10 MiB for one file", n)
	}
}

func TestAutomaticPolishProvidersIdleUnlessPolishWanted(t *testing.T) {
	stream := newStreamSource(12 << 20)
	f := &polishFake{}
	svc := polishService(t, f, polishProviders{napisy24: true, napiprojekt: true})
	ctx := context.Background()
	for _, p := range []AutomaticPlayback{
		polishPlayback("de"),
		polishPlayback("en", "fr"),
		func() AutomaticPlayback { p := polishPlayback("pl"); p.Manual = true; return p }(),
		func() AutomaticPlayback { p := polishPlayback("pl"); p.Preferences.Mode = "off"; return p }(),
	} {
		if st, err := runPolishAutomatic(t, ctx, svc, p, stream.automatic(23.976)); err != nil || st.ExternalURL != "" {
			t.Fatalf("%v: attached %+v %v", p.Languages, st, err)
		}
	}
	if reads, asked := stream.readLog(), f.requests(); len(reads) != 0 || len(asked) != 0 {
		t.Fatalf("no Polish wanted, yet read %v and asked %v", reads, asked)
	}
}

func TestAutomaticHashFailuresAndTimeoutsDoNotHoldTheLookup(t *testing.T) {
	oldNapi := automaticNapiHashTimeout
	automaticNapiHashTimeout = 50 * time.Millisecond
	t.Cleanup(func() { automaticNapiHashTimeout = oldNapi })

	// A stalled stream: no hash, but the title search still answers.
	stream := newStreamSource(12 << 20)
	stream.hang = true
	f := &polishFake{
		listing: n24Listing(n24Entry{id: "501", release: polishRelease, time: "02:00:00", fps: "23.976"}),
		n24Zips: map[string][]byte{"501": zipFiles(t, [2]string{"a.srt", "1\r\n00:00:01,000 --> 00:00:02,000\r\nZ wyszukiwania\r\n"})},
	}
	svc := polishService(t, f, polishProviders{napisy24: true, napiprojekt: true})
	start := time.Now()
	st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(23.976))
	if err != nil || st.Language != "pl" {
		t.Fatalf("attached %+v %v", st, err)
	}
	// The stream never answers. Whoever waits for it is far beyond this on any machine.
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("a stalled stream held the lookup for %v", took)
	}
	if svc.lookupNapiHash(polishTitle, polishRelease) != "" {
		t.Fatal("a failed read was cached as a hash")
	}
	if got := f.requests(); !slices.Equal(got, []string{"n24-search imdb=tt1234567", "n24-download 501 sr"}) {
		t.Fatalf("requests %v", got)
	}

	// A stalled site: the caller's deadline ends the lookup.
	f2 := &polishFake{stall: 5 * time.Minute}
	svc2 := polishService(t, f2, polishProviders{napisy24: true, napiprojekt: true})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start = time.Now()
	if st, _ := runPolishAutomatic(t, ctx, svc2, polishPlayback("pl"), newStreamSource(12<<20).automatic(23.976)); st.ExternalURL != "" {
		t.Fatalf("attached %+v from a stalled site", st)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("a stalled site held the lookup for %v", took)
	}
}

type n24Entry struct{ id, release, time, fps, cd, imdb, year, season, episode string }

// n24Listing builds a webapi.php answer: an XML declaration, then
// root-less <subtitle> elements, as the live service sends.
func n24Listing(entries ...n24Entry) string {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n\n")
	for _, e := range entries {
		cd, imdb, year := e.cd, e.imdb, e.year
		if cd == "" {
			cd = "1"
		}
		if imdb == "" {
			imdb = "tt1234567"
		}
		if year == "" {
			year = "2026"
		}
		fmt.Fprintf(&b, "<subtitle>\n\t\t<id>%s</id>\n\t\t<title>Film</title>\n\t\t<altTitle>Film</altTitle>\n\t\t<imdb>%s</imdb>\n\t\t<year>%s</year>\n\t\t<release>%s</release>\n\t\t<language>pl</language>\n\t\t<cd>%s</cd>\n\t\t<time>%s|||</time>\n\t\t<size>4818091825|||</size>\n\t\t<fps>%s</fps>\n\t\t<resolution>1920x1080</resolution>\n\t\t<author>Tłumacz<br></author>\n\t\t<rating>6.0000</rating>\n", e.id, imdb, year, e.release, cd, e.time, e.fps)
		if e.season != "" {
			fmt.Fprintf(&b, "\t\t<season>%s</season>\n\t\t<episode>%s</episode>\n", e.season, e.episode)
		}
		b.WriteString("</subtitle>\n\n")
	}
	return b.String()
}

// Running times never widen the pick: another release qualifies by its edition
// labels alone, as for every provider.
func TestNapisy24TitleSearchFollowsTheEditionRule(t *testing.T) {
	stream := newStreamSource(3 << 20)
	f := &polishFake{
		listing: n24Listing(
			n24Entry{id: "601", release: "Film.2026.EXTENDED.1080p.BluRay.x264-LONG", time: "02:00:00", fps: "23.976"},
			n24Entry{id: "602", release: "Film.2026.IMAX.1080p.WEB-DL-GRP", time: "02:00:00", fps: "23.976"},
			n24Entry{id: "603", release: "Film.2026.DVDRip.2CD-OLD", time: "00:58:00|01:02:00||", fps: "25.000", cd: "2"},
		),
	}
	svc := polishService(t, f, polishProviders{napisy24: true})
	if st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(23.976)); err != nil || st.ExternalURL != "" {
		t.Fatalf("attached another cut: %+v %v", st, err)
	}

	// A plain release at another frame rate is taken as listed, and its stated
	// rate reaches the existing timing correction.
	var cues strings.Builder
	for i := range 3 {
		fmt.Fprintf(&cues, "%d\r\n00:00:%d0,000 --> 00:00:%d2,000\r\nPAL\r\n\r\n", i+1, i+1, i+1)
	}
	f = &polishFake{
		listing: n24Listing(n24Entry{id: "604", release: "Film.2026.DVDRip.XviD-OLD", time: "01:55:05", fps: "25.000"}),
		n24Zips: map[string][]byte{"604": zipFiles(t, [2]string{"Napisy24.pl.url", "[InternetShortcut]"}, [2]string{"b.srt", cues.String()})},
	}
	svc = polishService(t, f, polishProviders{napisy24: true})
	st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(23.976))
	if err != nil || st.Language != "pl" {
		t.Fatalf("attached %+v %v", st, err)
	}
	srt := readSRT(t, svc, st)
	if !strings.Contains(srt, "00:00:10,000 --> 00:00:12,000") {
		t.Fatalf("download retimed:\n%s", srt)
	}
	raw, err := os.ReadFile(filepath.Join(svc.dir, cacheID(polishTitle, "pl", providerKeyFileID("napisy24:id:604"))+".json"))
	var meta sidecarMeta
	if err != nil || json.Unmarshal(raw, &meta) != nil {
		t.Fatalf("metadata %s %v", raw, err)
	}
	parsed, _ := ParseCues(srt)
	access := ReleaseAccess{Release: polishRelease, Info: &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", FrameRate: 23.976}}}}
	if fit, ok := FitFrameRateHeuristic(meta, parsed, access); !ok || fit.Rate < 1.04 {
		t.Fatalf("no frame-rate correction: %+v %v (meta %+v)", fit, ok, meta)
	}
}

func TestAutomaticNapisy24UsesOnlyPublicTitleSearch(t *testing.T) {
	stream := newStreamSource(3 << 20)
	f := &polishFake{
		listing: n24Listing(n24Entry{id: "701", release: polishRelease, time: "02:00:10", fps: "24"}),
		n24Zips: map[string][]byte{"701": zipFiles(t, [2]string{"a.sub", "{240}{288}Zażółć\r\n"})},
	}
	svc := polishService(t, f, polishProviders{napisy24: true})
	if svc.SearchNeedsHash() {
		t.Fatal("Napisy24 title search requested a movie hash")
	}
	st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(24))
	if err != nil || st.Language != "pl" {
		t.Fatalf("attached %+v %v", st, err)
	}
	if srt := readSRT(t, svc, st); !strings.Contains(srt, "00:00:10,000 --> 00:00:12,000") || !strings.Contains(srt, "Zażółć") {
		t.Fatalf("converted subtitle: %s", srt)
	}
	if got := stream.readLog(); len(got) != 0 {
		t.Fatalf("title-only search read media ranges: %v", got)
	}
	want := []string{"n24-search imdb=tt1234567", "n24-download 701 sr"}
	if got := f.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

func TestAutomaticPolishProvidersOffByDefault(t *testing.T) {
	stream := newStreamSource(3 << 20)
	f := &polishFake{}
	svc := polishService(t, f, polishProviders{})
	st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(24))
	if err != nil || st.ExternalURL != "" {
		t.Fatalf("attached %+v %v", st, err)
	}
	if reads, requests := stream.readLog(), f.requests(); len(reads) != 0 || len(requests) != 0 {
		t.Fatalf("disabled providers read %v and requested %v", reads, requests)
	}
}

func TestNapisy24ListingParsing(t *testing.T) {
	body := n24Listing(
		n24Entry{id: "1", release: "A.2026.1080p.WEB-DL-X; A.2026.720p.WEB-DL-X", time: "02:16:17", fps: "23,976"},
		n24Entry{id: "2", release: "B", time: "01:00:00|01:00:00||", fps: "25", cd: "2"},
		n24Entry{id: "3", release: "C", time: "02:00:00", fps: "25", imdb: "tt7654321"},
		n24Entry{id: "x", release: "D", time: "02:00:00", fps: "25"},
	)
	listings, err := parseNapisy24Listings([]byte(body))
	if err != nil || len(listings) != 4 {
		t.Fatalf("%d listings, %v", len(listings), err)
	}
	q, _ := napisy24TitleQuery(polishTitle)
	cands := napisy24ListingCandidates(polishTitle, q, listings)
	if len(cands) != 1 {
		t.Fatalf("candidates %+v", cands)
	}
	c := cands[0]
	if c.Release != "A.2026.1080p.WEB-DL-X" || !slices.Equal(c.Releases, []string{"A.2026.1080p.WEB-DL-X", "A.2026.720p.WEB-DL-X"}) || c.FPS != 23.976 ||
		c.Uploader != "Tłumacz" || c.HashMatch || c.providerKey != "napisy24:id:1" {
		t.Fatalf("candidate %+v", c)
	}
	if l, err := parseNapisy24Listings([]byte(napisy24NoResults)); err != nil || l != nil {
		t.Fatalf("no results: %v %v", l, err)
	}
	if _, err := parseNapisy24Listings([]byte("<html><body>Just a moment...</body></html>")); err == nil {
		t.Fatal("an HTML page parsed as a listing")
	}
}

func TestNapisy24TitleQueries(t *testing.T) {
	// Napisy24 files an episode under its own IMDb id; the show's id finds
	// nothing, so an episode known only by the show's id searches by name.
	episode := &core.Title{Key: core.MovieKey(9), Type: core.TypeEpisode, ShowTitle: "Serial", IDs: core.IDs{IMDB: "tt0000123"}, ShowIDs: core.IDs{IMDB: "tt0000100"}, Season: 2, Episode: 5}
	byTitle := &core.Title{Key: core.MovieKey(9), Type: core.TypeEpisode, ShowTitle: "Serial", ShowIDs: core.IDs{IMDB: "tt0000100"}, Season: 2, Episode: 5}
	showIDOnly := &core.Title{Key: core.MovieKey(9), Type: core.TypeEpisode, ShowTitle: "Serial", IDs: core.IDs{IMDB: "tt0000100"}, ShowIDs: core.IDs{IMDB: "tt0000100"}, Season: 2, Episode: 5}
	movieNoID := &core.Title{Key: core.MovieKey(9), Type: core.TypeMovie, Title: "Film", Year: 2020}
	for _, tc := range []struct {
		title *core.Title
		want  string
	}{
		{polishTitle, "imdb=tt1234567"},
		{episode, "imdb=tt0000123"},
		{byTitle, "title=Serial+2x05"},
		{showIDOnly, "title=Serial+2x05"},
		{movieNoID, "title=Film"},
		{&core.Title{Key: core.MovieKey(9), Type: core.TypeMovie, Title: "Film"}, ""},
	} {
		q, ok := napisy24TitleQuery(tc.title)
		if got := ""; ok {
			got = q.Encode()
			if got != tc.want {
				t.Fatalf("%+v: %q, want %q", tc.title, got, tc.want)
			}
		} else if tc.want != "" {
			t.Fatalf("%+v: no query, want %q", tc.title, tc.want)
		}
	}
	// An episode listing must name the right season and episode.
	listings, _ := parseNapisy24Listings([]byte(n24Listing(
		n24Entry{id: "1", release: "Serial.S02E05.1080p", time: "00:50:00", fps: "25", imdb: "tt0000123", season: "2", episode: "5"},
		n24Entry{id: "2", release: "Serial.S02E06.1080p", time: "00:50:00", fps: "25", imdb: "tt0000123", season: "2", episode: "6"},
		n24Entry{id: "3", release: "Serial.S02.1080p", time: "00:50:00", fps: "25", imdb: "tt0000123"},
	)))
	q, _ := napisy24TitleQuery(episode)
	if c := napisy24ListingCandidates(episode, q, listings); len(c) != 1 || c[0].Release != "Serial.S02E05.1080p" {
		t.Fatalf("episode candidates %+v", c)
	}
	// The live answer for Severance 2x01 (imdb=tt15180436 and title=Severance
	// 2x01 both return it; the show's tt11280740 returns "brak wynikow"),
	// trimmed to two releases.
	live := []byte("\n<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n\n<subtitle>\n\t\t<id>131435</id>\n\t\t<title>Severance 2x01</title>\n\t\t<altTitle>Rozdzielenie</altTitle>\n\t\t\t<season>2</season>\n\t\t\t<episode>1</episode>\n\t\t\t<epTitle>Hello, Ms. Cobel</epTitle>\n\t\t<imdb>tt15180436</imdb>\n\t\t<year>2025</year>\n\t\t<release>1080p.WEB.H264-SuccessfulCrab;1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb</release>\n\t\t<language>pl</language>\n\t\t<cd>1</cd>\n\t\t<time>00:48:53|||</time>\n\t\t<size>162206619|||</size>\n\t\t<fps>23.976</fps>\n\t\t<resolution>1280x534</resolution>\n\t\t<author>Marzena Falkowska</author>\n\t\t<rating>0.0000</rating>\n</subtitle>\n\n")
	severance := &core.Title{Key: core.EpisodeKey(95396, 2, 1), Type: core.TypeEpisode, ShowTitle: "Severance", IDs: core.IDs{IMDB: "tt15180436"}, ShowIDs: core.IDs{IMDB: "tt11280740"}, Season: 2, Episode: 1}
	q, _ = napisy24TitleQuery(severance)
	if q.Encode() != "imdb=tt15180436" {
		t.Fatalf("severance query %q", q.Encode())
	}
	listings, err := parseNapisy24Listings(live)
	if err != nil {
		t.Fatal(err)
	}
	if c := napisy24ListingCandidates(severance, q, listings); len(c) != 1 || c[0].Release != "1080p.WEB.H264-SuccessfulCrab" || len(c[0].Releases) != 2 || c[0].FPS != 23.976 {
		t.Fatalf("severance candidates %+v", c)
	}
	// A title search keeps the year within one.
	listings, _ = parseNapisy24Listings([]byte(n24Listing(
		n24Entry{id: "1", release: "Film.2020", time: "01:30:00", fps: "25", year: "2021"},
		n24Entry{id: "2", release: "Film.1987", time: "01:30:00", fps: "25", year: "1987"},
	)))
	q, _ = napisy24TitleQuery(movieNoID)
	if c := napisy24ListingCandidates(movieNoID, q, listings); len(c) != 1 || c[0].Release != "Film.2020" {
		t.Fatalf("title candidates %+v", c)
	}
}

func TestAutomaticPolishOrderHashThenReleaseThenTitle(t *testing.T) {
	stream := newStreamSource(12 << 20)
	napi, _ := NapiHash(bytes.NewReader(stream.data), int64(len(stream.data)))
	listing := n24Listing(
		n24Entry{id: "701", release: "Film.2026.1080p.BluRay.x264-NEAR", time: "02:00:00", fps: "23.976"},
		n24Entry{id: "702", release: polishRelease, time: "02:00:00", fps: "23.976"},
	)
	zips := map[string][]byte{
		"701": zipFiles(t, [2]string{"a.srt", "1\r\n00:00:01,000 --> 00:00:02,000\r\nNajbliższe wydanie\r\n"}),
		"702": zipFiles(t, [2]string{"b.srt", "1\r\n00:00:01,000 --> 00:00:02,000\r\nTo samo wydanie\r\n"}),
	}
	// Hash match (NapiProjekt) beats Napisy24's listing for this very release.
	f := &polishFake{listing: listing, n24Zips: zips, napi: map[string][]byte{napi: []byte("[10][20]Zgodny skrót\n")}}
	svc := polishService(t, f, polishProviders{napisy24: true, napiprojekt: true})
	st, err := runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(23.976))
	if err != nil || !strings.Contains(readSRT(t, svc, st), "Zgodny skrót") {
		t.Fatalf("hash match not taken: %+v %v", st, err)
	}
	// Without it, the listing for this release beats the nearest one.
	f = &polishFake{listing: listing, n24Zips: zips}
	svc = polishService(t, f, polishProviders{napisy24: true})
	st, err = runPolishAutomatic(t, context.Background(), svc, polishPlayback("pl"), stream.automatic(23.976))
	if err != nil || !strings.Contains(readSRT(t, svc, st), "To samo wydanie") {
		t.Fatalf("release match not taken: %+v %v", st, err)
	}
}

// A file whose start cannot be read is not read again by every play.
func TestFileMatchRemembersAnUnreadableFile(t *testing.T) {
	f := &polishFake{}
	svc := polishService(t, f, polishProviders{napiprojekt: true})
	budget := NewAutomaticBudget(store.OpenTest(t))
	src, reads := newStreamSource(12<<20).automatic(0), 0
	src.ReadAt = func(context.Context, []byte, int64) (int, error) { reads++; return 0, io.ErrUnexpectedEOF }
	for range 3 {
		if track, ok := svc.FileMatchTrack(t.Context(), budget, polishPlayback("pl"), src, "pl"); ok {
			t.Fatalf("track %+v", track)
		}
	}
	if reads != 1 {
		t.Fatalf("read the file %d times", reads)
	}
	// A play that stopped says nothing about the file.
	other := polishPlayback("pl")
	other.Release = "Another.Release"
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		src.ReadAt = func(ctx context.Context, _ []byte, _ int64) (int, error) { reads++; cancel(); return 0, ctx.Err() }
		svc.FileMatchTrack(ctx, budget, other, src, "pl")
	}
	if reads != 3 {
		t.Fatalf("a stopped play was remembered: %d reads", reads)
	}
}

// The owner's provider list decides, also when it changes during the read.
func TestFileMatchFollowsTheProviderList(t *testing.T) {
	list := func(on bool) []config.SubtitleProvider {
		return []config.SubtitleProvider{{ID: "napiprojekt", Kind: config.SubtitleProviderNapiProjekt, Enabled: on}}
	}
	for _, tc := range []struct {
		name              string
		before, meanwhile bool
		change            func(*Service)
		reads             int
	}{
		{"on", true, true, nil, 1},
		{"off", false, false, nil, 0},
		{"switched off during the read", true, false, nil, 1},
		{"settings changed during the read", true, true, func(s *Service) { s.UpdateConfig(config.OpenSubtitles{}) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &polishFake{}
			svc := polishService(t, f, polishProviders{napiprojekt: true})
			svc.UpdateProviders(list(tc.before))
			src, reads := newStreamSource(12<<20).automatic(0), 0
			read := src.ReadAt
			src.ReadAt = func(ctx context.Context, p []byte, off int64) (int, error) {
				reads++
				svc.UpdateProviders(list(tc.meanwhile))
				if tc.change != nil {
					tc.change(svc)
				}
				return read(ctx, p, off)
			}
			svc.FileMatchTrack(t.Context(), NewAutomaticBudget(store.OpenTest(t)), polishPlayback("pl"), src, "pl")
			asked := 0
			if tc.name == "on" {
				asked = 1
			}
			if got := len(f.requests()); reads != tc.reads || got != asked {
				t.Fatalf("read %d times and asked %d times, want %d and %d", reads, got, tc.reads, asked)
			}
		})
	}
}

// A failed read quotes the source's address, which stays out of the log.
func TestUnreadableFileLogHidesTheSource(t *testing.T) {
	var log strings.Builder
	svc := polishService(t, &polishFake{}, polishProviders{napiprojekt: true})
	svc.log = slog.New(slog.NewTextHandler(&log, nil))
	src := newStreamSource(12 << 20).automatic(0)
	src.ReadAt = func(context.Context, []byte, int64) (int, error) {
		return 0, errors.New(`Get "https://host.example/secret-path/film.mkv": refused`)
	}
	svc.FileMatchTrack(t.Context(), NewAutomaticBudget(store.OpenTest(t)), polishPlayback("pl"), src, "pl")
	if text := log.String(); !strings.Contains(text, "hash unavailable") || strings.Contains(text, "host.example") || strings.Contains(text, "secret-path") {
		t.Fatalf("log: %s", text)
	}
}
