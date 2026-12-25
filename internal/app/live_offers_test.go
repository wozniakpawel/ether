package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLiveOffersAreReadBackPerAppAndViewer(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	offers := liveOffers{(&App{db: db}).personalHomeDisk()}
	for _, body := range []string{"first", "second"} {
		if err := offers.SaveLiveOffer(t.Context(), "plex", 7, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for _, viewers := range [][]int64{{7}, {7, 8}} {
		got, err := offers.LoadLiveOffers(t.Context(), "plex", viewers)
		if err != nil || len(got) != 1 || string(got[7]) != "second" {
			t.Fatalf("%v in plex: %v, %v", viewers, got, err)
		}
		if got, err := offers.LoadLiveOffers(t.Context(), "emby", viewers); err != nil || len(got) != 0 {
			t.Fatalf("%v in emby: %v, %v", viewers, got, err)
		}
	}
}
