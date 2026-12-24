package app

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// This is the composed App/broker/playback/provider flow over checked-in local
// media and HTTP fakes. It proves live track serving, not a physical client's
// discovery or automatic selection of a newly introduced track.
func TestAutomaticSubtitleBrokerFlow(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{})
}

func TestAutomaticSubtitlePlexPlaybackStart(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{})
}

func TestAutomaticTranslationAfterLookupMiss(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{translate: true})
}

func TestAutomaticSubtitleFirstPlaybackInfo(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{firstPlaybackInfo: true})
		})
	}
	t.Run("refresh after timeout", func(t *testing.T) {
		automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{firstPlaybackInfo: true, lateSidecar: true})
	})
	t.Run("translation after playing", func(t *testing.T) {
		automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{firstPlaybackInfo: true, translate: true})
	})
}

func TestVelaOffersProviderSubtitleAfterPlaybackStarts(t *testing.T) {
	for _, transport := range []string{"file", "hls"} {
		t.Run(transport, func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, "vela", automaticSubtitleFixture{lateSidecar: true, velaTransport: transport})
		})
	}
}

type automaticSubtitleFixture struct {
	firstPlaybackInfo bool
	translate         bool
	lateSidecar       bool
	velaTransport     string
	// mounted replaces the broker flow with calls to a mounted frontend.
	// stopProvider takes the provider down and restarts the subtitle service.
	now     func() time.Time // the subtitle service's clock
	mounted func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (searches, downloads int32))
	// onSearch runs before the provider answers a search.
	onSearch func()
	// onSearchLanguage does so for one language.
	onSearchLanguage func(ctx context.Context, language string)
	// answerLimit replaces the longest wait of a play answer. By default an
	// answer does not leave early because the machine is busy.
	answerLimit time.Duration
	// hashable plays a file large enough for NapiProjekt, with readable ranges.
	hashable bool
	// onRead runs before NapiProjekt's read of the opened file.
	onRead func(context.Context) error
	// log receives the app's and the subtitle service's log.
	log io.Writer
}

type subtitleHLSTranscoder struct{ *operabilityTranscoder }

func (t subtitleHLSTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	opts.DirectPlay, opts.DirectStream = false, false
	d := t.operabilityTranscoder.Decide(info, caps, opts)
	// Vela declares fragmented MP4 HLS, while the shared fixture emits MPEG-TS.
	d.Container, d.AudioStream, d.SubtitleStream = "fmp4", 1, -1
	return d
}

// trackDecisionTranscoder plays the tracks it was asked for, as the real one does.
type trackDecisionTranscoder struct{ *operabilityTranscoder }

func (t trackDecisionTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	d := t.operabilityTranscoder.Decide(info, caps, opts)
	d.AudioStream, d.SubtitleStream = opts.AudioStream, opts.SubtitleStream
	return d
}

type subtitlePublicationLog chan struct{}

func (l subtitlePublicationLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "automatic subtitle attached") && !strings.Contains(string(p), "additional_language") {
		select {
		case l <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

// Exercise the mounted Vela watcher, real broker and source, and the provider
// publication path. The fixture encoder counts HLS starts without spawning a process.
func assertVelaLateProviderSubtitle(t *testing.T, ctx context.Context, a *App, encoder *operabilityTranscoder, viewer *core.Viewer, item core.RatingKey, transport string, unblock func(), published <-chan struct{}) {
	t.Helper()
	inst, err := a.frontends.registry.Mount(ctx, "vela")
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "automatic-vela"}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", token, device); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, dst any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Vela-Device-Id", device.ID)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			var failure struct{ Error struct{ Code string } }
			_ = json.Unmarshal(w.Body.Bytes(), &failure)
			t.Fatalf("Vela %s returned HTTP %d (%s)", method, w.Code, failure.Error.Code)
		}
		if dst != nil {
			if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	type path struct{ ID, URL, SourceID, Transport string }
	type plan struct {
		SessionID, SelectedPathID                  string
		SourceGeneration, SeekGeneration, Revision uint64
		SelectedSubtitleTrackID                    *string
		Paths                                      []path
		SubtitleTracks                             []struct{ ID, URL string }
	}
	var before plan
	call(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"late-subtitle","titleId":%q,"positionSeconds":0,"client":{"device":{"id":%q},"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, ids.RatingKeyGUID(item), device.ID), &before)
	if before.SessionID == "" || len(before.Paths) == 0 || before.Paths[0].ID != before.SelectedPathID || before.Paths[0].Transport != transport ||
		before.Paths[0].URL == "" || before.Paths[0].SourceID == "" || before.SelectedSubtitleTrackID != nil {
		t.Fatalf("expected a ready %s plan with a source and no selected subtitle", transport)
	}
	b := a.frontends.broker
	playID := b.PlayIDFor(before.SessionID)
	initialSource, ok := a.playback.Session(playID)
	if !ok || initialSource == nil {
		t.Fatal("no current playback source after start")
	}
	starts := encoder.starts()
	if (transport == "hls" && starts != 1) || (transport == "file" && starts != 0) {
		t.Fatalf("%s startup created %d HLS outputs", transport, starts)
	}
	base := "/vela/v0/sessions/" + before.SessionID
	call(http.MethodPost, base+"/observations", fmt.Sprintf(`{"sequence":1,"state":"playing","positionSeconds":1,"selectedPathId":%q,"sourceGeneration":%d,"seekGeneration":%d}`, before.SelectedPathID, before.SourceGeneration, before.SeekGeneration), nil)
	unblock()
	select {
	case <-published:
	case <-ctx.Done():
		t.Fatal("provider result never attached to the started source", ctx.Err())
	}
	var after struct{ Plan plan }
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		call(http.MethodGet, base, "", &after)
		if len(after.Plan.SubtitleTracks) > len(before.SubtitleTracks) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("mounted Vela watcher never offered the attached subtitle", ctx.Err())
		case <-ticker.C:
		}
	}
	live := after.Plan
	if len(live.SubtitleTracks) != len(before.SubtitleTracks)+1 || live.Revision <= before.Revision || live.SelectedSubtitleTrackID != nil ||
		live.SourceGeneration != before.SourceGeneration || live.SeekGeneration != before.SeekGeneration || live.SelectedPathID != before.SelectedPathID ||
		len(live.Paths) == 0 || live.Paths[0] != before.Paths[0] || b.PlayIDFor(before.SessionID) != playID || encoder.starts() != starts {
		t.Fatalf("late subtitle changed %s selection, source, or output", transport)
	}
	current, ok := a.playback.Session(playID)
	if !ok || frontend.PlaybackSourceRevision(current) != frontend.PlaybackSourceRevision(initialSource) {
		t.Fatal("late subtitle replaced the live source revision")
	}
	track := live.SubtitleTracks[len(before.SubtitleTracks)]
	if track.ID == "" || !strings.HasPrefix(track.URL, "/sessions/media/") {
		t.Fatal("late subtitle did not receive a scoped media URL")
	}
	response := httptest.NewRecorder()
	b.ServeMediaFor("vela", response, httptest.NewRequest(http.MethodGet, track.URL, nil).WithContext(ctx))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Automatische ondertiteling") {
		t.Fatalf("expected provider cues at the offered URL, got HTTP %d", response.Code)
	}
}

func automaticSubtitleBrokerFlow(t *testing.T, protocol core.Protocol, fixture automaticSubtitleFixture) {
	translate := fixture.translate
	if fixture.answerLimit == 0 && !fixture.lateSidecar && fixture.onSearch == nil {
		fixture.answerLimit = time.Minute
	}
	if fixture.answerLimit != 0 {
		limit := frontend.StartupTrackLimit
		frontend.StartupTrackLimit = fixture.answerLimit
		t.Cleanup(func() { frontend.StartupTrackLimit = limit })
	}
	body, err := os.ReadFile("../transcode/testdata/nativeprobe/h264_aac_movtext_faststart.mp4")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Subtitles.TranslateMissing = translate
		c.OpenSubtitles = config.OpenSubtitles{Enabled: true, APIKey: "offline-fixture", AutomaticPreferred: true}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = 0
			c.Quality.Profiles[i].MaxSizeMBPerMin = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	media := &operabilityMedia{tmdb: 999, relID: "automatic-fixture", body: body}
	opts := Options{FixtureMedia: media}
	if fixture.hashable {
		media.body = withFreeBox(body, 2<<20)
		opts.FixtureMedia = rangeMedia{media, fixture.onRead}
	}
	encoder := &operabilityTranscoder{max: 1}
	var transcoder core.Transcoder = encoder
	if fixture.velaTransport == "hls" {
		transcoder = subtitleHLSTranscoder{encoder}
	}
	if fixture.mounted != nil {
		transcoder = trackDecisionTranscoder{encoder}
	}
	var logOutput io.Writer = io.Discard
	var startupWait time.Duration
	published := make(subtitlePublicationLog, 1)
	releaseSearch := make(chan struct{})
	unblockSearch := sync.OnceFunc(func() { close(releaseSearch) })
	var waitForLateSidecar func()
	subtitleLog := io.Discard
	if fixture.log != nil {
		logOutput, subtitleLog = fixture.log, fixture.log
	}
	if fixture.lateSidecar {
		logOutput = published
	} else {
		startupWait = 30 * time.Second
		unblockSearch()
	}
	// Give the shared SQLite image the test's full setup time. Cancelling its
	// first migration forces the next subtest to start it from scratch.
	a, err := New(t.Context(), Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(logOutput, nil)), FixtureMedia: opts.FixtureMedia, FixtureTranscoder: transcoder, fixtureStartupSubtitleWait: startupWait, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var searches, downloads, modelCalls atomic.Int32
	modelStarted := make(chan string, 1)
	modelRelease := make(chan struct{})
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			searches.Add(1)
			if fixture.onSearch != nil {
				fixture.onSearch()
			}
			select {
			case <-releaseSearch:
			case <-r.Context().Done():
				return
			}
			language := r.URL.Query().Get("languages")
			if fixture.onSearchLanguage != nil {
				fixture.onSearchLanguage(r.Context(), language)
			}
			if translate {
				_, _ = io.WriteString(w, `{"data":[]}`)
				return
			}
			fileID := 286
			if language == "de" {
				fileID++
			}
			json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"language": language, "release": "Automatic Fixture.2000.720p.WEB-DL.H264.AAC", "files": []any{map[string]any{"file_id": fileID, "file_name": "fixture.srt"}}}}}})
		case "/download":
			downloads.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"link": provider.URL + "/file", "remaining": 99})
		case "/file":
			io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatische ondertiteling\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	defer unblockSearch()
	a.subtitles = subtitles.New(subtitles.Options{Config: cfg.Read().OpenSubtitles, CacheDir: filepath.Join(dir, "subtitles"), BaseURL: provider.URL, Now: fixture.now, Logger: slog.New(slog.NewTextHandler(subtitleLog, nil))})
	if err = a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "fixture-owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Automatic Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 100, VoteCount: 10000}
	if translate {
		_, err := a.subtitles.StoreText(&title, "en", "English", "1\n00:00:00,250 --> 00:00:01,000\nHello.\n", 68)
		if err != nil {
			t.Fatal(err)
		}
		a.lang = langfeat.New(langfeat.Options{
			Dir: filepath.Join(dir, "translation"), Subtitles: a.subtitles,
			Gates: func() langfeat.Gates { return langfeat.Gates{TextReady: true} },
			Translate: func(ctx context.Context, _, prompt string) (string, error) {
				modelCalls.Add(1)
				modelStarted <- prompt
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-modelRelease:
				}
				return `["Automatische ondertiteling"]`, nil
			},
		})
		defer a.lang.Close()
	}
	if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	rules := trackprefs.Default()
	rules.SubtitleMode = "always"
	rules.SubtitleLanguages = []string{"nl", "de"}
	rules.AudioLanguages = []string{"en"}
	wantSecondary := protocol != "plex" && !translate
	if fixture.velaTransport != "" {
		rules.SubtitleLanguages = []string{"nl"}
	} else if !wantSecondary {
		rules.SubtitleLanguages = []string{"de", "nl"}
		remembered := core.StreamInfo{Type: "subtitle", Language: "nl", Codec: "srt"}
		if err = a.trackprefs.Remember(ctx, viewer.ID, title.Key, "subtitle", &remembered); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
		t.Fatal(err)
	}
	if fixture.velaTransport != "" {
		assertVelaLateProviderSubtitle(t, ctx, a, encoder, viewer, title.Key, fixture.velaTransport, unblockSearch, published)
		return
	}
	if fixture.mounted != nil {
		rules.SubtitleLanguages = []string{"nl"}
		if err = a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
			t.Fatal(err)
		}
		fixture.mounted(ctx, a, viewer, title.Key, func() (int32, int32) {
			provider.Close()
			// Forgets every search result and offer, as a restart does.
			// Replacing a.subtitles would race with an ending play.
			a.subtitles.UpdateConfig(cfg.Read().OpenSubtitles)
			return searches.Load(), downloads.Load()
		})
		return
	}
	b := a.frontends.broker
	device := core.Device{ID: "automatic-device"}
	caps := core.ClientCaps{ClientID: device.ID, Product: "offline", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol}
	ledger := subtitles.NewAutomaticBudget(a.db)
	var session frontend.Session
	if fixture.firstPlaybackInfo {
		if fixture.lateSidecar {
			waitForLateSidecar = func() {
				unblockSearch()
				select {
				case <-published:
				case <-ctx.Done():
					t.Fatal("slow sidecar was never published", ctx.Err())
				}
			}
		}
		session.ID = assertFirstPlaybackInfoSubtitle(ctx, t, b, viewer, device, caps, protocol, title.Key, &searches, &downloads, translate, waitForLateSidecar)
		if !translate {
			return
		}
		if searches.Load() != 1 || downloads.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatalf("startup searches=%d downloads=%d model calls=%d", searches.Load(), downloads.Load(), modelCalls.Load())
		}
	} else {
		plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: protocol, Item: title.Key, Caps: caps, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
		if err != nil {
			t.Fatal(err)
		}
		opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: protocol, PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		path, err := b.StartStream(ctx, access, opened.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Range", "bytes=0-1023")
		response := httptest.NewRecorder()
		b.ServeMedia(response, request)
		if response.Code != http.StatusPartialContent && response.Code != http.StatusOK {
			t.Fatal("media", response.Code, response.Body.String())
		}
		if searches.Load() != 0 || downloads.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatal("prepare/start/input consumed provider")
		}
		session = opened
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if translate {
		waitForAutomaticTranslation(ctx, t, b, access, session.ID, modelStarted, &searches, &downloads)
		close(modelRelease)
	}
	for {
		primary, _ := ledger.Status(ctx, viewer.ID, title.Key, "nl")
		status, _ := ledger.Status(ctx, viewer.ID, title.Key, "de")
		if translate {
			live, liveErr := b.CurrentSubtitleSession(ctx, access, session.ID)
			if liveErr != nil {
				t.Fatal(liveErr)
			}
			source, _ := a.playback.Session(live.SourceID)
			if slices.ContainsFunc(source.Info.Streams, func(st core.StreamInfo) bool {
				return st.Title == langfeat.TranslatedSubtitleLabel && st.Language == "nl"
			}) {
				break
			}
		} else if primary.Status == "attached" && (!wantSecondary || status.Status == "attached") {
			break
		}
		for _, result := range []subtitles.AutomaticStatus{primary, status} {
			switch result.Status {
			case "error", "cancelled":
				t.Fatalf("worker status %+v", result)
			case "no_match":
				if !translate {
					t.Fatalf("worker status %+v", result)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not attach", status, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	live, err := b.CurrentSubtitleSession(ctx, access, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	source, ok := a.playback.Session(live.SourceID)
	if !ok {
		t.Fatal("source absent")
	}
	index := -1
	secondary := false
	for _, st := range source.Info.Streams {
		if st.External && st.Language == "nl" {
			index = st.Index
		}
		if st.External && st.Language == "de" {
			secondary = true
		}
	}
	if index < 0 || secondary != wantSecondary {
		t.Fatalf("preferred subtitles: Dutch index %d, German attached %t (want %t)", index, secondary, wantSecondary)
	}
	if protocol == "plex" {
		// A normal Plex metadata read must expose the downloaded sidecar as selected,
		// using the same server selection state as PUT /library/parts.
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			t.Fatal("Plex frontend not mounted")
		}
		metadata := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
		req.Header.Set("X-Plex-Client-Identifier", device.ID)
		inst.Handler().ServeHTTP(metadata, req)
		var document struct {
			Streams []struct {
				Type     int    `xml:"streamType,attr"`
				Language string `xml:"languageCode,attr"`
				Selected string `xml:"selected,attr"`
				Key      string `xml:"key,attr"`
				Title    string `xml:"title,attr"`
			} `xml:"Video>Media>Part>Stream"`
		}
		if err := xml.Unmarshal(metadata.Body.Bytes(), &document); err != nil {
			t.Fatal(err)
		}
		selected := false
		for _, stream := range document.Streams {
			if stream.Type == 3 && stream.Language == "nld" && stream.Selected == "1" && stream.Key != "" && (!translate || stream.Title == langfeat.TranslatedSubtitleLabel) {
				selected = true
			}
		}
		if metadata.Code != http.StatusOK || !selected {
			t.Fatal("Plex selected sidecar", metadata.Code, metadata.Body.String())
		}
		intent, err := sessions.NewSubtitleIntents(a.db).Snapshot(ctx, viewer.ID, title.Key)
		if err != nil || intent.Manual {
			t.Fatal("automatic selection became manual", intent, err)
		}

	}
	subtitleURL, err := b.SubtitleURL(ctx, access, session.ID, index, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	b.ServeMedia(response, httptest.NewRequest(http.MethodGet, subtitleURL, nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Automatische ondertiteling") {
		t.Fatal("live cues", response.Code, response.Body.String())
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: 2 * time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	wantDownloads := int32(1)
	if wantSecondary {
		wantDownloads++
	}
	wantSearches := wantDownloads
	wantModelCalls := int32(0)
	if translate {
		wantDownloads, wantModelCalls = 0, 1
	}
	if searches.Load() != wantSearches || downloads.Load() != wantDownloads || modelCalls.Load() != wantModelCalls || encoder.starts() != 0 {
		t.Fatal("counts", searches.Load(), downloads.Load(), encoder.starts())
	}
	if protocol == "plex" || fixture.firstPlaybackInfo {
		if err = b.Stop(ctx, access, session.ID); err != nil {
			t.Fatal(err)
		}
		if protocol == "plex" && translate {
			inst, _ := a.frontends.registry.Instance("plex")
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
			req.Header.Set("X-Plex-Client-Identifier", device.ID)
			inst.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), langfeat.TranslatedSubtitleLabel) {
				t.Fatalf("translated subtitle escaped its playback session: %d %s", rec.Code, rec.Body.String())
			}
		}
		return
	}
	// Extend the composed lifecycle matrix with authenticated observed selection.
	intents := sessions.NewSubtitleIntents(a.db)
	before, err := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	off, invalid := -1, 9999
	report := func(a frontend.SessionAccess, index *int) error {
		return b.Report(ctx, a, session.ID, frontend.Timeline{State: "playing", Position: 3 * time.Second, Duration: time.Minute, SubtitleStreamIndex: index})
	}
	if err = report(access, nil); err != nil {
		t.Fatal(err)
	}
	initial := live.Options.SubtitleStream
	if err = report(access, &initial); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("routine echo marked manual", unchanged, before)
	}
	foreign := access
	foreign.Device.ID = "foreign-device"
	if err = report(foreign, &index); err == nil {
		t.Fatal("foreign selection accepted")
	}
	if err = report(access, &invalid); err == nil {
		t.Fatal("invalid selection accepted")
	}
	unchanged, _ = intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("invalid selection wrote intent")
	}
	// A failed durable veto must leave the observation available to retry.
	if _, err = a.db.ExecContext(ctx, `CREATE TRIGGER fixture_reject_intent BEFORE INSERT ON sessions_subtitle_intent BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = report(access, &index); err == nil {
		t.Fatal("DB failure hidden")
	}
	if _, err = a.db.ExecContext(ctx, `DROP TRIGGER fixture_reject_intent`); err != nil {
		t.Fatal(err)
	}
	retry, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if retry.Options.SubtitleStream != live.Options.SubtitleStream || retry.ManualSubtitle {
		t.Fatal("failed observation advanced", retry)
	}
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	selected, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if !selected.Manual || selected.Revision <= before.Revision {
		t.Fatal("changed selection missing durable veto", selected)
	}
	if err = report(access, &off); err != nil {
		t.Fatal(err)
	}
	observed, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if observed.Options.SubtitleStream != -1 || !observed.ManualSubtitle {
		t.Fatal("explicit off lost", observed)
	}
	// The existing command path is already explicit manual intent. Its echo
	// must not become a second intent write. No automatic command exists yet.
	if err = b.Command(ctx, viewer, session.ID, frontend.Command{Kind: frontend.CommandSetSubtitle, StreamIndex: index}); err != nil {
		t.Fatal(err)
	}
	commanded, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	echoed, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if echoed != commanded {
		t.Fatal("manual command echo duplicated intent", commanded, echoed)
	}
	t.Logf("manual_revision=%d source_revision=%s off=observed absent=preserved invalid=denied foreign_device=denied db_retry=preserved command_echo=no_write auto_command=NOT_IMPLEMENTED", echoed.Revision, live.SourceRevision)

	t.Logf("source=%s revision=%s stream=%d provider_searches=%d downloads=%d encoder_starts=%d cues=served selection=NOT_PROVEN", live.SourceID, live.SourceRevision, index, searches.Load(), downloads.Load(), encoder.starts())
	if err = b.Stop(ctx, access, session.ID); err != nil {
		t.Fatal(err)
	}
}

// unhurriedBroker lets a first Play wait for its subtitle search as long as the
// fixture allows. The product answers three seconds after the press, which a
// slow test machine can use up before the search has even begun.
type unhurriedBroker struct{ *sessions.Broker }

func (b unhurriedBroker) StartPreferredSubtitle(ctx context.Context, a frontend.SessionAccess, id, revision string, _ time.Time) bool {
	return b.Broker.StartPreferredSubtitle(ctx, a, id, revision, time.Time{}) // no press, no limit
}

func (b unhurriedBroker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	later := time.Now().Add(time.Hour)
	return b.Broker.PreferredSubtitleAtStart(frontend.WithStartupTrackDeadline(ctx, later, later), a, id, revision)
}

func assertFirstPlaybackInfoSubtitle(ctx context.Context, t *testing.T, b *sessions.Broker, viewer *core.Viewer, device core.Device, caps core.ClientCaps, protocol core.Protocol, item core.RatingKey, searches, downloads *atomic.Int32, wantMiss bool, awaitLateSidecar func()) string {
	t.Helper()
	mount := (mediabrowser.Jellyfin{MachineID: "test"}).Mount
	if protocol == "emby" {
		mount = (mediabrowser.Emby{MachineID: "test"}).Mount
	}
	var broker frontend.Sessions = b
	if awaitLateSidecar == nil {
		broker = unhurriedBroker{b}
	}
	inst, err := mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }},
		Sessions: sessions.BindSurface(broker, protocol),
		Capabilities: frontendtest.Capabilities{BuildFunc: func(context.Context, frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: caps}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	path := "/Items/" + ids.RatingKeyGUID(item) + "/PlaybackInfo"
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", `MediaBrowser Client="offline", DeviceId="`+device.ID+`", Token="test"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		return w
	}
	if w := call(`{"IsPlayback":false}`); w.Code != http.StatusOK || searches.Load() != 0 || downloads.Load() != 0 {
		t.Fatalf("informational PlaybackInfo = %d %s, searches=%d downloads=%d", w.Code, w.Body, searches.Load(), downloads.Load())
	}
	var info struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                                       int
				Language, Type, DeliveryMethod, DeliveryURL string
				IsDefault, IsExternal                       bool
			}
		}
	}
	readPlayback := func() *httptest.ResponseRecorder {
		t.Helper()
		w := call(`{"IsPlayback":true}`)
		info.MediaSources = nil
		info.PlaySessionId = ""
		if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || w.Code != http.StatusOK || len(info.MediaSources) != 1 || info.PlaySessionId == "" {
			t.Fatalf("PlaybackInfo = %d %s (%v)", w.Code, w.Body, err)
		}
		return w
	}
	w := readPlayback()
	if awaitLateSidecar != nil {
		for _, track := range info.MediaSources[0].MediaStreams {
			if track.Type == "Subtitle" && track.IsExternal && track.Language == "nld" {
				t.Fatal("PlaybackInfo returned the sidecar before the provider was released")
			}
		}
		awaitLateSidecar()
		w = readPlayback()
	}
	source := info.MediaSources[0]
	for _, track := range source.MediaStreams {
		if track.Type != "Subtitle" || !track.IsExternal || track.Language != "nld" {
			continue
		}
		if wantMiss {
			t.Fatalf("PlaybackInfo included a preferred subtitle after a lookup miss: %s", w.Body)
		}
		if !track.IsDefault || source.DefaultSubtitleStreamIndex == nil || *source.DefaultSubtitleStreamIndex != track.Index || track.DeliveryMethod != "External" || track.DeliveryURL == "" {
			t.Fatalf("preferred sidecar was not selected and deliverable: %s", w.Body)
		}
		cues := httptest.NewRecorder()
		inst.Handler().ServeHTTP(cues, httptest.NewRequest(http.MethodGet, track.DeliveryURL, nil).WithContext(ctx))
		if cues.Code != http.StatusOK || !strings.Contains(cues.Body.String(), "Automatische ondertiteling") {
			t.Fatalf("first sidecar URL = %d %s", cues.Code, cues.Body)
		}
		// The second language is searched and fetched beside the first.
		if n := downloads.Load(); searches.Load() != 2 || n < 1 || n > 2 {
			t.Fatalf("first list used %d searches and %d downloads", searches.Load(), downloads.Load())
		}
		access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol}
		if err := b.Report(ctx, access, info.PlaySessionId, frontend.Timeline{State: "playing", Position: time.Second, SubtitleStreamIndex: &track.Index}); err != nil {
			t.Fatal(err)
		}
		live, err := b.CurrentSubtitleSession(ctx, access, info.PlaySessionId)
		if err != nil || live.ManualSubtitle {
			t.Fatalf("automatic default echoed as manual: %+v, %v", live, err)
		}
		return info.PlaySessionId
	}
	if !wantMiss {
		t.Fatalf("first PlaybackInfo omitted the preferred sidecar: %s", w.Body)
	}
	return info.PlaySessionId
}

func waitForAutomaticTranslation(ctx context.Context, t *testing.T, b *sessions.Broker, access frontend.SessionAccess, sessionID string, modelStarted <-chan string, searches, downloads *atomic.Int32) {
	t.Helper()
	progress := time.NewTicker(10 * time.Millisecond)
	defer progress.Stop()
	for {
		select {
		case prompt := <-modelStarted:
			if !strings.Contains(prompt, "Translate into nl.") || searches.Load() != 1 || downloads.Load() != 0 {
				t.Fatalf("model called before the preferred language lookup missed: %q", prompt)
			}
			return
		case <-progress.C:
			// If the startup response outpaced the provider miss, the broker
			// admits the translation phase on the next playing report.
			if err := b.Report(ctx, access, sessionID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("model did not start", ctx.Err())
		}
	}
}
