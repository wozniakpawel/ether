package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// folderExperience holds a viewer's Home rows, collections, watchlist and
// watched titles.
type folderExperience struct {
	frontendtest.Experience
	collections map[frontend.RatingKey][]frontend.Title
	watchlist   []frontend.Title
	watched     map[frontend.RatingKey]bool
}

func (e folderExperience) Children(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
	members, ok := e.collections[key]
	if !ok {
		return frontend.Page{}, frontend.ErrNotFound
	}
	members = slices.DeleteFunc(slices.Clone(members), func(title frontend.Title) bool {
		return len(q.Types) > 0 && !slices.Contains(q.Types, title.Type) || q.Watched != nil && e.watched[title.Key] != *q.Watched
	})
	total := len(members)
	members = members[min(q.Offset, total):]
	if q.Limit > 0 {
		members = members[:min(q.Limit, len(members))]
	}
	return frontend.Page{Items: members, Total: total}, nil
}

func (e folderExperience) PersonalList(_ context.Context, _ *frontend.Viewer, _ frontend.Device, kind frontend.PersonalList, q frontend.PageQuery) (frontend.PersonalListPage, error) {
	if kind != frontend.WatchlistList || q.Limit < 1 || q.Limit > 200 {
		return frontend.PersonalListPage{}, frontend.ErrNotAvailable
	}
	page := frontend.PersonalListPage{Titles: map[frontend.RatingKey]frontend.Title{}}
	end := min(q.Offset+q.Limit, len(e.watchlist))
	for _, title := range e.watchlist[min(q.Offset, end):end] {
		page.Keys = append(page.Keys, title.Key)
		page.Titles[title.Key] = title
	}
	if end < len(e.watchlist) {
		page.NextOffset = end
	}
	return page, nil
}

func (e folderExperience) TitlesWatched(_ context.Context, _ *frontend.Viewer, titles []frontend.Title) (map[frontend.RatingKey]bool, error) {
	seen := map[frontend.RatingKey]bool{}
	for _, title := range titles {
		if e.watched[title.Key] {
			seen[title.Key] = true
		}
	}
	return seen, nil
}

func movies(first, n int) []frontend.Title {
	out := make([]frontend.Title, n)
	for index := range out {
		id := first + index
		out[index] = frontend.Title{Key: core.MovieKey(int64(id)), Type: core.TypeMovie, Title: fmt.Sprintf("Movie %d", id)}
	}
	return out
}

func shows(first, n int) []frontend.Title {
	out := make([]frontend.Title, n)
	for index := range out {
		id := first + index
		out[index] = frontend.Title{Key: core.ShowKey(int64(id)), Type: core.TypeShow, Title: fmt.Sprintf("Show %d", id)}
	}
	return out
}

func folderRow(id string, purpose frontend.RowPurpose, titles []frontend.Title) frontend.Row {
	row := frontend.Row{ID: id, Title: id, Purpose: purpose}
	row.Layout.Present.RowID = "row-" + id
	for index := range titles {
		row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &titles[index]})
	}
	return row
}

func collectionFolderRow(key frontend.RatingKey, titles []frontend.Title) frontend.Row {
	row := folderRow("collection.netflix", frontend.RowCollection, titles)
	row.Collection = key
	return row
}

func mountFolders(t *testing.T, exp frontend.Experience, rows ...frontend.Row) frontend.Instance {
	t.Helper()
	switch e := exp.(type) {
	case folderExperience:
		e.RowsFunc = func(context.Context, frontend.RowRequest) ([]frontend.Row, error) { return rows, nil }
		exp = e
	case countingExperience:
		e.RowsFunc = func(context.Context, frontend.RowRequest) ([]frontend.Row, error) { return rows, nil }
		exp = e
	}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1, Username: "ada"}, nil
	}}
	instance, err := Jellyfin{MachineID: "test"}.Mount(t.Context(), frontend.Host{Identity: identity, Experience: exp, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close(context.Background()) })
	return instance
}

func askFolder(instance frontend.Instance, client, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Token="grant", DeviceId="folders-%s", Client=%q`, client, client))
	w := httptest.NewRecorder()
	instance.Handler().ServeHTTP(w, r)
	return w
}

func readFolder(t *testing.T, instance frontend.Instance, client, path string, out any) {
	t.Helper()
	w := askFolder(instance, client, path)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

type folderItem struct {
	ID, Name, CollectionType string
	ChildCount               int
}

type folderItems struct {
	Items            []folderItem
	TotalRecordCount int
}

func folderViews(t *testing.T, instance frontend.Instance, client string) []folderItem {
	t.Helper()
	var views folderItems
	readFolder(t, instance, client, "/UserViews", &views)
	return views.Items
}

// browseFolder reads a folder 50 titles at a time.
func browseFolder(t *testing.T, instance frontend.Instance, client, id, extra string) []string {
	t.Helper()
	var names []string
	for {
		var page folderItems
		readFolder(t, instance, client, fmt.Sprintf("/Items?ParentId=%s&StartIndex=%d&Limit=50&SortBy=SortName%s", id, len(names), extra), &page)
		for _, item := range page.Items {
			names = append(names, item.Name)
		}
		if len(page.Items) == 0 || len(names) >= page.TotalRecordCount {
			if len(names) != page.TotalRecordCount {
				t.Fatalf("folder returned %d of %d titles", len(names), page.TotalRecordCount)
			}
			return names
		}
	}
}

func latestFolder(t *testing.T, instance frontend.Instance, client, id string) []string {
	t.Helper()
	var latest []folderItem
	readFolder(t, instance, client, "/Items/Latest?Limit=100&ParentId="+id, &latest)
	return folderNames(latest)
}

func folderNames(items []folderItem) []string {
	names := make([]string, len(items))
	for index, item := range items {
		names[index] = item.Name
	}
	return names
}

func titleNames(titles []frontend.Title) []string {
	names := make([]string, len(titles))
	for index, title := range titles {
		names[index] = title.Title
	}
	return names
}

func TestCollectionRowFolderPagesTheWholeCollection(t *testing.T) {
	key := core.SmartKey(16)
	films, series := movies(1, 60), shows(1, 40)
	all := slices.Concat(films, series)
	preview := slices.Concat(films[:24], series[:24])
	instance := mountFolders(t, folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: all}}, collectionFolderRow(key, preview))

	views := folderViews(t, instance, "Test")
	if len(views) != 1 || views[0].ChildCount != 100 {
		t.Fatalf("views = %+v, want one folder of 100", views)
	}
	if got := browseFolder(t, instance, "Test", views[0].ID, ""); !slices.Equal(got, titleNames(all)) {
		t.Fatalf("folder = %v", got)
	}
	if got := browseFolder(t, instance, "Test", views[0].ID, "&IncludeItemTypes=Series"); !slices.Equal(got, titleNames(series)) {
		t.Fatalf("series in folder = %v", got)
	}
	if got := latestFolder(t, instance, "Test", views[0].ID); !slices.Equal(got, titleNames(preview)) {
		t.Fatalf("Latest = %v, want the row", got)
	}
}

func TestCollectionRowsThatHoldOnlyWhatTheyShow(t *testing.T) {
	key := core.SmartKey(16)
	all := movies(1, 60)
	for name, edit := range map[string]func(*frontend.Row){
		"ranked":           func(row *frontend.Row) { row.RankedTop10 = true },
		"one library":      func(row *frontend.Row) { row.Layout.Present.Library = 3 },
		"chosen libraries": func(row *frontend.Row) { row.Layout.Present.ExplicitLibrary = true },
		"removed":          func(row *frontend.Row) { row.Collection = core.SmartKey(17) },
	} {
		t.Run(name, func(t *testing.T) {
			row := collectionFolderRow(key, all[:10])
			edit(&row)
			instance := mountFolders(t, folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: all}}, row)
			views := folderViews(t, instance, "Test")
			if len(views) != 1 || views[0].ChildCount != 10 {
				t.Fatalf("views = %+v, want one folder of 10", views)
			}
			if got := browseFolder(t, instance, "Test", views[0].ID, ""); !slices.Equal(got, titleNames(all[:10])) {
				t.Fatalf("folder = %v", got)
			}
		})
	}
}

func TestWatchlistFolderPagesTheWholeList(t *testing.T) {
	list := slices.Concat(movies(1, 180), shows(1, 40))
	for id, want := range map[string]int{"watchlist.saved": 220, "watchlist.saved.available": 50, "watchlist.saved.coming": 50} {
		t.Run(id, func(t *testing.T) {
			instance := mountFolders(t, folderExperience{watchlist: list}, folderRow(id, frontend.RowWatchlist, list[:50]))
			views := folderViews(t, instance, "Test")
			if len(views) != 1 || views[0].ChildCount != want {
				t.Fatalf("views = %+v, want one folder of %d", views, want)
			}
			if got := browseFolder(t, instance, "Test", views[0].ID, ""); !slices.Equal(got, titleNames(list[:want])) {
				t.Fatalf("folder has %d titles, want %d", len(got), want)
			}
			if got := latestFolder(t, instance, "Test", views[0].ID); len(got) != 50 {
				t.Fatalf("Latest has %d titles, want the row's 50", len(got))
			}
		})
	}
}

// Layout already filled the rows' previews with unwatched titles.
func TestHideWatchedRowsLeaveWatchedTitlesOutOfTheirFolders(t *testing.T) {
	key := core.SmartKey(16)
	all := movies(1, 100)
	watched := map[frontend.RatingKey]bool{}
	for _, title := range slices.Concat(all[:15], all[60:65]) {
		watched[title.Key] = true
	}
	left := slices.Concat(all[15:60], all[65:])
	collection := collectionFolderRow(key, left[:24])
	watchlist := folderRow("watchlist.saved", frontend.RowWatchlist, all[15:50])
	collection.Layout.HideWatched, watchlist.Layout.HideWatched = true, true
	exp := folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: all}, watchlist: all, watched: watched}
	instance := mountFolders(t, exp, collection, watchlist)

	views := folderViews(t, instance, "Test")
	if len(views) != 2 || views[0].ChildCount != 80 || views[1].ChildCount != 80 {
		t.Fatalf("views = %+v, want two folders of 80", views)
	}
	for _, view := range views {
		if got := browseFolder(t, instance, "Test", view.ID, ""); !slices.Equal(got, titleNames(left)) {
			t.Fatalf("%s folder = %v", view.Name, got)
		}
	}
	if got := browseFolder(t, instance, "Test", views[0].ID, "&IsPlayed=true"); len(got) != 0 {
		t.Fatalf("watched titles in the folder = %v", got)
	}
	if got := latestFolder(t, instance, "Test", views[0].ID); !slices.Equal(got, titleNames(left[:24])) {
		t.Fatalf("Latest = %v, want the row", got)
	}
}

// countingExperience counts a watchlist without its titles, and records how
// many titles the frontend was handed.
type countingExperience struct {
	folderExperience
	handed *int
}

func (e countingExperience) Children(ctx context.Context, v *frontend.Viewer, dev frontend.Device, key frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
	page, err := e.folderExperience.Children(ctx, v, dev, key, q)
	*e.handed += len(page.Items)
	return page, err
}

func (e countingExperience) PersonalList(ctx context.Context, v *frontend.Viewer, dev frontend.Device, kind frontend.PersonalList, q frontend.PageQuery) (frontend.PersonalListPage, error) {
	page, err := e.folderExperience.PersonalList(ctx, v, dev, kind, q)
	*e.handed += len(page.Keys)
	return page, err
}

func (e countingExperience) WatchlistCount(_ context.Context, _ *frontend.Viewer, unwatched bool) (frontend.WatchlistTotals, error) {
	var total frontend.WatchlistTotals
	for _, title := range e.watchlist {
		switch {
		case unwatched && e.watched[title.Key]:
		case title.Type == core.TypeShow:
			total.Shows++
		default:
			total.Movies++
		}
	}
	return total, nil
}

func TestFolderListCountsLargeListsWithoutReadingThem(t *testing.T) {
	key := core.SmartKey(16)
	all := movies(1, 10000)
	watched := map[frontend.RatingKey]bool{all[0].Key: true, all[9000].Key: true}
	collection := collectionFolderRow(key, all[1:25])
	watchlist := folderRow("watchlist.saved", frontend.RowWatchlist, all[1:25])
	collection.Layout.HideWatched, watchlist.Layout.HideWatched = true, true
	var handed int
	instance := mountFolders(t, countingExperience{folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: all}, watchlist: all, watched: watched}, &handed}, collection, watchlist)
	views := folderViews(t, instance, "Test")
	if len(views) != 2 || views[0].ChildCount != 9998 || views[1].ChildCount != 9998 {
		t.Fatalf("views = %+v, want two folders of 9998", views)
	}
	if handed > 1 {
		t.Fatalf("listing the folders read %d titles", handed)
	}
}

func TestClientsAreServedOnlyTheFoldersTheyAreListed(t *testing.T) {
	continuing := folderRow("home.continue", frontend.RowContinue, movies(1, 3))
	instance := mountFolders(t, folderExperience{}, continuing, folderRow("home.trending", frontend.RowRecommendation, movies(10, 3)))
	id, err := ids.GUID(ids.View, personalViewNumber(1, "home.continue"))
	if err != nil {
		t.Fatal(err)
	}
	if views := folderViews(t, instance, "Test"); len(views) != 2 || views[0].ID != id {
		t.Fatalf("views = %+v", views)
	}
	if got := browseFolder(t, instance, "Test", id, ""); len(got) != 3 {
		t.Fatalf("a listed folder has %d titles, want 3", len(got))
	}

	if views := folderViews(t, instance, "Infuse-Direct"); len(views) != 1 || views[0].ID == id {
		t.Fatalf("Infuse views = %+v", views)
	}
	if got := browseFolder(t, instance, "Infuse-Direct", id, ""); len(got) != 0 {
		t.Fatalf("an unlisted folder has %v", got)
	}
	if got := latestFolder(t, instance, "Infuse-Direct", id); len(got) != 0 {
		t.Fatalf("Latest of an unlisted folder = %v", got)
	}
	if w := askFolder(instance, "Infuse-Direct", "/Items/"+id); w.Code != http.StatusNotFound {
		t.Fatalf("unlisted folder: %d", w.Code)
	}
}
