package plex

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

type savedHomes struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func (m *savedHomes) LoadPersonalHome(_ context.Context, protocol string, _ int64, config string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rows[protocol+config], nil
}
func (m *savedHomes) SavePersonalHome(_ context.Context, protocol string, _ int64, config string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[protocol+config] = body
	return nil
}
func (*savedHomes) PersonalHomeViewers(context.Context) ([]core.User, error) { return nil, nil }

// The first question of the Plex app lists a child's guide tabs without the TV
// guide: on a large guide and a slow disk that took 39 seconds. They are the
// tabs of the last use, under the same limits and today's rights.
func TestGuideTabsOfAChildNeedNoGuide(t *testing.T) {
	f, service, ch := liveFixture(t)
	ctx := t.Context()
	f.srv.mutateHost(func(h *frontend.Host) { h.PersonalHomes = &savedHomes{rows: map[string][]byte{}} })
	guides := []livetv.OwnerGroup{{ID: "family", Name: "Family", All: true}}
	if err := service.SaveOwnerGroups(ctx, guides); err != nil {
		t.Fatal(err)
	}
	limited := func(rating string) *frontend.User {
		return &frontend.User{ID: 77, Username: "child", MaxContentRating: rating}
	}
	ask := func(u *frontend.User) (family bool, guideReads int) {
		ctx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		for _, tab := range f.srv.liveGuideFilters(ctx, u) {
			family = family || tab.Identifier == "guide-family"
		}
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "livetv_programmes") || strings.Contains(statement.SQL, "livetv_airings") {
				guideReads += int(statement.Count)
			}
		}
		return family, guideReads
	}
	child := limited("TV-MA")
	for { // the first snapshot is built beside the answer
		if family, _ := ask(child); family {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("the group never got a tab")
		}
	}
	restart := func() {
		f.srv.liveGuideDay.mu.Lock()
		defer f.srv.liveGuideDay.mu.Unlock()
		f.srv.liveGuideDay.entries = nil
	}
	restart()
	if family, reads := ask(child); !family || reads != 0 {
		t.Fatalf("after a restart: tab %v, %d reads of the guide", family, reads)
	}
	// Stricter limits know nothing of the earlier tabs.
	if family, _ := ask(limited("TV-Y")); family {
		t.Fatal("a stricter limit got the tabs of a milder one")
	}
	// A channel that this viewer may no longer have takes its tab with it.
	restart()
	ch.Private = true
	if _, err := service.SaveChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	if family, reads := ask(child); family || reads != 0 {
		t.Fatalf("a private channel: tab %v, %d reads of the guide", family, reads)
	}
	ch.Private = false
	// So does one that the owner rates above the limit.
	for _, tc := range []struct {
		rating string
		tab    bool
	}{{"NC-17", false}, {"PG", true}} {
		ch.Rating = tc.rating
		if _, err := service.SaveChannel(ctx, ch); err != nil {
			t.Fatal(err)
		}
		if family, reads := ask(child); family != tc.tab || reads != 0 {
			t.Fatalf("all channels rated %s: tab %v, %d reads of the guide", tc.rating, family, reads)
		}
	}
	// Or whose group they rate above it.
	ch.Rating = ""
	if _, err := service.SaveChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	for _, rating := range []string{"NC-17", "PG"} {
		guides[0].UnratedRating = rating
		if err := service.SaveOwnerGroups(ctx, guides); err != nil {
			t.Fatal(err)
		}
		if family, _ := ask(child); family != (rating == "PG") {
			t.Fatalf("the group rated %s: tab %v", rating, family)
		}
	}
	guides[0].Hidden = true
	if err := service.SaveOwnerGroups(ctx, guides); err != nil {
		t.Fatal(err)
	}
	if family, _ := ask(child); family {
		t.Fatal("a hidden group keeps its tab")
	}
}
