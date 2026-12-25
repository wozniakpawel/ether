package plex

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// deadIndexer answers for some copies with an error, or not until the caller
// gives up.
type deadIndexer struct {
	*issue94Indexer
	dead  map[string]error
	hangs map[string]bool
}

var errCopyGone = errors.New("the indexer no longer has it")

func (i *deadIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if i.hangs[r.ID] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := i.dead[r.ID]; err != nil {
		return nil, err
	}
	return i.issue94Indexer.FetchNZB(ctx, r)
}

// listedCopies offers the single copies of a title beside its rows, as the
// server does.
type listedCopies struct {
	testEditions
	rs *resolver.Service
}

func (v listedCopies) ReleaseChoices(ctx context.Context, req core.ResolveRequest, live bool) ([]core.ReleaseVariant, error) {
	return v.rs.ReleaseChoices(ctx, req, live)
}

func (v listedCopies) CheckReleaseChoice(ctx context.Context, req core.ResolveRequest, release core.Release, actual core.MediaInfo) error {
	return v.rs.CheckReleaseChoice(ctx, req, release, actual)
}

func (v listedCopies) LookupReleaseChoice(_ context.Context, key core.RatingKey, id string) (core.Release, bool) {
	release, item, ok := v.rs.LookupReleaseMeta(id)
	return release, ok && item == key
}

// Somebody picks 1080p from the list and that copy is gone. Another copy of
// 1080p plays, else the next lower resolution, and Auto's 4K only as the last.
// Auto itself plays as ever.
func TestPlexPlaysThePickedResolutionFromAnotherCopy(t *testing.T) {
	wait := copyInsteadWait
	copyInsteadWait = 200 * time.Millisecond
	defer func() { copyInsteadWait = wait }()
	uhd := mobileSlotRelease("uhd", "Fjord.Harbor.1999.2160p.WEB-DL.H.265.DDP5.1-AAA", 20)
	gone := mobileSlotRelease("gone", "Fjord.Harbor.1999.1080p.BluRay.H.264.DDP5.1-BBB", 12)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-CCC", 6)
	sd := mobileSlotRelease("sd", "Fjord.Harbor.1999.720p.WEB-DL.H.264.DDP5.1-DDD", 3)
	for _, tc := range []struct {
		name, pick, plays string
		releases          []core.Release
		dead              map[string]error
		hangs             map[string]bool
	}{
		{"another copy of 1080p", "gone", "hd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, nil},
		{"720p when no 1080p opens", "gone", "sd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone, "hd": errCopyGone}, nil},
		{"720p when there is no other 1080p", "gone", "sd", []core.Release{uhd, gone, sd}, map[string]error{"gone": errCopyGone}, nil},
		{"Auto when nothing lower is there", "gone", "uhd", []core.Release{uhd, gone}, map[string]error{"gone": errCopyGone}, nil},
		{"Auto when the others are refused", "gone", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone, "hd": core.ErrDownloadLimit, "sd": core.ErrDownloadLimit}, nil},
		{"Auto when the others hang", "gone", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, map[string]bool{"hd": true, "sd": true}},
		{"the picked copy when it opens", "gone", "gone", []core.Release{uhd, gone, hd, sd}, nil, nil},
		{"Auto stays Auto", "", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			cfg.Cache.DisableSpeculation = true
			cfg.Cache.DetailWarmup = "off"
			rs := resolver.New(&deadIndexer{&issue94Indexer{tc.releases}, tc.dead, tc.hangs}, nil, nil, cfg, resolver.Options{})
			defer rs.Close()
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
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
			f.srv.setVariants(listedCopies{testEditions{src: plezySlotVariants{rs, mgr}}, rs})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			key := fightClub.Key
			path := "/library/metadata/" + key.String()
			headers := []string{"X-Plex-Product", "Plex Web", "X-Plex-Client-Identifier", "viewer-app", "X-Plex-Platform", "Chrome"}
			// A search has run, so the list holds the single copies.
			title, err := f.catalog.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if done := rs.RefillSearchCache(title); done != nil {
				<-done
			}
			rec := f.get(t, path+"?checkFiles=1&includeStreams=1", headers...)
			var body struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("detail HTTP %d: %v", rec.Code, err)
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "viewer-app", key: key}
			index := 0
			var listed []string
			for i, v := range f.srv.playIDs.pinned(ik, false, f.srv.now()).variants {
				listed = append(listed, v.ID)
				if tc.pick != "" && v.ID == releaseChoicePrefix+tc.pick {
					index = i
				}
			}
			if tc.pick != "" && index == 0 {
				t.Fatalf("the copy is not listed: %q in %+v", listed, body.Media)
			}
			q := url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"}, "session": {"pick"},
				"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
			rec = f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
			ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
			if rec.Code != http.StatusOK || !ok || strings.Contains(rec.Body.String(), fmt.Sprintf(`generalDecisionCode="%d"`, codeGeneralError)) {
				t.Fatalf("nothing plays: HTTP %d %s", rec.Code, rec.Body.String())
			}
			if got := ps.Resolution.Release.ID; got != tc.plays {
				t.Errorf("plays %s, want %s", got, tc.plays)
			}
			if live := mgr.Sessions(); len(live) != 1 {
				t.Errorf("%d sessions are open", len(live))
			}
		})
	}
}
