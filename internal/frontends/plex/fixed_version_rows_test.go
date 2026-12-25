package plex

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type countingIndexer struct {
	*issue94Indexer
	searches, downloads atomic.Int64
}

func (i *countingIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	return i.issue94Indexer.Search(ctx, req)
}

func (i *countingIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	i.downloads.Add(1)
	return i.issue94Indexer.FetchNZB(ctx, r)
}

// A film nobody searched yet lists the profile's resolutions in every Plex
// app (#1913). Listing them costs nothing, an app that asks about each of
// them while Auto starts costs nothing either, and a viewer who picks one
// gets that resolution, also while Auto still hangs.
func TestPlexListsAndPlaysUnsearchedResolutions(t *testing.T) {
	for _, pick := range []string{pickLater, "after Back", "in a new playback session while Auto hangs", "later in the same playback session while Auto hangs"} {
		for _, onePer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, one version per resolution %v", pick, onePer), func(t *testing.T) { listAndPlayUnsearchedResolutions(t, pick, onePer) })
		}
	}
}

// The page has stood open for so long that Ether no longer knows which list the
// app holds, as after a restart. The app names the row by its place alone.
const pickLater = "an hour after the page was read"

func listAndPlayUnsearchedResolutions(t *testing.T, pick string, onePer bool) {
	uhd := mobileSlotRelease("uhd", "Fjord.Harbor.1999.2160p.WEB-DL.H.265.DDP5.1-AAA", 20)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-BBB", 9)
	sd := mobileSlotRelease("sd", "Fjord.Harbor.1999.720p.WEB-DL.H.264.DDP5.1-CCC", 3)
	for _, client := range []struct {
		name    string
		headers []string
	}{
		{"Plex for Android (Mobile)", []string{"X-Plex-Platform", "Android", "X-Plex-Platform-Version", "16", "X-Plex-Device", "SM-X230", "X-Plex-Model", "gta11pwifi"}},
		{"Plex for Android (TV)", []string{"X-Plex-Platform", "Android", "X-Plex-Platform-Version", "11", "X-Plex-Device", "SHIELD Android TV"}},
		{"Plex Web", []string{"X-Plex-Platform", "Chrome"}},
		{"Plex for iOS", []string{"X-Plex-Platform", "iOS"}},
		{"Plex for Apple TV", []string{"X-Plex-Platform", "tvOS"}},
	} {
		t.Run(client.name, func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "hd1080", "", nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd1080", MaxHeight: 1080}}
			cfg.Resolver.SameQualityAlternatives = 2
			cfg.Resolver.AlternativesPerResolution = true
			want := "[1080 720]"
			if onePer {
				cfg.Resolver.SameQualityAlternatives, cfg.Resolver.AlternativesPerResolution, cfg.Resolver.OneVersionPerResolution = 0, false, true
				want = "[1080 720 480]"
			}
			cfg.Resolver.OfferHigherVersions = false
			cfg.Cache.DisableSpeculation = true
			cfg.Cache.DetailWarmup = "off"
			indexer := &countingIndexer{issue94Indexer: &issue94Indexer{[]core.Release{uhd, hd, sd}}}
			rs := resolver.New(indexer, nil, nil, cfg, resolver.Options{})
			defer rs.Close()
			var later atomic.Int64
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				setDepsNow(d, func() time.Time { return fixedNow.Add(time.Duration(later.Load())) })
				d.DisableEnrichment = true
			})
			defer f.srv.Close()
			tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
			mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
					return mobileSlotProbe(source.ReleaseID()), nil
				},
			}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			f.srv.setPlayback(mgr)
			f.srv.setTranscoder(tr)
			f.srv.setVariants(plezySlotVariants{rs, mgr})

			key := fightClub.Key
			path := "/library/metadata/" + key.String()
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "viewer-app", key: key}
			headers := append([]string{"X-Plex-Product", client.name, "X-Plex-Client-Identifier", "viewer-app", "X-Plex-Session-Identifier", "viewer-playback"}, client.headers...)
			rec := f.get(t, path+"?checkFiles=1&includeStreams=1", headers...)
			var body struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("detail HTTP %d: %v\n%s", rec.Code, err, rec.Body.String())
			}
			issued := f.srv.playIDs.pinned(ik, false, f.srv.now()).variants
			var heights []int
			for i, v := range issued {
				if i == 0 {
					continue
				}
				heights = append(heights, v.Release.Info.Height)
				m := body.Media[i]
				kbps, _ := strconv.Atoi(m.Bitrate)
				if !placeholderSlot(v) || len(m.Part) != 1 || m.Part[0].Key == "" || m.VideoCodec != "" || m.Width != 0 || m.Height != 0 || strings.Contains(client.name, "Android") && kbps <= 0 {
					t.Fatalf("Media[%d] is not a plain resolution row: %+v", i, m)
				}
			}
			if fmt.Sprint(heights) != want || len(body.Media) != len(heights)+1 {
				t.Fatalf("%d Media with resolutions %v, want Auto and %s:\n%s", len(body.Media), heights, want, rec.Body.String())
			}
			if indexer.searches.Load() != 0 || indexer.downloads.Load() != 0 {
				t.Fatalf("opening the page searched %d times and fetched %d NZBs", indexer.searches.Load(), indexer.downloads.Load())
			}

			decide := func(index int, session string) (played bool) {
				t.Helper()
				q := url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"},
					"mediaID": {fmt.Sprint(body.Media[index].ID)}, "session": {session},
					"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
				if pick == pickLater {
					q.Del("mediaID")
				} else if index > 0 {
					q.Set("key", body.Media[index].Part[0].Key)
				}
				rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
				return rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), `generalDecisionCode="`+strconv.Itoa(codeGeneralError)+`"`)
			}
			if pick == pickLater {
				later.Store(int64(time.Hour))
				if _, issued := f.srv.playIDs.releases(ik, f.srv.now()); issued {
					t.Fatal("the list is still known")
				}
				if !decide(2, "pick") {
					t.Fatal("the picked 720p version did not play")
				}
				if ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key); !ok || ps.Resolution.Release.ID != "sd" {
					t.Fatalf("picked 720p, played %+v", ps)
				}
				return
			}
			if !decide(0, "start") {
				t.Fatal("Auto did not start")
			}
			auto, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
			if !ok || auto.Resolution.Release.ID != "hd" {
				t.Fatalf("Auto = %+v", auto)
			}
			searches, downloads := indexer.searches.Load(), indexer.downloads.Load()
			for i := 1; i < len(issued); i++ {
				if decide(i, "start") {
					t.Fatalf("the question about Media[%d] started it beside Auto", i)
				}
			}
			if indexer.searches.Load() != searches || indexer.downloads.Load() != downloads {
				t.Fatalf("asking about each row searched %d times and fetched %d NZBs", indexer.searches.Load()-searches, indexer.downloads.Load()-downloads)
			}
			if _, playID := f.srv.playIDs.admitted(ik); playID != auto.ID {
				t.Fatalf("asking about each row replaced the starting Auto: %q", playID)
			}
			if ps, ok := mgr.Session(auto.ID); !ok || ps.Liveness == core.SessionLivenessStopped {
				t.Fatal("asking about each row ended the starting Auto")
			}

			// The viewer picks 720p.
			switch pick {
			case "after Back":
				f.srv.endVersionFlow(t.Context(), ik)
				mgr.Stop(auto.ID)
			case "in a new playback session while Auto hangs":
				headers[slices.Index(headers, "viewer-playback")] = "viewer-playback-2"
			default:
				later.Store(int64(startQuestionsTime))
			}
			if !decide(2, "pick") {
				t.Fatal("the picked 720p version did not play")
			}
			ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
			if !ok || ps.Resolution.Release.ID != "sd" {
				t.Fatalf("picked 720p, played %+v", ps)
			}
			// It takes the place of the hanging Auto.
			if live := mgr.Sessions(); len(live) != 1 || live[0].ID != ps.ID {
				t.Fatalf("%d sessions after the pick: %+v", len(live), live)
			}
		})
	}
}
