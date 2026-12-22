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
	// Programmes of the guide whose shown name is not what was typed come after
	// this many titles: behind the films and series meant, on the first page.
	searchUnnamedAfter = 5
)

// A mixed result has these consecutive sections: live, exact titles, people,
// further titles, programmes found by another text than their name (unnamed),
// and the remaining titles. The title sections share one contiguous source
// range, so there is only one title page to render. A request that names types
// has no unnamed section: its programmes are all in live.
type searchSequencePage struct {
	live      []any
	titles    []frontend.Title
	people    []frontend.PersonDetail
	unnamed   []any
	exact     int // the people come before this title of the page
	unnamedAt int // the unnamed programmes come before this one
	total     int
	pending   bool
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
		for _, section := range [][]any{page.live, page.unnamed} {
			for _, raw := range section {
				if dto, ok := raw.(map[string]any); ok {
					dto["ItemId"] = dto["Id"]
				}
			}
		}
		titles := i.titleSearchHints(r, v, page.titles)
		items := append([]any{}, page.live...)
		items = append(items, titles[:page.exact]...)
		items = append(items, people...)
		items = append(items, titles[page.exact:page.unnamedAt]...)
		items = append(items, page.unnamed...)
		items = append(items, titles[page.unnamedAt:]...)
		if r.Context().Err() != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		perftrace.CataloguePhase(r.Context(), "search_hints_response")
		i.replyItems(w, r, map[string]any{"SearchHints": items, "TotalRecordCount": page.total})
		return
	}
	titles := i.renderTitlePage(r, v, page.titles, 0, "", titlePageInsert{page.exact, people}, titlePageInsert{page.unnamedAt, page.unnamed})
	items := append(page.live, titles...)
	i.replyItems(w, r, i.queryResult(items, page.total+len(titles)-len(page.titles)-len(people)-len(page.unnamed), q.Offset))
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
	// Infuse opens mixed search hits directly. Return playable airings
	// after the library instead of routing it through catch-up folders.
	libraryFirst := i.protocol == "jellyfin" && !hints && len(q.Types) == 0 &&
		len(q.UnservedTypes) == 0 && len(q.ExcludedTypes) == 0 && isInfuseRequest(r)
	var liveRead <-chan liveSearchFound
	if includeMedia && !personsEndpoint && !onlyPeople {
		sources := planLiveSearch(r, q)
		sources.airings = sources.catchUp && libraryFirst
		liveRead = startSearchSequenceRead(ctx, hints, "search_hints_live", func(ctx context.Context) liveSearchFound {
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
	var live, unnamed []any
	if peopleRead != nil {
		searchHintsPhase(ctx, hints, "search_hints_wait_people")
		people = frontend.ReadSearchResult(ctx, peopleRead)
	}
	if personsEndpoint || onlyPeople {
		page.people = peopleInSearchRange(people, 0, start, end)
		page.total = len(people)
		return page, nil
	}
	insertAfter := searchUnnamedAfter
	if liveRead != nil {
		searchHintsPhase(ctx, hints, "search_hints_wait_live")
		found := frontend.ReadSearchResult(ctx, liveRead)
		live, unnamed = found.named, found.unnamed
		if libraryFirst {
			live, unnamed = nil, append(live, unnamed...)
			insertAfter = end // capped at the actual library total below
		} else if len(q.Types) > 0 || len(q.UnservedTypes) > 0 || !includeMedia {
			live, unnamed = append(live, unnamed...), nil
		}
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
		position = max(0, position-len(live))
		position -= min(len(people), max(0, position-exact))
		return position - min(len(unnamed), max(0, position-max(exact, insertAfter)))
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
	unnamedAfter := min(max(exact, insertAfter), max(exact, result.Page.Total))
	unnamedStart := len(live) + len(people) + unnamedAfter
	from = max(start, unnamedStart)
	page.unnamed = paging.Slice(unnamed, from-unnamedStart, max(0, end-from))
	page.unnamedAt = min(len(page.titles), max(page.exact, unnamedAfter-titleStart))
	page.total = len(live) + len(people) + len(unnamed) + result.Page.Total
	return page, nil
}

func peopleInSearchRange(people []frontend.PersonDetail, position, start, end int) []frontend.PersonDetail {
	from := max(0, start-position)
	return paging.Slice(people, from, max(0, end-position-from))
}
