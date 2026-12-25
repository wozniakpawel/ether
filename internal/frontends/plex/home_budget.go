package plex

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// withPageReadValues retains earlier read facts while using the deadline of
// the phase that will consume them.
func withPageReadValues(work, source context.Context) context.Context {
	return pageReadContext{Context: work, values: context.WithoutCancel(source)}
}

type pageReadContext struct {
	context.Context
	values context.Context
}

func (c pageReadContext) Value(key any) any { return c.values.Value(key) }

// Prime candidate facts before individual shelves select membership.
func (s *Server) preloadHomeRowFacts(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if loader, ok := s.catalog().(frontend.RowFactsLoader); ok && len(candidates) > 0 {
		loader.LoadRowFacts(ctx, candidates)
	}
	if len(candidates) == 0 {
		return ctx
	}
	return s.prepareHomeVisibility(ctx, pr, candidates)
}

func (s *Server) prepareHomeVisibility(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if policy, ok := s.policy().(frontend.VisibilityEvidencePreparer); ok && len(candidates) > 0 {
		ctx = policy.PrepareVisibilityEvidence(ctx, pr.User, candidates)
	}
	// Each shelf checks its cards against Local folders libraries. Read
	// that admission for every shelf's candidates at once.
	return s.visibilityCtx(ctx).PrepareLocalMovies(ctx, pr.User, candidates)
}

func (s *Server) prepareHomeHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) hubRender {
	page := s.prepareHub(ctx, pr, hs, hc, vis)
	if page.paint == nil {
		page.paint = func(context.Context) model.Hub { return model.Hub{} }
	}
	return page
}

// Variant rendering records errors on the request for ordinary metadata
// pages. A failed shelf must leave its siblings' request state usable.
func readPaintedHomeHub(ctx context.Context, pr *Request, paint func(context.Context) model.Hub) (row model.Hub) {
	if !buildingHomeScreen(ctx) {
		return paint(ctx)
	}
	previous := pr.versionErr
	defer func() {
		pr.versionErr = previous
		if v := recover(); v != nil {
			slog.ErrorContext(ctx, "Plex Home row panicked", "panic", v, "stack", string(debug.Stack()))
			homeRowLeftOut(ctx, 0)
			row = model.Hub{}
		}
	}()
	row = paint(ctx)
	if pr.versionErr != nil {
		homeRowLeftOut(ctx, 0)
		return model.Hub{}
	}
	return row
}

// paintHomePages paints pages that share their reads. Those that are late may be left
// out, each by itself: one that hangs does not keep the others.
func (s *Server) paintHomePages(ctx context.Context, pr *Request, pages []hubRender, late map[int]*homeLateRow) []model.Hub {
	if !buildingHomeScreen(ctx) {
		return s.paintHubPages(ctx, pr, pages)
	}
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	rows := make([]model.Hub, len(pages))
	slotsByRow := make([]slotMediaPage, len(pages))
	var refs []frontend.VariantRef
	painted := map[*homeLateRow]bool{} // to its end
	for i := range pages {
		row := late[i]
		if row != nil {
			if len(painted) == 0 {
				homeRowsPainted(ctx)
				for _, row := range late {
					row.goOn()
				}
			}
			painted[row] = false
		}
		rows[i] = readPaintedHomeHub(row.context(ctx), pr, func(ctx context.Context) model.Hub {
			rowBatch := batch
			rowBatch.slots = &slotsByRow[i]
			return pages[i].paint(context.WithValue(ctx, hubTitlePageKey{}, rowBatch))
		})
		if row != nil && late[i+1] != row {
			painted[row] = row.done()
		}
		if ctx.Err() != nil {
			break
		}
	}
	for i, row := range late {
		if !painted[row] {
			rows[i] = model.Hub{}
		}
	}
	for i, row := range rows {
		if row.HubIdentifier != "" {
			refs = append(refs, slotsByRow[i].refs...)
		}
	}
	if len(refs) > 0 {
		// One read supplies the IDs for every painted card.
		ids, err := s.variantIDsFor(ctx, refs)
		failures := 0 // in a row: a database that is gone is not asked for every row
		for i := range rows {
			slots := &slotsByRow[i]
			if rows[i].HubIdentifier == "" || len(slots.refs) == 0 {
				continue
			}
			ids := ids
			if err != nil {
				// What broke the read for all rows may concern only one.
				rowErr := err
				if failures < 2 {
					ids, rowErr = s.variantIDsFor(ctx, slots.refs)
				}
				if rowErr != nil {
					failures++
					s.log.Warn("Plex Home row left out", "row", rows[i].HubIdentifier, "err", rowErr)
					homeRowLeftOut(ctx, 0)
					rows[i] = model.Hub{}
					continue
				}
				failures = 0
			}
			for _, finish := range slots.finish {
				finish(ctx, ids)
			}
		}
	}

	return rows
}

// homeRowUnread reports an error that only says a row could not be read. Any
// other is about what the viewer may see, or a library that is gone, and stops
// the page.
func homeRowUnread(err error) bool {
	return pluginShelfErrorStatus(err) == http.StatusServiceUnavailable && !errors.Is(err, frontend.ErrPolicyUnconfirmed)
}

// pluginPageError is what a failed read of a plugin library's rows means for a
// page of this library that has rows of its own.
func pluginPageError(ctx context.Context, err error, rows int) error {
	if err == nil || ctx.Err() != nil || rows == 0 || !homeRowUnread(err) {
		return err
	}
	homeRowLeftOut(ctx, 0)
	return nil
}

// homeRowLeftOut marks a screen that lacks a row. Nobody keeps it, or only the
// server and for so long. A refresh behind a stored screen never takes its place.
func homeRowLeftOut(ctx context.Context, keep time.Duration) {
	frontend.ReportHomeWorkPending(ctx)
	responseexpiry.From(ctx).MarkUnread()
	until := responseexpiry.Never
	if keep > 0 && ctx.Value(homeRefreshKey{}) == nil {
		until = time.Now().Add(keep)
	}
	responseexpiry.Note(ctx, until)
}

const (
	// homePagesAtOnce is how many rows are prepared and painted together. They
	// share their reads.
	homePagesAtOnce = 24
	// homeRowsAlways is how many rows even the slowest screen shows.
	homeRowsAlways = 6
)

// paintHomeRows prepares and paints the rows of a screen in the given order. The
// pages of one group are the pieces of one row. When the time is up, the rows
// that are not done stay empty. above is how many rows were painted before these:
// with one of them there is something to show, so all of these may be left out.
func (s *Server) paintHomeRows(ctx context.Context, pr *Request, above int, pages []hubRender, groups [][]int, prepare func(context.Context, int) hubRender) []model.Hub {
	rows := make([]model.Hub, len(pages))
	apart := homePaintsApart(ctx) // the first rows by themselves
	for next := 0; next < len(groups); {
		first := next
		part, done := ctx, func() bool { return true }
		if above > 0 || first >= homeRowsAlways {
			var ok bool
			if part, done, ok = homePart(ctx); !ok {
				return rows
			}
		}
		var chunk []hubRender
		var at []int
		var late map[int]*homeLateRow // the pages that may be left out, of those that share their reads with the first rows
		for ; next < len(groups) && len(at) < homePagesAtOnce; next++ {
			if above+next >= homeRowsAlways && !homeStep(ctx) {
				groups = groups[:next]
				break
			}
			if next-first >= homeRowsAlways && (homeIsSlow(ctx) || above+first == 0 && apart) {
				break // paint what there is before the time is up
			}
			var row *homeLateRow
			if above+first == 0 && next >= homeRowsAlways {
				row = newHomeLateRow(ctx)
			}
			inTime := row.context(part)
			for _, i := range groups[next] {
				if pages[i].paint == nil {
					pages[i] = prepare(inTime, i)
				}
			}
			if !row.prepared() {
				row.done()
				continue // it is not on this screen
			}
			for _, i := range groups[next] {
				if row != nil {
					if late == nil {
						late = map[int]*homeLateRow{}
					}
					late[len(chunk)] = row
				}
				chunk, at = append(chunk, pages[i]), append(at, i)
			}
		}
		painted := s.paintHomePages(part, pr, chunk, late)
		if !done() {
			return rows
		}
		for n, row := range painted {
			rows[at[n]], pages[at[n]] = row, chunk[n]
		}
		homeRowsPainted(ctx)
	}
	return rows
}

// paintedGroups counts the rows that have something on them.
func paintedGroups(rows []model.Hub, groups [][]int) (n int) {
	for _, group := range groups {
		if slices.ContainsFunc(group, func(i int) bool { return rows[i].HubIdentifier != "" }) {
			n++
		}
	}
	return n
}

// liveHomePart is liveHomeRows, or nothing when the time is up.
func (s *Server) liveHomePart(ctx context.Context, r *http.Request, count int) ([]model.Hub, error) {
	part, done, ok := homePart(ctx)
	if !ok {
		return nil, nil
	}
	rows, err := s.liveHomeRows(r.WithContext(part), count)
	if !done() {
		return nil, ctx.Err()
	}
	return rows, err
}

// playlistsHomePart is the same for the row of playlists.
func (s *Server) playlistsHomePart(ctx context.Context, pr *Request, count int) (model.Hub, bool) {
	part, done, ok := homePart(ctx)
	if !ok {
		return model.Hub{}, false
	}
	row, _, ok := s.playlistsHubProjection(part, pr, count)
	return row, done() && ok
}

// homePagePlace says where on the screen a page belongs: its row, and the place
// of that row in its library's list. Each library brings a piece of the same row.
type homePagePlace struct {
	row  string
	rank int
	id   string // the producer's name for it
}

// homeRowGroups orders the pages of all libraries row by row, the first rows
// first, with the pieces of a row together.
func homeRowGroups(ctx context.Context, places []homePagePlace) [][]int {
	rank := map[string]int{}
	pieces := map[string][]int{}
	var order []string
	for i, place := range places {
		if !homeWants(ctx, place.id) {
			continue
		}
		if old, ok := rank[place.row]; !ok {
			order = append(order, place.row)
			rank[place.row] = place.rank
		} else {
			rank[place.row] = min(old, place.rank)
		}
		pieces[place.row] = append(pieces[place.row], i)
	}
	slices.SortStableFunc(order, func(a, b string) int { return rank[a] - rank[b] })
	groups := make([][]int, len(order))
	for i, row := range order {
		groups[i] = pieces[row]
	}
	return groups
}
