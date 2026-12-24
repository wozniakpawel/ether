package mediabrowser

import (
	"cmp"
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

func (i *instance) facets(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, _, err := i.viewer(r)
		if err != nil || v == nil {
			http.Error(w, "Unauthorized", 401)
			return
		}
		if i.host.Experience == nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		// Ether keeps no favorites for people, genres or studios.
		if favoritesRequested(r) {
			jsonReply(w, i.queryResult([]any{}, 0, queryInt(r, "StartIndex", 0)))
			return
		}
		term := strings.TrimSpace(firstQuery(r, "SearchTerm"))
		if kind == "person" {
			// Read indexed credits even when the client supplies no name.
			if _, ok := i.host.Experience.(frontend.PeopleReader); ok {
				i.searchPersons(w, r, v, term)
				return
			}
		}
		queryKind := kind
		if kind == "musicgenre" {
			queryKind = "genre"
		}
		offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", 50)
		var page []frontend.FacetValue
		total := 0
		viewID := facetView(r)
		// The filter dialogs ask for a list without a Limit and show what they
		// get: that is the whole list, not its first page. A list over
		// maxPageSize names starts with the ones on the most titles; a request
		// for the rest (a StartIndex without a Limit, which these dialogs do
		// not send) goes on by name, so it can repeat or miss some.
		whole := kind != "person" && term == "" && len(route.Query(r.URL.Query(), "Limit")) == 0
		if whole {
			limit = maxPageSize
		}
		levelHint := ""
		if viewID != "" {
			if rawTypes := route.Query(r.URL.Query(), "IncludeItemTypes"); len(rawTypes) > 0 {
				parts := strings.Split(strings.TrimSpace(rawTypes[0]), ",")
				if len(parts) == 1 {
					levelHint = strings.TrimSpace(parts[0])
				}
			}
		}
		if shelf, personal := i.personalFacetShelf(r, v); personal {
			var values []frontend.FacetValue
			values, err = i.personalFacetValues(r.Context(), v, shelf, queryKind)
			if term != "" {
				folded := strings.ToLower(term)
				values = slices.DeleteFunc(values, func(f frontend.FacetValue) bool {
					return !strings.Contains(strings.ToLower(f.Title), folded)
				})
			}
			page, total = paging.Slice(values, offset, limit), len(values)
		} else if term != "" {
			page, total, err = i.searchFacetValues(r, v, viewID, levelHint, queryKind, term, offset, limit)
		} else if levelHint != "" {
			if lp, ok := i.host.Experience.(frontend.LevelFacetPager); ok {
				page, total, err = lp.FacetPageAtLevel(r.Context(), v, device(r), viewID, levelHint, queryKind, offset, limit)
			} else if lr, ok := i.host.Experience.(frontend.LevelFacetReader); ok {
				var facets []frontend.FacetValue
				facets, err = lr.FacetsAtLevel(r.Context(), v, device(r), viewID, levelHint, queryKind)
				page, total = paging.Slice(facets, offset, limit), len(facets)
			} else if pager, ok := i.host.Experience.(frontend.FacetPager); ok {
				page, total, err = pager.FacetPage(r.Context(), v, device(r), viewID, queryKind, offset, limit)
			} else {
				var facets []frontend.FacetValue
				facets, err = i.host.Experience.Facets(r.Context(), v, device(r), viewID, queryKind)
				page, total = paging.Slice(facets, offset, limit), len(facets)
			}
		} else if pager, ok := i.host.Experience.(frontend.FacetPager); ok {
			// A page of names and their count, not every studio listed
			// to slice fifty.
			page, total, err = pager.FacetPage(r.Context(), v, device(r), viewID, queryKind, offset, limit)
		} else {
			var facets []frontend.FacetValue
			facets, err = i.host.Experience.Facets(r.Context(), v, device(r), viewID, queryKind)
			page, total = paging.Slice(facets, offset, limit), len(facets)
		}
		if err != nil {
			i.logFacetFailure(kind, err)
			jsonReply(w, i.queryResult([]any{}, 0, offset))
			return
		}
		if whole && offset == 0 && total > len(page) {
			if used := i.mostUsedFacets(r, v, viewID, levelHint, queryKind); len(used) > 0 {
				page = used
			}
		}
		items := make([]any, 0, len(page))
		typeName := map[string]string{"genre": "Genre", "musicgenre": "MusicGenre", "studio": "Studio", "person": "Person", "tag": "Tag"}[kind]
		var numbers map[string]int32
		if kind != "person" && i.protocol == "emby" {
			keys := make([]string, len(page))
			for n, facet := range page {
				keys[n] = facet.Key
			}
			numbers = i.embyFacetNumbers(r.Context(), kind, keys)
		}
		for _, facet := range page {
			id := facet.ID
			if i.protocol == "emby" && kind != "person" {
				id = embyFacetFallback(kind, facet.Key)
				if compact := numbers[facet.Key]; compact > 0 {
					id = ids.Decimal(int64(compact))
				}
			}
			items = append(items, map[string]any{"Id": id, "Name": i.viewerFacet(r, kind, facet.Title), "Type": typeName, "ServerId": i.info.ID})
		}
		jsonReply(w, i.queryResult(items, total, offset))
	}
}

// mostUsedFacets is the values of a library's longest lists that a filter is
// likely to want, by name: the ones on the most titles. A catalogue names tens
// of thousands of studios, and its first thousand by name end within "A".
func (i *instance) mostUsedFacets(r *http.Request, v *frontend.Viewer, viewID, level, kind string) []frontend.FacetValue {
	reader, ok := i.host.Experience.(frontend.LibraryFacetCollections)
	if !ok || viewID == "" || (kind != "studio" && kind != "genre") {
		return nil
	}
	page, err := reader.LibraryFacetCollections(r.Context(), v, device(r), viewID, kind, "count", frontend.PageQuery{
		NamesOnly: true, Level: level, Limit: maxPageSize,
	})
	if err != nil {
		if !errors.Is(err, frontend.ErrNotFound) {
			i.logFacetFailure(kind, err)
		}
		return nil
	}
	values := make([]frontend.FacetValue, 0, len(page.Items))
	for _, item := range page.Items {
		values = append(values, frontend.FacetValue{ID: frontend.FacetID(kind, item.ID), Key: item.ID, Title: item.Name})
	}
	slices.SortFunc(values, func(a, b frontend.FacetValue) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)), cmp.Compare(a.Title, b.Title))
	})
	return values
}

// searchFacetValues searches the scoped facet vocabulary before pagination.
func (i *instance) searchFacetValues(r *http.Request, v *frontend.Viewer, viewID, level, kind, term string, offset, limit int) ([]frontend.FacetValue, int, error) {
	ctx := r.Context()
	if reader, ok := i.host.Experience.(frontend.LibraryFacetCollections); ok && viewID != "" && (kind == "studio" || kind == "genre") {
		page, err := reader.LibraryFacetCollections(ctx, v, device(r), viewID, kind, "name", frontend.PageQuery{
			NamesOnly: true, Query: term, Level: level, Offset: offset, Limit: limit,
		})
		if err == nil {
			values := make([]frontend.FacetValue, 0, len(page.Items))
			for _, item := range page.Items {
				values = append(values, frontend.FacetValue{ID: frontend.FacetID(kind, item.ID), Key: item.ID, Title: item.Name})
			}
			total := len(values)
			if total > 0 {
				total += max(offset, 0)
			}
			if page.More {
				total++
			}
			return values, total, nil
		}
		if !errors.Is(err, frontend.ErrNotFound) {
			return nil, 0, err
		}
	}
	var values []frontend.FacetValue
	var err error
	if pager, ok := i.host.Experience.(frontend.FacetPager); ok {
		// Keep global and optional-provider fallback vocabulary reads
		// bounded. The scoped catalogue search above handles deep pages.
		values, _, err = pager.FacetPage(ctx, v, device(r), viewID, kind, 0, 200)
	} else {
		values, err = i.host.Experience.Facets(ctx, v, device(r), viewID, kind)
	}
	term = strings.ToLower(term)
	values = slices.DeleteFunc(slices.Clone(values), func(f frontend.FacetValue) bool {
		return !strings.Contains(strings.ToLower(f.Title), term)
	})
	return paging.Slice(values, offset, limit), len(values), err
}

// searchPersons answers /Persons?searchTerm= from the people-name index:
// the people whose names match, visible to the viewer through at least one
// credited title, at most 100.
func (i *instance) searchPersons(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, term string) {
	q := frontend.ItemQuery{Offset: queryInt(r, "StartIndex", 0), Limit: queryInt(r, "Limit", 50)}
	i.writeSearchSequence(w, r, v, "", term, q, false, true)
}

// logFacetFailure records a genre/studio/person list that could not be
// built; the app is answered an empty list instead of an error.
func (i *instance) logFacetFailure(kind string, err error) {
	if i.host.Log != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, frontend.ErrNotFound) {
		i.host.Log.Warn("mediabrowser facet list unavailable", "frontend", i.protocol, "kind", kind, "err", err)
	}
}

func (i *instance) resolveFilters(r *http.Request, v *frontend.Viewer, q *frontend.ItemQuery) error {
	return i.resolveBrowseFilters(r, v, q, true)
}

func (i *instance) resolveBrowseFilters(r *http.Request, v *frontend.Viewer, q *frontend.ItemQuery, artistIDs bool) error {
	view := facetView(r)
	return i.resolveItemFacetFilters(r, q, artistIDs, func(kind, id string) (frontend.FacetValue, error) {
		return i.resolveFacetFilter(r, v, view, kind, id)
	})
}

func (i *instance) resolveItemFacetFilters(r *http.Request, q *frontend.ItemQuery, artistIDs bool, resolve func(string, string) (frontend.FacetValue, error)) error {
	q.Filter.Genres = i.storedGenres(r, q.Filter.Genres)
	var studios []string
	var people []int64
	if q.Filter.Person != 0 {
		people = append(people, q.Filter.Person)
	}
	for _, field := range []struct {
		name, kind string
	}{
		{"GenreIds", "genre"},
		{"StudioIds", "studio"},
		{"PersonIds", "person"},
		{"ArtistIds", "person"},
		{"AlbumArtistIds", "person"},
		{"ContributingArtistIds", "person"},
	} {
		artist := strings.HasSuffix(field.name, "ArtistIds")
		if artist && !artistIDs {
			continue
		}
		// The upstream Items endpoint resolves Studios in place of StudioIds.
		if field.kind == "studio" && (q.Filter.Studio != "" || len(q.Filter.Studios) > 0) {
			continue
		}
		for _, value := range route.Query(r.URL.Query(), field.name) {
			values := strings.Split(value, ",")
			if field.name == "StudioIds" || field.name == "PersonIds" {
				values = strings.FieldsFunc(value, func(c rune) bool { return c == ',' || c == '|' })
			}
			for _, id := range values {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				if artist {
					if _, err := ids.ParseRatingKeyGUID(id); err == nil {
						continue
					}
				}
				if folded := strings.ToLower(id); guidLike(folded) {
					id = strings.ReplaceAll(folded, "-", "")
				}
				facet, e := resolve(field.kind, id)
				if e != nil {
					return e
				}
				switch field.kind {
				case "genre":
					q.Filter.Genres = append(q.Filter.Genres, facet.Key)
				case "studio":
					if !slices.Contains(studios, facet.Key) {
						studios = append(studios, facet.Key)
					}
				case "person":
					n, e := strconv.ParseInt(facet.Key, 10, 64)
					if e != nil || n <= 0 {
						return strconv.ErrSyntax
					}
					if !slices.Contains(people, n) {
						people = append(people, n)
					}
				}
			}
		}
	}
	addStudios(&q.Filter, studios)
	switch {
	case len(people) == 1:
		q.Filter.Person = people[0]
	case len(people) > 1:
		// Ranked search supports an OR across all requested credit IDs.
		// A plugin browse page still accepts only one plugin person.
		if !slices.ContainsFunc(route.Query(r.URL.Query(), "SearchTerm"), func(term string) bool { return strings.TrimSpace(term) != "" }) {
			for _, n := range people {
				if frontend.IsPluginPersonID(n) {
					return strconv.ErrSyntax
				}
			}
		}
		q.Filter.Person = 0
		q.Filter.Credits = append(q.Filter.Credits, frontend.CreditFilter{People: people})
	}
	if q.Filter.Person == 0 && len(people) < 2 {
		for _, name := range itemTextList(route.Query(r.URL.Query(), "Artists")) {
			pid := frontend.PluginPersonID(name)
			fid := frontend.FacetID("person", strconv.FormatInt(pid, 10))
			facet, e := resolve("person", fid)
			if e != nil {
				return e
			}
			n, e := strconv.ParseInt(facet.Key, 10, 64)
			if e != nil || n <= 0 || (q.Filter.Person != 0 && q.Filter.Person != n) {
				return strconv.ErrSyntax
			}
			q.Filter.Person = n
		}
	}
	return nil
}

func (i *instance) personalFacetShelf(r *http.Request, v *frontend.Viewer) (personalShelf, bool) {
	number, err := ids.ParseGUID(ids.View, firstLibraryParent(r))
	if err != nil || !ids.PersonalView(number) {
		return personalShelf{}, false
	}
	shelf, _ := i.personalByNumber(r, v, number)
	return shelf, true
}

func (i *instance) personalFacetValues(ctx context.Context, v *frontend.Viewer, shelf personalShelf, kind string) ([]frontend.FacetValue, error) {
	reader, ok := i.host.Experience.(frontend.TitleSetFilterReader)
	if !ok {
		return nil, nil
	}
	return reader.TitleSetFacets(ctx, v, personalShelfKeys(shelf), kind)
}

func (i *instance) resolvePersonalFacet(r *http.Request, v *frontend.Viewer, shelf personalShelf, kind, id string) (frontend.FacetValue, error) {
	ctx := r.Context()
	if kind == "person" {
		if reader, ok := i.host.Experience.(frontend.TitleSetFilterReader); ok {
			key, err := reader.TitleSetPersonKey(ctx, id)
			return frontend.FacetValue{Key: strconv.FormatInt(key, 10)}, err
		}
		return frontend.FacetValue{}, frontend.ErrNotFound
	}
	if isEmbyFacetRef(id) && i.protocol == "emby" {
		refKind, name, err := i.embyFacetRef(ctx, id)
		if err != nil || (refKind != kind && !(kind == "genre" && refKind == "musicgenre")) {
			return frontend.FacetValue{}, frontend.ErrNotFound
		}
		id = frontend.FacetID(kind, name)
	}
	values, err := i.personalFacetValues(ctx, v, shelf, kind)
	if err != nil {
		return frontend.FacetValue{}, err
	}
	for _, facet := range values {
		if facet.ID == id {
			return facet, nil
		}
	}
	return frontend.FacetValue{}, frontend.ErrNotFound
}

func (i *instance) resolveFacetFilter(r *http.Request, viewer *frontend.Viewer, view, kind, id string) (frontend.FacetValue, error) {
	ctx := r.Context()
	if !isEmbyFacetRef(id) || i.protocol != "emby" || kind == "person" {
		return i.host.Experience.ResolveFacet(ctx, viewer, device(r), view, kind, id)
	}
	refKind, name, err := i.embyFacetRef(ctx, id)
	if err != nil || (refKind != kind && !(kind == "genre" && refKind == "musicgenre")) {
		return frontend.FacetValue{}, strconv.ErrSyntax
	}
	reader, ok := i.host.Experience.(frontend.NamedFacetLookup)
	if !ok {
		return frontend.FacetValue{}, frontend.ErrNotFound
	}
	return reader.LookupNamedFacet(ctx, viewer, view, refKind, name)
}

// writeFacetItem answers detail requests for Emby's compact named facet IDs.
func (i *instance) writeFacetItem(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, id string) {
	kind, name, err := i.embyFacetRef(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	title, ok := i.lookupFacetName(r, v, kind, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	i.writeFacetDetail(w, id, i.viewerFacet(r, kind, title), kind)
}

// writeFacetIDItem answers a detail request for a studio or genre id. Jellyfin
// Web reads the item behind a studio or genre link before it lists that
// studio's or genre's titles, and waits on that read. The vocabulary holds the
// names of every library, so a name is given only to a viewer whose own list
// has a title under it.
func (i *instance) writeFacetIDItem(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, wireID string) bool {
	id := strings.ToLower(wireID)
	if !guidLike(id) || i.host.Experience == nil {
		return false
	}
	id = strings.ReplaceAll(id, "-", "")
	for _, kind := range []string{"studio", "genre"} {
		facet, err := i.host.Experience.ResolveFacet(r.Context(), v, device(r), "", kind, id)
		if err != nil || facet.Title == "" {
			continue
		}
		q := frontend.ItemQuery{Limit: 1, NoTotal: true, Recursive: true, MediaBrowserTypes: true}
		if kind == "studio" {
			q.Filter.Studio = facet.Key
		} else {
			q.Filter.Genres = []string{facet.Key}
		}
		page, err := i.host.Experience.LibraryItems(r.Context(), v, device(r), "", q)
		if err == nil && len(page.Items) > 0 {
			i.writeFacetDetail(w, wireID, facet.Title, kind)
			return true
		}
	}
	return false
}

func (i *instance) lookupFacetName(r *http.Request, viewer *frontend.Viewer, kind, name string) (string, bool) {
	reader, ok := i.host.Experience.(frontend.NamedFacetLookup)
	if !ok || name == "" || len(name) > 1024 {
		return "", false
	}
	facet, err := reader.LookupNamedFacet(r.Context(), viewer, facetView(r), kind, name)
	return facet.Title, err == nil && facet.Title != ""
}

func (i *instance) facetByName(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, _, err := i.viewer(r)
		if err != nil || v == nil {
			http.Error(w, "Unauthorized", 401)
			return
		}
		names := []string{r.PathValue("name")}
		if kind != "studio" {
			names = i.storedGenres(r, names)
		}
		var title string
		var ok bool
		for _, name := range names {
			if title, ok = i.lookupFacetName(r, v, kind, name); ok {
				break
			}
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		id := embyFacetFallback(kind, title)
		if compact, err := i.embyFacetNumber(r.Context(), kind, title); err == nil && compact > 0 {
			id = ids.Decimal(int64(compact))
		}
		i.writeFacetDetail(w, id, i.viewerFacet(r, kind, title), kind)
	}
}

func (i *instance) writeFacetDetail(w http.ResponseWriter, id, title, kind string) {
	typeName := map[string]string{"genre": "Genre", "musicgenre": "MusicGenre", "studio": "Studio", "tag": "Tag"}[kind]
	jsonReply(w, map[string]any{"Id": id, "Name": title, "Type": typeName, "ServerId": i.info.ID, "IsFolder": true,
		"UserData": i.userDataDTO(id, frontend.WatchStatus{})})
}

// favoriteFilter reads both MediaBrowser forms of the favorite filter.
func favoriteFilter(r *http.Request) *bool {
	query := r.URL.Query()
	for _, raw := range route.Query(query, "Filters") {
		for _, filter := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(filter), "IsFavorite") {
				value := true
				return &value
			}
		}
	}
	for _, raw := range route.Query(query, "IsFavorite") {
		if value, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
			return &value
		}
	}
	return nil
}

func favoritesRequested(r *http.Request) bool {
	filter := favoriteFilter(r)
	return filter != nil && *filter
}

// addStudios unions names and resolved IDs, keeping the indexed path for a single studio.
func addStudios(f *frontend.Filter, studios []string) {
	if len(studios) == 0 {
		return
	}
	all := slices.Clone(f.Studios)
	if f.Studio != "" {
		all = append(all, f.Studio)
	}
	for _, studio := range studios {
		if studio != "" && !slices.Contains(all, studio) {
			all = append(all, studio)
		}
	}
	switch len(all) {
	case 1:
		f.Studio, f.Studios = all[0], nil
	default:
		f.Studio, f.Studios = "", all
	}
}
