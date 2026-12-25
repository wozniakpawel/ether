package plex

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
)

type fakeTrickplay struct {
	bif       []byte
	frame     []byte
	available bool
	ensured   int
	source    core.TrickplaySource
}

func (f *fakeTrickplay) EnsureTrickplay(_ context.Context, src core.TrickplaySource) {
	f.ensured++
	f.source = src
}
func (f *fakeTrickplay) TrickplayAvailable(string) bool { return f.available }
func (f *fakeTrickplay) TrickplayBIF(string) ([]byte, bool) {
	return append([]byte(nil), f.bif...), len(f.bif) > 0
}

func TestTimelineDoesNotStartTrickplayForConsumedPlayback(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	provider := &fakeTrickplay{}
	f.srv.setTrickplay(provider)
	addIndexSession(f, fightClub.Key)
	f.playback.sessions["index-session"].BytesServed = 1000 // consumed source, not just prepared
	rec := f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&time=30000&duration=8340000&state=playing")
	if rec.Code != http.StatusOK || provider.ensured != 0 {
		t.Fatalf("timeline: status=%d Ensure calls=%d", rec.Code, provider.ensured)
	}
}
func (f *fakeTrickplay) TrickplayFrame(string, time.Duration) ([]byte, bool) {
	return append([]byte(nil), f.frame...), len(f.frame) > 0
}
func (f *fakeTrickplay) SetTrickplayFallback(string, []byte) {}

func addIndexSession(f *fixture, key core.RatingKey) {
	f.playback.mu.Lock()
	defer f.playback.mu.Unlock()
	f.playback.sessions["index-session"] = &core.PlaySession{
		ID: "index-session", UserID: ownerUser.ID, ClientID: "client-1", Key: key,
		Resolution: &core.Resolution{Release: core.Release{ID: "release-1"}},
		StartedAt:  fixedNow,
	}
}

type storedTrickplay struct {
	fakeTrickplay
	path string
}

func (f *storedTrickplay) TrickplayEnabled() bool                                 { return true }
func (f *storedTrickplay) RequestTrickplay(context.Context, core.TrickplaySource) {}
func (f *storedTrickplay) StoredTrickplayIndex(core.TrickplaySource) string {
	if _, err := os.Stat(f.path); err != nil {
		return ""
	}
	return f.path
}

func storedIndexFixture(t *testing.T) (f *fixture, path string, stored []byte) {
	t.Helper()
	f = newFixture()
	t.Cleanup(func() { f.srv.Close() })
	var frames []transcode.BIFFrame
	for at := time.Duration(0); at < time.Minute; at += 10 * time.Second {
		frames = append(frames, transcode.BIFFrame{Time: at, JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}})
	}
	stored, err := transcode.MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "index-sd.bif")
	provider := &storedTrickplay{path: path}
	provider.frame = []byte{0xff, 0xd8, 0xff, 0xd9}
	f.srv.setTrickplay(provider)
	addIndexSession(f, fightClub.Key)
	f.playback.sessions["index-session"].Info = core.MediaInfo{Duration: time.Minute}
	return f, path, stored
}

func TestIndexServesStoredPreviewWithEveryFrame(t *testing.T) {
	f, file, stored := storedIndexFixture(t)
	if err := os.WriteFile(file, stored, 0600); err != nil {
		t.Fatal(err)
	}
	path := "/library/parts/" + fightClub.Key.String() + "/indexes/sd"
	if rec := f.get(t, path); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), stored) {
		t.Fatalf("index: status=%d, %d bytes, want the stored %d", rec.Code, rec.Body.Len(), len(stored))
	}
	rec := f.get(t, path+"?interval=30000")
	bif, err := transcode.ParseBIF(rec.Body.Bytes())
	if err != nil || bif.Len() != 2 || bif.Time(1) != 30*time.Second {
		t.Fatalf("30-second index: status=%d err=%v", rec.Code, err)
	}
}

// A client reads an index in pieces, so one playback only ever sees one layout.
func TestIndexKeepsItsLayoutDuringPlayback(t *testing.T) {
	index := "/library/parts/" + fightClub.Key.String() + "/indexes/sd"
	piece := []string{"Range", "bytes=0-79"}
	restart := func(f *fixture) {
		f.playback.mu.Lock()
		defer f.playback.mu.Unlock()
		ps := *f.playback.sessions["index-session"]
		delete(f.playback.sessions, "index-session")
		ps.ID = "index-session-2"
		f.playback.sessions[ps.ID] = &ps
	}
	t.Run("stored index appears", func(t *testing.T) {
		f, file, stored := storedIndexFixture(t)
		first := f.get(t, index, piece...)
		if first.Code != http.StatusPartialContent || bytes.Equal(first.Body.Bytes(), stored[:80]) {
			t.Fatalf("own index: status=%d", first.Code)
		}
		if err := os.WriteFile(file, stored, 0600); err != nil {
			t.Fatal(err)
		}
		if again := f.get(t, index, piece...); !bytes.Equal(again.Body.Bytes(), first.Body.Bytes()) {
			t.Fatal("the layout changed during playback")
		}
		restart(f)
		if next := f.get(t, index, piece...); !bytes.Equal(next.Body.Bytes(), stored[:80]) {
			t.Fatal("the next playback does not use the stored index")
		}
	})
	t.Run("stored index is replaced or removed", func(t *testing.T) {
		f, file, stored := storedIndexFixture(t)
		if err := os.WriteFile(file, stored, 0600); err != nil {
			t.Fatal(err)
		}
		if first := f.get(t, index, piece...); !bytes.Equal(first.Body.Bytes(), stored[:80]) {
			t.Fatalf("stored index: status=%d", first.Code)
		}
		if err := os.WriteFile(file, append(bytes.Clone(stored), 0), 0600); err != nil {
			t.Fatal(err)
		}
		if again := f.get(t, index, piece...); again.Code != http.StatusNotFound {
			t.Fatalf("replaced index: status=%d", again.Code)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if again := f.get(t, index, piece...); again.Code != http.StatusNotFound {
			t.Fatalf("removed index: status=%d", again.Code)
		}
	})
}

func TestIndexRoutesPrecedePartRouteAndServeBIFAndFrame(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	frame := []byte{0xff, 0xd8, 0xff, 0xd9}
	bif, err := transcode.MarshalBIF([]transcode.BIFFrame{
		{Time: 0, JPEG: frame}, {Time: 10 * time.Second, JPEG: frame},
		{Time: 20 * time.Second, JPEG: frame}, {Time: 30 * time.Second, JPEG: frame},
	})
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeTrickplay{bif: bif, frame: frame}
	f.srv.setTrickplay(provider)
	addIndexSession(f, fightClub.Key)

	// This path would otherwise be consumed as /library/parts/{part}/{file}.
	rec := f.get(t, "/library/parts/"+fightClub.Key.String()+"/indexes/sd")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" || !bytes.Equal(rec.Body.Bytes(), provider.bif) {
		t.Fatalf("BIF response: status=%d content-type=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
	}
	variantPart := f.srv.variantIDs.idFor(fightClub.Key, "release-1")
	rec = f.get(t, "/library/parts/"+strconv.FormatInt(variantPart, 10)+"/indexes/sd")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), provider.bif) {
		t.Fatalf("variant BIF response: status=%d body=%q", rec.Code, rec.Body.Bytes())
	}
	rec = f.request(t, http.MethodGet, "/library/parts/"+fightClub.Key.String()+"/indexes/sd", map[string]string{"Range": "bytes=0-2"})
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), provider.bif[:3]) {
		t.Fatalf("BIF range: status=%d body=%q", rec.Code, rec.Body.Bytes())
	}
	rec = f.get(t, "/library/parts/"+fightClub.Key.String()+"/indexes/sd?interval=20000")
	downsampled, err := transcode.ParseBIF(rec.Body.Bytes())
	if rec.Code != http.StatusOK || err != nil || downsampled.Len() != 2 || downsampled.Time(1) != 20*time.Second {
		t.Fatalf("interval response: status=%d BIF=%v err=%v", rec.Code, downsampled, err)
	}
	rec = f.get(t, "/library/parts/"+fightClub.Key.String()+"/indexes/sd/10000")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(rec.Body.Bytes(), frame) {
		t.Fatalf("frame response: status=%d content-type=%q body=%v", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
	}
	if rec = f.get(t, "/library/parts/9999999999999999/indexes/sd"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown part status=%d", rec.Code)
	}
}

func TestPartIndexesAttributeOnlyWhenAvailable(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	provider := &fakeTrickplay{available: false}
	f.srv.setTrickplay(provider)
	addIndexSession(f, fightClub.Key)
	path := "/library/metadata/" + fightClub.Key.String()
	if rec := f.get(t, path); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `indexes="sd"`) {
		t.Fatalf("unexpected indexes attribute: status=%d body=%s", rec.Code, rec.Body.String())
	}
	provider.available = true
	if rec := f.get(t, path); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `indexes="sd"`) {
		t.Fatalf("missing indexes attribute: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

type cancelingTrickplay struct {
	fakeTrickplay
	cancels int
}

func (p *cancelingTrickplay) CancelTrickplay(string) { p.cancels++ }
func TestPlexOnlyTrickplayIdleCancelParity(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(strconv.FormatBool(shared), func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			raw := &cancelingTrickplay{}
			var provider core.TrickplayProvider = raw
			if shared {
				owner := trickplay.New(raw)
				defer owner.Close()
				provider = owner.Borrow()
			}
			f.srv.setTrickplay(provider)
			addIndexSession(f, fightClub.Key)
			playing := f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&time=30000&duration=8340000&state=playing")
			if raw.ensured != 0 {
				t.Fatal("playback started preview generation")
			}
			// A second active source preserves the historical idle decision, even if it
			// has not sent a timeline and therefore has no thumbnail lease yet.
			f.playback.mu.Lock()
			f.playback.sessions["other"] = &core.PlaySession{ID: "other", Key: fightClub.Key, Resolution: &core.Resolution{Release: core.Release{ID: "release-1"}}}
			f.playback.mu.Unlock()
			stopped := f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&time=30000&duration=8340000&state=stopped")
			if raw.cancels != 0 {
				t.Fatal("canceled before idle")
			}
			f.playback.Stop("other")
			f.srv.cancelTrickplayIfIdle(&core.PlaySession{ID: "other", Key: fightClub.Key, Resolution: &core.Resolution{Release: core.Release{ID: "release-1"}}})
			if raw.cancels != 1 {
				t.Fatalf("idle cancels=%d", raw.cancels)
			}
			if playing.Code != 200 || stopped.Code != 200 || !bytes.Equal(playing.Body.Bytes(), stopped.Body.Bytes()) {
				t.Fatalf("timeline bytes changed: %q %q", playing.Body.Bytes(), stopped.Body.Bytes())
			}
		})
	}
}
func TestPlexStopCannotCancelJellyfinOrPrewarmLease(t *testing.T) {
	for _, name := range []string{"jellyfin", "prewarm"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			raw := &cancelingTrickplay{}
			owner := trickplay.New(raw)
			defer owner.Close()
			p := owner.Borrow()
			f.srv.setTrickplay(p)
			addIndexSession(f, fightClub.Key)
			f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&time=30000&state=playing")
			other, err := p.(core.TrickplayLeaser).AcquireTrickplay(context.Background(), core.TrickplaySource{ReleaseID: core.TrickplayCacheKey(f.playback.sessions["index-session"]), InputURL: "prewarm"})
			if err != nil {
				t.Fatal(err)
			}
			f.get(t, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=stopped")
			if raw.cancels != 0 {
				t.Fatal("Plex stop canceled another holder")
			}
			other.Release(true)
			if raw.cancels != 1 {
				t.Fatal("last release failed")
			}
		})
	}
}

func TestSharedTrickplayPlexExactWireParity(t *testing.T) {
	type response struct {
		status  int
		headers http.Header
		body    []byte
	}
	var legacy []response
	for _, shared := range []bool{false, true} {
		f := newFixture()
		raw := &cancelingTrickplay{fakeTrickplay: fakeTrickplay{bif: []byte("identical-bif"), frame: []byte("identical-jpeg"), available: true}}
		if shared {
			owner := trickplay.New(raw)
			defer owner.Close()
			f.srv.setTrickplay(owner.Borrow())
		} else {
			f.srv.setTrickplay(raw)
		}
		addIndexSession(f, fightClub.Key)
		paths := []string{
			"/:/timeline?ratingKey=" + fightClub.Key.String() + "&time=30000&state=playing",
			"/library/parts/" + fightClub.Key.String() + "/indexes/sd",
			"/library/parts/" + fightClub.Key.String() + "/indexes/sd/0",
			"/:/timeline?ratingKey=" + fightClub.Key.String() + "&state=stopped",
		}
		for i, path := range paths {
			rec := f.get(t, path)
			got := response{rec.Code, rec.Header().Clone(), append([]byte(nil), rec.Body.Bytes()...)}
			if !shared {
				legacy = append(legacy, got)
			} else if !reflect.DeepEqual(got, legacy[i]) {
				t.Fatalf("wire changed for %s: legacy=%+v shared=%+v", path, legacy[i], got)
			}
		}
		if raw.cancels != 1 {
			t.Fatalf("idle cancellation changed: shared=%v calls=%d", shared, raw.cancels)
		}
		f.srv.Close()
	}
}

func TestPreviewIndexRangesStayStableWhileFramesArrive(t *testing.T) {
	dur := 90 * time.Second
	cold := newPreviewIndex(dur, time.Minute)
	warm := newPreviewIndex(dur, time.Minute)
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	warm.frames[0], warm.frames[1] = jpeg, jpeg

	if !bytes.Equal(cold.header, warm.header) || cold.size != warm.size {
		t.Fatal("warming changed the published BIF byte offsets")
	}
	data, err := io.ReadAll(warm)
	if err != nil {
		t.Fatal(err)
	}
	index, err := transcode.ParseBIF(data)
	if err != nil || index.Len() != 2 || index.Time(1) != time.Minute || !bytes.HasPrefix(index.Frame(1), jpeg) {
		t.Fatalf("invalid BIF with padded image records: index=%v err=%v", index, err)
	}
}
