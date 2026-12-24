package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A watched state narrows a collection's page and count without judging its
// members again: a title admitted through the viewer's own library stays, even
// though browsing the streamed catalogue would not list it.
func TestCollectionPageWatchedFilterKeepsOwnedMembers(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS collections_members (spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL DEFAULT 1, PRIMARY KEY (spec_id, pos))`)
	exec(`CREATE TABLE IF NOT EXISTS libraries_catalogue_members (source_id TEXT NOT NULL, key BIGINT NOT NULL, PRIMARY KEY (source_id, key))`)

	const viewer, collection = 7, 1
	source := core.LocalCatalogueSource(9)
	streamed, streamedSeen := core.MovieKey(1), core.MovieKey(2)
	owned, ownedSeen := core.MovieKey(3), core.MovieKey(4)
	show := core.ShowKey(5)
	members := []core.RatingKey{ownedSeen, streamed, owned, streamedSeen, show}
	for pos, key := range members {
		title := core.Title{Key: key, Type: core.TypeMovie, Title: "Member", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		if key == show {
			title.Type = core.TypeShow
		}
		inLibrary := key == owned || key == ownedSeen
		if err := c.UpsertTitle(ctx, title, !inLibrary); err != nil {
			t.Fatal(err)
		}
		if inLibrary {
			exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)`, source, key)
		}
		exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES (?,?,?,1)`, collection, pos, key)
	}
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (?,?,1),(?,?,1)`, viewer, streamedSeen, viewer, ownedSeen)

	filters := []core.Filter{
		{Type: core.TypeMovie, CatalogViewerID: viewer, CatalogueSources: []string{"tmdb-movies", source}},
		{Type: core.TypeShow, CatalogViewerID: viewer},
	}
	yes, no := true, false
	for _, test := range []struct {
		name    string
		typ     core.MediaType
		watched *bool
		want    []core.RatingKey
	}{
		{"all", "", nil, members},
		{"unwatched", "", &no, []core.RatingKey{streamed, owned, show}},
		{"watched", "", &yes, []core.RatingKey{ownedSeen, streamedSeen}},
		{"unwatched movies", core.TypeMovie, &no, []core.RatingKey{streamed, owned}},
		{"watched movies", core.TypeMovie, &yes, []core.RatingKey{ownedSeen, streamedSeen}},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := core.BrowseQuery{Filter: core.Filter{Type: test.typ, CatalogViewerID: viewer}, Limit: 10}
			if test.watched != nil {
				query.Filter.Group = &core.FilterGroup{UserID: viewer, Watched: test.watched}
			}
			page, err := c.SortedCollectionCardPage(ctx, filters, query, collection, "", "", nil, "", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]core.RatingKey, len(page.Items))
			for n, title := range page.Items {
				got[n] = title.Key
			}
			if page.Total != len(test.want) || !slices.Equal(got, test.want) {
				t.Errorf("total %d, page %v, want %v", page.Total, got, test.want)
			}
		})
	}
}
