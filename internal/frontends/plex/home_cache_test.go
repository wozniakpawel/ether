package plex

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// buildCountingRecommender titles its first row with the build number, so a
// response shows which build produced it.
type buildCountingRecommender struct {
	*fakeRecommender
	n atomic.Int64
}

func TestHomeCacheRebuildsAtReleaseBoundary(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 14, 12, 0, 1, 0, time.UTC).Unix())
	release := time.Unix(clock.Load()+5, 0)
	var rec *buildCountingRecommender
	f := newFixture(func(d *testServerDeps) {
		rec = &buildCountingRecommender{fakeRecommender: d.Recommender.(*fakeRecommender)}
		d.Recommender = rec
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{Viewer: "same"}, nil
		}}
		d.Deps.Host.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
		d.Deps.Host.BrowseBoundary = func(_ context.Context, now time.Time) (time.Time, error) {
			if now.Before(release) {
				return release, nil
			}
			return time.Time{}, nil
		}
	})
	defer f.srv.Close()
	check := func(want, builds int64) {
		t.Helper()
		defer homeQuiet(f.srv)
		w := f.get(t, "/hubs/promoted?count=12", "Accept", "application/json", "X-Plex-Token", ownerToken,
			"X-Plex-Client-Identifier", "release-tv", "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS")
		if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, fmt.Sprintf("Trending build %d", want)) || builds != 0 && rec.n.Load() != builds {
			t.Fatalf("status %d, builds %d, want build %d of %d, body %s", w.Code, rec.n.Load(), want, builds, body)
		}
	}
	check(1, 1)
	clock.Store(release.Unix() - 1)
	check(1, 1)
	clock.Store(release.Unix())
	check(1, 0) // the new one is built behind it
	check(2, 2)
	check(2, 2)
}

func (c *buildCountingRecommender) HomeHubs(ctx context.Context, u *core.User, n int) ([]core.Hub, error) {
	hubs := append([]core.Hub(nil), c.fakeRecommender.home...)
	hubs[0].Title = fmt.Sprintf("Trending build %d", c.n.Add(1))
	return hubs, nil
}

// TestHomeCacheRevisionContract pins what may be served from a viewer's
// cached Home: devices with the same effective profile share a cached screen;
// a viewer revision change (watch state, playlists, exclusions) is rebuilt
// on the request; the shared policy epoch only refreshes behind the response
// for an unrestricted viewer, but is rebuilt on the request for a restricted
// one.
func TestHomeCacheRevisionContract(t *testing.T) {
	var mu sync.Mutex
	revs := map[int64]experience.HomeRevision{}
	setRev := func(id int64, fn func(*experience.HomeRevision)) {
		mu.Lock()
		r := revs[id]
		fn(&r)
		revs[id] = r
		mu.Unlock()
	}
	restricted := core.User{ID: 3, PlexID: 3003, Username: "kid", Title: "Kid", MaxContentRating: "NC-17"}
	var rec *buildCountingRecommender
	f := newFixture(func(d *testServerDeps) {
		rec = &buildCountingRecommender{fakeRecommender: d.Recommender.(*fakeRecommender)}
		d.Recommender = rec
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{ownerToken: ownerUser, friendToken: friendUser, "kid-token": restricted}})
		d.HomeCache = &testHomeCache{Revision: func(_ context.Context, u *core.User) (experience.HomeRevision, error) {
			mu.Lock()
			defer mu.Unlock()
			return revs[u.ID], nil
		}}
	})
	defer f.srv.Close()
	home := func(token, client string) string {
		t.Helper()
		r := f.get(t, "/hubs/promoted?count=12", "Accept", "application/json", "X-Plex-Token", token, "X-Plex-Client-Identifier", client, "X-Plex-Device-Name", client, "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS")
		if r.Code != 200 {
			t.Fatalf("status %d", r.Code)
		}
		body := r.Body.String()
		if !strings.Contains(body, "Trending build ") {
			t.Fatalf("no recommender row: %s", body)
		}
		return body
	}
	first := home(ownerToken, "living-room")
	if again := home(ownerToken, "bedroom"); again != first {
		t.Fatal("a second client of the same kind rebuilt the viewer's Home")
	}
	setRev(ownerUser.ID, func(r *experience.HomeRevision) { r.Policy++ })
	if soft := home(ownerToken, "living-room"); soft != first {
		t.Fatal("an unrestricted viewer waited for a rebuild on a shared policy change")
	}
	setRev(ownerUser.ID, func(r *experience.HomeRevision) { r.Viewer = "watched-more" })
	if hard := home(ownerToken, "living-room"); hard == first {
		t.Fatal("a viewer revision change was served from the cache")
	}

	kid := home("kid-token", "kid-tv")
	if home("kid-token", "kid-tv") != kid {
		t.Fatal("an unchanged restricted viewer rebuilt")
	}
	setRev(restricted.ID, func(r *experience.HomeRevision) { r.Policy++ })
	if home("kid-token", "kid-tv") == kid {
		t.Fatal("a restricted viewer was served a screen from before a policy change")
	}
}

func TestHomeStampsDistinguishCatalogueChangesAndPublishedInputs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	fresh := frontend.PageFreshness{Config: 1, Layout: 1, KindSync: 1}
	f.srv.mutateHost(func(host *frontend.Host) {
		host.PageFreshness = func() frontend.PageFreshness { return fresh }
	})
	ctx := context.Background()
	pr := &Request{User: &ownerUser}
	rev := frontend.HomeRevision{Viewer: "first"}
	before, beforeSoft := f.srv.homeStamps(ctx, pr, rev, "hubs/promoted")
	beforeSection, _ := f.srv.homeStamps(ctx, pr, rev, "hubs/sections/1")

	fresh.Catalog++
	after, afterSoft := f.srv.homeStamps(ctx, pr, rev, "hubs/promoted")
	if !before.matches(after, true) || beforeSoft == afterSoft {
		t.Fatal("catalogue changes must refresh the stored Home behind the response")
	}
	afterSection, _ := f.srv.homeStamps(ctx, pr, rev, "hubs/sections/1")
	if beforeSection.matches(afterSection, true) {
		t.Fatal("library Recommended must keep its strict stamp")
	}

	rev.AvailabilityRows = "newly verified title"
	admitted, _ := f.srv.homeStamps(ctx, pr, rev, "hubs/promoted")
	if after.matches(admitted, true) {
		t.Fatal("newly available titles must invalidate the stored Home")
	}
	fresh.EpisodeOrder++
	ordered, _ := f.srv.homeStamps(ctx, pr, rev, "hubs/promoted")
	if admitted.matches(ordered, true) {
		t.Fatal("episode order must invalidate the stored Home")
	}
	rev.Recommendations++
	published, _ := f.srv.homeStamps(ctx, pr, rev, "hubs/promoted")
	if ordered.matches(published, true) {
		t.Fatal("shared recommendation publication must invalidate the stored Home")
	}
}

func TestSharedHomeCandidatesKeepPendingUntilSettledAndFollowPublication(t *testing.T) {
	revision := uint64(1)
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{Recommendations: revision}, nil
		}}
	})
	defer f.srv.Close()

	pr := &Request{User: &ownerUser, ClientID: "apple-tv"}
	var reads int
	load := func(ctx context.Context) ([]hubSpec, error) {
		reads++
		if reads == 1 {
			frontend.ReportHomeWorkPending(ctx)
		}
		return []hubSpec{{Hub: frontend.Hub{ID: fmt.Sprint(reads)}}}, nil
	}
	read := func(want string, wantPending bool) {
		t.Helper()
		var pending bool
		ctx := frontend.WithFullHomeWorkPending(t.Context(), func() { pending = true })
		rows, err := f.srv.sharedHubCandidates(ctx, pr, 0, 12, "recommendations", load)
		if err != nil || len(rows) != 1 || rows[0].ID != want || pending != wantPending {
			t.Fatalf("rows=%v pending=%t err=%v, want %s pending=%t", rows, pending, err, want, wantPending)
		}
	}
	// A pending set is kept, and still reported as pending, until the
	// deferred work it lacks settles.
	read("1", true)
	read("1", true)
	frontend.HomeWorkSettled()
	read("2", false)
	read("2", false)
	revision++
	read("3", false)
}
