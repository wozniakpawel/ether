package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const (
	searchPeoplePool        = 100
	searchPeopleSuggestions = 4
)

// A mixed result has four consecutive sections: live, exact titles, people,
// and remaining titles. The two title sections share one contiguous source
// range, so there is only one title page to render.
type searchSequencePage struct {
	live    []any
	titles  []frontend.Title
	people  []frontend.PersonDetail
	exact   int
	total   int
	pending bool
}

func (i *instance) writeSearchSequence(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, token, term string, q frontend.ItemQuery, hints, personsEndpoint bool) {
	r = r.WithContext(frontend.WithSearchMemo(frontend.WithPublishedAvailability(reqmemo.WithPageSnapshot(r.Context()))))
	page, err := i.searchSequence(r, v, token, term, q, hints, personsEndpoint)
	if err != nil || hints && r.Context().Err() != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	searchHintsPhase(r.Context(), hints, "search_hints_assembly")
	if !beginItemPage(w, r) {
		return
	}
	if page.pending {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Ether-Search-Pending", "true")
		w.Header().Set("X-Ether-Total-Exact", "false")
	}
	people := i.renderSearchPeople(r, page.people, hints)
	if hints {
		perftrace.CataloguePhase(r.Context(), "search_hints_artwork")
		for _, raw := range page.live {
			if dto, ok := raw.(map[string]any); ok {
				dto["ItemId"] = dto["Id"]
			}
		}
		titles := i.titleSearchHints(r, v, page.titles)
		items := append([]any{}, page.live...)
		items = append(items, titles[:page.exact]...)
		items = append(items, people...)
		items = append(items, titles[page.exact:]...)
		if r.Context().Err() != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		perftrace.CataloguePhase(r.Context(), "search_hints_response")
		if i.replyItems(w, r, map[string]any{"SearchHints": items, "TotalRecordCount": page.total}) {
			i.listSearchResults(r, v, page.titles)
		}
		return
	}
	titles := i.renderTitlePage(r, v, page.titles, 0, "", page.exact, people)
	items := append(page.live, titles...)
	if i.replyItems(w, r, i.queryResult(items, page.total+len(titles)-len(page.titles)-len(people), q.Offset)) {
		i.listSearchResults(r, v, page.titles)
	}
}

func searchHintsPhase(ctx context.Context, hints bool, phase string) {
	if hints {
		perftrace.CataloguePhase(ctx, phase)
	}
}

func startSearchSequenceRead[T any](ctx context.Context, hints bool, phase string, read func(context.Context) T) <-chan T {
	if !hints {
		return frontend.StartSearchRead(ctx, read)
	}
	return frontend.StartSearchRead(ctx, func(ctx context.Context) T {
		ctx, finish := perftrace.WithCatalogueBranch(ctx, phase)
		defer finish()
		return read(ctx)
	})
}

func (i *instance) searchSequence(r *http.Request, v *frontend.Viewer, token, term string, q frontend.ItemQuery, hints, personsEndpoint bool) (searchSequencePage, error) {
	var page searchSequencePage
	start, end := paging.Bounds(maxPageOffset+maxPageSize, q.Offset, q.Limit)
	term = strings.TrimSpace(term)
	if term == "" && !personsEndpoint {
		return page, nil
	}
	onlyPeople, _ := personTypesOnly(q)
	explicitPeople := personsEndpoint || slices.Contains(q.UnservedTypes, "person")
	implicitPeople := hints && len(q.Types) == 0 && len(q.UnservedTypes) == 0
	wantPeople := (explicitPeople || implicitPeople) && !personExcluded(q) &&
		(q.Favorite == nil || !*q.Favorite) && (!hints || queryBool(r, "IncludePeople", true))
	ctx := r.Context()
	includeMedia := !hints || queryBool(r, "IncludeMedia", true)
	var liveRead <-chan []any
	if includeMedia && !personsEndpoint && !onlyPeople {
		sources := planLiveSearch(r, q)
		liveRead = startSearchSequenceRead(ctx, hints, "search_hints_live", func(ctx context.Context) []any {
			return i.liveSearchItems(r.WithContext(ctx), v, token, term, sources)
		})
	}
	var peopleRead <-chan []frontend.PersonDetail
	if reader, ok := i.host.Experience.(frontend.PeopleReader); ok && wantPeople && utf8.RuneCountInString(term) <= 200 {
		pool := searchPeopleSuggestions
		if explicitPeople {
			pool = searchPeoplePool
		}
		peopleQuery := i.peopleQuery(r, v, term, pool)
		peopleQuery.IndexedOnly = true
		peopleRead = startSearchSequenceRead(ctx, hints, "search_hints_people", func(ctx context.Context) []frontend.PersonDetail {
			found, err := reader.People(ctx, v, device(r), peopleQuery)
			if err != nil {
				i.logFacetFailure("person", err)
				return nil
			}
			people := make([]frontend.PersonDetail, 0, min(pool, len(found)))
			for _, person := range found {
				// Jellyfin clients decode both IDs in hints as UUIDs.
				if hints && i.protocol == "jellyfin" && !guidLike(person.ID) {
					continue
				}
				people = append(people, person)
				if len(people) == pool {
					break
				}
			}
			return people
		})
	}
	q.Filter.Query = ""
	box := searchesBoxSets(r, q)
	titlesWithBoxSets := box && searchesTitlesWithBoxSets(r, q)
	read := func(query frontend.ItemQuery, request *http.Request) (frontend.SearchPage, error) {
		result, err := i.searchPage(request, v, term, query, box, titlesWithBoxSets)
		if errors.Is(err, frontend.ErrNotFound) {
			return frontend.SearchPage{}, nil
		}
		return result, err
	}

	type titleRead struct {
		page frontend.SearchPage
		err  error
	}
	startTitles := func(query frontend.ItemQuery) <-chan titleRead {
		return startSearchSequenceRead(ctx, hints, "search_hints_titles", func(ctx context.Context) titleRead {
			page, err := read(query, r.WithContext(ctx))
			return titleRead{page, err}
		})
	}
	var resultRead <-chan titleRead
	if start == 0 && end > 0 && includeMedia && !personsEndpoint && !onlyPeople && !liveSearchTypesOnly(r) {
		first := q
		first.Offset, first.Limit = 0, end
		resultRead = startTitles(first)
	}
	var people []frontend.PersonDetail
	var live []any
	if peopleRead != nil {
		searchHintsPhase(ctx, hints, "search_hints_wait_people")
		people = frontend.ReadSearchResult(ctx, peopleRead)
	}
	if personsEndpoint || onlyPeople {
		page.people = peopleInSearchRange(people, 0, start, end)
		page.total = len(people)
		return page, nil
	}
	if liveRead != nil {
		searchHintsPhase(ctx, hints, "search_hints_wait_live")
		live = frontend.ReadSearchResult(ctx, liveRead)
	}
	if !includeMedia || liveSearchTypesOnly(r) {
		page.live = paging.Slice(live, start, end-start)
		page.people = peopleInSearchRange(people, len(live), start, end)
		page.total = len(live) + len(people)
		return page, nil
	}

	// Read the union of the title ranges for people before or after the
	// exact matches. The returned rank supplies the actual insertion point.
	titlePosition := func(position, exact int) int {
		personStart := len(live) + exact
		return max(0, position-len(live)-min(len(people), max(0, position-personStart)))
	}
	titleQuery := q
	from, to := titlePosition(start, 0), titlePosition(end, end)
	titleQuery.Offset, titleQuery.Limit = from, to-from
	if titleQuery.Limit == 0 {
		titleQuery.Offset, titleQuery.Limit = 0, 1
		titleQuery.CountOnly = true
	}
	if resultRead == nil {
		resultRead = startTitles(titleQuery)
	} else {
		titleQuery.Offset = 0
	}
	searchHintsPhase(ctx, hints, "search_hints_wait_titles")
	answer, err := frontend.AwaitSearchRead(ctx, resultRead)
	if err != nil {
		return page, err
	}
	if answer.err != nil {
		return page, answer.err
	}
	result := answer.page
	page.pending = result.Pending
	exact := 0
	if len(people) > 0 && q.Limit > 0 {
		if result.ExactTitlePrefix != nil {
			exact = *result.ExactTitlePrefix
		} else {
			for _, hit := range result.Rank {
				if !hit.ExactTitle {
					break
				}
				exact++
			}
		}
	}
	personStart := len(live) + exact
	titleStart, titleEnd := titlePosition(start, exact), titlePosition(end, exact)
	page.live = paging.Slice(live, start, end-start)
	page.people = peopleInSearchRange(people, personStart, start, end)
	if titleEnd > titleStart {
		page.titles = paging.Slice(result.Page.Items, max(0, titleStart-titleQuery.Offset), titleEnd-titleStart)
	}
	page.exact = min(len(page.titles), max(0, exact-titleStart))
	page.total = len(live) + len(people) + result.Page.Total
	return page, nil
}

func peopleInSearchRange(people []frontend.PersonDetail, position, start, end int) []frontend.PersonDetail {
	from := max(0, start-position)
	return paging.Slice(people, from, max(0, end-position-from))
}
