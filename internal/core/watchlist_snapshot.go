package core

import "errors"

// WatchlistSnapshot describes one source read. Titles are in upstream order.
// Observed counts upstream entries before filtering and catalogue resolution.
type WatchlistSnapshot struct {
	Titles   []Title
	Observed int
	Complete bool
	// Capped marks a valid prefix that can refresh observed titles.
	Capped bool
	// Unidentified holds the entries Titles leaves out because the source
	// gave no TMDB ID: their type and whatever IDs it did give.
	Unidentified []Title
}

// ErrTraktWatchlistFull is a Trakt watchlist write refused because the
// account is at its list limit (HTTP 420, Account Limit Exceeded).
var ErrTraktWatchlistFull = errors.New("trakt watchlist: account limit exceeded")
