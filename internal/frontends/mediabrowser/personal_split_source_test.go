package mediabrowser

import (
	"context"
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

// judgedFolders says which titles the viewer may see now.
type judgedFolders struct {
	folderExperience
	withdrawn frontend.RatingKey
}

func (e judgedFolders) BatchTitles(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	var out []frontend.Title
	for _, key := range keys {
		if key != e.withdrawn {
			out = append(out, frontend.Title{Key: key})
		}
	}
	return out, nil
}

// A title withdrawn while the list was built leaves the folder counted by
// everything behind the row, not by what is left of the row.
func TestWithdrawnTitleKeepsTheFolderMeasured(t *testing.T) {
	key := core.SmartKey(16)
	films, series := movies(1, 60), shows(1, 40)
	row := collectionFolderRow(key, slices.Concat(films[:3], series[:2]))
	picks := folderRow("home.picks", frontend.RowRecommendation, slices.Concat(films[:3], series[:1]))
	for _, withdrawn := range []frontend.RatingKey{0, films[0].Key, series[0].Key} {
		exp := judgedFolders{withdrawn: withdrawn}
		exp.collections = map[frontend.RatingKey][]frontend.Title{key: slices.DeleteFunc(slices.Concat(films, series), func(title frontend.Title) bool { return title.Key == withdrawn })}
		i := &instance{protocol: "jellyfin", host: frontend.Host{Experience: exp}}
		viewer, dev := &frontend.Viewer{ID: 1}, frontend.Device{ID: "tv"}
		shelves := shelvesFromRows(viewer, []frontend.Row{row, picks}, frontend.PlacementHome, "")
		for n := range shelves {
			i.measurePersonalShelf(t.Context(), viewer, dev, &shelves[n])
		}
		shelves, err := i.allowedShelves(t.Context(), viewer, dev, shelves)
		if err != nil || len(shelves) != 2 {
			t.Fatalf("shelves %d, err %v", len(shelves), err)
		}
		want, wantPicks, wantParts := 100, 4, 2
		if withdrawn != 0 {
			want, wantPicks = 99, 3
		}
		if withdrawn == series[0].Key {
			wantParts = 0 // the picks have no show left
		}
		if shelves[0].count != want || len(shelves[0].parts) != 2 {
			t.Errorf("without %d: collection %d in %d parts, want %d in 2", withdrawn, shelves[0].count, len(shelves[0].parts), want)
		}
		if shelves[1].count != wantPicks || len(shelves[1].parts) != wantParts {
			t.Errorf("without %d: picks %d in %d parts, want %d in %d", withdrawn, shelves[1].count, len(shelves[1].parts), wantPicks, wantParts)
		}
	}
}
