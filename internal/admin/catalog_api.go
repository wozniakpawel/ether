package admin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// Catalogue helpers for the Collection Studio and the TMDB image proxy.

// CatalogHelper backs /ether/api/catalog/*. Implemented by
// internal/collections.
type CatalogHelper interface {
	SearchTitles(ctx context.Context, q string, t core.MediaType, limit int) ([]core.Title, error)
	// Facets: genre, decade, contentRating, studio, country, language.
	Facets(ctx context.Context, t core.MediaType, facet string) ([]core.FacetValue, error)
	// Lookup kinds: person, keyword, company, network, collection, watchProvider.
	Lookup(ctx context.Context, kind, q, region string) ([]core.LookupResult, error)
	TitleDetail(ctx context.Context, key core.RatingKey) (*core.Title, error)
}

// CatalogExternal names titles by their IMDb ids.
type CatalogExternal interface {
	TitlesByIMDB(ctx context.Context, ids []string) []core.Title
}

// handleCatalogExternal resolves ?imdb=tt1,tt2 (at most 24) to title cards.
func (h *Handler) handleCatalogExternal(w http.ResponseWriter, r *http.Request) {
	ext, ok := h.deps.CatalogHelper.(CatalogExternal)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Catalog lookup is unavailable")
		return
	}
	var ids []string
	for _, id := range strings.Split(r.URL.Query().Get("imdb"), ",") {
		if id = strings.TrimSpace(id); strings.HasPrefix(id, "tt") && len(id) <= 16 {
			ids = append(ids, id)
		}
		if len(ids) == 24 {
			break
		}
	}
	type card struct {
		TitleCard
		IMDBID string `json:"imdbId"`
	}
	items := []card{}
	for _, t := range ext.TitlesByIMDB(r.Context(), ids) {
		items = append(items, card{h.cardFor(r, t), t.IDs.IMDB})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// CatalogBrowser exposes paginated local browsing without a remote TMDB search.
type CatalogBrowser interface {
	BrowseTitles(context.Context, core.BrowseQuery) (core.Page, error)
}

func (h *Handler) handleCatalogBrowse(w http.ResponseWriter, r *http.Request) {
	browser, ok := h.deps.CatalogHelper.(CatalogBrowser)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Catalog browsing is unavailable")
		return
	}
	p := r.URL.Query()
	q := core.BrowseQuery{Limit: 48, Sort: core.SortPopularity, Desc: true, CursorPage: true, NoTotal: true}
	if visibility := p.Get("ruleVisibility"); visibility != "" {
		if visibility != "shown" && visibility != "hidden" {
			writeError(w, 400, "invalid_filter", "Invalid visibility")
			return
		}
		q.Filter.RuleVisibility = visibility
		q.Filter.PreviewFallback = p.Get("ruleFallback")
		if err := json.Unmarshal([]byte(p.Get("rules")), &q.Filter.PreviewRules); err != nil {
			writeError(w, 400, "invalid_filter", "Invalid rules")
			return
		}
		q.Filter.PreviewRules, _ = libraryfilter.PreviewableRules(q.Filter.PreviewRules)
		if _, err := libraryfilter.CompilePolicy(q.Filter.PreviewRules, q.Filter.PreviewFallback); err != nil {
			writeError(w, 400, "invalid_filter", "Invalid rules")
			return
		}
	}
	if err := decodeCatalogFilter(p.Get("filter"), &q.Filter); err != nil {
		writeError(w, 400, "invalid_filter", err.Error())
		return
	}
	if p.Has("type") {
		q.Filter.Type = mediaTypeParam(p.Get("type"))
	}
	q.Filter.LocalOnly = true
	if rawLib := p.Get("libraryId"); rawLib != "" {
		libID, err := strconv.ParseInt(rawLib, 10, 64)
		if err != nil || libID <= 0 {
			writeError(w, 400, "invalid_filter", "Invalid library id")
			return
		}
		if h.deps.LibraryBrowseFilter != nil {
			sf, err := h.deps.LibraryBrowseFilter(r.Context(), core.LibraryID(libID), q.Filter)
			if err != nil {
				writeError(w, 404, "not_found", "Library not found")
				return
			}
			q.Filter = sf
		}
		q.Filter.LibraryScopeID = core.LibraryID(libID)
	}

	if p.Has("q") {
		q.Filter.Query = strings.TrimSpace(p.Get("q"))
	}
	if genre := p.Get("genre"); genre != "" {
		q.Filter.Genres = []string{genre}
	}
	if waiting := p.Get("waiting"); waiting == "1" || waiting == "true" {
		q.Filter.Type = core.TypeMovie
		if h.deps.WaitingReleaseKeys != nil {
			q.Filter.IncludeKeys = h.deps.WaitingReleaseKeys(r.Context())
			if q.Filter.IncludeKeys == nil {
				q.Filter.IncludeKeys = []core.RatingKey{}
			}
		} else {
			q.Filter.IncludeKeys = []core.RatingKey{}
		}
	}
	if decade := p.Get("decade"); decade != "" {
		year, err := strconv.Atoi(decade)
		if err != nil || year < 1800 || year > 2200 || year%10 != 0 {
			writeValidationError(w, []FieldError{{Field: "decade", Message: "Choose a valid decade"}})
			return
		}
		q.Filter.YearFrom, q.Filter.YearTo = year, year+9
	}
	if sort := p.Get("sort"); sort != "" {
		switch core.SortOrder(sort) {
		case core.SortPopularity, core.SortRating, core.SortReleased, core.SortAdded, core.SortTitle, core.SortYear, core.SortDuration, core.SortUpdated:
			q.Sort = core.SortOrder(sort)
			q.Desc = q.Sort != core.SortTitle
		default:
			writeValidationError(w, []FieldError{{Field: "sort", Message: "Unknown catalog sort"}})
			return
		}
	}
	if p.Has("desc") {
		q.Desc = p.Get("desc") == "1"
	}
	if secondary := p.Get("secondarySort"); secondary != "" {
		if !catalogSortValid(core.SortOrder(secondary)) {
			writeError(w, 400, "invalid_filter", "Unknown secondary sort")
			return
		}
		q.SecondarySorts = []core.SortSpec{{Sort: core.SortOrder(secondary), Desc: p.Get("secondaryDesc") == "1"}}
	}
	for _, field := range []string{"offset", "limit"} {
		if raw := p.Get(field); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || (field == "limit" && (n == 0 || n > 100)) {
				writeValidationError(w, []FieldError{{Field: field, Message: "Invalid page bounds"}})
				return
			}
			if field == "offset" {
				q.Offset = n
			} else {
				q.Limit = n
			}
		}
	}
	if p.Get("describe") == "1" {
		h.writeCatalogDescription(w, r, q.Filter, browser)
		return
	}
	if p.Get("countOnly") == "1" {
		if c, ok := h.deps.CatalogHelper.(interface {
			ConsoleCount(context.Context, core.Filter) (int, bool, error)
		}); ok {
			total, pending, err := c.ConsoleCount(r.Context(), q.Filter)
			if err != nil {
				h.writeServiceError(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"total": total, "pending": pending, "totalExact": !pending})
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Catalog counts are unavailable")
		return
	}
	// Every result request is keyset-paged and count-free, including callers
	// that omit the modern flags. Never revive a deep OFFSET/full COUNT path.
	if q.Offset != 0 {
		writeError(w, 400, "cursor_required", "Use the next cursor to continue browsing")
		return
	}
	if raw := p.Get("after"); raw != "" {
		key, err := decodeCatalogCursor(raw, q)
		if err != nil {
			writeError(w, 400, "invalid_cursor", err.Error())
			return
		}
		q.AfterKey = key
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	requestedLimit := q.Limit
	if q.NoTotal {
		q.Limit++
	} // one lookahead row; counts run separately
	page, err := browser.BrowseTitles(ctx, q)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	hasMore := q.Offset+len(page.Items) < page.Total
	if q.NoTotal {
		hasMore = len(page.Items) > requestedLimit
		if hasMore {
			page.Items = page.Items[:requestedLimit]
		}
		page.Total = q.Offset + len(page.Items)
	}
	nextCursor := ""
	if q.CursorPage && hasMore && len(page.Items) > 0 {
		nextCursor = encodeCatalogCursor(q, page.Items[len(page.Items)-1].Key)
	}
	titleQuery := false
	if q.Filter.Query != "" {
		// Keep the cursor in the original browse order. The response can
		// promote whole-title matches within the fetched page.
		titleQuery = catalog.RankTitleNames(q.Filter.Query, page.Items) != catalog.UnmatchedTitleName
		if p.Get("lexical") == "1" && !titleQuery && q.AfterKey == 0 && !core.IsShortSearch(q.Filter.Query) {
			// Preserve the browse cursor and supplement the first page with
			// local fuzzy results, projected through the same filters.
			searchCtx, stop := context.WithTimeout(core.WithSearchLocalOnly(core.WithLocalResponse(ctx)), 220*time.Millisecond)
			defer stop()
			matches, searchErr := h.deps.CatalogHelper.SearchTitles(searchCtx, q.Filter.Query, q.Filter.Type, requestedLimit)
			if searchErr == nil {
				rank := catalog.TitleNameMatcher(q.Filter.Query)
				visible, filterErr := projectCatalogCandidates(searchCtx, browser, q.Filter, matches)
				if filterErr == nil {
					seen := make(map[core.RatingKey]bool, len(visible))
					for _, title := range visible {
						titleQuery = titleQuery || rank(title) != catalog.UnmatchedTitleName
						seen[title.Key] = true
					}
					for _, title := range page.Items {
						if !seen[title.Key] {
							visible = append(visible, title)
						}
					}
					page.Items = visible[:min(requestedLimit, len(visible))]
					page.Total = max(page.Total, len(page.Items))
				}
			}
		}
	}
	cards := h.cardsFor(r, page.Items)
	if h.deps.CatalogPoster != nil {
		for i, title := range page.Items {
			if !title.Key.IsPluginKey() && (title.Type == core.TypeMovie || title.Type == core.TypeShow) &&
				title.PosterPath != "" && title.ManualArtwork&(core.ManualPoster|core.ManualStill) == 0 {
				cards[i].Poster = "/ether/api/catalog/poster/" + cards[i].Key + "?w=342"
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": cards, "total": page.Total, "totalExact": !q.NoTotal, "hasMore": hasMore, "nextCursor": nextCursor, "titleQuery": titleQuery})
}

// ImageProxy serves TMDB artwork by path at the TMDB size covering w.
// Implemented by internal/artwork. It must reject anything that is not a
// TMDB image path.
type ImageProxy interface {
	Get(ctx context.Context, path string, w int) ([]byte, string, error)
}

// TitleCard is the shared title shape of the owner API.
type TitleCard struct {
	TMDBID        int64   `json:"tmdbId,omitempty"`
	ManualType    string  `json:"manualType,omitempty"`
	Key           string  `json:"key"`
	Type          string  `json:"type"`
	ContentKind   string  `json:"contentKind,omitempty"`
	MediaClass    string  `json:"mediaClass,omitempty"`
	KindLabel     string  `json:"kindLabel,omitempty"`
	ItemRef       string  `json:"itemRef,omitempty"`
	Title         string  `json:"title"`
	Year          int     `json:"year,omitempty"`
	Summary       string  `json:"summary,omitempty"`
	Poster        string  `json:"poster,omitempty"`
	Backdrop      string  `json:"backdrop,omitempty"`
	Rating        float64 `json:"rating,omitempty"`
	VoteCount     int     `json:"voteCount,omitempty"`
	Popularity    float64 `json:"popularity,omitempty"`
	ContentRating string  `json:"contentRating,omitempty"`
	// ContentRatingSource is where ContentRating came from ("tmdb:US:6",
	// "omdb"); see core.Title.
	ContentRatingSource string   `json:"contentRatingSource,omitempty"`
	RuntimeMinutes      int      `json:"runtimeMinutes,omitempty"`
	Genres              []string `json:"genres,omitempty"`
	ShowTitle           string   `json:"showTitle,omitempty"`
	Season              int      `json:"season,omitempty"`
	Episode             int      `json:"episode,omitempty"`
}

// ImageURL is the browser-loadable proxy URL of a TMDB image path.
func ImageURL(path string, w int) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return "/ether/api/image?path=" + url.QueryEscape(path) + "&w=" + strconv.Itoa(w)
}

func pluginImageURL(path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return ""
}

// CardFor converts a catalogue title to a TitleCard.
func CardFor(t core.Title) TitleCard {
	c := TitleCard{
		Key: t.Key.String(), Type: string(t.Type), ContentKind: string(t.ContentKind), MediaClass: string(t.MediaClass), KindLabel: t.KindLabel, ItemRef: string(t.ItemRef),
		TMDBID: t.IDs.TMDB, ManualType: t.ManualType, Title: t.Title, Year: t.Year, Summary: t.Summary,
		Rating: roundRating(t.Rating), VoteCount: t.VoteCount, Popularity: t.Popularity, ContentRating: t.ContentRating, ContentRatingSource: t.ContentRatingSource, RuntimeMinutes: int(t.Runtime / time.Minute),
		Genres: t.Genres, ShowTitle: t.ShowTitle, Season: t.Season, Episode: t.Episode,
	}
	poster := t.PosterPath
	if t.Type == core.TypeEpisode && t.StillPath != "" {
		poster = t.StillPath
	}
	if t.Key.IsPluginKey() {
		// Plugin items never live in the TMDB image proxy or generated movie/show
		// poster endpoint; only pass through browser-loadable HTTP(S) artwork URLs.
		c.Poster = pluginImageURL(poster)
		c.Backdrop = pluginImageURL(t.BackdropPath)
		return c
	}
	c.Poster = ImageURL(poster, 342)
	if c.Poster == "" {
		c.Poster = GeneratedPosterURL(&t, 342)
	}
	c.Backdrop = ImageURL(t.BackdropPath, 780)
	if t.ManualArtwork&core.ManualStill != 0 {
		c.Poster = "/ether/api/catalog/title/" + c.Key + "/manual-artwork/still"
	}
	if t.ManualArtwork&core.ManualPoster != 0 {
		c.Poster = "/ether/api/catalog/title/" + c.Key + "/manual-artwork/poster"
	}
	if t.ManualArtwork&core.ManualBackdrop != 0 {
		c.Backdrop = "/ether/api/catalog/title/" + c.Key + "/manual-artwork/backdrop"
	}
	return c
}

// GeneratedPosterURL is the console URL of Ether's poster for a movie or
// show with no artwork, or "" for any other title. The URL describes the
// whole image, so it is stable and caches like a TMDB path.
func GeneratedPosterURL(t *core.Title, w int) string {
	if t == nil || (t.Key.Kind() != core.KindMovie && t.Key.Kind() != core.KindShow) {
		return ""
	}
	p, ok := artwork.ForTitle(t)
	if !ok {
		return ""
	}
	q := p.Query()
	q.Set("w", strconv.Itoa(w))
	return "/ether/api/image/generated?" + q.Encode()
}

func (h *Handler) handleGeneratedImage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, ok := artwork.TitlePosterFromQuery(q)
	if !ok || h.deps.TitlePosters == nil {
		writeError(w, http.StatusNotFound, "not_found", "image not found")
		return
	}
	p.Width, _ = strconv.Atoi(q.Get("w"))
	etag := `"g` + strconv.Itoa(p.Width) + p.Stamp() + `"`
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, ct, err := h.deps.TitlePosters.Title(r.Context(), p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "render", "could not draw the poster")
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", ct)
	hdr.Set("Content-Security-Policy", imageCSP)
	hdr.Set("Cache-Control", "public, max-age=2592000, immutable")
	hdr.Set("ETag", etag)
	hdr.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (h *Handler) cardFor(r *http.Request, t core.Title) TitleCard {
	card := CardFor(t)
	if pluginID := t.ItemRef.Plugin(); t.Key.IsPluginKey() && pluginID != "" &&
		h.deps.PluginArtwork != nil && r.Header.Get("X-Ether-Scoped-Artwork") == "1" {
		key := h.deps.Config.DerivedKey(PluginArtworkProxyKey)
		card.Poster = PluginArtworkProxyURL(key, pluginID, card.Poster)
		card.Backdrop = PluginArtworkProxyURL(key, pluginID, card.Backdrop)
	}
	return card
}

func (h *Handler) cardsFor(r *http.Request, ts []core.Title) []TitleCard {
	out := make([]TitleCard, 0, len(ts))
	for _, t := range ts {
		out = append(out, h.cardFor(r, t))
	}
	return out
}

func roundRating(r float64) float64 { return float64(int(r*10+0.5)) / 10 }

func mediaTypeParam(v string) core.MediaType {
	v = strings.TrimSpace(v)
	if pluginID, kindKey, ok := core.ParsePluginMediaType(v); ok {
		return core.MediaType(core.PluginMediaType(pluginID, kindKey))
	}
	switch strings.ToLower(v) {
	case "movie", "movies":
		return core.TypeMovie
	case "show", "shows", "tv":
		return core.TypeShow
	}
	return ""
}

func (h *Handler) handleCatalogSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	typ := mediaTypeParam(q.Get("type"))
	if q.Get("describe") == "1" {
		h.writeCatalogDescription(w, r, core.Filter{Type: typ, Query: q.Get("q")}, nil)
		return
	}
	withOrder := typ == core.TypeShow && q.Get("episodeOrder") == "1" && h.deps.TitleManagement != nil
	if withOrder {
		limit = min(limit, 15)
	}
	commandSearch := typ == "" && q.Get("includeEpisodes") == "1"
	window := limit
	if commandSearch {
		window = min(100, max(24, 4*limit))
	}
	ctx := core.WithLocalResponse(core.WithExplicitSearch(r.Context()))
	var (
		items []core.Title
		err   error
	)
	readCtx := ctx
	var episodeRead <-chan []core.Title
	if commandSearch {
		if search, ok := h.deps.CatalogHelper.(interface {
			SearchEpisodeTitles(context.Context, string, int) ([]core.Title, error)
		}); ok {
			episodeRead = frontend.StartSearchRead(readCtx, func(ctx context.Context) []core.Title {
				episodes, _ := search.SearchEpisodeTitles(ctx, q.Get("q"), window)
				return episodes
			})
		}
	}
	if browser, ok := h.deps.CatalogHelper.(CatalogBrowser); ok && withOrder && strings.TrimSpace(q.Get("q")) == "" {
		page, browseErr := browser.BrowseTitles(readCtx, core.BrowseQuery{
			Filter: core.Filter{Type: core.TypeShow, LocalOnly: true},
			Limit:  limit, Sort: core.SortPopularity, Desc: true, NoTotal: true,
		})
		items, err = page.Items, browseErr
	} else if (q.Get("all") == "1" || q.Get("all") == "true") && h.deps.CatalogHelper != nil {
		if all, ok := h.deps.CatalogHelper.(CatalogUnfilteredSearch); ok {
			items, err = all.SearchAllTitles(readCtx, q.Get("q"), typ, window)
		} else {
			items, err = h.deps.CatalogHelper.SearchTitles(readCtx, q.Get("q"), typ, window)
		}
	} else {
		// The console search finds titles hidden from browsing only.
		items, err = h.deps.CatalogHelper.SearchTitles(readCtx, q.Get("q"), typ, window)
	}
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if episodeRead != nil {
		items = append(items, frontend.ReadSearchResult(readCtx, episodeRead)...)
	}
	titleQuery := catalog.IsExternalTitleSearch(q.Get("q"))
	if !titleQuery {
		titleQuery = catalog.RankTitleNames(q.Get("q"), items) != catalog.UnmatchedTitleName
	}
	if commandSearch {
		items = distinctCommandTitles(items)
		known := knownCommandTitles(q.Get("q"), items)
		items = keepKnownCommandTitles(diversifyCommandTitles(q.Get("q"), items, limit), known)
	} else {
		items = items[:min(limit, len(items))]
	}
	if !withOrder {
		writeJSON(w, http.StatusOK, map[string]any{"items": h.cardsFor(r, items), "titleQuery": titleQuery})
		return
	}
	type card struct {
		TitleCard
		EpisodeOrder *EpisodeOrderProvenance `json:"episodeOrder,omitempty"`
	}
	out := make([]card, 0, min(len(items), limit))
	for _, title := range items[:min(len(items), limit)] {
		item := card{TitleCard: h.cardFor(r, title)}
		if order, err := h.deps.TitleManagement.StoredTitleEpisodeOrder(ctx, title.Key); err == nil {
			item.EpisodeOrder = &order
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// Take one card per represented kind within each name rank before giving
// another slot to the same kind. Keep the source order within a kind.
func diversifyCommandTitles(query string, items []core.Title, limit int) []core.Title {
	if len(items) <= 1 || limit < 2 {
		return items[:min(limit, len(items))]
	}
	if !catalog.IsExternalTitleSearch(query) {
		match := catalog.TitleNameMatcher(query)
		for start := 0; start < min(limit, len(items)); {
			rank := match(items[start])
			end := start + 1
			for end < len(items) && match(items[end]) == rank {
				end++
			}
			byKind := make(map[core.MediaType][]core.Title)
			var kinds []core.MediaType
			for _, title := range items[start:end] {
				if len(byKind[title.Type]) == 0 {
					kinds = append(kinds, title.Type)
				}
				byKind[title.Type] = append(byKind[title.Type], title)
			}
			at := start
			for at < end {
				for _, kind := range kinds {
					if queue := byKind[kind]; len(queue) > 0 {
						items[at] = queue[0]
						byKind[kind] = queue[1:]
						at++
					}
				}
			}
			start = end
		}
	}
	if len(items) <= limit {
		return items
	}
	leading := items[0].Type
	otherKind := func(t core.Title) bool { return t.Type != leading }
	if !slices.ContainsFunc(items[:limit], otherKind) {
		if other := slices.IndexFunc(items[limit:], otherKind); other >= 0 {
			items[limit-1] = items[limit+other]
		}
	}
	return items[:limit]
}

// commandKnownVotes is the vote count from which a title counts as well known.
const commandKnownVotes = 1000

// knownCommandTitles returns the well-known titles whose name holds the typed
// words, the last perhaps unfinished, in their order.
func knownCommandTitles(query string, items []core.Title) []core.Title {
	typed := core.FoldSearchWords(query)
	if len(typed) == 0 {
		return nil
	}
	last := len(typed) - 1
	var known []core.Title
	for _, t := range items {
		name := core.FoldSearchWords(t.Title)
		if t.VoteCount >= commandKnownVotes &&
			!slices.ContainsFunc(typed[:last], func(w string) bool { return !slices.Contains(name, w) }) &&
			slices.ContainsFunc(name, func(w string) bool { return strings.HasPrefix(w, typed[last]) }) {
			known = append(known, t)
		}
	}
	return known
}

// keepKnownCommandTitles gives up to half the cards, from the last one up, to
// well-known titles the page left out: many little-known films and episodes
// are called "Home", and Home Alone is a likelier answer than the fifth, or
// than Hope, which only the spelling check suggests.
func keepKnownCommandTitles(page, known []core.Title) []core.Title {
	place := func(in []core.Title, t core.Title) int {
		return slices.IndexFunc(in, func(o core.Title) bool { return o.Key == t.Key })
	}
	var missing []core.Title
	for _, t := range known {
		if place(page, t) < 0 {
			missing = append(missing, t)
		}
	}
	missing = missing[:min(len(missing), len(page)/2)]
	first := len(page)
	for i := len(page) - 1; i > 0 && len(missing) > 0; i-- {
		if place(known, page[i]) < 0 {
			page[i], missing, first = missing[len(missing)-1], missing[:len(missing)-1], i
		}
	}
	// From the first card given away on, the known titles keep their order.
	var at []int
	var kept []core.Title
	for i := first; i < len(page); i++ {
		if place(known, page[i]) >= 0 {
			at, kept = append(at, i), append(kept, page[i])
		}
	}
	slices.SortStableFunc(kept, func(a, b core.Title) int { return place(known, a) - place(known, b) })
	for n, i := range at {
		page[i] = kept[n]
	}
	return page
}

func (h *Handler) handleCatalogFacets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	facet := q.Get("facet")
	if facet == "" {
		writeValidationError(w, []FieldError{{Field: "facet", Message: "facet is required"}})
		return
	}
	if q.Get("deferred") == "1" {
		if c, ok := h.deps.CatalogHelper.(interface {
			ConsoleFacets(context.Context, core.MediaType, string) ([]core.FacetValue, bool, error)
		}); ok {
			vals, pending, err := c.ConsoleFacets(r.Context(), mediaTypeParam(q.Get("type")), facet)
			if err != nil {
				writeError(w, 400, "invalid_filter", "Unknown facet")
				return
			}
			writeJSON(w, 200, map[string]any{"values": vals, "pending": pending})
			return
		}
	}
	vals, err := h.deps.CatalogHelper.Facets(r.Context(), mediaTypeParam(q.Get("type")), facet)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if vals == nil {
		vals = []core.FacetValue{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"values": vals})
}

// lookupResult is a lookup hit with a browser-loadable image.
type lookupResult struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Subtitle string `json:"subtitle,omitempty"`
	Image    string `json:"image,omitempty"`
}

func (h *Handler) handleCatalogLookup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	switch kind {
	case "person", "keyword", "company", "network", "collection", "watchProvider":
	default:
		writeValidationError(w, []FieldError{{Field: "kind", Message: "kind is person, keyword, company, network, collection or watchProvider"}})
		return
	}
	res, err := h.deps.CatalogHelper.Lookup(r.Context(), kind, q.Get("q"), strings.ToUpper(q.Get("region")))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	out := make([]lookupResult, 0, len(res))
	for _, x := range res {
		lr := lookupResult{ID: x.ID, Name: x.Name, Subtitle: x.Subtitle}
		if x.ImagePath != "" {
			lr.Image = ImageURL(x.ImagePath, 185)
		}
		out = append(out, lr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

type personCard struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Role  string `json:"role,omitempty"`
	Image string `json:"image,omitempty"`
}

type musicTrackDetail struct {
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
	Number int    `json:"number,omitempty"`
}

type titleDetail struct {
	IMDBID  string `json:"imdbId,omitempty"`
	TVDBID  int64  `json:"tvdbId,omitempty"`
	ShowKey string `json:"showKey,omitempty"` // an episode's show
	TitleCard
	Cast       []personCard `json:"cast"`
	Directors  []personCard `json:"directors"`
	Keywords   []string     `json:"keywords"`
	Collection *struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"collection"`
	EpisodeOrder     *TitleEpisodeOrder  `json:"episodeOrder,omitempty"`
	EpisodeNumbering *bool               `json:"episodeNumbering,omitempty"`
	MusicTrack       *musicTrackDetail   `json:"musicTrack,omitempty"`
	AudiobookPart    *core.AudiobookPart `json:"audiobookPart,omitempty"`

	// Facts for the drawer's overview; dates are YYYY-MM-DD.
	Tagline                string   `json:"tagline,omitempty"`
	OriginalTitle          string   `json:"originalTitle,omitempty"`
	Language               string   `json:"language,omitempty"`
	Status                 string   `json:"status,omitempty"`
	Studios                []string `json:"studios,omitempty"`
	Countries              []string `json:"countries,omitempty"`
	IsReleased             bool     `json:"isReleased"`
	ReleaseDate            string   `json:"releaseDate,omitempty"`
	HomeRelease            string   `json:"homeReleaseDate,omitempty"`
	HomeReleaseAgeAdmitted bool     `json:"homeReleaseAgeAdmitted,omitempty"`
	LastAirDate            string   `json:"lastAirDate,omitempty"`
	Seasons                int      `json:"seasonCount,omitempty"`
	Episodes               int      `json:"episodeCount,omitempty"`
}

func people(ps []core.Person, max int) []personCard {
	out := []personCard{}
	for _, p := range ps {
		if len(out) >= max {
			break
		}
		out = append(out, personCard{ID: p.TMDB, Name: p.Name, Role: p.Role, Image: ImageURL(p.ThumbPath, 185)})
	}
	return out
}

func (h *Handler) handleCatalogTitle(w http.ResponseWriter, r *http.Request) {
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil {
		if ref, refErr := core.ParseItemRef(r.PathValue("key")); refErr == nil {
			if resolver, ok := h.deps.CatalogHelper.(interface {
				ResolvePluginTitle(context.Context, core.ItemRef) (core.RatingKey, error)
			}); ok {
				key, err = resolver.ResolvePluginTitle(r.Context(), ref)
			}
		}
	}

	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "no such title")
		return
	}
	var t *core.Title
	if key.IsPluginKey() {
		if h.deps.PluginTitleDetail == nil {
			writeError(w, http.StatusNotFound, "not_found", "no such title")
			return
		}
		t, err = h.deps.PluginTitleDetail(r.Context(), key)
	} else {
		t, err = h.deps.CatalogHelper.TitleDetail(r.Context(), key)
	}
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if t == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such title")
		return
	}
	now := time.Now()
	d := titleDetail{IMDBID: t.IDs.IMDB, TVDBID: t.IDs.TVDB, TitleCard: h.cardFor(r, *t), Cast: people(t.Cast, 20), Directors: people(t.Directors, 5), Keywords: t.Keywords,
		Tagline: t.Tagline, Language: t.Language, Status: t.Status, Studios: t.Studios, Countries: t.Countries,
		IsReleased: t.IsReleased(now), ReleaseDate: airDate(t.Released), HomeRelease: airDate(t.HomeReleased), LastAirDate: airDate(t.LastAirDate),
		Seasons: t.ChildCount, Episodes: t.LeafCount}
	if t.Type == core.TypeEpisode && !key.IsPluginKey() && t.ShowKey.Valid() {
		d.ShowKey = t.ShowKey.String()
	}
	if key.IsPluginKey() {
		episodeNumbering := t.HasEpisodeNumbering()
		d.EpisodeNumbering = &episodeNumbering
		if part, ok := t.AudiobookPart(); ok {
			d.AudiobookPart = &part
		}
		if track, ok := t.MusicTrack(); ok && (t.MediaClass == core.MediaClassMusic || t.MediaClass == "") {
			artist := track.Artist.Title
			if artist == "" {
				if performers, _ := t.MusicArtists(); len(performers) > 0 {
					artist = performers[0].Name
				}
			}
			d.MusicTrack = &musicTrackDetail{Artist: artist, Album: track.Album.Title, Number: track.Position}
		}
	} else {
		av := h.deps.Config.Get().Availability
		d.HomeReleaseAgeAdmitted = av.ModeFor(string(t.Type)) == config.ModeDigital && catalog.HomeReleaseAgeAdmitted(t, now) && (!t.HomeReleaseChecked || t.HomeReleased.IsZero() || catalog.HomeReleaseAdmission(t.HomeReleased, av.HomeReleaseOffsetDays).After(now))
	}
	if t.OriginalTitle != t.Title {
		d.OriginalTitle = t.OriginalTitle
	}
	if d.Keywords == nil {
		d.Keywords = []string{}
	}
	if t.CollectionID > 0 {
		d.Collection = &struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}{t.CollectionID, t.CollectionName}
	}
	if key.Kind() == core.KindShow && !key.IsPluginKey() && h.deps.TitleManagement != nil {
		if order, err := h.deps.TitleManagement.TitleEpisodeOrder(r.Context(), t); err == nil {
			d.EpisodeOrder = order
		}
	}
	writeJSON(w, http.StatusOK, d)
}

// errImageNotFound and errInvalidImage are matched by message-agnostic
// interfaces so the proxy can live in another package.
var errBadImagePath = errors.New("path must be a TMDB image path like /abc123.jpg")

func (h *Handler) handleCatalogPoster(w http.ResponseWriter, r *http.Request) {
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || h.deps.CatalogPoster == nil {
		writeError(w, http.StatusNotFound, "not_found", "image not found")
		return
	}
	width, _ := strconv.Atoi(r.URL.Query().Get("w"))
	if width <= 0 || width > 4000 {
		width = 500
	}
	data, ct, err := h.deps.CatalogPoster(r.Context(), key, width)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "image not found")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Security-Policy", imageCSP)
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// handleImage proxies TMDB artwork for the owner UI. It is public (images
// are loaded by <img> tags, which cannot send the owner token) but only
// ever serves TMDB image paths, so it is not an open proxy.
func (h *Handler) handleImage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	if !validImagePath(path) {
		writeError(w, http.StatusBadRequest, "bad_path", errBadImagePath.Error())
		return
	}
	width, _ := strconv.Atoi(q.Get("w"))
	if width <= 0 || width > 4000 {
		width = 500 // never pull TMDB originals (often several MB) by default
	}
	etag := `"` + strconv.Itoa(width) + path + `"`
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, ct, err := h.deps.Images.Get(r.Context(), path, width)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "not_found", "image not found")
			return
		}
		if r.Context().Err() == nil {
			h.log.Debug("image proxy", "path", path, "err", err)
		}
		writeError(w, http.StatusBadGateway, "upstream", "could not fetch the image")
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", ct)
	// Images (SVG logos, owner-supplied custom art) must never run script on
	// the owner UI origin.
	hdr.Set("Content-Security-Policy", imageCSP)
	// TMDB image paths are content-addressed: a path never changes.
	hdr.Set("Cache-Control", "public, max-age=2592000, immutable")
	hdr.Set("ETag", etag)
	hdr.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

const PluginArtworkProxyKey = "console-plugin-artwork/v1"

func pluginArtworkProof(key []byte, pluginID, rawURL string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(pluginID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(rawURL))
	return mac.Sum(nil)
}

// PluginArtworkProxyURL binds the owning plugin and the exact URL already
// selected by the server. The console posts the proof to the image proxy.
func PluginArtworkProxyURL(key []byte, pluginID, rawURL string) string {
	if pluginID == "" || rawURL == "" {
		return rawURL
	}
	q := url.Values{
		"url": {rawURL}, "plugin": {pluginID},
		"proof": {hex.EncodeToString(pluginArtworkProof(key, pluginID, rawURL))},
	}
	return "/ether/api/image/remote?" + q.Encode()
}

// handleRemoteImage reuses the guarded artwork cache for console images from
// services and feeds. The JSON request goes through the console auth and CSRF checks.
func (h *Handler) handleRemoteImage(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner && !access.Admins {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in with an owner account")
		return
	}
	var request struct {
		URL    string `json:"url"`
		Plugin string `json:"plugin,omitempty"`
		Proof  string `json:"proof,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := decodeJSON(r, &request); err != nil || len(request.URL) > 8192 {
		writeError(w, http.StatusBadRequest, "bad_image", errBadImagePath.Error())
		return
	}
	if request.Plugin == "" && request.Proof == "" {
		h.serveRemoteImage(w, r, request.URL)
		return
	}
	signature, err := hex.DecodeString(request.Proof)
	key := h.deps.Config.DerivedKey(PluginArtworkProxyKey)
	if err != nil || request.Plugin == "" || h.deps.PluginArtwork == nil ||
		!hmac.Equal(signature, pluginArtworkProof(key, request.Plugin, request.URL)) {
		writeError(w, http.StatusForbidden, "forbidden", "could not fetch the image")
		return
	}
	h.serveRemoteImageForPlugin(w, r, request.URL, request.Plugin)
}

func (h *Handler) serveRemoteImage(w http.ResponseWriter, r *http.Request, rawURL string) {
	h.serveRemoteImageForPlugin(w, r, rawURL, "")
}

func (h *Handler) serveRemoteImageForPlugin(w http.ResponseWriter, r *http.Request, rawURL, pluginID string) {
	u, err := url.Parse(rawURL)
	if err != nil || len(rawURL) > 8192 || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		writeError(w, http.StatusBadRequest, "bad_image", errBadImagePath.Error())
		return
	}
	var data []byte
	var contentType string
	if pluginID != "" {
		data, contentType, err = h.deps.PluginArtwork(r.Context(), pluginID, rawURL)
	} else {
		images, ok := h.deps.Images.(interface {
			GetUntrustedURL(context.Context, string) ([]byte, string, error)
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "could not fetch the image")
			return
		}
		u.Fragment = ""
		data, contentType, err = images.GetUntrustedURL(r.Context(), u.String())
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream", "could not fetch the image")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", imageCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(data)
}

// imageCSP sandboxes proxied images: an SVG opened directly cannot run
// script or load anything.
const imageCSP = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox"

// validImagePath accepts a single TMDB file name: "/abc_123-x.jpg".
func validImagePath(p string) bool {
	if len(p) < 6 || len(p) > 140 || p[0] != '/' {
		return false
	}
	dot := strings.LastIndexByte(p, '.')
	if dot < 2 {
		return false
	}
	switch strings.ToLower(p[dot+1:]) {
	case "jpg", "jpeg", "png", "webp", "svg":
	default:
		return false
	}
	for _, c := range p[1:dot] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func isNotFound(err error) bool {
	if errors.Is(err, core.ErrNotFound) {
		return true
	}
	var nf interface{ NotFound() bool }
	if errors.As(err, &nf) && nf.NotFound() {
		return true
	}
	return strings.Contains(err.Error(), "not found")
}

func (h *Handler) handleVisibilityPreview(w http.ResponseWriter, r *http.Request) {
	if h.deps.CatalogVisibility == nil {
		writeError(w, 503, "unavailable", "Catalog preview unavailable")
		return
	}
	var body struct {
		Exclusions        []core.LibraryExclusion `json:"exclusions"`
		VisibilityDefault string                  `json:"visibilityDefault"`
		LibraryID         core.LibraryID          `json:"libraryId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&body); err != nil {
		writeError(w, 400, "bad_json", "Invalid filter")
		return
	}
	kept, _ := libraryfilter.PreviewableRules(body.Exclusions)
	if _, err := libraryfilter.CompilePolicy(kept, body.VisibilityDefault); err != nil && (body.LibraryID == 0 || body.LibraryID == core.LibraryMovies || body.LibraryID == core.LibraryShows) {
		writeError(w, 400, "invalid_filter", "Could not preview catalogue")
		return
	}
	p, err := h.deps.CatalogVisibility(r.Context(), body.Exclusions, body.VisibilityDefault, body.LibraryID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, 404, "not_found", "Library not found")
			return
		}
		if libraryfilter.IsInvalidFilter(err) {
			writeError(w, 400, "invalid_filter", "Could not preview catalogue")
			return
		}
		writeError(w, 500, "preview_failed", "Could not preview catalogue")
		return
	}
	writeJSON(w, 200, p)
}
