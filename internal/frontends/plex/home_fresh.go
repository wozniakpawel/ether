package plex

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Continue Watching and Up Next follow everything the viewer watches, and the Live TV
// rows the clock. Before a stored screen is shown they are built again, by the page's
// own build, which then makes nothing else. So they have their names, their order and
// their look.

const (
	upNextHubID = "tv.ondeck"
	// liveRowsID stands for all Live TV rows, whose producer has one read for them.
	liveRowsID = "livetv"
)

// continueRow reports a row of what the viewer has begun, on Home or on the page of
// a library.
func continueRow(id string) bool {
	switch id = rowHubID(id); id {
	case "home.continue", "home.ondeck", movedContinueHubID, "continueWatching":
		return true
	}
	return strings.Contains(id, ".inprogress.")
}

// upNextRow reports the row of the next episodes.
func upNextRow(id string) bool { return !continueRow(id) && producerStem(rowHubID(id)) == "ondeck" }

type homeRowsKey struct{}

// homeWants reports whether a page is built with the row that its producer calls id.
func homeWants(ctx context.Context, id string) bool {
	want, some := ctx.Value(homeRowsKey{}).(func(id string) bool)
	return !some || want(id)
}

// wholeHome is false while only some rows of a page are built.
func wholeHome(ctx context.Context) bool {
	_, some := ctx.Value(homeRowsKey{}).(func(id string) bool)
	return !some
}

var errHomeRowsPending = errors.New("plex: the rows are not ready")

// freshRows builds the rows of a stored screen that want takes, and returns them
// encoded as they stand in it.
func (s *Server) freshRows(r *http.Request, e *homeEntry, want func(id string) bool) (rows []encodedRow, err error) {
	defer func() {
		if v := recover(); v != nil {
			s.log.ErrorContext(r.Context(), "a row of an old Plex Home panicked", "panic", v, "stack", string(debug.Stack()))
			rows, err = nil, frontend.ErrNotAvailable
		}
	}()
	ctx := r.Context()
	pr := *FromContext(ctx)
	pr.versionErr = nil
	ctx = context.WithValue(withRequest(reqmemo.With(reqmemo.Detach(ctx)), &pr), homeRowsKey{}, want)
	r = r.WithContext(ctx)
	b := s.buildHomeScreen(r, e.build)
	if err := errors.Join(ctx.Err(), b.err, pr.versionErr); err != nil {
		return nil, err
	}
	if b.partial {
		return nil, errHomeRowsPending
	}
	if b.outcome == homeFailed {
		return nil, frontend.ErrNotAvailable
	}
	b.mc.Hub = slices.DeleteFunc(b.mc.Hub, func(row model.Hub) bool { return !want(row.HubIdentifier) })
	body, err := s.encodeResponse(r, b.mc)
	if err != nil {
		return nil, err
	}
	return encodedRows(body, pr.Format)
}
