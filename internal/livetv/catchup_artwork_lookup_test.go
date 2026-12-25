package livetv

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// A page of shows asks for a poster of each. Finding a show reads its own
// newest airing, not the archive, whether it is always on or was on once.
func TestCatchUpShowLookupReadsOnlyItsShow(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s, ch, h := catchUpWatchFixture(t, now) // News at -5h and -3h
	insertCatchUpProgramme(t, s, ch, "Rare", now.Add(-45*time.Hour), 30*time.Minute)
	for i := range 1500 {
		title := fmt.Sprintf("Filler %d", i)
		if i%3 == 0 {
			title = "Always On"
		}
		insertCatchUpProgramme(t, s, ch, title, now.Add(-time.Hour-time.Duration(i)*105*time.Second), 90*time.Second)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	for title, start := range map[string]time.Time{"Rare": now.Add(-45 * time.Hour), "News": now.Add(-3 * time.Hour), "Always On": now.Add(-time.Hour)} {
		for _, kind := range []frontend.MediaType{frontend.TypeShow, frontend.TypeSeason} {
			id := frontend.CatchUpGroupID(kind, title)
			ctx, stats := store.WithQueryStats(t.Context())
			item, err := h.CatchUpItem(ctx, owner, id)
			if err != nil || item.ID != id || item.Type != kind || !item.Programme.Start.Equal(start) {
				t.Fatalf("%s %s: %+v, %v", title, kind, item, err)
			}
			// The page shows the same airing: its artwork is the one asked for.
			byGUID, err := h.CatchUpItem(t.Context(), owner, frontend.CatchUpGUID(item))
			if err != nil || byGUID.Programme.ID != item.Programme.ID {
				t.Fatalf("%s %s by its GUID: %+v, %v", title, kind, byGUID, err)
			}
			if stats.Rows() > 90 {
				t.Errorf("%s %s read %d rows in %d queries of an archive with 1,500 airings", title, kind, stats.Rows(), stats.Queries())
			}
		}
	}
	for name, viewer := range map[string]*core.User{"a viewer without the channel": {ID: 2}} {
		if _, err := h.CatchUpItem(t.Context(), viewer, frontend.CatchUpGroupID(frontend.TypeShow, "News")); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s got the show: %v", name, err)
		}
	}
	if _, err := h.CatchUpItem(t.Context(), owner, frontend.CatchUpGroupID(frontend.TypeShow, "Never Aired")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a show that never aired: %v", err)
	}
}
