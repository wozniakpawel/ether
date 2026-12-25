package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

func holdPluginUnlistedIndex(t *testing.T, a *App) {
	t.Helper()
	if _, err := a.db.ExecContext(t.Context(), `DROP INDEX plugin_items_hidden_library`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE component='pluginitems' AND version=92`); err != nil {
		t.Fatal(err)
	}
	// Every connection reads the schema again now, all of them at the driver's one
	// allocator. With the race detector that takes longer than a page waits.
	store.UseTestConnections(t, a.db)
}

func TestLibrariesConsolePendingUnlistedIndex(t *testing.T) {
	ctx := t.Context()
	dsn, postgres := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	dir := t.TempDir()
	a := setupTestAppIn(t, dir, true, Options{fixtureDisablePluginWriteChunkBudget: true}, nil)
	items := a.pluginsRT.pluginitems
	// Keep the flags and the rest of the current schema, as an online upgrade
	// does while the index build is pending.
	holdPluginUnlistedIndex(t, a)

	decl := plugins.MediaKindMeta{
		Key: "book", Label: "Books", Media: "book", Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels: []plugins.KindLevel{{Key: "series", Label: "Series"}, {Key: "book", Label: "Book", Playable: true}},
		Fields: []plugins.KindField{{Key: "genre", Type: "string", Label: "Genre", Indexed: true}},
		Browse: plugins.KindBrowseDecl{Facets: []string{"genre"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	register := func(plugin string, data []core.KindItem) core.Library {
		t.Helper()
		root := t.TempDir()
		lib, err := a.pluginsRT.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{
			PluginID: plugin, Kind: decl, Root: func() string { return root },
			Resolve: func(context.Context, core.KindItem) ([]core.PlayableSource, error) { return nil, core.ErrNotAvailable },
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(data) > 0 {
			if _, err := items.UpsertItems(ctx, plugin, decl.Key, data); err != nil {
				t.Fatal(err)
			}
		}
		return lib
	}
	const visibleCount = 512
	listed := []core.KindItem{{ID: "root", Title: "Listed series", Level: "series"}}
	for i := range visibleCount {
		id := fmt.Sprintf("book-%04d", i)
		listed = append(listed, core.KindItem{ID: id, Title: id, Level: "book", ParentID: "root"})
	}
	public := register("ether.listed-books", listed)
	mixed := register("ether.mixed-books", []core.KindItem{
		{ID: "hidden", Title: "Hidden series", Level: "series", Hidden: true, Fields: map[string]json.RawMessage{"genre": json.RawMessage(`"Private"`)}},
		{ID: "hidden-child", Title: "Book under hidden series", Level: "book", ParentID: "hidden"},
		{ID: "visible", Title: "Visible series", Level: "series", Fields: map[string]json.RawMessage{"genre": json.RawMessage(`"Public"`)}},
		{ID: "hidden-book", Title: "Unlisted book", Level: "book", ParentID: "visible", Hidden: true},
		{ID: "visible-book", Title: "Visible book", Level: "book", ParentID: "visible"},
	})
	empty := register("ether.empty-books", nil)

	if !postgres {
		reader, err := store.OpenSQLitePlanReader(filepath.Join(dir, "ether.db"), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reader.Close() })
		steps, err := store.SQLiteStatementSteps(ctx, reader,
			`SELECT EXISTS(SELECT 1 FROM plugin_items WHERE library_id=? AND (item_flags & 2) <> 0)`, []any{int64(public.ID)})
		if err != nil || steps <= visibleCount {
			t.Fatalf("old pending visibility read = %d VM steps, error = %v", steps, err)
		}
		receipt, err := store.SQLiteStatementSteps(ctx, reader,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`, []any{"pluginitems", int64(92)})
		if err != nil || receipt >= 64 {
			t.Fatalf("pending receipt read = %d VM steps, error = %v", receipt, err)
		}
		t.Logf("pending SQLite visibility probe: %d VM steps before, %d per indexed receipt check after", steps, receipt)
	}

	list := func(pending bool) map[core.LibraryID]libraryDTO {
		t.Helper()
		requestCtx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		rec := httptest.NewRecorder()
		start := time.Now()
		(&librariesConsole{app: a}).handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/list", nil).WithContext(requestCtx))
		var body struct{ Libraries []libraryDTO }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("list failed: status %d, %s", rec.Code, rec.Body.String())
		}
		byID := make(map[core.LibraryID]libraryDTO, len(body.Libraries))
		for _, lib := range body.Libraries {
			byID[lib.ID] = lib
		}
		var scans int64
		for _, stat := range stats.Statements() {
			if strings.Contains(stat.SQL, "(item_flags & 2) <> 0") {
				scans += stat.Count
			}
		}
		if pending && scans != 0 || !pending && scans == 0 {
			t.Fatalf("list queried item flags %d times with pending=%t", scans, pending)
		}
		t.Logf("libraries list pending=%t: %d DB queries, %d result rows, %d unlisted item probes in %s", pending, stats.Queries(), stats.Rows(), scans, time.Since(start))
		return byID
	}
	checkDiscovery := func(pending bool, want []string) {
		t.Helper()
		policyCtx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		policy, err := items.DiscoveryPolicy(policyCtx, mixed)
		if err != nil || !policy.HasPluginDiscoveryScope() {
			t.Fatalf("discovery policy missing with pending=%t, err=%v", pending, err)
		}
		for _, stat := range stats.Statements() {
			if pending && strings.Contains(stat.SQL, "(item_flags & 2) <> 0") {
				t.Fatal("pending discovery searched the library for hidden items")
			}
		}
		page, err := items.Browse(ctx, pluginitems.BrowseQuery{LibraryID: mixed.ID, Level: "book", Policy: policy, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, item := range page.Items {
			got = append(got, item.ID)
		}
		if !slices.Equal(got, want) || !page.TotalExact || page.Total != len(want) {
			t.Fatalf("discovery pending=%t items=%v total=%d exact=%t", pending, got, page.Total, page.TotalExact)
		}
		facetCtx, facetStats := store.WithQueryStats(ctx)
		facetStats.TrackAllStatements()
		buckets, err := a.pluginsRT.kindCatalog.ShelfFacetBuckets(facetCtx, mixed, "genre", 10)
		if err != nil || len(buckets) != len(want) || len(buckets) > 0 && (buckets[0].Label != "Public" || buckets[0].Count != 1) {
			t.Fatalf("shelf facets pending=%t: buckets=%+v, error=%v", pending, buckets, err)
		}
		for _, stat := range facetStats.Statements() {
			if pending && strings.Contains(stat.SQL, "(item_flags & 2) <> 0") {
				t.Fatal("pending shelf facets searched the library for hidden items")
			}
		}
	}

	pending := list(true)
	for _, lib := range []core.Library{public, mixed} {
		dto := pending[lib.ID]
		if !dto.VisibilityPending || dto.NoVisibleTitles || dto.ItemCount != nil || dto.ContainerCount != nil || dto.StoredItems == nil || *dto.StoredItems <= 0 {
			t.Fatalf("pending library published speculative counts or emptiness: %+v", dto)
		}
	}
	if dto := pending[empty.ID]; !dto.NoVisibleTitles || dto.VisibilityPending || dto.ItemCount == nil || *dto.ItemCount != 0 {
		t.Fatalf("known empty library lost its exact zero: %+v", dto)
	}
	checkDiscovery(true, []string{"visible-book"})
	if found, err := items.HasUnlisted(ctx, mixed.ID); err != nil || !found {
		t.Fatalf("exact pending fallback: found=%t error=%v", found, err)
	}

	if err := store.Migrate(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	ready := list(false)
	if dto := ready[public.ID]; dto.VisibilityPending || dto.NoVisibleTitles || dto.ItemCount == nil || *dto.ItemCount != visibleCount || dto.ContainerCount == nil || *dto.ContainerCount != 1 {
		t.Fatalf("completed listed library did not restore exact counts: %+v", dto)
	}
	if dto := ready[mixed.ID]; dto.NoVisibleTitles || dto.ItemCount != nil || dto.ContainerCount != nil {
		t.Fatalf("completed mixed library advertised unlisted counts or false emptiness: %+v", dto)
	}
	checkDiscovery(false, []string{"visible-book"})
	if _, err := items.UpsertItems(ctx, mixed.PluginID, decl.Key, []core.KindItem{{
		ID: "visible", Title: "Visible series", Level: "series", Hidden: true,
		Fields: map[string]json.RawMessage{"genre": json.RawMessage(`"Public"`)},
	}}); err != nil {
		t.Fatal(err)
	}
	checkDiscovery(false, nil)
}
