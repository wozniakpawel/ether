package mediabrowser

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// The Movies and Shows folders of a row page their kind of everything behind
// the row, not only of the titles it shows.
func TestSplitFoldersPageTheirKindOfTheWholeList(t *testing.T) {
	key := core.SmartKey(16)
	films, series := movies(1, 60), shows(1, 40)
	all := slices.Concat(films, series)
	for _, hide := range []bool{false, true} {
		for _, counted := range []bool{false, true} {
			watched := map[frontend.RatingKey]bool{films[0].Key: hide, series[0].Key: hide}
			wantFilms, wantSeries := films, series
			if hide {
				wantFilms, wantSeries = films[1:], series[1:]
			}
			collection := collectionFolderRow(key, slices.Concat(wantFilms[:20], wantSeries[:20]))
			// The newest titles on the list are all movies.
			watchlist := folderRow("watchlist.saved", frontend.RowWatchlist, wantFilms[:50])
			collection.Layout.HideWatched, watchlist.Layout.HideWatched = hide, hide
			source := folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: all}, watchlist: all, watched: watched}
			var exp frontend.Experience = source
			if counted {
				exp = countingExperience{source, new(int)}
			}
			instance := mountFolders(t, exp, collection, watchlist)
			views := folderViews(t, instance, "Infuse-Direct")
			if len(views) != 4 {
				t.Fatalf("hide=%v counted=%v: folders = %+v", hide, counted, views)
			}
			for n, view := range views {
				want := [][]frontend.Title{wantFilms, wantSeries}[n%2]
				if view.ChildCount != len(want) {
					t.Errorf("hide=%v counted=%v: %s has %d titles, want %d", hide, counted, view.Name, view.ChildCount, len(want))
				}
				if got := browseFolder(t, instance, "Infuse-Direct", view.ID, ""); !slices.Equal(got, titleNames(want)) {
					t.Errorf("hide=%v counted=%v: %s = %v", hide, counted, view.Name, got)
				}
			}
		}
	}
}

// A list left with one kind is one folder of that kind, even while its row
// still shows a title of the other.
func TestSplitLeavesOutAnEmptyHalf(t *testing.T) {
	key := core.SmartKey(16)
	films, series := movies(1, 3), shows(1, 3)
	for _, left := range [][]frontend.Title{films, series} {
		row := slices.Concat(films[:1], series[:1])
		source := folderExperience{collections: map[frontend.RatingKey][]frontend.Title{key: left}, watchlist: left}
		instance := mountFolders(t, countingExperience{source, new(int)}, collectionFolderRow(key, row), folderRow("watchlist.saved", frontend.RowWatchlist, row))
		views := folderViews(t, instance, "Infuse-Direct")
		if len(views) != 2 {
			t.Fatalf("folders = %+v", views)
		}
		for _, view := range views {
			if view.CollectionType != personalCollectionType(left) || view.ChildCount != 3 {
				t.Errorf("folder = %+v, want 3 %s", view, personalCollectionType(left))
			}
			if got := browseFolder(t, instance, "Infuse-Direct", view.ID, ""); !slices.Equal(got, titleNames(left)) {
				t.Errorf("%s = %v", view.Name, got)
			}
		}
	}
}
