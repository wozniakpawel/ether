package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type brokenLiveHome struct {
	liveHomeLineup
	err error
}

func (l *brokenLiveHome) LiveHomeShelves(ctx context.Context, v *frontend.Viewer, now time.Time, limit int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.liveHomeLineup.LiveHomeShelves(ctx, v, now, limit, kinds...)
}

// Live now rows that cannot be read cost Home these rows and no others.
func TestBrokenLiveRowsLeaveTheRestOfHome(t *testing.T) {
	for _, target := range []string{"/hubs/promoted?count=12", "/hubs/promoted?count=12&contentDirectoryID=1,2"} {
		f := newFixture()
		want := decodeShelfContainer(t, f.get(t, target, jsonAccept...).Body.Bytes())
		f.srv.Close()
		f = newFixture()
		live := &brokenLiveHome{err: errors.New("guide unavailable")}
		f.srv.setLiveTV(live)
		f.srv.setTestSubscription(true)
		rec := f.get(t, target, jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", target, rec.Code)
		} else if got := decodeShelfContainer(t, rec.Body.Bytes()); len(want.Hub) == 0 || len(got.Hub) != len(want.Hub) {
			t.Errorf("%s: %d rows, %d without Live TV", target, len(got.Hub), len(want.Hub))
		}
		for range 2 { // built, then stored
			if rec := f.get(t, target, jsonAccept...); rec.Header().Get("X-Ether-Home-Partial") == "" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: an app may keep the unfinished Home: %v", target, rec.Header())
			}
		}
		for err, status := range map[error]int{frontend.ErrForbidden: 403, frontend.ErrUnauthorized: 401, frontend.ErrPolicyUnconfirmed: 503} {
			live.err = fmt.Errorf("read: %w", err)
			if rec := f.get(t, fmt.Sprintf("%s&status=%d", target, status), jsonAccept...); rec.Code != status {
				t.Errorf("%s: %d after %v, want %d", target, rec.Code, err, status)
			}
		}
		f.srv.Close()
	}
}

// A refresh that cannot read the Live now rows leaves the stored Home as it is.
func TestRefreshWithoutLiveRowsKeepsTheGoodHome(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, nil
		}}
	})
	defer f.srv.Close()
	live := &brokenLiveHome{}
	f.srv.setLiveTV(live)
	f.srv.setTestSubscription(true)
	const target = "/hubs/promoted?count=12"
	good := f.get(t, target, jsonAccept...).Body.String()
	c := f.srv.homeCache()
	if len(c.entries) != 1 || !strings.Contains(good, "On now") {
		t.Fatalf("%d stored, body %s", len(c.entries), good)
	}
	live.err = errors.New("guide unavailable")
	for key := range c.entries {
		f.srv.refreshHome(key)
	}
	if got := f.get(t, target, jsonAccept...); got.Body.String() != good || got.Header().Get("X-Ether-Home-Partial") != "" {
		t.Errorf("after a refresh without the guide: %v %s", got.Header(), got.Body.String())
	}
}

type brokenVariantIDs struct {
	frontend.VariantIDs
	broken frontend.RatingKey // 0: everything
	reads  int
}

func (b *brokenVariantIDs) ReadIDs(_ context.Context, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	b.reads++
	if slices.ContainsFunc(refs, func(ref frontend.VariantRef) bool { return b.broken == 0 || ref.Key == b.broken }) {
		return nil, errors.New("unreadable version")
	}
	return map[frontend.VariantRef]int64{}, nil
}

// A row that cannot be painted, for whatever reason, takes no other with it.
func TestOneBrokenRowLeavesTheOthers(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	versions := &brokenVariantIDs{broken: core.MovieKey(2)}
	f.srv.variantIDs = &variantIDRegistry{shared: versions}
	page := func(id string, key int64) hubRender {
		return hubRender{paint: func(ctx context.Context) model.Hub {
			if key == 3 {
				panic("broken row")
			}
			slots := ctx.Value(hubTitlePageKey{}).(hubTitlePage).slots
			slots.refs = append(slots.refs, frontend.VariantRef{Key: core.MovieKey(key), ReleaseID: "a"})
			return model.Hub{HubIdentifier: id}
		}}
	}
	pr := &Request{User: &ownerUser}
	ctx, expiry := responseexpiry.Track(withRequest(t.Context(), pr), nil)
	ctx = context.WithValue(ctx, homePluginReadKey{}, &atomic.Bool{})
	var got []string
	for _, row := range f.srv.paintHomePages(ctx, pr, []hubRender{page("first", 1), page("version", 2), page("panic", 3), page("last", 4)}, nil) {
		got = append(got, row.HubIdentifier)
	}
	if want := []string{"first", "", "", "last"}; !slices.Equal(got, want) {
		t.Errorf("rows %q, want %q", got, want)
	}
	if responseexpiry.Valid(expiry.Until(), time.Now()) {
		t.Error("a screen that lacks a row is kept")
	}
	// A database that is gone is not asked for every row.
	versions.broken, versions.reads = 0, 0
	pages := make([]hubRender, 13)
	for i := range pages {
		pages[i] = page("row", 1)
	}
	f.srv.paintHomePages(ctx, pr, pages, nil)
	if versions.reads != 3 {
		t.Errorf("%d reads of version IDs", versions.reads)
	}
}

type onlyPluginLibrary struct {
	*revisionedPluginShelfExperience
}

func (e onlyPluginLibrary) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	views, err := e.revisionedPluginShelfExperience.PublishedViews(ctx)
	return slices.DeleteFunc(views, func(view frontend.View) bool { return view.ID != "9" }), err
}

// A library whose rows cannot be read keeps the other rows of its page. A viewer
// who lost the library gets nothing of it.
func TestPluginLibraryPageStopsOnlyForRights(t *testing.T) {
	for err, status := range map[error]int{
		frontend.ErrNotAvailable: 200, errors.New("disk busy"): 200,
		frontend.ErrForbidden: 403, frontend.ErrUnauthorized: 401, frontend.ErrNotFound: 404, frontend.ErrPolicyUnconfirmed: 503,
	} {
		deps := testServerDeps{}
		exp := onlyPluginLibrary{&revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: deps.experienceService()},
			read: func(context.Context, *frontend.Viewer, frontend.Device, string, string) ([]frontend.Row, error) {
				return nil, fmt.Errorf("read plugin row: %w", err)
			},
		}}}
		srv := newTestServer(testServerDeps{Experience: exp})
		srv.setLiveTV(&liveHomeLineup{})
		srv.setTestSubscription(true)
		w := httptest.NewRecorder()
		ctx := withRequest(t.Context(), &Request{User: &ownerUser, Format: model.JSON})
		srv.handlePromotedHubs(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?contentDirectoryID=9&pinnedContentDirectoryID=9", nil))
		if live := strings.Contains(w.Body.String(), "On now"); w.Code != status || live != (status == 200) || live && w.Header().Get("X-Ether-Home-Partial") == "" {
			t.Errorf("%v: %d, live row %t, headers %v", err, w.Code, live, w.Header())
		}
		srv.Close()
	}
}
