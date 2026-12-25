package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// An update from the last release gives recordings their genres before anything
// else, while the server still rests for its first clients: until then a viewer
// with a blocked genre sees no recording.
func TestUpdateSettlesRecordingsFirst(t *testing.T) {
	db := openAsServer(t, releaseDatabase(t, "v0.4.1"))
	defer db.Close()
	if err := store.FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	store.RestOnlineUpgrade(t.Context(), db)
	before := store.OnlineUpgrade(t.Context(), db)
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan struct{})
	go func() { defer close(served); store.ServeOnlineWork(ctx, db, nil) }()
	for done := false; !done; time.Sleep(time.Millisecond) {
		var err error
		if done, err = store.Applied(t.Context(), db, "livetv_dvr_recording_genres", 1); err != nil {
			t.Fatal(err)
		}
	}
	after := store.OnlineUpgrade(t.Context(), db)
	stop()
	<-served
	if before.Steps < 10 || after.Done > before.Done+3 {
		t.Errorf("%d of %d steps were done when the recordings had their turn", after.Done, after.Steps)
	}
}
