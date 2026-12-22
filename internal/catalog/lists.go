package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func (c *Catalog) upsertSummaries(ctx context.Context, titles []core.Title, browsable bool) error {
	return c.upsertSummaryBatch(ctx, titles, browsable, false)
}

func (c *Catalog) upsertSummaryBatch(ctx context.Context, titles []core.Title, browsable, preserveDetailed bool) error {
	if browsable {
		return c.upsertMany(ctx, titles, upsertOpts{browsable: true, preserveDetailed: preserveDetailed})
	}
	// Retain each title's threshold.
	if len(titles) == 0 {
		return nil
	}
	// Concurrent nodes may refresh overlapping lists in different rank order.
	// Take row locks in key order, while the caller retains its display order.
	titles = append([]core.Title(nil), titles...)
	sort.SliceStable(titles, func(i, j int) bool { return titles[i].Key < titles[j].Key })
	postgres := store.DialectOf(c.db) == store.Postgres
	write := func(ctx context.Context, start, end int) error {
		now := c.now().Unix()
		items := make([]upsertItem, end-start)
		for i, t := range titles[start:end] {
			items[i] = upsertItem{t: t, o: upsertOpts{browsable: c.meetsThreshold(t), preserveDetailed: preserveDetailed, postgres: postgres}}
		}
		var aliases []sourceAliasWrite
		var aliasLocks sourceAliasLocks
		packedKeys := packedWriteKeys(titles[start:end])
		var marked func()
		wrote := c.writingRows()
		err := c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if postgres {
				if err := lockUpsertShows(ctx, tx, items, aliasLocks); err != nil {
					return err
				}
			}
			for _, item := range items {
				c.applyMark(&item.t, &item.o)
				if err := upsertOne(ctx, tx, item.t, item.o, now); err != nil {
					return err
				}
			}
			var err error
			if marked, err = c.storeMarks(ctx, tx, itemMarkKeys(items)); err != nil {
				return err
			}
			aliases, err = c.reconcilePackedWrites(ctx, tx, packedKeys, &aliasLocks)
			return err
		})
		if err == nil {
			marked()
			wrote(itemMarkKeys(items)...)
			c.writeGen.Add(1)
			c.noteSlowTitle(ctx, titles[start:end])
			c.publishSourceAliases(ctx, aliases, titles[start:end])
		}
		return err
	}
	return c.writeSummaryChunks(ctx, len(titles), func(ctx context.Context, start, end int) {
		ahead := make([]savedTitle, 0, end-start)
		for _, t := range titles[start:end] {
			ahead = append(ahead, savedAs(t))
		}
		c.readTitlesAhead(ctx, ahead)
	}, write)
}

func limitTitles(items []core.Title, limit int) []core.Title {
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	if items == nil {
		return []core.Title{}
	}
	return items
}

// reloadSummaries retains the source order and fallback used by the old
// per-title reads, while hydrating all saved summaries by key set.
// It deliberately does not apply browse visibility: Collection may include
// future members, and its caller applies its own policy.
func (c *Catalog) reloadSummaries(ctx context.Context, titles []core.Title) []core.Title {
	if len(titles) == 0 {
		return titles
	}
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT "+titleCols+" FROM catalog_titles WHERE "+filter, args...)
	if err != nil {
		return c.reloadSummariesIndividually(ctx, titles)
	}
	var found []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			rows.Close()
			return c.reloadSummariesIndividually(ctx, titles)
		}
		found = append(found, st.t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || c.hydrateSlice(ctx, found) != nil {
		return c.reloadSummariesIndividually(ctx, titles)
	}
	byKey := make(map[core.RatingKey]core.Title, len(found))
	for _, title := range found {
		byKey[title.Key] = title
	}
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if found, ok := byKey[t.Key]; ok {
			out = append(out, found)
		} else {
			out = append(out, t)
		}
	}
	return out
}

func (c *Catalog) reloadSummariesIndividually(ctx context.Context, titles []core.Title) []core.Title {
	if core.ExplicitSearch(ctx) || ctx.Err() != nil {
		return titles
	}
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if st, err := c.loadByKey(ctx, t.Key); err == nil {
			out = append(out, st.t)
		} else {
			out = append(out, t)
		}
	}
	return out
}

// reloadSearchRows retains reloadSummaries' source order and missing-row
// fallback, without fetching facts before the merged ranking is known.
func (c *Catalog) reloadSearchRows(ctx context.Context, titles []core.Title) []core.Title {
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	const batch = 200
	notStored := c.notStored(ctx, titleKeys(titles))
	stored := slices.DeleteFunc(slices.Clone(titles), func(t core.Title) bool { return notStored(t.Key) })
	for chunk := range store.Chunks(stored, batch) {
		part := chunk
		args := make([]any, len(part))
		for i := range part {
			args[i] = int64(part[i].Key)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return c.reloadSummaries(ctx, titles)
		}
		for rows.Next() {
			st, err := scanTitle(rows)
			if err != nil {
				rows.Close()
				return c.reloadSummaries(ctx, titles)
			}
			byKey[st.t.Key] = st.t
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c.reloadSummaries(ctx, titles)
		}
	}
	out := make([]core.Title, 0, len(titles))
	for _, t := range titles {
		if row, ok := byKey[t.Key]; ok {
			t = row
		}
		out = append(out, t)
	}
	return out
}

// A search waits at most searchRemoteWait for TMDB when the mirror has too
// few matches, and searchRemoteGrace when it already has enough.
const (
	// searchChildDiscount ranks a season or episode found by its own name
	// after the films, series and people that match as well: the many talk
	// show episodes called "Tom Hanks" follow his films, and episodes of
	// other series called "Breaking Bad" follow the series and its film.
	searchChildDiscount  = 0.82
	searchRemoteWait     = time.Second
	searchRemoteGrace    = 150 * time.Millisecond
	coldSourceSearchWait = 2 * time.Second
)

// Search combines indexed titles with hits from configured metadata sources.
func (c *Catalog) Search(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return c.searchWithOpts(ctx, query, types, limit, false)
}

// SearchAll searches local and remote titles without applying browse-shelf
// visibility or home-release gating (used when importing external watch state).
func (c *Catalog) SearchAll(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return c.searchWithOpts(ctx, query, types, limit, true)
}

func (c *Catalog) searchWithOpts(ctx context.Context, query string, types []core.MediaType, limit int, unfiltered bool) (items []core.Title, err error) {
	defer core.MeasureSearch(ctx, "catalog")()
	query = strings.TrimSpace(query)
	if query == "" {
		return []core.Title{}, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if start := debuggate.Start(ctx, c.log); !start.IsZero() {
		defer func() {
			c.log.DebugContext(ctx, "catalog: search", "results", len(items), "types", len(types),
				"limit", limit, "unfiltered", unfiltered, "took", time.Since(start), "outcome", logredact.ErrorKind(err))
		}()
	}
	coldCtx := ctx
	if core.ColdSearch(ctx) && c.TMDBConfigured() {
		// A cold search with nothing local to show waits for the provider's
		// answer: its search, an exact release check and any retry for a
		// trailing year. Each provider request keeps its own allowance.
		coldCtx = withAwaitedProvider(core.WithoutLocalResponse(ctx))
	} else if core.ExplicitSearch(ctx) && !c.TMDBConfigured() {
		// A query with a trailing year can take two passes. Both share
		// the same provider allowance.
		coldCtx = WithReadWaitBudget(ctx, coldSourceSearchWait)
	}
	title, year := searchTitleYear(query)
	// Preserve literal titles such as Blade Runner 2049. If a year query
	// misses locally, spend its single TMDB lookup on the title portion.
	skipTMDB := year != 0 && boundedExplicitTMDB(ctx)
	items, err = c.searchTitlesOpts(ctx, coldCtx, query, types, limit, 0, unfiltered, skipTMDB)
	if err != nil || len(items) > 0 {
		return items, err
	}
	if year == 0 {
		return items, nil
	}
	return c.searchTitlesOpts(ctx, coldCtx, title, types, limit, year, unfiltered, false)
}

// Only interpret a final, separated year after the literal query found nothing.
// Numeric titles and titles such as Blade Runner 2049 retain their literal match.
func searchTitleYear(query string) (string, int) {
	split := strings.LastIndexAny(query, " \t\n\r")
	if split < 1 {
		return query, 0
	}
	title, suffix := strings.TrimSpace(query[:split]), query[split+1:]
	if strings.HasPrefix(suffix, "(") && strings.HasSuffix(suffix, ")") {
		suffix = suffix[1 : len(suffix)-1]
	}
	if title == "" || len(suffix) != 4 {
		return query, 0
	}
	year, err := strconv.Atoi(suffix)
	if err != nil || year < 1900 || year > 2099 {
		return query, 0
	}
	return title, year
}

func (c *Catalog) searchTitlesOpts(ctx, coldCtx context.Context, query string, types []core.MediaType, limit, year int, unfiltered, skipTMDB bool) ([]core.Title, error) {
	scope, localLibrary := localSearchScope(ctx)
	mcpSummary := ctx.Value(mcpTitleSearchKey{}) == true
	// Stored local files use the library's browse predicate before the
	// result cut. Streamed release checks would discard them before then.
	skipRelease := unfiltered || localLibrary
	providerCtx := ctx
	if core.ColdSearch(ctx) && c.TMDBConfigured() {
		providerCtx = coldCtx
	}
	// Track origins so visibility and final hydration retain the different
	// local and remote semantics.
	localKeys := make(map[core.RatingKey]bool)
	remoteKeys := make(map[core.RatingKey]bool)
	deferredLocal := false
	hydrateLocalLate := false
	// A caller ranking the candidate window itself reads its page in full
	// (core.SearchCandidates); a summary search shows rows as they are.
	cand := core.SearchCandidatesFrom(ctx)
	if cand == nil && core.SearchSummaryFacts(ctx) {
		cand = &core.SearchCandidates{Facts: core.VisibilityFacts}
	}
	// partial holds the library titles read as rows, with windowFacts: the
	// facts the visibility rules and the release gate decide by. The rest
	// waits for the titles that survive.
	// A deferred search (no rule or gate decides by a fact) reads none.
	partial := make(map[core.RatingKey]bool)
	var windowFacts core.TitleFacts
	if !unfiltered {
		windowFacts = c.policyFacts(c.visibilityFor(ctx))
	}
	// Episodes can use the same candidate projection as series. Keep the
	// season path when requested: an undated season needs aired counts to
	// establish its premiere before it can be ranked.
	deferEpisodes := cand != nil && !unfiltered && !core.SearchSummaryFacts(ctx) &&
		slices.Contains(types, core.TypeEpisode) && !slices.Contains(types, core.TypeSeason)
	if deferEpisodes {
		// Child rating policy inherits keywords only if the episode has none.
		windowFacts |= core.FactKeywords
	}
	sq := parseSearchQuery(query)
	matchName := TitleNameMatcher(query)
	tmdbLookupStarted := false
	awaitedTMDB := false
	externalID, personID := false, false
	rankedRoots, joinedSearch := false, false
	finish := func(items []core.Title) ([]core.Title, error) {
		defer core.MeasureSearch(ctx, "catalog_finish")()
		doneVisibility := core.MeasureSearch(ctx, "catalog_policy")
		if localLibrary {
			var err error
			items, err = c.filterLocalSearchTitles(ctx, scope, items)
			if err != nil {
				return nil, err
			}
		} else if !unfiltered {
			if !externalID && (awaitedTMDB || !tmdbLookupStarted) {
				checkCtx := providerCtx
				if awaitedTMDB {
					checkCtx = withAwaitedProvider(core.WithoutLocalResponse(ctx))
				}
				c.checkExactSearchMovieHomeRelease(checkCtx, sq, items)
			}
			var remote []core.Title
			for _, item := range items {
				if !localKeys[item.Key] {
					remote = append(remote, item)
				}
			}
			remoteVisible := make(map[core.RatingKey]core.Title)
			for _, item := range c.FilterVisibility(ctx, remote) {
				remoteVisible[item.Key] = item
			}
			filtered := items[:0]
			mask := c.searchVisibilityMask(ctx, c.visibilityFor(ctx), items, localKeys)
			for i, item := range items {
				if localKeys[item.Key] {
					if mask[i/64]&(1<<(i%64)) != 0 {
						filtered = append(filtered, item)
					}
				} else if visible, ok := remoteVisible[item.Key]; ok {
					filtered = append(filtered, visible)
				}
			}
			items = filtered
		}
		doneVisibility()
		if year != 0 {
			var matching []core.Title
			for _, t := range items {
				if t.Year == year {
					matching = append(matching, t)
				}
			}
			if len(matching) > 0 {
				items = matching
			}
		}
		if !personID {
			// As the stored search does: what the viewer has watched moves a
			// title only in a search for several titles at once. In any other
			// it put a watched sequel before the film the viewer had typed.
			if joinedSearch {
				applySearchAffinity(ctx, items)
			}
		} else if PersonSearchCandidatesRequested(ctx) {
			limit = min(limit, PersonSearchCandidateLimit)
		} else {
			limit = min(limit, PersonSearchLimit)
		}
		named := core.ExplicitSearch(ctx) && !externalID
		if named && !localLibrary {
			if err := c.markOutsideTitles(ctx, items, localKeys); err != nil {
				return nil, err
			}
		}
		sortTitlesForSearch(items)
		if named {
			RankTitleNames(query, items)
		}
		if !unfiltered && !personID && core.ViewerSearch(ctx) {
			if cand != nil {
				items = c.dropViewerSearch(ctx, query, items)
			} else {
				items = c.keepViewerSearch(ctx, query, items)
			}
		}
		items = limitTitles(items, limit)
		if (deferredLocal || hydrateLocalLate) && cand != nil {
			// The caller's candidate window: library rows stay partial,
			// with the facts its policy and filters read.
			if err := c.finishCandidates(ctx, cand, items, partial, windowFacts, deferEpisodes); err != nil {
				return nil, err
			}
		} else if (deferredLocal || hydrateLocalLate) && !mcpSummary {
			// The page's library titles in full, read once in a batch and
			// cached as Get caches them, so the frontend's own reads of
			// these titles (visibility, playability, a show's seasons) hit
			// the cache instead of loading each one again.
			keys := make([]core.RatingKey, 0, len(items))
			for _, t := range items {
				if localKeys[t.Key] && (t.Type == core.TypeMovie || t.Type == core.TypeShow) {
					keys = append(keys, t.Key)
				}
			}
			if core.SearchListFacts(ctx) {
				// Shown as list items: the facts a list shows, not cached.
				loaded, err := c.searchListRows(ctx, keys)
				if err != nil {
					return nil, err
				}
				for i, t := range items {
					if full, ok := loaded[t.Key]; ok && localKeys[t.Key] {
						full.SearchScore = t.SearchScore
						full.SearchExactName = t.SearchExactName
						full.SearchOutside = t.SearchOutside
						items[i] = full
					}
				}
			} else {
				loaded, err := c.readStoredBatch(ctx, keys)
				if err != nil {
					return nil, err
				}
				for i, t := range items {
					if st, ok := loaded[t.Key]; ok {
						full := st.t
						full.SearchScore = t.SearchScore
						full.SearchExactName = t.SearchExactName
						full.SearchOutside = t.SearchOutside
						items[i] = full
					}
				}
			}
		}
		if deferredLocal {
			var remote []core.Title
			for _, t := range items {
				if remoteKeys[t.Key] {
					remote = append(remote, t)
				}
			}
			loadedRemote := c.reloadSummaries(ctx, remote)
			byRemote := make(map[core.RatingKey]core.Title, len(loadedRemote))
			for _, t := range loadedRemote {
				byRemote[t.Key] = t
			}
			for i, t := range items {
				if full, ok := byRemote[t.Key]; ok {
					full.SearchScore = t.SearchScore
					full.SearchOutside = t.SearchOutside
					full.SearchExactName = t.SearchExactName
					full.SearchOutside = t.SearchOutside
					items[i] = full
				}
			}
		}
		// Resolve effective orders for stored results after selecting and
		// hydrating the page. Provider hits can still be unopened summaries.
		var stored []core.Title
		var at []int
		for i, t := range items {
			if t.Type != core.TypeMovie && localKeys[t.Key] &&
				(t.Type != core.TypeShow || (!mcpSummary && !core.SearchSummaryFacts(ctx))) {
				stored = append(stored, t)
				at = append(at, i)
			}
		}
		doneProjection := core.MeasureSearch(ctx, "episode_order")
		err := c.ProjectEpisodeTitles(ctx, stored)
		doneProjection()
		if err != nil {
			return nil, err
		}
		for j, i := range at {
			items[i] = stored[j]
		}
		// Posters last, on the final page: ranking never sees them. A long-
		// tail hit whose poster is unknown is looked up under posterWait;
		// one that misses it shows Ether's generated poster this time.
		wait := posterWait
		if externalID || core.LocalResponse(ctx) || noReadWait(ctx) {
			wait = 0
		}
		posterCtx := ctx
		if core.ExplicitSearch(ctx) {
			posterCtx = core.WithSearchLocalOnly(ctx)
		}
		c.FillPosters(posterCtx, items, func(t *core.Title) bool { return !localKeys[t.Key] && c.tailPosterUnknown(ctx, t) }, wait)
		return items, nil
	}
	wantMovie, wantTV, wantSeason, wantEpisode := true, true, false, false
	if len(types) > 0 {
		wantMovie, wantTV = false, false
		for _, t := range types {
			switch t {
			case core.TypeMovie:
				wantMovie = true
			case core.TypeShow:
				wantTV = true
			case core.TypeSeason:
				wantSeason = true
			case core.TypeEpisode:
				wantEpisode = true
			}
		}
	}
	seen := map[core.RatingKey]bool{}
	var out []core.Title
	add := func(ts []core.Title) {
		for _, t := range ts {
			if t.Adult || (!skipRelease && !t.IsReleased(c.now()) && !c.upcomingMovie(&t)) || t.Key == 0 || seen[t.Key] {
				continue
			}
			seen[t.Key] = true
			if t.SearchScore == 0 {
				t.SearchScore = scoreSearchText(sq, &t)
				if (t.Type == core.TypeSeason || t.Type == core.TypeEpisode) && matchName(t) == UnmatchedTitleName {
					t.SearchScore *= searchChildDiscount
				}
			}
			out = append(out, t)
		}
	}
	wanted := func(ts []core.Title) []core.Title {
		var filtered []core.Title
		for _, t := range ts {
			if (t.Type == core.TypeMovie && wantMovie) || (t.Type == core.TypeShow && wantTV) || (t.Type == core.TypeSeason && wantSeason) || (t.Type == core.TypeEpisode && wantEpisode) {
				filtered = append(filtered, t)
			}
		}
		return filtered
	}
	if core.ExplicitSearch(ctx) {
		if id := parseSearchTitleID(query); id.valid() || id.rejectedLink {
			externalID, personID = id.external(), id.person()
			items, err := c.searchByTitleID(ctx, id, wantMovie, wantTV)
			if err != nil {
				return nil, err
			}
			if personID && cand != nil {
				if err := c.hydrateFacts(ctx, items, cand.Facts|c.viewerPolicyFacts(ctx)); err != nil {
					return nil, err
				}
			}
			for i := range items {
				items[i].SearchScore = 1
			}
			add(items)
			return finish(out)
		}
	}
	// Local first (instant, works offline). Movies and shows come from the
	// in-memory title index (search_titles.go); seasons and episodes, and
	// every type until the index's first build, from the literal match.
	var localErr error
	searchScope, scoped := searchLibraryScope(ctx)
	leadingOnly := scoped && scopedLeadingOnly(query)
	var ix *titleIndex
	coldToolSearch := mcpSummary && c.searchIx.ix.Load() == nil
	picker := (ctx.Value(titlePickerKey{}) != nil || coldToolSearch) && !scoped && !localLibrary && !core.ScopedSearch(ctx) &&
		!wantSeason && !wantEpisode && (wantMovie || wantTV) && !joinedTitleSeparator.MatchString(query)
	if picker {
		ready, err := c.StoredSearchReady(ctx)
		if err != nil {
			return nil, err
		}
		// Whoever picks a title asks once, and has to hear of every one there is.
		picker = ready && !c.searchFileInPart()
	}
	if picker {
		waitSearchLoads(ctx, nil, c.startTailLoad())
	} else if !leadingOnly {
		ix = c.searchIndexes(ctx, wantMovie || wantTV)
		if ix == nil && c.searchIndexBuilding() {
			// Just after startup the index is still being built: the literal
			// match answers without franchises, aliases or spelling, so a
			// client that can ask again (core.WithSearchPending) does.
			core.SearchPendingFrom(ctx).Mark()
		}
	}
	// Resolve a joined title query before fuzzy child and provider searches.
	if core.ExplicitSearch(ctx) && (wantMovie || wantTV) && year == 0 {
		keys, scores, tail, groups := c.joinedRootTitles(ctx, query, wantMovie, wantTV, ix != nil, skipRelease, unfiltered, min(max(limit, 4), 20))
		if len(groups) > 0 {
			local, err := c.searchCandidateRows(ctx, keys, skipRelease, cand != nil)
			if err != nil {
				return nil, err
			}
			if err := c.hydrateFacts(ctx, local, windowFacts); err != nil {
				return nil, err
			}
			if scoped && !localLibrary {
				local, err = c.filterJoinedTitleScope(ctx, searchScope, local)
				if err != nil {
					return nil, err
				}
			}
			if scoped {
				// Provider-only summaries cannot prove stored membership.
				tail = nil
			}
			for i := range local {
				local[i].SearchScore = scores[local[i].Key]
				localKeys[local[i].Key] = true
				partial[local[i].Key] = true
			}
			for _, t := range tail {
				remoteKeys[t.Key] = true
			}
			add(local)
			add(tail)
			hydrateLocalLate = true
			// The indexes already answered this search. Skip the exact
			// release lookup for the unsplit phrase.
			tmdbLookupStarted = true
			// Check policy before cutting the list, so several films of the
			// same name cannot crowd out a different requested title.
			pageLimit := limit
			limit = len(out)
			joinedSearch = true
			joined, err := finish(out)
			joinedSearch = false
			limit = pageLimit
			if err != nil {
				return nil, err
			}
			if hasEveryJoinedTitle(joined, groups) {
				return rankJoinedTitles(joined, groups, pageLimit, strings.Join(sq.words, " ")), nil
			}
			out = nil
			clear(seen)
			clear(partial)
			clear(localKeys)
			clear(remoteKeys)
			tmdbLookupStarted = false
		}
	}
	// Start the explicit provider read while local rows and policy facts
	// are loaded. An exact local answer can leave the same lookup running.
	type discoveryResult struct {
		items   []core.Title
		started bool
	}
	var discovery <-chan discoveryResult
	tmdbConfigured := c.TMDBConfigured()
	explicitTMDB := tmdbConfigured && boundedExplicitTMDB(ctx)
	tmdbReady := tmdbConfigured && !skipTMDB
	if (wantMovie || wantTV) && !core.IsShortSearch(query) && explicitTMDB && tmdbReady && !core.SearchLocalOnly(ctx) {
		ch := make(chan discoveryResult, 1)
		discovery = ch
		language := c.config().Language
		key := fmt.Sprintf("explicit-title:%t%t:%s:%q", wantMovie, wantTV, language, strings.ToLower(query))
		go func() {
			// Without a confident local answer the response waits for
			// this lookup below, so it runs to TMDB's own answer.
			items, started := c.awaitExplicitTMDBSearch(ctx, key, func(work context.Context) ([]core.Title, error) {
				return c.fetchTitleSearch(work, query, wantMovie, wantTV, limit, 1)
			})
			ch <- discoveryResult{items, started}
		}()
	}
	deferredLocal = year == 0 && !wantSeason && !wantEpisode && (unfiltered || (c.visibilityFor(ctx).Passive() && c.config().ReleaseMode != config.ModeDigital))
	if scoped {
		var supplemental []core.RatingKey
		var scores map[core.RatingKey]float64
		var exact map[core.RatingKey]string
		if ix != nil && (wantMovie || wantTV) {
			supplemental, scores, exact = c.searchKeys(sq, wantMovie, wantTV, searchMaxCandidates, true)
		}
		for _, target := range []struct {
			kind core.MediaType
			want bool
		}{
			{core.TypeMovie, wantMovie}, {core.TypeShow, wantTV},
			{core.TypeSeason, wantSeason}, {core.TypeEpisode, wantEpisode},
		} {
			if !target.want {
				continue
			}
			extra := supplemental
			child := target.kind == core.TypeSeason || target.kind == core.TypeEpisode
			if child {
				extra = nil
				if ix != nil {
					extra, _ = ix.childShort.candidates(query, target.kind == core.TypeSeason, target.kind == core.TypeEpisode)
				}
			}
			keys, err := c.scopedSearchTitleKeys(ctx, searchScope, target.kind, query, year, limit, skipRelease, extra)
			if err != nil {
				return nil, err
			}
			var hits []core.Title
			if child && !deferEpisodes {
				hits, err = c.searchCandidates(ctx, keys, skipRelease, cand != nil)
			} else {
				hits, err = c.searchCandidateRows(ctx, keys, skipRelease, cand != nil)
				if err == nil && child {
					err = c.hydrateRows(ctx, hits, factSet(windowFacts)|factEpisodeAirLoaded, false)
					if err == nil {
						err = c.hydrateShowPolicy(ctx, hits)
					}
				} else if err == nil {
					err = c.hydrateFacts(ctx, hits, windowFacts)
				}
			}
			if err != nil {
				return nil, err
			}
			for i := range hits {
				hits[i].SearchScore = scores[hits[i].Key]
				hits[i].SearchExactName = exact[hits[i].Key]
			}
			add(hits)
			for _, hit := range hits {
				if seen[hit.Key] {
					localKeys[hit.Key] = true
					if !child || deferEpisodes {
						partial[hit.Key] = true
					}
				}
			}
		}
		if !leadingOnly && year == 0 && (wantSeason || wantEpisode) && !slices.ContainsFunc(out, func(t core.Title) bool {
			return matchName(t) != UnmatchedTitleName
		}) {
			fuzzyCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			for _, anchor := range childSearchAnchors(sq.words) {
				for _, kind := range []core.MediaType{core.TypeSeason, core.TypeEpisode} {
					if (kind == core.TypeSeason && !wantSeason) || (kind == core.TypeEpisode && !wantEpisode) {
						continue
					}
					keys, err := c.scopedSearchTitleKeys(fuzzyCtx, searchScope, kind, anchor, 0, 32, skipRelease, nil)
					if err != nil {
						break
					}
					hits, err := c.searchCandidates(fuzzyCtx, keys, skipRelease, cand != nil)
					if err != nil {
						break
					}
					hits = slices.DeleteFunc(hits, func(t core.Title) bool { return matchName(t) == UnmatchedTitleName })
					add(hits)
					for _, hit := range hits {
						if seen[hit.Key] {
							localKeys[hit.Key] = true
						}
					}
				}
			}
			cancel()
		}
		hydrateLocalLate = true
	}
	// Mixed searches reserve separate root and child windows even before the
	// lexicon is published. Popular episode matches cannot crowd out a series.
	mixed := cand != nil && (wantMovie || wantTV) && (wantSeason || wantEpisode)
	if !scoped && (ix != nil || picker || mixed) && (wantMovie || wantTV) {
		var local []core.Title
		var err error
		var scores map[core.RatingKey]float64
		var exact map[core.RatingKey]string
		if picker {
			var keys []core.RatingKey
			keys, scores, exact, err = c.titlePickerRanks(ctx, sq, wantMovie, wantTV, limit)
			if err == nil {
				local, err = c.searchCandidateRows(ctx, keys, skipRelease, cand != nil)
			}
		} else if ix != nil {
			doneLexicon := core.MeasureSearch(ctx, "title_lexicon")
			// With no other title source and no title-name promotion, the
			// index score and affinity completely determine root ordering.
			// SQL can apply the row eligibility and take the page before
			// sending title metadata to the caller.
			generation := c.writeGen.Load()
			c.searchIx.mu.Lock()
			current := c.searchIx.gen == generation && c.searchIx.ix.Load() == ix
			c.searchIx.mu.Unlock()
			useRanked := current && deferredLocal && cand != nil && !unfiltered && !localLibrary &&
				!core.ScopedSearch(ctx) && sq.yearless == nil && !tmdbConfigured &&
				c.tail.cur.Load() == nil && len(c.sourceSearches(wantMovie, wantTV)) == 0
			var names func(core.Title) TitleNameRank
			if useRanked {
				names = matchName
			}
			candidateWindow := limit
			if core.ExplicitSearch(ctx) {
				// Titles from outside the library move down after this cut.
				candidateWindow = max(3*limit, 30)
			}
			if core.ViewerSearch(ctx) && !unfiltered && limit <= searchCutMaxPage {
				// Room for the weaker matches the page leaves out.
				candidateWindow = max(candidateWindow, limit+searchCutWindow)
			}
			keys, indexScores, exactNames, requiresTitleRows := c.searchIx.searchKeyRanks(sq, wantMovie, wantTV, candidateWindow,
				localLibrary || core.ScopedSearch(ctx), names)
			scores, exact = indexScores, exactNames
			// Titles named in the language the viewer reads
			// (title_text_search.go). Their rows are read like the others.
			var translated bool
			keys, translated = c.addTranslatedKeys(ctx, sq, wantMovie, wantTV, candidateWindow, keys, scores, exact)
			requiresTitleRows = requiresTitleRows || translated
			doneLexicon()
			if useRanked && !requiresTitleRows {
				local, err = c.readRankedRoots(ctx, keys, scores, limit)
				rankedRoots = err == nil && c.writeGen.Load() == generation && c.tail.cur.Load() == nil &&
					!c.TMDBConfigured() && len(c.sourceSearches(wantMovie, wantTV)) == 0
				if rankedRoots {
					for _, item := range local {
						scores[item.Key] = item.SearchScore
					}
				}
			}
			if !rankedRoots {
				if useRanked {
					keys = keys[:min(len(keys), candidateWindow)]
				}
				local, err = c.searchCandidateRows(ctx, keys, skipRelease, cand != nil)
			}
		}
		if (ix == nil && !picker) || (err == nil && len(local) == 0 && year > 0) {
			// A year retry must still find an admitted title when the
			// popularity-ranked lexicon cut held only future titles.
			var roots []string
			if wantMovie {
				roots = append(roots, "'movie'")
			}
			if wantTV {
				roots = append(roots, "'show'")
			}
			local, err = c.searchLiteral(ctx, query, strings.Join(roots, ","), year, limit*2, skipRelease, false, true, !unfiltered, nil, false)
		}
		if err == nil {
			err = c.hydrateFacts(ctx, local, windowFacts)
		}
		if err != nil {
			localErr = err
		}
		hydrateLocalLate = true
		for i := range local {
			local[i].SearchScore = scores[local[i].Key]
			local[i].SearchExactName = exact[local[i].Key]
		}
		add(wanted(local))
		for _, item := range local {
			if seen[item.Key] {
				localKeys[item.Key] = true
				partial[item.Key] = true
			}
		}
		if rankedRoots {
			return finish(out)
		}
	}
	if !scoped && !picker && (ix == nil || wantSeason || wantEpisode) {
		var children []string
		if wantSeason {
			children = append(children, "'season'")
		}
		if wantEpisode {
			children = append(children, "'episode'")
		}
		types := children
		if ix == nil && !mixed {
			var roots []string
			if wantMovie {
				roots = append(roots, "'movie'")
			}
			if wantTV {
				roots = append(roots, "'show'")
			}
			types = append(roots, children...)
		}
		if len(types) > 0 {
			// Deferred, or for a candidate search, the literal match reads
			// movies and shows as rows, as the title index's are read.
			rows := deferredLocal || (cand != nil && !unfiltered)
			var keys []core.RatingKey
			bounded := false
			if ix != nil && year == 0 {
				keys, bounded = ix.childShort.candidates(query, wantSeason, wantEpisode)
			}
			local, err := c.searchLiteral(ctx, query, strings.Join(types, ","), year, limit*2, skipRelease, ix == nil && !mixed && wantMovie && wantTV && len(children) == 0, deferredLocal || deferEpisodes, cand != nil && !unfiltered, keys, bounded)
			if err == nil && !bounded && year == 0 && len(children) > 0 {
				anchors := childSearchAnchors(sq.words)
				named := func(t core.Title) bool { return matchName(t) != UnmatchedTitleName }
				if len(anchors) > 0 && !slices.ContainsFunc(out, named) && !slices.ContainsFunc(local, named) {
					// Reuse the literal indexes to find candidates with an
					// unchanged part of the title. Score only bounded hits.
					fuzzyCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
					seenChild := make(map[core.RatingKey]bool, len(local))
					for _, t := range local {
						seenChild[t.Key] = true
					}
					for _, anchor := range anchors {
						hits, fuzzyErr := c.searchLiteral(fuzzyCtx, anchor, strings.Join(children, ","), 0, 32, skipRelease, false, deferredLocal || deferEpisodes, cand != nil && !unfiltered, nil, false)
						if fuzzyErr != nil {
							break
						}
						for _, hit := range hits {
							if !seenChild[hit.Key] && named(hit) {
								seenChild[hit.Key] = true
								local = append(local, hit)
							}
						}
					}
					cancel()
				}
			}
			if err == nil && rows {
				hydrateLocalLate = true
				if deferEpisodes {
					// Read only the local policy facts and inherited rating.
					// Credits, numbering, and display metadata wait for the page.
					err = c.hydrateRows(ctx, local, factSet(windowFacts)|factEpisodeAirLoaded, false)
					if err == nil {
						err = c.hydrateShowPolicy(ctx, local)
					}
				} else {
					var roots []core.Title
					var at []int
					for i := range local {
						if local[i].Type == core.TypeMovie || local[i].Type == core.TypeShow {
							roots = append(roots, local[i])
							at = append(at, i)
						}
					}
					err = c.hydrateFacts(ctx, roots, windowFacts)
					for j, i := range at {
						local[i] = roots[j]
					}
				}
			}
			if err != nil && localErr == nil {
				localErr = err
			}
			add(wanted(local))
			for _, item := range local {
				if seen[item.Key] {
					localKeys[item.Key] = true
					if rows && (item.Type == core.TypeMovie || item.Type == core.TypeShow || deferEpisodes && item.Type == core.TypeEpisode) {
						partial[item.Key] = true
					}
				}
			}
		}
	}
	// The long tail (tail_index.go): every other title in TMDB's export,
	// from this node's own index. Hits are summaries, never stored; the
	// visibility pass treats them as remote. A title whose date is not
	// known yet is let through; a confirmed undated or future one is not,
	// as for library titles.
	// Tail hits rank under the outside margin (search_tail_merge.go); one
	// that is the exact title answers without waiting for TMDB.
	tailKeys := map[core.RatingKey]bool{}
	tailAnswered := false
	if wantMovie || wantTV {
		doneTail := core.MeasureSearch(ctx, "tail_lexicon")
		hits, scores := c.searchTail(sq, wantMovie, wantTV, limit)
		doneTail()
		inLibrary, err := c.searchMembership(ctx, picker, len(hits), func(i int) core.RatingKey { return hits[i].Title.Key })
		if err != nil {
			return nil, err
		}
		tail := make([]core.Title, 0, len(hits))
		for _, e := range hits {
			t := e.Title
			if seen[t.Key] || inLibrary(t.Key) || (!unfiltered && !e.DateUnknown && !t.IsReleased(c.now())) {
				continue
			}
			tail = append(tail, t)
			tailKeys[t.Key] = true
		}
		tailAnswered = tailAnswers(tail, scores)
		if len(tail) > 0 {
			liftKnownTitles(out)
			out = mergeTailHits(out, tail, scores, limit)
			for _, t := range out {
				seen[t.Key] = true
			}
		}
	}
	// A missing or failing metadata service must not fail the request.
	// Context cancellation still aborts. A local query error is returned
	// only when there is nothing else to answer with.
	localAnswer := func() ([]core.Title, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if localErr != nil && len(out) == 0 {
			return nil, localErr
		}
		return finish(out)
	}
	// A one- or two-letter prefix answers from the mirror's indexes only:
	// asking TMDB on every keystroke is work the next one throws away.
	if (!wantMovie && !wantTV) || ((core.IsShortSearch(query) || core.SearchLocalOnly(ctx)) && !core.WantsSearchOffers(ctx)) {
		return localAnswer()
	}
	sources := c.sourceSearches(wantMovie, wantTV)
	if !tmdbReady && len(sources) == 0 {
		return localAnswer()
	}
	kinds := fmt.Sprintf("%t%t", wantMovie, wantTV)
	language := c.config().Language
	searchKey := fmt.Sprintf("search:%t:%s:%d:%d:%s:%q", tmdbReady, kinds, limit, year, language, query)
	for _, source := range sources {
		searchKey += "|" + string(source.ID())
	}
	fetchTMDB := func(ctx context.Context) ([]core.Title, error) {
		return c.fetchTitleSearch(ctx, query, wantMovie, wantTV, limit, 3)
	}
	var remote []core.Title
	if discovery != nil {
		tmdbLookupStarted = true
		if tailAnswered || slices.ContainsFunc(out, func(t core.Title) bool { return t.SearchScore >= searchConfident }) {
			select {
			case hit := <-discovery:
				remote = hit.items
				tmdbLookupStarted = hit.started
			default:
				core.SearchPendingFrom(ctx).Mark()
			}
		} else {
			select {
			case hit := <-discovery:
				remote = hit.items
				tmdbLookupStarted = hit.started
				awaitedTMDB = len(remote) > 0
			case <-ctx.Done():
				core.SearchPendingFrom(ctx).Mark()
			}
		}
	} else if explicitTMDB && tmdbReady {
		// Without a confident local answer the response holds for TMDB's
		// answer; with one, TMDB runs detached for the next search.
		wait := !tailAnswered && !slices.ContainsFunc(out, func(t core.Title) bool { return t.SearchScore >= searchConfident })
		if wait || !core.SearchLocalOnly(ctx) {
			key := fmt.Sprintf("explicit-title:%s:%s:%q", kinds, language, strings.ToLower(query))
			fetch := func(work context.Context) ([]core.Title, error) {
				return c.fetchTitleSearch(work, query, wantMovie, wantTV, limit, 1)
			}
			if wait {
				remote, tmdbLookupStarted = c.awaitExplicitTMDBSearch(ctx, key, fetch)
				awaitedTMDB = len(remote) > 0
			} else {
				remote, tmdbLookupStarted = c.cachedExplicitTMDBSearch(ctx, key, 0, fetch)
			}
		}
	}
	if core.SearchLocalOnly(ctx) {
		if tmdbReady && !explicitTMDB {
			core.CollectSearchOffer(ctx, core.SearchOffer{
				ID: "metadata:tmdb", Kind: "metadata", Label: "More from TMDB",
				Find: func(work context.Context) ([]core.Title, error) {
					titles, err := fetchTMDB(work)
					if err != nil {
						return nil, err
					}
					c.rememberListSummaries(titles)
					return c.FilterVisibility(work, titles), nil
				},
			})
		}
		for _, source := range sources {
			core.CollectSearchOffer(ctx, core.SearchOffer{
				ID: "metadata:" + string(source.ID()), Kind: "metadata", Label: "More from the catalogue",
				Find: func(work context.Context) ([]core.Title, error) {
					hits := c.searchSourceRows(work, []core.MetadataSource{source}, core.MetadataSearch{Title: query, Year: year, Language: language}, wantMovie, wantTV, 12)
					return c.FilterVisibility(work, hits), work.Err()
				},
			})
		}
	}
	// Other providers retain their existing search path and cache. Keep
	// them separate so their response cannot delay the bounded TMDB result.
	if !core.SearchLocalOnly(ctx) && (tmdbReady && !explicitTMDB || len(sources) > 0) {
		if explicitTMDB {
			searchKey += ":sources"
		}
		fetch := func(ctx context.Context) (any, error) {
			var remote []core.Title
			var err error
			if tmdbReady && !explicitTMDB {
				remote, err = fetchTMDB(ctx)
			}
			remote = append(remote, c.searchSourceRows(ctx, sources, core.MetadataSearch{Title: query, Year: year, Language: language}, wantMovie, wantTV, min(max(limit, 20), 100))...)
			if len(remote) == 0 && err != nil {
				return nil, err
			}
			// Search hits are summaries in memory only: a title is stored when
			// someone opens it (Get), never because it matched a search.
			c.rememberListSummaries(remote)
			c.remoteSearches.put(searchKey, remote, c.now())
			return remote, nil
		}
		wait := searchRemoteWait
		switch {
		case explicitTMDB:
			wait = 0
		case core.ColdSearch(ctx) && len(out) > 0:
			wait = 0
		case tailAnswered || slices.ContainsFunc(out, func(t core.Title) bool { return t.SearchScore >= searchConfident }) || (!noReadWait(ctx) && c.hasExactPersonMatch(ctx, sq)):
			// The mirror holds the title or credited person the viewer typed:
			// answer now. TMDB still runs, detached, and what it finds answers the
			// next search (remoteSearches).
			wait = 0
		case len(out) >= limit:
			// The mirror already answers the search; take TMDB's results only if
			// they are immediate.
			wait = searchRemoteGrace
		}
		if noReadWait(providerCtx) || core.LocalResponse(providerCtx) {
			wait = 0
		} else if !tmdbReady && core.ExplicitSearch(ctx) && !explicitTMDB {
			wait = 0
			if len(out) == 0 {
				wait = coldSourceSearchWait
				providerCtx = coldCtx
			}
		}
		// A detached search that finished answers the next one: its hits are
		// summaries in memory, never stored, so the mirror cannot.
		providerHits, ok := c.remoteSearches.get(searchKey, c.now())
		if !ok {
			var got any
			var err error
			if wait > 0 && providerAwaited(providerCtx) {
				// Nothing local answers this cold search: hold the response
				// for the provider, bounded by its request allowance.
				got, err = c.awaitHydrationValue(providerCtx, searchKey, func(work context.Context) (any, error) {
					work, cancel := context.WithTimeout(work, explicitTMDBSearchWait)
					defer cancel()
					return fetch(work)
				})
			} else {
				got, err = c.hydrateValue(providerCtx, searchKey, wait, fetch)
			}
			if err != nil {
				if len(sources) > 0 && errors.Is(err, errHydrating) && c.refreshing(searchKey) {
					core.SearchPendingFrom(ctx).Mark()
				}
			} else {
				providerHits, _ = got.([]core.Title)
			}
		}
		remote = append(remote, providerHits...)
	}
	if len(remote) == 0 || ctx.Err() != nil {
		return localAnswer()
	}

	// Reload so callers get hydrated/genres-preserved rows, in one
	// batch rather than a read per result.
	loaded := c.reloadSummaries
	if deferredLocal {
		loaded = c.reloadSearchRows
	}
	reloaded := loaded(ctx, remote)
	inLibrary, err := c.searchMembership(ctx, picker, len(reloaded), func(i int) core.RatingKey { return reloaded[i].Key })
	if err != nil {
		return nil, err
	}
	for _, t := range reloaded {
		if t.SearchScore = scoreSearchText(sq, &t); t.SearchScore == 0 {
			// TMDB matched a name the catalogue does not hold.
			t.SearchScore = searchRemoteOnly + popularityPrior(t.Popularity, t.VoteCount)
		}
		if !inLibrary(t.Key) {
			t.SearchScore, t.SearchOutside = outsideScore(t.SearchScore), true
		}
		if tailKeys[t.Key] {
			// TMDB's summary of a tail hit: its display title, date,
			// poster and votes replace the export's name alone.
			if i := slices.IndexFunc(out, func(o core.Title) bool { return o.Key == t.Key }); i >= 0 {
				t.SearchScore = max(t.SearchScore, out[i].SearchScore)
				out[i] = t
			}
			continue
		}
		wasSeen := seen[t.Key]
		add([]core.Title{t})
		if deferredLocal && !wasSeen && seen[t.Key] {
			remoteKeys[t.Key] = true
		}
	}
	return finish(out)
}

func (c *Catalog) queryTitlesUnfiltered(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	out, err := c.queryTitleRowsUnfiltered(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(t core.Title) bool { return t.Adult })
	if err := c.hydrateSlice(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Catalog) queryTitleRowsUnfiltered(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st.t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// sortTitlesForSearch orders search results best match first (SearchScore,
// see search_titles.go), then most popular.
func sortTitlesForSearch(items []core.Title) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].SearchScore != items[j].SearchScore {
			return items[i].SearchScore > items[j].SearchScore
		}
		if items[i].Popularity != items[j].Popularity {
			return items[i].Popularity > items[j].Popularity
		}
		return items[i].Key < items[j].Key
	})
}

// searchLiteral is the literal title match over types (a quoted SQL list):
// the most popular titles whose name holds query. Without the title index
// (walk) a dense movie and show term is read from the popularity index.
func (c *Catalog) searchLiteral(ctx context.Context, query, types string, year, n int, unfiltered, walk, deferFacts, partial bool, keys []core.RatingKey, bounded bool) ([]core.Title, error) {
	defer core.MeasureSearch(ctx, "child_sql")()
	if query == "" || bounded && len(keys) == 0 {
		return nil, nil
	}
	dialect := store.DialectOf(c.db)
	shortSQLite := !bounded && dialect == store.SQLite && !sqliteTrigramMatch(query)
	folded := c.pgSearchReady.Load() && !store.IsASCII(query)
	shortPostgres := !bounded && dialect == store.Postgres && !postgresLiteralTrigram(query, folded)
	// Client searches run the indexed literal query even if the in-memory
	// index is still publishing. The density probe and popularity streams
	// otherwise add several reads only when the term has many matches.
	if walk && core.SearchMemoFrom(ctx) == nil && !core.ExplicitSearch(ctx) && year == 0 && !shortSQLite && !shortPostgres {
		if keys, ok, err := c.searchByPopularity(ctx, query, n, unfiltered); err == nil && ok {
			if deferFacts {
				return c.searchCandidateRows(ctx, keys, unfiltered, partial)
			}
			return c.searchCandidates(ctx, keys, unfiltered, partial)
		}
	}
	adult := ""
	if unfiltered {
		adult = "adult=0 AND "
	}
	// With the rank built, movies and shows order by its popularity
	// snapshot, as the popularity walk does.
	pop := "popularity"
	if walk && c.rankReady.Load() {
		pop = "COALESCE((SELECT CAST(-r.rk AS DOUBLE PRECISION) FROM catalog_rank r WHERE r.key=catalog_titles.key), popularity)"
	}
	gateWhere := ""
	var gateArgs []any
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			gateWhere = " AND " + gc
			gateArgs = ga
		}
		if year > 0 {
			// Both literal root legs must discard unreleased titles
			// before they pick their preferred-year/popularity prefix.
			release, releaseArgs := c.searchRootReleaseSQL("catalog_titles")
			gateWhere += " AND " + release
			gateArgs = append(gateArgs, releaseArgs...)
		}
	}
	var q string
	var args []any
	memoRatings := deferFacts && !unfiltered && reqmemo.Active(ctx)
	columns := titleCols
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles") + " AS _stored_enforcement"
	}
	if dialect == store.SQLite && !bounded && !shortSQLite && year == 0 && (!walk || core.SearchMemoFrom(ctx) != nil || core.ExplicitSearch(ctx)) {
		q, args = searchLiteralSQLiteRanked(query, types, columns, gateWhere, gateArgs, n)
	} else if dialect == store.Postgres && !bounded && !shortPostgres {
		q, args = searchLiteralPostgresQuery(query, types, adult, pop, gateWhere, gateArgs, year, n, memoRatings, folded)
	} else {
		match, matchArgs := c.titleMatch("", query)
		switch {
		case shortSQLite:
			match, matchArgs = sqliteShortLiteralMatch("catalog_titles.", query)
		case shortPostgres:
			match, matchArgs = postgresShortLiteralMatch("catalog_titles.", query, folded)
		}
		if bounded {
			match, matchArgs = titleMatchRow(dialect, "catalog_titles.", query, folded)
			match = "catalog_titles.key IN (" + placeholders(len(keys)) + ") AND " + match
			keyArgs := make([]any, 0, len(keys)+len(matchArgs))
			for _, key := range keys {
				keyArgs = append(keyArgs, int64(key))
			}
			args = append(keyArgs, matchArgs...)
		} else {
			args = matchArgs
		}
		table := "catalog_titles"
		if store.DialectOf(c.db) == store.SQLite && (bounded || shortSQLite || sqliteTrigramMatch(query)) {
			// Drive this lookup from the matched rowids. A type index
			// otherwise lets SQLite walk every episode to test membership.
			table += " NOT INDEXED"
		}
		q = `SELECT ` + columns + ` FROM ` + table + ` WHERE ` + adult + `type IN (` + types + `) AND ` + searchWithoutAlias("catalog_titles.key") + ` AND ` + match + gateWhere + ` ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, ` + pop + ` DESC, key ASC LIMIT ?`
		args = append(args, gateArgs...)
		args = append(args, year, year, n)
	}
	generation := c.writeGen.Load()
	if deferFacts {
		titles, err := c.querySearchRows(ctx, unfiltered, partial, memoRatings, q, args...)
		if err == nil && !unfiltered && gateWhere != "" {
			c.rememberSearchShowEvidence(ctx, generation, titles)
		}
		return titles, err
	}
	if unfiltered {
		return c.queryTitlesUnfiltered(ctx, q, args...)
	}
	if candidate := core.SearchCandidatesFrom(ctx); core.SearchSummaryFacts(ctx) && candidate != nil {
		// Card and hint searches need episode ancestry and policy facts,
		// but do not render credits, trailers or alternative titles.
		facts := candidate.Facts | c.viewerPolicyFacts(ctx) | c.policyFacts(c.visibilityFor(ctx))
		// Inherited episode policy uses the child's keywords when present.
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, factSet(facts|core.FactKeywords))
	}
	titles, err := c.queryTitlesRows(ctx, false, partial, q, args...)
	if err == nil && gateWhere != "" {
		c.rememberSearchShowEvidence(ctx, generation, titles)
	}
	return titles, err
}

// Intersect individual trigrams because upgraded SQLite indexes may use
// detail=column, which cannot match a multi-trigram phrase. The LIKE
// predicates still check the literal substring and its existing case rules.
func searchLiteralSQLiteRanked(query, types, columns, gateWhere string, gateArgs []any, limit int) (string, []any) {
	runes := []rune(query)
	grams := make([]string, 0, len(runes)-2)
	seen := make(map[string]bool, len(runes)-2)
	for i := 0; i+3 <= len(runes); i++ {
		gram := string(runes[i : i+3])
		if !seen[gram] {
			seen[gram] = true
			grams = append(grams, `"`+strings.ReplaceAll(gram, `"`, `""`)+`"`)
		}
	}
	match := strings.Join(grams, " AND ")
	like := "%" + escapeLike(query) + "%"
	eligible := "adult=0 AND type IN (" + types + ") AND " + searchWithoutAlias("catalog_titles.key") + gateWhere
	primary := `SELECT catalog_titles.key AS key FROM catalog_titles_fts f
		CROSS JOIN catalog_titles NOT INDEXED ON catalog_titles.key=f.rowid
		WHERE catalog_titles_fts MATCH ? AND (catalog_titles.title LIKE ? OR catalog_titles.original_title LIKE ?)
		AND ` + eligible + ` ORDER BY f.rank LIMIT ?`
	alternate := `SELECT catalog_titles.key AS key FROM catalog_alt_titles_fts f
		CROSS JOIN catalog_alt_titles a ON a.rowid=f.rowid
		CROSS JOIN catalog_titles NOT INDEXED ON catalog_titles.key=a.key
		WHERE catalog_alt_titles_fts MATCH ? AND a.title LIKE ?
		AND NOT EXISTS (SELECT 1 FROM catalog_alt_titles prior
			WHERE prior.key=a.key AND prior.rowid<a.rowid AND prior.title LIKE ?)
		AND ` + eligible + ` ORDER BY f.rank LIMIT ?`
	args := []any{match, like, like}
	args = append(args, gateArgs...)
	args = append(args, limit, match, like, like)
	args = append(args, gateArgs...)
	args = append(args, limit, limit)
	return `SELECT ` + columns + ` FROM catalog_titles NOT INDEXED WHERE key IN (
		SELECT key FROM (` + primary + `) UNION SELECT key FROM (` + alternate + `)
	) ORDER BY popularity DESC,key LIMIT ?`, args
}

// searchLiteralPostgresQuery splits primary title matching from alternative-title
// matching into a UNION of two bounded top-N legs so PostgreSQL uses its
// pg_trgm BitmapOr plan on catalog_titles and catalog_alt_titles_title_trgm
// without scanning catalog_titles or fetching matching heap blocks twice.
func searchLiteralPostgresQuery(query, types, adult, pop, gateWhere string, gateArgs []any, year, n int, memoRatings, folded bool) (string, []any) {
	primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates("", query, folded)
	legs := []struct {
		cond string
		args []any
	}{
		{
			cond: primary,
			args: primaryArgs,
		},
		{
			cond: `catalog_titles.key IN (SELECT a.key FROM catalog_alt_titles a WHERE ` + alternate + `)`,
			args: alternateArgs,
		},
	}
	parts := make([]string, 0, len(legs))
	args := make([]any, 0, len(legs)*(2+len(gateArgs)+3)+3)
	for _, leg := range legs {
		parts = append(parts, `(SELECT `+titleCols+`, `+pop+` AS _search_pop FROM catalog_titles WHERE `+adult+`type IN (`+types+`) AND `+searchWithoutAlias("catalog_titles.key")+` AND `+leg.cond+gateWhere+` ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, `+pop+` DESC, key ASC LIMIT ?)`)
		args = append(args, leg.args...)
		args = append(args, gateArgs...)
		args = append(args, year, year, n)
	}
	columns := titleCols
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles")
	}
	q := `SELECT ` + columns + ` FROM (` + strings.Join(parts, ` UNION `) + `) catalog_titles ORDER BY CASE WHEN ?>0 AND year=? THEN 0 ELSE 1 END, _search_pop DESC, key ASC LIMIT ?`
	args = append(args, year, year, n)
	return q, args
}

// List returns curated and trending rows from a configured metadata source.
func (c *Catalog) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	return c.list(ctx, list, t, limit, false)
}

// BuildList gives model workers a bounded chance to use a newly refreshed
// chart. The chart fill owns its deadline and can finish after a worker moves on.
func (c *Catalog) BuildList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	return c.list(ctx, list, t, limit, true)
}

func (c *Catalog) list(ctx context.Context, list string, t core.MediaType, limit int, build bool) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	tmdbReady := c.TMDBConfigured()
	if tmdbReady && (list == "trending_day" || list == "trending_week") {
		return c.readTrendingList(ctx, list, t, limit, build)
	}
	cacheKey := fmt.Sprint(tmdbReady, core.CatalogCandidates(ctx)) + list + "|" + string(t) + "|" + strconv.Itoa(limit) + fmt.Sprint("|viewer:", core.CatalogViewerID(ctx), "|revision:", c.ViewerRulesRevision(&core.User{ID: core.CatalogViewerID(ctx)}))
	var sources []core.MetadataSource
	if !tmdbReady {
		sources = c.metadataListSources(list, t)
		if len(sources) == 0 {
			return nil, nil
		}
		for _, source := range sources {
			cacheKey += "|" + string(source.ID())
		}
	}
	c.listMu.Lock()
	var staleItems []core.Title
	if e, ok := c.listCache[cacheKey]; ok {
		if c.now().Before(e.expires) {
			items := append([]core.Title(nil), e.items...)
			c.listMu.Unlock()
			return c.releasedTitles(ctx, c.FilterVisibility(ctx, items)), nil
		}
		if len(e.items) > 0 {
			staleItems = append([]core.Title(nil), e.items...)
		}
	}
	c.listMu.Unlock()
	refreshKey := "list-refresh:" + cacheKey
	if (core.LocalResponse(ctx) || noReadWait(ctx)) && len(staleItems) > 0 {
		if !c.refreshMissed(refreshKey) {
			bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
			_ = c.hydrate(bgCtx, refreshKey, 0, func(ctx context.Context) error {
				_, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
				return err
			})
		}
		return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, staleItems)), limit), nil
	}
	if noReadWait(ctx) && len(staleItems) == 0 {
		if !c.refreshMissed(refreshKey) {
			bgCtx := core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget))
			_ = c.hydrate(bgCtx, refreshKey, 0, func(ctx context.Context) error {
				_, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
				return err
			})
		}
		return nil, nil
	}
	out, err := c.refreshCachedList(ctx, cacheKey, tmdbReady, sources, list, t, limit)
	if (err != nil || len(out) == 0) && len(staleItems) > 0 {
		retryTTL := min(c.listTTL, 5*time.Minute)
		c.listMu.Lock()
		if cur, ok := c.listCache[cacheKey]; !ok || len(cur.items) == 0 {
			c.keepListLocked(cacheKey, listEntry{items: append([]core.Title(nil), staleItems...), expires: c.now().Add(retryTTL)})
		} else {
			cur.expires = c.now().Add(retryTTL)
			c.listCache[cacheKey] = cur
		}
		c.listMu.Unlock()
		return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, staleItems)), limit), nil
	}
	return out, err
}

const (
	// An expired list is still shown while a fresh one loads, so it stays for
	// a day without use: the first page of the next morning has it.
	listStale = 24 * time.Hour
	// Expired similar titles are shown the same way. Without them a page shows
	// the title's stored recommendations while they load.
	similarStale = time.Hour
	// maxListTitles bounds the titles all kept lists hold, about 3 KB each.
	maxListTitles = 20_000
)

// keepListLocked stores a list. Past the bound it drops the lists that
// expired first, down to three quarters of it. Callers hold listMu.
func (c *Catalog) keepListLocked(key string, entry listEntry) {
	c.listCache[key] = entry
	held := 0
	for _, e := range c.listCache {
		held += 1 + len(e.items)
	}
	if held <= maxListTitles {
		return
	}
	keys := slices.Collect(maps.Keys(c.listCache))
	slices.SortFunc(keys, func(a, b string) int { return c.listCache[a].expires.Compare(c.listCache[b].expires) })
	for _, old := range keys {
		if held <= maxListTitles*3/4 {
			return
		}
		if old != key {
			held -= 1 + len(c.listCache[old].items)
			delete(c.listCache, old)
		}
	}
}

// DropStaleLists forgets the lists nothing has asked for since they expired
// listStale ago: also those of viewer rules that no longer exist. It also
// forgets old similar titles, and the episode lists no request can use again.
func (c *Catalog) DropStaleLists() {
	c.listMu.Lock()
	now := c.now()
	maps.DeleteFunc(c.listCache, func(_ string, e listEntry) bool { return now.Sub(e.expires) >= listStale })
	maps.DeleteFunc(c.similarCache, func(_ core.RatingKey, e listEntry) bool { return now.Sub(e.expires) >= similarStale })
	c.listMu.Unlock()

	c.cacheMu.Lock()
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	maps.DeleteFunc(c.grandCache, func(_ core.RatingKey, e cachedBrowse) bool { return e.gen != gen || e.minute != minute })
	c.cacheMu.Unlock()
}

func (c *Catalog) refreshCachedList(ctx context.Context, cacheKey string, tmdbReady bool, sources []core.MetadataSource, list string, t core.MediaType, limit int) ([]core.Title, error) {
	storeResult := func(items []core.Title) []core.Title {
		c.listMu.Lock()
		prev, hasPrev := c.listCache[cacheKey]
		if len(items) == 0 && hasPrev && len(prev.items) > 0 {
			prev.expires = c.now().Add(min(c.listTTL, 5*time.Minute))
			c.listCache[cacheKey] = prev
			kept := append([]core.Title(nil), prev.items...)
			c.listMu.Unlock()
			return limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, kept)), limit)
		}
		c.keepListLocked(cacheKey, listEntry{items: append([]core.Title(nil), items...), expires: c.now().Add(c.listTTL)})
		c.listMu.Unlock()
		return items
	}
	if !tmdbReady {
		items, err := c.sourceListRows(ctx, sources, list, t, limit)
		if err != nil || len(items) == 0 {
			return nil, err
		}
		items = limitTitles(c.releasedTitles(ctx, c.FilterVisibility(ctx, items)), limit)
		c.rememberListSummaries(items)
		return storeResult(items), nil
	}
	items, err := c.fetchList(ctx, list, t, limit)
	if errors.Is(err, tmdb.ErrNoKey) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := c.mirrorListSummaries(ctx, "list:"+cacheKey, items, false); err != nil {
		return nil, err
	}
	// Hydrate the list together: the facet queries are already batch-aware.
	keys := make([]core.RatingKey, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	hydrated, loadErr := c.titlesByKeys(ctx, keys)
	byKey := make(map[core.RatingKey]core.Title, len(hydrated))
	for _, t := range hydrated {
		byKey[t.Key] = t
	}
	out := make([]core.Title, 0, len(items))
	for _, it := range items {
		if t, ok := byKey[it.Key]; ok {
			out = append(out, t)
		} else if loadErr != nil {
			if st, err := c.loadByKey(ctx, it.Key); err == nil {
				out = append(out, st.t)
			} else {
				out = append(out, it)
			}
		} else {
			out = append(out, it)
		}
	}
	out = limitTitles(c.releasedTitles(ctx, out), limit)
	return storeResult(out), nil
}

func (c *Catalog) fetchList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	pages := (limit + 19) / 20
	if pages < 1 {
		pages = 1
	}
	maxPages := 5
	if list == "trending_day" || list == "trending_week" {
		maxPages = trendPoolSize / 20
	}
	if pages > maxPages {
		pages = maxPages
	}
	collectMovies := func(fn func(page int) (*tmdb.Paged[tmdb.Movie], error)) ([]core.Title, error) {
		var out []core.Title
		for p := 1; p <= pages; p++ {
			res, err := fn(p)
			if err != nil {
				return out, err
			}
			for _, m := range res.Results {
				if t := c.movieToTitle(ctx, m); !c.omitsVideo(t) {
					out = append(out, t)
				}
			}
			if p >= res.TotalPages || len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	collectTV := func(fn func(page int) (*tmdb.Paged[tmdb.TVShow], error)) ([]core.Title, error) {
		var out []core.Title
		for p := 1; p <= pages; p++ {
			res, err := fn(p)
			if err != nil {
				return out, err
			}
			for _, s := range res.Results {
				out = append(out, c.tvToTitle(ctx, s))
			}
			if p >= res.TotalPages || len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	switch list {
	case "trending_day", "trending_week":
		window := "week"
		if list == "trending_day" {
			window = "day"
		}
		switch t {
		case core.TypeMovie:
			return collectMovies(func(p int) (*tmdb.Paged[tmdb.Movie], error) { return c.tmdb().TrendingMovies(ctx, window, p) })
		case core.TypeShow:
			return collectTV(func(p int) (*tmdb.Paged[tmdb.TVShow], error) { return c.tmdb().TrendingTV(ctx, window, p) })
		default:
			var out []core.Title
			for p := 1; p <= pages; p++ {
				res, err := c.tmdb().TrendingAll(ctx, window, p)
				if err != nil {
					return out, err
				}
				for _, r := range res.Results {
					if r.MediaType == "movie" {
						if t := c.movieToTitle(ctx, r.AsMovie()); !c.omitsVideo(t) {
							out = append(out, t)
						}
					} else if r.MediaType == "tv" {
						out = append(out, c.tvToTitle(ctx, r.AsTV()))
					}
				}
				if p >= res.TotalPages || len(out) >= limit {
					break
				}
			}
			return out, nil
		}
	case "popular", "top_rated", "now_playing", "upcoming", "airing_today", "on_the_air":
		if t == core.TypeShow {
			l := list
			if l == "now_playing" {
				l = "airing_today"
			}
			if l == "upcoming" {
				l = "on_the_air"
			}
			return collectTV(func(p int) (*tmdb.Paged[tmdb.TVShow], error) { return c.tmdb().TVList(ctx, l, p) })
		}
		l := list
		if l == "airing_today" || l == "on_the_air" {
			l = "now_playing"
		}
		return collectMovies(func(p int) (*tmdb.Paged[tmdb.Movie], error) { return c.tmdb().MovieList(ctx, l, p) })
	default:
		return nil, fmt.Errorf("catalog: unknown list %q", list)
	}
}

// Similar returns TMDB recommendations ∪ similar (recommendations first).
func (c *Catalog) Similar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	items, err := c.similarCached(ctx, key, limit, 0)
	return copySummaryTitles(items), err
}

// BuildSimilar lets background recommendation builders warm and use the same
// candidate pool that feeds client requests.
func (c *Catalog) BuildSimilar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	if limit <= 0 {
		limit = 20
	}
	return c.similarCached(ctx, key, limit, hydrateBudget)
}

func (c *Catalog) similarCached(ctx context.Context, key core.RatingKey, limit int, wait time.Duration) ([]core.Title, error) {
	switch key.Kind() {
	case core.KindSeason, core.KindEpisode:
		key = core.ShowKey(key.TMDB())
	case core.KindMovie, core.KindShow:
	default:
		return nil, fmt.Errorf("%w: key %s", core.ErrNotFound, key)
	}
	if !c.TMDBConfigured() {
		return []core.Title{}, nil
	}
	cacheKey := "similar:" + key.String()
	c.listMu.Lock()
	cached, ok := c.similarCache[key]
	c.listMu.Unlock()
	if (!ok || !c.now().Before(cached.expires)) && !c.refreshMissed(cacheKey) {
		items, err := c.refreshSimilar(ctx, key, wait)
		if err == nil {
			cached.items, _ = items.([]core.Title)
		} else if wait > 0 && !ok {
			return nil, err
		}
	}
	if !ok && wait == 0 {
		// Detail hydration already stores the provider's recommendations.
		// Use them while the combined recommendation and similar list warms.
		items, _, err := c.CrowdRecommendations(ctx, key, 1, false)
		if err != nil {
			return nil, err
		}
		cached.items = items
	}
	return limitTitles(c.releasedTitles(ctx, cached.items), limit), nil
}

func copySummaryTitles(items []core.Title) []core.Title {
	if items == nil {
		return nil
	}
	out := make([]core.Title, len(items))
	for i := range items {
		t := items[i]
		t.Genres = slices.Clone(t.Genres)
		t.Keywords = slices.Clone(t.Keywords)
		t.AlternativeTitles = slices.Clone(t.AlternativeTitles)
		t.ShowAlternativeTitles = slices.Clone(t.ShowAlternativeTitles)
		t.Studios = slices.Clone(t.Studios)
		t.Countries = slices.Clone(t.Countries)
		t.Cast = slices.Clone(t.Cast)
		t.Directors = slices.Clone(t.Directors)
		t.Writers = slices.Clone(t.Writers)
		t.Crew = slices.Clone(t.Crew)
		out[i] = t
	}
	return out
}

func (c *Catalog) refreshSimilar(ctx context.Context, key core.RatingKey, wait time.Duration) (any, error) {
	return c.hydrateValue(ctx, "similar:"+key.String(), wait, func(bg context.Context) (any, error) {
		items, err := c.fetchSimilar(core.WithoutCatalogViewer(bg), key)
		if err != nil {
			return nil, err
		}
		c.listMu.Lock()
		if c.similarCache == nil || len(c.similarCache) >= listMirrorMax {
			c.similarCache = make(map[core.RatingKey]listEntry)
		}
		c.similarCache[key] = listEntry{items: items, expires: c.now().Add(c.listTTL)}
		c.listMu.Unlock()
		return items, nil
	})
}

func (c *Catalog) fetchSimilar(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	recs, recErr := c.fetchCrowd(ctx, key, 1)
	var similar []core.Title
	var simErr error
	switch key.Kind() {
	case core.KindMovie:
		var result *tmdb.Paged[tmdb.Movie]
		result, simErr = c.tmdb().MovieSimilar(ctx, key.TMDB(), 1)
		similar = movieCrowdTitles(c, ctx, result)
	case core.KindShow:
		var result *tmdb.Paged[tmdb.TVShow]
		result, simErr = c.tmdb().TVSimilar(ctx, key.TMDB(), 1)
		similar = tvCrowdTitles(c, ctx, result)
	default:
		return nil, core.ErrNotFound
	}
	similar = slices.DeleteFunc(similar, func(t core.Title) bool { return t.Key == key })
	recs = slices.DeleteFunc(recs, func(t core.Title) bool { return t.Key == key })
	if simErr == nil {
		simErr = c.saveDetailList(ctx, "similar", int64(key), "", similar)
	}
	if recErr == nil {
		recErr = c.saveDetailList(ctx, "recommendations", int64(key), "", recs)
	}
	if simErr != nil || recErr != nil {
		c.noteRefreshMiss("similar:"+key.String(), errors.Join(simErr, recErr))
		if simErr != nil && recErr != nil {
			return nil, errors.Join(simErr, recErr)
		}
	}
	// Legacy candidate consumers retain the recommendations-first union.
	items := append(recs, similar...)
	return c.readDetailListTitles(ctx, keyList(items))
}

// Collection returns a TMDB franchise and its parts sorted by release date.
func (c *Catalog) Collection(ctx context.Context, tmdbCollection int64) (string, []core.Title, error) {
	type collectionResult struct {
		name  string
		items []core.Title
	}
	r, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:collection:%p:%d", c, tmdbCollection), func() (collectionResult, error) {
		name, items, err := c.collection(ctx, tmdbCollection)
		return collectionResult{name, items}, err
	})
	return r.name, copySummaryTitles(r.items), err
}

func (c *Catalog) collection(ctx context.Context, tmdbCollection int64) (string, []core.Title, error) {
	if tmdbCollection <= 0 {
		return "", nil, core.ErrNotFound
	}
	// A franchise the mirror holds is served from it; TMDB refreshes it
	// behind the read at most once a day (new parts land in the mirror for
	// the next read). A franchise page never waits on TMDB or writes on the
	// request, except for one the mirror has no parts of yet.
	var name string
	var fetchedAt int64
	var parts sql.NullString
	_ = c.db.QueryRowContext(ctx, `SELECT c.name, c.fetched_at, d.items FROM catalog_collections c
		LEFT JOIN catalog_detail_lists d ON d.source='collection' AND d.id=c.tmdb_id
		WHERE c.tmdb_id=?`, tmdbCollection).Scan(&name, &fetchedAt, &parts)
	items, err := c.queryTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE collection_id=? AND type='movie' ORDER BY released_ts ASC`, tmdbCollection)
	if err != nil {
		return "", nil, err
	}
	if len(items) > 0 {
		if name == "" {
			name = items[0].CollectionName
		}
		if keys := c.unlinkedCollectionParts(ctx, tmdbCollection, parts); keys != nil {
			_ = c.hydrate(ctx, fmt.Sprintf("collection-link:%d", tmdbCollection), 0, func(ctx context.Context) error {
				return c.linkCollectionParts(ctx, tmdbCollection, name, keys)
			})
		}
		if c.TMDBConfigured() && c.now().Sub(time.Unix(fetchedAt, 0)) > collectionRefreshAfter {
			_ = c.hydrate(ctx, fmt.Sprintf("collection-refresh:%d", tmdbCollection), 0, func(ctx context.Context) error {
				_, _, err := c.fetchCollection(ctx, tmdbCollection, true)
				return err
			})
		}
		return name, c.seriesTitles(ctx, items), nil
	}
	if c.TMDBConfigured() {
		if !core.LocalResponse(ctx) {
			return c.fetchCollection(ctx, tmdbCollection, false)
		}
		refreshKey := fmt.Sprintf("collection-refresh:%d", tmdbCollection)
		if !c.refreshMissed(refreshKey) {
			_ = c.hydrate(ctx, refreshKey, 0, func(bg context.Context) error {
				_, _, err := c.fetchCollection(bg, tmdbCollection, true)
				return err
			})
		}
	}
	return "", nil, core.ErrNotFound
}

// collectionRefreshAfter spaces a mirrored franchise's TMDB refreshes.
const collectionRefreshAfter = 24 * time.Hour

// unlinkedCollectionParts returns the stored part list of a franchise when a
// film of it that the catalogue holds isn't linked to it yet. The link is made
// from what is stored, so TMDB is never asked for it. A part without a film row
// can't be linked and is no reason to try.
func (c *Catalog) unlinkedCollectionParts(ctx context.Context, id int64, parts sql.NullString) []core.RatingKey {
	var keys []core.RatingKey
	if !parts.Valid || json.Unmarshal([]byte(parts.String), &keys) != nil || len(keys) == 0 {
		return nil
	}
	where, args := c.keyMembership("key", false, keys)
	var one int
	if err := c.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE type='movie' AND collection_id<>? AND `+where+` LIMIT 1`,
		append([]any{id}, args...)...).Scan(&one); err != nil {
		return nil
	}
	return keys
}

// linkCollectionParts links the films of a franchise's part list to it,
// without replacing their details or advancing their own freshness timestamp.
func (c *Catalog) linkCollectionParts(ctx context.Context, id int64, name string, keys []core.RatingKey) error {
	where, args := c.keyMembership("key", false, keys)
	res, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=?,
		collection_name=COALESCE(NULLIF(?, ''), collection_name)
		WHERE type='movie' AND (collection_id<>? OR (?<>'' AND collection_name<>?)) AND `+where,
		append([]any{id, name, id, name, name}, args...)...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		c.writeGen.Add(1)
	}
	return err
}

// fetchCollection reads TMDB parts. Only the detached fill writes them directly.
func (c *Catalog) fetchCollection(ctx context.Context, tmdbCollection int64, background bool) (string, []core.Title, error) {
	d, err := c.tmdb().CollectionDetails(ctx, tmdbCollection)
	if err != nil {
		if isNotFound(err) {
			return "", nil, err
		}
		return "", nil, core.ErrNotFound
	}
	var items []core.Title
	for _, m := range d.Parts {
		t := c.movieToTitle(ctx, m)
		t.CollectionID = d.ID
		t.CollectionName = d.Name
		items = append(items, t)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Released.Before(items[j].Released) })
	save := func(ctx context.Context) error {
		if err := c.saveCollection(ctx, d.ID, d.Name, d.Overview, d.PosterPath, d.BackdropPath); err != nil {
			return err
		}
		return c.saveDetailList(ctx, "collection", tmdbCollection, d.Name, items)
	}
	if background {
		if err := save(ctx); err != nil {
			return d.Name, nil, err
		}
	} else {
		c.rememberListSummaries(items)
		_ = c.hydrate(ctx, fmt.Sprintf("collection-refresh:%d", tmdbCollection), 0, save)
	}
	out := c.reloadSummaries(ctx, items)
	return d.Name, c.seriesTitles(ctx, out), nil
}

func isNotFound(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "not found") || err == core.ErrNotFound)
}

// LocalExternalKey resolves an IMDb or TVDB ID from the local mirror without
// calling TMDB, including resolving an episode IMDb ID to its parent show key.
func (c *Catalog) LocalExternalKey(ctx context.Context, imdbID string, tvdbID int64, typ core.MediaType) core.RatingKey {
	imdbID = strings.TrimSpace(imdbID)
	if imdbID != "" {
		var k int64
		var err error
		switch typ {
		case core.TypeMovie, core.TypeShow:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE imdb=? AND type=? LIMIT 1`, imdbID, string(typ)).Scan(&k)
		default:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE imdb=? AND type IN ('movie','show') ORDER BY popularity DESC LIMIT 1`, imdbID).Scan(&k)
		}
		if err == nil && k != 0 {
			return core.RatingKey(k)
		}
		if typ == core.TypeShow || typ == "" {
			if err = c.db.QueryRowContext(ctx, `SELECT show_key FROM catalog_titles WHERE imdb=? AND type='episode' AND show_key<>0 LIMIT 1`, imdbID).Scan(&k); err == nil && k != 0 {
				return core.RatingKey(k)
			}
		}
	}
	if tvdbID > 0 {
		var k int64
		var err error
		switch typ {
		case core.TypeMovie, core.TypeShow:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE tvdb=? AND type=? LIMIT 1`, tvdbID, string(typ)).Scan(&k)
		default:
			err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE tvdb=? AND type IN ('movie','show') ORDER BY CASE type WHEN 'show' THEN 0 ELSE 1 END, popularity DESC LIMIT 1`, tvdbID).Scan(&k)
		}
		if err == nil && k != 0 {
			return core.RatingKey(k)
		}
	}
	return 0
}

// KeysByProviderID resolves one external provider id ("tmdb", "imdb", "tvdb",
// case-insensitive) to candidate rating keys through the catalogue's external-id
// indexes only. It never calls TMDB: a request path (a watch-sync sweep can ask
// for hundreds of ids) must not wait on the network, and a title with no local
// row is not on this server anyway. types restricts
// the media types considered; empty allows movie, show, season, and episode.
// Unknown providers or malformed ids return nil, nil.
func (c *Catalog) KeysByProviderID(ctx context.Context, source, id string, types []core.MediaType) ([]core.RatingKey, error) {
	if c == nil || c.db == nil {
		return nil, nil
	}
	source = strings.ToLower(strings.TrimSpace(source))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	allowed := normalizeProviderMediaTypes(types)
	if len(allowed) == 0 {
		return nil, nil
	}
	switch source {
	case "tmdb":
		n, ok := parseProviderInt(id)
		if !ok {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "tmdb_id", n, allowed)
	case "imdb":
		id = strings.ToLower(id)
		if !validProviderIMDbID(id) {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "imdb", id, allowed)
	case "tvdb":
		n, ok := parseProviderInt(id)
		if !ok {
			return nil, nil
		}
		return c.localKeysByProviderCol(ctx, "tvdb", n, allowed)
	default:
		return nil, nil
	}
}

func normalizeProviderMediaTypes(types []core.MediaType) []core.MediaType {
	if len(types) == 0 {
		return []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	}
	out := make([]core.MediaType, 0, len(types))
	for _, mt := range types {
		switch mt {
		case core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode:
			if !slices.Contains(out, mt) {
				out = append(out, mt)
			}
		}
	}
	return out
}

func parseProviderInt(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n >= 1_000_000_000_000_000 || strconv.FormatInt(n, 10) != raw {
		return 0, false
	}
	return n, true
}

func validProviderIMDbID(id string) bool {
	if len(id) < 3 || len(id) > 20 || !strings.HasPrefix(id, "tt") {
		return false
	}
	raw := id[2:]
	if strings.ContainsAny(raw, "+- /") {
		return false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && n > 0
}

func (c *Catalog) localKeysByProviderCol(ctx context.Context, col string, val any, allowed []core.MediaType) ([]core.RatingKey, error) {
	args := make([]any, 0, 1+len(allowed))
	args = append(args, val)
	for _, mt := range allowed {
		args = append(args, string(mt))
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE `+col+`=? AND type IN (`+placeholders(len(allowed))+`) ORDER BY key ASC LIMIT ?`, append(args, core.ProviderCandidateLimit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if k != 0 {
			keys = append(keys, core.RatingKey(k))
		}
	}
	return keys, rows.Err()
}

// ByExternalID looks up by imdb ("tt123") or tvdb id.
func (c *Catalog) ByExternalID(ctx context.Context, source, id string) (*core.Title, error) {
	return c.byExternalID(ctx, source, id, "", false)
}

// ByExternalIDForType looks up an external ID restricted to typ ("movie",
// "show", or "episode"), avoiding cross-type integer ID collisions on TVDB and
// allowing stored non-adult titles even when gated on browse shelves.
func (c *Catalog) ByExternalIDForType(ctx context.Context, source, id string, typ core.MediaType) (*core.Title, error) {
	return c.byExternalID(ctx, source, id, typ, true)
}

func (c *Catalog) getOrStored(ctx context.Context, key core.RatingKey, allowUnfiltered bool) (*core.Title, error) {
	t, err := c.Get(ctx, key)
	if err != nil && allowUnfiltered {
		if st, serr := c.loadByKey(ctx, key); serr == nil && st != nil && !c.hiddenFrom(ctx, &st.t) {
			return &st.t, nil
		}
	}
	return t, err
}

// ErrNoSuchTitle is the ErrNotFound of ByExternalID and ByExternalIDForType
// when TMDB and every other configured source answered and none has the title.
// A title that is hidden, or a source that failed, gives another error.
var ErrNoSuchTitle = fmt.Errorf("no metadata source has this title: %w", core.ErrNotFound)

func (c *Catalog) byExternalID(ctx context.Context, source, id string, typ core.MediaType, allowUnfiltered bool) (*core.Title, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, core.ErrNotFound
	}
	queryFn := c.queryTitles
	if allowUnfiltered {
		queryFn = c.queryTitlesUnfiltered
	}
	// Local first.
	var items []core.Title
	var err error
	switch source {
	case "imdb", "imdb_id":
		if typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeEpisode {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE imdb=? AND type=? LIMIT 1`, id, string(typ))
		} else {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE imdb=? AND type IN ('movie','show','episode') ORDER BY CASE type WHEN 'episode' THEN 1 ELSE 0 END LIMIT 1`, id)
		}
	case "tvdb", "tvdb_id":
		n, perr := strconv.ParseInt(id, 10, 64)
		if perr != nil {
			return nil, fmt.Errorf("catalog: tvdb id %q: %w", id, perr)
		}
		if typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeEpisode {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE tvdb=? AND type=? LIMIT 1`, n, string(typ))
		} else {
			items, err = queryFn(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE tvdb=? AND type IN ('movie','show') ORDER BY CASE type WHEN 'show' THEN 0 ELSE 1 END LIMIT 1`, n)
		}
	default:
		return nil, fmt.Errorf("catalog: unsupported external source %q", source)
	}
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		// Return the detail-enriched version.
		return c.getOrStored(ctx, items[0].Key, allowUnfiltered)
	}
	fromSource, sourceErr := c.findSourceExternal(ctx, externalMetadataIDs(source, id), typ, allowUnfiltered)
	if !errors.Is(sourceErr, core.ErrNotFound) {
		return fromSource, sourceErr
	}
	if !c.TMDBConfigured() {
		return nil, core.ErrNotFound
	}
	found, err := c.tmdb().FindByExternalID(ctx, source, id)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if found == nil {
		found = &tmdb.FindResult{}
	}
	nothing := ErrNoSuchTitle
	if !errors.Is(sourceErr, ErrNoSuchTitle) {
		nothing = core.ErrNotFound // TMDB has none, another source did not answer
	}
	pickMovie := func() (*core.Title, bool, error) {
		if len(found.MovieResults) == 0 {
			return nil, false, nil
		}
		t := c.movieToTitle(ctx, found.MovieResults[0])
		if err := c.upsertSummaries(ctx, []core.Title{t}, false); err != nil {
			return nil, true, err
		}
		res, err := c.getOrStored(ctx, t.Key, allowUnfiltered)
		return res, true, err
	}
	pickTV := func() (*core.Title, bool, error) {
		if len(found.TVResults) == 0 {
			return nil, false, nil
		}
		t := c.tvToTitle(ctx, found.TVResults[0])
		if err := c.upsertSummaries(ctx, []core.Title{t}, false); err != nil {
			return nil, true, err
		}
		res, err := c.getOrStored(ctx, t.Key, allowUnfiltered)
		return res, true, err
	}
	pickEpisode := func() (*core.Title, bool, error) {
		for _, e := range found.TVEpisodeResults {
			if e.ShowID != 0 && episodeKeyFits(e.SeasonNumber, e.EpisodeNumber) {
				res, err := c.getOrStored(ctx, core.EpisodeKey(e.ShowID, e.SeasonNumber, e.EpisodeNumber), allowUnfiltered)
				return res, true, err
			}
		}
		return nil, false, nil
	}
	switch typ {
	case core.TypeMovie:
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
		return nil, nothing
	case core.TypeShow:
		if res, ok, err := pickTV(); ok {
			return res, err
		}
		for _, e := range found.TVEpisodeResults {
			if e.ShowID != 0 {
				return c.getOrStored(ctx, core.ShowKey(e.ShowID), allowUnfiltered)
			}
		}
		return nil, nothing
	case core.TypeEpisode:
		if res, ok, err := pickEpisode(); ok {
			return res, err
		}
		return nil, nothing
	}
	if source == "tvdb" || source == "tvdb_id" {
		if res, ok, err := pickTV(); ok {
			return res, err
		}
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
	} else {
		if res, ok, err := pickMovie(); ok {
			return res, err
		}
		if res, ok, err := pickTV(); ok {
			return res, err
		}
	}
	if res, ok, err := pickEpisode(); ok {
		return res, err
	}
	return nil, nothing
}

// Apply the same release rule to remote lists and cached responses as SQL reads.
func (c *Catalog) releasedTitles(ctx context.Context, items []core.Title) []core.Title {
	ctx = c.judgeTogether(ctx, items)
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if !t.Adult && t.IsReleased(c.now()) && c.visibleFor(ctx, c.visibilityFor(ctx), &t) {
			out = append(out, t)
		}
	}
	return out
}

// searchListRows reads keys' rows with their list facts (hydrateListSlice).
func (c *Catalog) searchListRows(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := make(map[core.RatingKey]core.Title, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT `+titleCols+` FROM catalog_titles WHERE `+filter, args...)
	if err != nil {
		return nil, err
	}
	var items []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, st.t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := c.hydrateListSlice(ctx, items); err != nil {
		return nil, err
	}
	for _, t := range items {
		out[t.Key] = t
	}
	return out, nil
}

// searchCandidateRows reads the same title rows as searchCandidates without
// their facts. It retains key order and the ordinary release and cache rules;
// partial rows stay rows (a cached title is not swapped in).
func (c *Catalog) searchCandidateRows(ctx context.Context, keys []core.RatingKey, unfiltered, partial bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	filter, args := c.keyMembership("key", false, keys)
	columns := titleCols
	memoRatings := !unfiltered && reqmemo.Active(ctx)
	if memoRatings {
		columns += ", " + storedEnforcementSQL("catalog_titles")
	}
	q := `SELECT ` + columns + ` FROM catalog_titles WHERE ` + filter + ` AND adult=0 AND ` + searchWithoutAlias("catalog_titles.key")
	if !unfiltered {
		// This projection reads raw title rows, before home release facts
		// are hydrated. Match the raw release check in querySearchRows.
		release, releaseArgs := c.searchRootReleaseSQL("catalog_titles")
		q += " AND " + release
		args = append(args, releaseArgs...)
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			q += " AND " + gc
			args = append(args, ga...)
		}
	}
	generation := c.writeGen.Load()
	titles, err := c.querySearchRows(ctx, unfiltered, partial, memoRatings, q, args...)
	if err != nil {
		return nil, err
	}
	if !unfiltered {
		c.rememberSearchShowEvidence(ctx, generation, titles)
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, t := range titles {
		byKey[t.Key] = t
	}
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if t, ok := byKey[key]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

func (c *Catalog) querySearchRows(ctx context.Context, unfiltered, partial, memoRatings bool, query string, args ...any) ([]core.Title, error) {
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ratings map[core.RatingKey]storedRatingFacts
	if memoRatings {
		ratings = make(map[core.RatingKey]storedRatingFacts)
	}
	var out []core.Title
	for rows.Next() {
		var source scanner = rows
		var enforcement string
		if memoRatings {
			source = extraScan{rows, []any{&enforcement}}
		}
		st, err := scanTitle(source)
		if err != nil {
			return nil, err
		}
		t := st.t
		if t.Adult || (!unfiltered && !t.IsReleased(c.now()) && !c.upcomingMovie(&t)) {
			continue
		}
		if memoRatings {
			ratings[t.Key] = storedRatingFacts{
				found: true, content: t.ContentRating, enforcement: enforcement, certifications: t.ContentRatings,
			}
		}
		if !unfiltered && !partial {
			if cached, ok := c.snapshotTitle(ctx, t.Key, gen, minute); ok {
				t = cached
			}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Availability may recheck ranked results against summary policy.
	c.rememberStoredRatings(ctx, gen, ratings)
	return out, nil
}

// searchCandidates reads and hydrates titles in the supplied key order;
// partial leaves movies and shows rows (queryTitlesRows).
func (c *Catalog) searchCandidates(ctx context.Context, keys []core.RatingKey, unfiltered, partial bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	at := make(map[core.RatingKey]int, len(keys))
	for i, k := range keys {
		args[i] = int64(k)
		at[k] = i
	}
	q := `SELECT ` + titleCols + ` FROM catalog_titles WHERE key IN (` + placeholders(len(keys)) + `) AND ` + searchWithoutAlias("catalog_titles.key")
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			q += " AND " + gc
			args = append(args, ga...)
		}
	}
	generation := c.writeGen.Load()
	var titles []core.Title
	var err error
	if unfiltered {
		titles, err = c.queryTitlesUnfiltered(ctx, q, args...)
	} else {
		titles, err = c.queryTitlesRows(ctx, false, partial, q, args...)
	}
	if err != nil {
		return nil, err
	}
	if !unfiltered {
		c.rememberSearchShowEvidence(ctx, generation, titles)
	}
	sort.SliceStable(titles, func(i, j int) bool { return at[titles[i].Key] < at[titles[j].Key] })
	return titles, nil
}
