package plex

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

const midfilmBytes = 1_000_000

// breakingSource is a copy whose articles are missing from 60% on.
type breakingSource struct{ *issue94Source }

func (s breakingSource) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > midfilmBytes*6/10 {
		return 0, core.ErrArticleMissing
	}
	return s.issue94Source.ReadAt(p, off)
}

type breakingEngine struct{ issue94Engine }

func (breakingEngine) Open(_ context.Context, id string, _ []byte) (core.MediaSource, error) {
	source := &issue94Source{bytes.NewReader(bytes.Repeat([]byte("x"), midfilmBytes)), id}
	if id == "first" {
		return breakingSource{source}, nil
	}
	return source, nil
}

// Plex for Android TV plays the original file and hears French. The copy
// breaks far ahead of the picture, and the app starts again without naming a
// position or a track.
func TestPlexGoesOnAtPictureInSameLanguageAfterCopyBreaks(t *testing.T) {
	french, english := []string{"fra", "eng"}, []string{"eng", "fra"}
	for _, c := range []struct {
		name        string
		picked      string
		mde         bool // the app decides by itself whether it plays the file
		first, then []string
		during      string // picked while the first copy plays
		want        int
	}{
		{"picked French", "fra", false, french, english, "", 2},
		{"picked French by hand, app decides", "fra", true, english, english, "", 2},
		// Nothing is picked: the viewer's own language is, over the file's first track.
		{"viewer's own English", "", true, french, french, "", 2},
		{"changed to English while it plays", "fra", true, english, english, "eng", 1},
		{"changed to French while it plays", "", true, french, french, "fra", 1},
		{"back to automatic while it plays", "fra", true, english, english, "automatic", 1},
		{"picked in another version while it plays", "", true, french, french, "other version", 2},
	} {
		t.Run(c.name, func(t *testing.T) { goesOnInLanguage(t, c.picked, c.mde, c.first, c.then, c.during, c.want) })
	}
}

// goesOnInLanguage plays a copy whose tracks are first and goes on in one whose
// tracks are second.
func goesOnInLanguage(t *testing.T, picked string, mde bool, firstCopy, secondCopy []string, during string, want int) {
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "test", "", nil
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 1080}}
	cfg.Cache.DisableSpeculation = true
	cfg.Cache.DetailWarmup = "off"
	first := mobileSlotRelease("first", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-AAA", 9)
	second := mobileSlotRelease("second", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-BBB", 8)
	rs := resolver.New(&issue94Indexer{[]core.Release{first, second}}, nil, nil, cfg, resolver.Options{})
	defer rs.Close()
	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		d.DisableEnrichment = true
	})
	defer f.srv.Close()
	tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
	const duration = 100 * time.Minute
	mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: breakingEngine{}, Transcoder: tr,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
			languages := firstCopy
			if source.ReleaseID() == "second" {
				languages = secondCopy
			}
			return &core.MediaInfo{Container: "mkv", Duration: duration, Size: midfilmBytes, BitrateKbps: 5000, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "high", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: languages[0], Default: true},
				{Index: 2, Type: "audio", Codec: "eac3", Channels: 6, Language: languages[1]},
			}}, nil
		},
	}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	f.srv.setPlayback(mgr)
	f.srv.setTranscoder(tr)
	f.srv.setVariants(plezySlotVariants{rs, mgr})
	server := httptest.NewServer(f.srv)
	defer server.Close()

	path := "/library/metadata/" + fightClub.Key.String()
	request := func(method, target string, header ...string) (int, []byte, error) {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+target, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, h := 0, append([]string{"X-Plex-Token", ownerToken, "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android",
			"X-Plex-Version", "10.22.0", "X-Plex-Device", "SHIELD Android TV", "X-Plex-Client-Identifier", "tv",
			"X-Plex-Session-Identifier", "tv-playback",
			"X-Plex-Client-Profile-Extra", "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=h264&audioCodec=eac3,aac)+add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mpegts&videoCodec=h264&audioCodec=aac,eac3)+add-settings(DirectPlayStreamSelection=true)"}, header...); i+1 < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body bytes.Buffer
		_, err = body.ReadFrom(res.Body)
		return res.StatusCode, body.Bytes(), err
	}
	query := url.Values{"path": {path}, "mediaIndex": {"0"}, "partIndex": {"0"}, "session": {"tv-1"}, "protocol": {"hls"},
		"directPlay": {"1"}, "directStream": {"1"}}
	decide := func() string {
		t.Helper()
		code, body, _ := request(http.MethodGet, "/video/:/transcode/universal/decision?"+query.Encode())
		if code != http.StatusOK {
			t.Fatalf("decision HTTP %d\n%s", code, body)
		}
		return string(body)
	}
	decide()
	type part struct {
		ID      int64  `xml:"id,attr"`
		Key     string `xml:"key,attr"`
		Streams []struct {
			ID       int64  `xml:"id,attr"`
			Language string `xml:"languageCode,attr"`
		} `xml:"Stream"`
	}
	detail := func() part {
		t.Helper()
		code, body, _ := request(http.MethodGet, path)
		var page struct {
			Parts []part `xml:"Video>Media>Part"`
		}
		if err := xml.Unmarshal(body, &page); err != nil || code != http.StatusOK || len(page.Parts) == 0 {
			t.Fatalf("detail HTTP %d, %v\n%s", code, err, body)
		}
		return page.Parts[0]
	}
	file := detail()
	for _, stream := range file.Streams {
		if picked != "" && stream.Language == picked {
			query.Set("audioStreamID", fmt.Sprint(stream.ID))
		}
	}
	if mde {
		query.Set("hasMDE", "1")
		query.Set("protocol", "http")
	}
	if started, ok := mgr.SessionFor(ownerUser.ID, "tv", fightClub.Key); ok {
		mgr.Stop(started.ID)
	}
	query.Set("session", "tv-2")
	if answer := decide(); !strings.Contains(answer, `directPlayDecisionCode="1000"`) && !strings.Contains(answer, `mdeDecisionCode="1000"`) {
		t.Fatalf("the original file does not play:\n%s", answer)
	}
	file = detail()
	ps, ok := mgr.SessionFor(ownerUser.ID, "tv", fightClub.Key)
	if !ok || ps.Resolution.Release.ID != "first" {
		t.Fatalf("plays %+v", ps)
	}
	const picture = 20 * time.Minute
	if code, body, _ := request(http.MethodGet, file.Key, "Range", "bytes=0-99999"); code != http.StatusPartialContent || len(body) != 100_000 {
		t.Fatalf("file HTTP %d with %d bytes", code, len(body))
	}
	if code, body, _ := request(http.MethodGet, fmt.Sprintf("/:/timeline?ratingKey=%s&key=%s&state=playing&time=%d&duration=%d", fightClub.Key, url.QueryEscape(path), picture.Milliseconds(), duration.Milliseconds())); code != http.StatusOK {
		t.Fatalf("timeline HTTP %d %s", code, body)
	}
	switch during {
	case "":
	case "other version":
		f.srv.noteDirectAudio(&Request{User: &ownerUser, ClientID: "tv"}, fightClub.Key, &frontend.StreamBinding{
			Key: fightClub.Key, Info: core.StreamInfo{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "deu"}})
	default:
		id := int64(-1)
		for _, stream := range file.Streams {
			if stream.Language == during {
				id = stream.ID
			}
		}
		if code, body, _ := request(http.MethodPut, fmt.Sprintf("/library/parts/%d?audioStreamID=%d", file.ID, id)); code != http.StatusOK {
			t.Fatalf("pick HTTP %d %s", code, body)
		}
	}
	if _, body, err := request(http.MethodGet, file.Key, "Range", "bytes=100000-"); err == nil || len(body) < midfilmBytes*4/10 {
		t.Fatalf("the copy did not break: %s: %d bytes, %v\n%s", file.Key, len(body), err, body[:min(len(body), 600)])
	}
	ps, _ = mgr.SessionFor(ownerUser.ID, "tv", fightClub.Key)
	if ps == nil || ps.Resolution.Release.ID != "second" {
		t.Fatalf("no replacement: %+v", ps)
	}

	query.Del("audioStreamID")
	decide()
	start := func() {
		t.Helper()
		code, body, err := request(http.MethodGet, "/video/:/transcode/universal/start.m3u8?"+query.Encode())
		if code != http.StatusOK || err != nil && !errors.Is(err, http.ErrBodyReadAfterClose) {
			t.Fatalf("start HTTP %d, %v\n%s", code, err, body)
		}
	}
	start()
	tr.mu.Lock()
	if len(tr.sessions) != 1 {
		t.Fatalf("%d encoders", len(tr.sessions))
	}
	for _, encoder := range tr.sessions {
		at := encoder.req.StartOffset + encoder.req.FirstSegmentAt
		if at < picture || at > picture+time.Minute {
			t.Errorf("goes on at %s, the picture was at %s", at, picture)
		}
		if encoder.req.Decision.AudioStream != want {
			t.Errorf("goes on with audio track %d, want %d", encoder.req.Decision.AudioStream, want)
		}
	}
	tr.mu.Unlock()

	// The viewer can still pick the other track once the restart plays, which
	// the session broker notes.
	mgr.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: want})
	other := 3 - want
	for _, stream := range detail().Streams {
		if stream.Language == secondCopy[other-1] {
			query.Set("audioStreamID", fmt.Sprint(stream.ID))
		}
	}
	query.Set("session", "tv-3")
	decide()
	start()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if encoder := tr.sessions["tv-3"]; encoder == nil || encoder.req.Decision.AudioStream != other {
		t.Errorf("picked track %d, plays %+v", other, encoder)
	}
}
