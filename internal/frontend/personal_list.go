package frontend

import "context"

type PersonalList string

const (
	FavoritesList     PersonalList = "favorite"
	WatchlistList     PersonalList = "watchlist"
	NotInterestedList PersonalList = "not_interested"
)

// PersonalListPage is a window of unique saved identities in membership order.
// NextOffset refers to the membership window, including entries whose titles
// are missing or hidden. Zero marks the last page.
type PersonalListPage struct {
	Keys       []RatingKey
	NextOffset int
	// Saved watchlist entries can have metadata before they are in the catalogue.
	Titles map[RatingKey]Title
	Badges map[RatingKey]string
}

type PersonalListReader interface {
	PersonalList(context.Context, *Viewer, Device, PersonalList, PageQuery) (PersonalListPage, error)
}

// TitlesWatchedReader reports which titles a viewer has fully watched: a
// played movie, or a show with every aired episode played.
type TitlesWatchedReader interface {
	TitlesWatched(context.Context, *Viewer, []Title) (map[RatingKey]bool, error)
}

// WatchlistTotals counts a watchlist's movies and shows. Saved seasons and
// episodes count as shows.
type WatchlistTotals struct{ Movies, Shows int }

// WatchlistCounter counts the titles PersonalList pages of a watchlist without
// reading them, or only those the viewer has not finished. ErrNotAvailable
// means the list has to be read.
type WatchlistCounter interface {
	WatchlistCount(ctx context.Context, viewer *Viewer, unwatched bool) (WatchlistTotals, error)
}
