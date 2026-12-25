package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/m3u"
	"github.com/braedonsaunders/ether/internal/frontends/xtream"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

type guideTestLogin struct {
	frontendtest.Identity
	grants *identity.Grants
}

func (l guideTestLogin) AuthenticateAppPassword(ctx context.Context, _, password string) (*core.Viewer, error) {
	return l.grants.Resolve(ctx, "xtream", password)
}

type scalarGuideHost struct{ frontend.LiveTV }

type exportLineupStreams struct{}

func (exportLineupStreams) Issue(context.Context, string, frontend.PlanRequest) (string, error) {
	return "", fmt.Errorf("scalar lineup issue forbidden")
}
func (exportLineupStreams) IssueLineup(context.Context, string, frontend.PlanRequest) (string, error) {
	return "/sessions/lineup/export/", nil
}
func (exportLineupStreams) ServeHTTP(http.ResponseWriter, *http.Request) {}

func TestGuideExportQueryBudget(t *testing.T) {
	for _, count := range []int{3, 1500} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			testGuideExport(t, count)
		})
	}
}

func testGuideExport(t *testing.T, count int) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{}, nil)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "export-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.livetv.SavePolicy(ctx, livetv.Policy{UserID: id, MaxRating: "PG"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Hour)
	seedExportGuide(t, a, now, count)
	source := *a.artwork
	source.URLImages = testRemoteLogo{}
	for _, surface := range []frontend.Protocol{"xtream", "m3u"} {
		t.Run(string(surface), func(t *testing.T) {
			testGuideExportSurface(t, a, id, count, now, surface, source)
		})
	}
}

func testGuideExportSurface(t *testing.T, a *App, id int64, count int, now time.Time, surface frontend.Protocol, source frontend.Artwork) {
	ctx := t.Context()
	art := *a.artwork
	live := surfaceLiveTV{app: a, surface: string(surface), channelArtwork: art.ChannelImage, programmeArtwork: art.ProgrammeImages, artwork: source}
	exp, err := a.newSurfaceExperience(surface, source)
	if err != nil {
		t.Fatal(err)
	}
	live.guideArtwork, _ = exp.(frontend.ItemArtworkPage)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, id, nil, string(surface), core.Device{ID: "export-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	images, err := identity.NewArtworkImageGrantService(a.db, surface, grants, func() frontend.Experience { return exp }, source, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	host := frontend.Host{
		Identity: guideTestLogin{grants: grants, Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, credential string) (*core.Viewer, error) {
			return grants.Resolve(ctx, string(surface), credential)
		}}}, LiveTV: live, Sessions: frontendtest.Sessions{}, Experience: exp, ImageGrants: images, Capabilities: frontendtest.Capabilities{}, LazyStreams: exportLineupStreams{},
		Now: func() time.Time { return now }, SurfaceURL: func(context.Context, *http.Request) (string, error) {
			return "http://ether.test/" + string(surface), nil
		},
		ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("127.0.0.1"), true },
	}
	compact, err := compactids.New(a.db)
	if err != nil {
		t.Fatal(err)
	}
	host.IDs = ids.Codecs{Allocator: compact}
	request := func(label string, openHost frontend.Host) (*bytes.Buffer, int64) {
		t.Helper()
		var mount frontend.Frontend = xtream.Frontend{}
		path := "/xmltv.php?username=" + frontend.XtreamUsername(token) + "&password=" + token
		if surface == "m3u" {
			mount = m3u.Frontend{}
			path = "/m3u/" + token + "/guide.xml"
		}
		inst, err := mount.Mount(ctx, openHost)
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close(ctx)
		reqCtx, stats := store.WithQueryStats(ctx)
		rec := httptest.NewRecorder()
		start := time.Now()
		inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(reqCtx))
		elapsed := time.Since(start)
		t.Logf("%s: %v, %d queries, %d rows, %v DB", label, elapsed, stats.Queries(), stats.Rows(), stats.DBTime())
		if rec.Code != http.StatusOK {
			t.Fatalf("guide status %d: %s", rec.Code, rec.Body)
		}
		return rec.Body, stats.Queries()
	}
	got, queries := request("batched", host)
	if count == 1500 && queries > 12 {
		perfbudget.Exceeded(t, "guide used %d queries, want at most 12", queries)
	}
	if n := bytes.Count(got.Bytes(), []byte("<programme ")); n != count*39 {
		t.Fatalf("got %d allowed programmes, want %d", n, count*39)
	}
	wantIcons := count * 39
	if surface == "m3u" {
		wantIcons = count
		if count == 3 {
			wantIcons += count
		}
	}
	if n := bytes.Count(got.Bytes(), []byte(`<icon src="http://ether.test/`+string(surface)+`/image/`)); n != wantIcons {
		t.Fatalf("got %d authorized icons, want %d", n, wantIcons)
	}
	if count == 3 || surface == "m3u" && !raceEnabled {
		host.LiveTV = scalarGuideHost{live}
		want, _ := request("legacy", host)
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatal("XMLTV differs from the legacy export")
		}
	}
	paths := []string{"/player_api.php?username=" + frontend.XtreamUsername(token) + "&password=" + token + "&action=get_live_streams", "/player_api.php?username=" + frontend.XtreamUsername(token) + "&password=" + token + "&action=get_live_categories"}
	if surface == "m3u" {
		paths = []string{"/m3u/" + token + "/playlist.m3u"}
	}
	for _, path := range paths {
		var mount frontend.Frontend = xtream.Frontend{}
		if surface == "m3u" {
			mount = m3u.Frontend{}
		}
		inst, err := mount.Mount(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		reqCtx, stats := store.WithQueryStats(ctx)
		rec := httptest.NewRecorder()
		start := time.Now()
		inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(reqCtx))
		elapsed := time.Since(start)
		_ = inst.Close(ctx)
		t.Logf("lineup %s: %v, %d queries, %d rows, %v DB", path, elapsed, stats.Queries(), stats.Rows(), stats.DBTime())
		if rec.Code != http.StatusOK {
			t.Fatalf("lineup status %d: %s", rec.Code, rec.Body)
		}
		if surface == "m3u" {
			if got := rec.Result().Header.Get("Content-Type"); got != "audio/x-mpegurl; charset=utf-8" {
				t.Fatalf("playlist content type = %q", got)
			}
			if got := bytes.Count(rec.Body.Bytes(), []byte("#EXTINF:")); got != count {
				t.Fatalf("playlist channels=%d, want %d", got, count)
			}
		} else if strings.Contains(path, "get_live_streams") {
			if got := bytes.Count(rec.Body.Bytes(), []byte(`"stream_type":"live"`)); got != count {
				t.Fatalf("Xtream streams=%d, want %d", got, count)
			}
		}
		queryBudget := int64(30)
		if surface == "m3u" {
			queryBudget = 16
		}
		if count == 1500 && stats.Queries() > queryBudget {
			perfbudget.Exceeded(t, "lineup used %d queries, want at most %d", stats.Queries(), queryBudget)
		}
	}
}

func seedExportGuide(t *testing.T, a *App, now time.Time, count int) {
	t.Helper()
	ctx := t.Context()
	var titleKey core.RatingKey
	if count == 3 {
		titleKey = core.MovieKey(1024)
		title := core.Title{Key: titleKey, Type: core.TypeMovie, Title: "Export movie", IDs: core.IDs{TMDB: 1024}, ContentRating: "PG",
			PosterPath: "/export-movie.jpg", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), titleKey); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	channels, err := tx.PrepareContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer channels.Close()
	var slots [40]struct {
		start, end int64
		data       []byte
	}
	for j := range slots {
		start := now.Add(time.Duration(j-4) * time.Hour)
		rating := "PG"
		if j == 1 {
			rating = "R"
		}
		p := livetv.Programme{Start: start, End: start.Add(time.Hour), Item: livetv.Item{Title: "News <&>", Summary: "Summary & details", Rating: rating, Thumb: "https://example.invalid/picture.png?token=secret"}}
		if j == 0 && titleKey != 0 {
			p.Item.Key, p.Item.Thumb = titleKey, ""
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		slots[j].start, slots[j].end, slots[j].data = p.Start.UnixMilli(), p.End.UnixMilli(), b
	}
	for i := range count {
		id := fmt.Sprintf("export-%04d", i)
		channel := livetv.Channel{ID: id, Number: fmt.Sprint(i + 1), Name: "News & " + id, Kind: "iptv", Enabled: true, SourceID: "export", GuideID: id}
		b, err := json.Marshal(channel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = channels.ExecContext(ctx, id, b); err != nil {
			t.Fatal(err)
		}
		for _, slot := range slots {
			if _, err = livetvtest.InsertAiring(ctx, tx, "export", id, slot.start, slot.end, slot.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	a.livetv.LineupWritten(ctx) // channels written in SQL, outside the service
}
