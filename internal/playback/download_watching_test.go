package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A download can run for hours. Nobody watches it, so what its viewer opens
// meanwhile is prepared as always, and so is everybody else's.
func TestDownloadIsNobodyWatching(t *testing.T) {
	for _, download := range []bool{true, false} {
		h := newHarness(t, []*fakeRelease{mkv("film", 8<<20, time.Minute), mkv("other", 8<<20, time.Minute)}, []string{"film"})
		caps := defaultCaps("phone/download/1")
		caps.Download = download
		if _, err := h.m.Prepare(t.Context(), owner, movieKey, caps); err != nil {
			t.Fatal(err)
		}
		if h.m.isBackgroundBusy() == download {
			t.Errorf("download %v: the checks in the background stop: %v", download, !download)
		}
		if got := h.m.Prewarm(t.Context(), owner, movie2, defaultCaps("phone"), core.PrewarmOptions{Reason: core.PrewarmDetail}); got != download {
			t.Errorf("download %v: the page is prepared: %v", download, got)
		}
		settleWarm(t, h, identity{userID: owner.ID, clientID: "phone", key: movie2, surface: h.m.playbackSurface(string(defaultCaps("phone").Protocol))})
	}
}
