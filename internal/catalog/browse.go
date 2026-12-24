package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

func (c *Catalog) ensureBrowseCredits(ctx context.Context, f core.Filter) {
	if !f.LocalOnly && f.Person > 0 {
		c.ensurePersonCredits(ctx, f.Person)
	}
	for _, cf := range f.Credits {
		for _, p := range cf.People {
			if !f.LocalOnly && p > 0 {
				c.ensurePersonCredits(ctx, p)
			}
		}
	}
}

// Browse queries the browsable mirror entirely in SQL, with generation-stamped
// in-memory count and page caching so repeated library/recommendation reads
// return without hitting disk.
func (c *Catalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	if ctx.Value(libraryRowFactsKey{}) != nil && (q.Sort != core.SortAdded || !q.Filter.KnownAddedDate ||
		!q.NoTotal || q.AfterKey != 0 || q.CursorPage || q.SortLastViewed || len(q.SortTerms) != 0 ||
		q.Filter.LocalFileAdded || q.PlaylistSource != nil || q.ListRows != nil || q.ListDisplayFacts || q.ListPolicyFacts ||
		core.RankingCandidatesFrom(ctx) != nil) {
		ctx = context.WithValue(ctx, libraryRowFactsKey{}, libraryRowFacts(nil))
	}
	if q.Sort == "" || q.Sort == core.SortTitle || sortNameRangeOf(q.Filter).bounded ||
		slices.ContainsFunc(q.SecondarySorts, func(term core.SortSpec) bool { return term.Sort == core.SortTitle }) {
		c.requestSortTitleRepair()
	}
	// Share labels read live owner tags and collection membership. Their
	// durable policy epoch lets the small-page path reuse counts and offsets
	// across requests, including edits that bypass the catalogue write stamp.
	if q.Filter.Type == core.TypeEpisode || !c.hasLiveCollectionLabels(q.Filter) || q.PlaylistSource != nil || q.AfterKey != 0 ||
		filterHasViewerState(q.Filter) || !smallTitleWalkPage(useIndexedSort(q), q.Limit) ||
		c.indexedBy(titleBrowseIndex) == "" {
		return c.browse(ctx, q, 0)
	}
	db := c.metadataReader(ctx)
	epoch, err := viewerpolicy.Read(ctx, db)
	if err != nil || epoch <= 0 {
		return c.browse(ctx, q, 0)
	}
	page, err := c.browse(ctx, q, epoch)
	if err != nil {
		return page, err
	}
	if current, err := viewerpolicy.Read(ctx, db); err == nil && current == epoch {
		return page, nil
	}
	// A concurrent edit can move the ordinal of a previously cached title
	// or change the total. Read both again with the live predicates.
	return c.browse(ctx, q, 0)
}

func (c *Catalog) browse(ctx context.Context, q core.BrowseQuery, labelEpoch int64) (out core.Page, outErr error) {
	q.Filter.MovieFilter, q.Filter.EpisodeFilter = nil, nil
	if core.TallyOnlyFacetReads(ctx) {
		q.Filter = c.viewerPaging(ctx, q.Filter)
		return c.browseJumpPage(ctx, q)
	}
	if q.PlaylistSource == nil && (q.Filter.Type == core.TypeEpisode || q.Filter.Type == core.TypeSeason) &&
		q.Filter.IncludeKeys != nil && len(q.Filter.IncludeKeys) == 0 {
		return emptyStoredChildPage(q), nil
	}
	if err := c.ensureCatalogueSources(ctx, q.Filter); err != nil {
		return core.Page{}, err
	}
	if q.PlaylistSource != nil {
		return c.browsePlaylist(ctx, q)
	}
	if q.Filter.LocalOnly {
		q.Filter = normalizeConsoleFilter(q.Filter)
	}
	q.Filter = c.viewerPaging(ctx, q.Filter)
	q = useIndexedSort(q)
	if q.Sort == core.SortRandom && len(q.SortTerms) == 0 && !q.SortLastViewed {
		// A plain Random order (Jellyfin and Emby) uses the same indexed
		// shuffle as Plex's sort term: the whole library, seeded per scope.
		q.SortTerms = []core.BrowseSortTerm{{Sort: core.SortRandom, Desc: q.Desc}}
		q.Sort, q.SecondarySorts = "", nil
	}
	switch q.Filter.Type {
	case core.TypeEpisode:
		return c.BrowseStoredEpisodes(ctx, q)
	case core.TypeSeason:
		return c.BrowseStoredSeasons(ctx, q)
	}
	if q.Filter.LocalFileAdded && q.Sort == core.SortAdded && len(q.SortTerms) == 0 && !q.SortLastViewed {
		if _, ok := parseLocalLibrarySource(localLibrarySource(q.Filter)); ok {
			q.SortTerms = []core.BrowseSortTerm{{Sort: core.SortAdded, Desc: q.Desc}}
			for _, secondary := range q.SecondarySorts {
				q.SortTerms = append(q.SortTerms, core.BrowseSortTerm{Sort: secondary.Sort, Desc: secondary.Desc})
			}
		}
	}
	c.ensureBrowseCredits(ctx, q.Filter)
	if q.Filter.LocalOnly && q.CursorPage {
		return c.consoleCursorPage(ctx, q)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	maxLimit := 500
	if q.Sort == core.SortKey && q.ListRows == nil {
		maxLimit = 10000
	}
	if q.NoTotal && q.CheapTotal && core.ClientCatalogueCount(ctx) && limit == maxLimit+1 {
		// The client-count caller included one lookahead row above the
		// normal page size. Returning it in the same read avoids a second
		// page query merely to decide whether a full page has a successor.
		maxLimit++
	}
	limit = min(limit, maxLimit)
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	cfg, nowTS := c.config(), c.now().Unix()
	c.trackBrowseGate(ctx, q.Filter, nowTS)
	evidenceKey, err := c.browseEvidenceRevision(ctx, q.Filter, nowTS)
	if err != nil {
		return core.Page{}, err
	}
	ckey := c.browseAvailabilityPolicyKey(q.Filter) + "|" + browseFilterKey(c.policyKeyFilter(q.Filter)) + responseexpiry.Partition(ctx) + evidenceKey
	if labelEpoch != 0 {
		ckey += "|labels:" + strconv.FormatInt(labelEpoch, 10)
	}
	bkey := fmt.Sprintf("after:%d|", q.AfterKey) + fmt.Sprintf("%s|%s|%v|%v|%d|%d|%v|%v", ckey, q.Sort, q.Desc, q.SecondarySorts, offset, limit, q.NoTotal, q.CheapTotal)
	boundedTotal := core.BoundedItemTotals(ctx) && !q.NoTotal
	indexedClientPage := core.ClientCatalogueCount(ctx) || core.ExactListingTotal(ctx)
	if indexedClientPage {
		bkey += "|client-page"
	}
	if boundedTotal {
		bkey += "|bounded-total"
	}
	if q.NoTotal && q.CheapTotal && core.ClientCatalogueCount(ctx) {
		bkey += "|client-count"
	}
	if q.TalliedTotalOnly {
		bkey += "|tallied-total"
	}
	if q.GenreWindow {
		bkey += "|genre-window"
	}
	if q.ListPolicyFacts {
		facts := c.policyFacts(c.visibilityFor(ctx)) | c.viewerPolicyFacts(ctx) | core.FactHomeRelease
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, factSet(facts))
		bkey += fmt.Sprintf("|list-policy:%d", facts)
	} else if q.ListDisplayFacts {
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, factsVisibility)
		bkey += "|list-display"
	}
	voteCountSample := q.VoteCountSample && q.Sort == core.SortPopularity && (q.Filter.Type == core.TypeMovie || q.Filter.Type == core.TypeShow)
	if voteCountSample {
		ctx = context.WithValue(ctx, voteCountSampleKey{}, true)
	}
	liveLabels := c.hasLiveCollectionLabels(q.Filter)
	cacheable := !filterHasViewerState(q.Filter) && q.Filter.CollectionMembers == 0 && (!liveLabels || labelEpoch != 0)
	// An export page holds partial titles (ListRows) and is read once per
	// export: it neither serves from nor fills the page cache.
	listRows := q.ListRows != nil && q.Sort == core.SortKey
	// A page read while series counts are deferred (DeferSearchShowCounts)
	// lacks them until the caller completes the page; it never fills the cache.
	deferredCounts := ctx.Value(searchShowCountsKey{}) != nil
	pageCacheable := cacheable && !liveLabels && !listRows && len(q.SortTerms) == 0 && !deferredCounts && !voteCountSample
	// A ranking window (core.WithRankingCandidates) reads its titles
	// partial and caches that page apart, under rkey; a full page serves it.
	var rank *rankProjection
	rkey := ""
	cand := core.RankingCandidatesFrom(ctx)
	if cand != nil && !listRows {
		rank = &rankProjection{facts: cand.Facts | c.policyFacts(c.visibilityFor(ctx)) | c.viewerPolicyFacts(ctx), detail: cand.Detail}
		rkey = bkey + fmt.Sprintf("|rank:%d", rank.facts)
	}
	c.cacheMu.Lock()
	if ent, ok := c.browseCache.Get(bkey); pageCacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		c.cacheMu.Unlock()
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}

		return core.Page{Items: items, Total: ent.page.Total, TotalExact: ent.page.TotalExact}, nil
	}
	if ent, ok := c.browseCache.Get(rkey); rank != nil && pageCacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		c.cacheMu.Unlock()
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		partial := slices.Clone(ent.partial)
		if err := c.finishRankPage(ctx, cand, items, partial); err != nil {
			return core.Page{}, err
		}

		return core.Page{Items: items, Total: ent.page.Total, TotalExact: ent.page.TotalExact}, nil
	}
	cntEnt, hasCnt := c.countCache[ckey]
	if !cacheable {
		hasCnt = false
	}
	c.cacheMu.Unlock()

	if items, ok, err := c.genreWindowPage(ctx, q, cfg, nowTS, limit); ok || err != nil {
		if err != nil {
			return core.Page{}, err
		}
		page := core.Page{Items: items, Total: len(items)}
		if pageCacheable && c.writeGen.Load() == gen {
			kept := page
			kept.Items = make([]core.Title, len(items))
			for i := range items {
				kept.Items[i] = cloneTitle(items[i])
			}
			c.cacheMu.Lock()
			c.browseCache.Add(bkey, cachedBrowse{page: kept, gen: gen, minute: minBucket})
			c.cacheMu.Unlock()
		}
		return page, nil
	}

	if q.Filter.LocalOnly && q.NoTotal {
		empty, err := c.consoleDomainEmpty(ctx, q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		if empty {
			if q.CheapTotal {
				return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
			}
			return core.Page{Items: []core.Title{}, Total: offset}, nil
		}
	}
	if c.usePostgresPlexRecentMovies(ctx, q) {
		return c.postgresPlexRecentMovies(ctx, q.Filter, cfg, nowTS, offset, limit)
	}

	resolvedStudios, err := c.resolveRareStudios(ctx, q.Filter.Studios)
	if err != nil {
		return core.Page{}, err
	}
	labelledMovieRankPage := store.DialectOf(c.db) == store.Postgres && q.Filter.Type == core.TypeMovie && len(q.Filter.IncludeCollectionNames) > 0 &&
		q.NoTotal && !q.CheapTotal && q.Sort == "" && q.AfterKey == 0 && len(q.SortTerms) == 0 &&
		q.Filter.IncludeKeys == nil && q.Filter.CollectionMembers == 0 && !q.Filter.LocalOnly && c.canRankPage(q, core.TypeMovie)
	labelledLatestMoviePage := c.usePostgresEmbyMovieLatest(ctx, q)
	conditionFilter := q.Filter
	if labelledMovieRankPage {
		// Apply these same label predicates through the live grant joins when
		// building the ranked page. All other policy conditions stay here.
		conditionFilter.IncludeCollectionNames, conditionFilter.ExcludeCollectionNames = nil, nil
	}
	if labelledLatestMoviePage {
		// The Latest page starts from the live allow labels.
		conditionFilter.IncludeCollectionNames = nil
	}
	sqliteLabelledMoviePage := c.useSQLiteLabelledMoviePage(ctx, q)
	if sqliteLabelledMoviePage && core.BoundedItemTotals(ctx) {
		if sqliteLabelledMoviePage, err = c.hasFewLabelledMovies(ctx, q.Filter); err != nil {
			return core.Page{}, err
		}
	}
	if sqliteLabelledMoviePage {
		conditionFilter.IncludeCollectionNames, conditionFilter.ExcludeCollectionNames = nil, nil
	}
	conditions, args, err := c.browseConditions(ctx, conditionFilter, false, browseAllTiers, cfg, nowTS, false, q.Filter.IncludeKeys != nil, resolvedStudios)
	if err != nil {
		return core.Page{}, err
	}
	where := strings.Join(conditions, " AND ")
	var labelled labelledMovies
	if sqliteLabelledMoviePage {
		labelled = c.sqliteMovieLabelScope(q.Filter, where, args, nowTS)
	}
	studioSource, studioArgs := c.studioReleaseCandidates(ctx, q)
	postgresLabelledPage := false
	if studioSource == "" && !labelledMovieRankPage && !labelledLatestMoviePage && q.AfterKey == 0 && !q.SortLastViewed &&
		q.Sort != core.SortUpdated && len(q.SortTerms) == 0 && q.ListRows == nil {
		scope, ok, err := c.postgresLabelledMovies(ctx, q.Filter)
		if err == nil && ok {
			ok, err = scope.few(ctx, c.metadataReader(ctx))
		}
		if err != nil {
			return core.Page{}, err
		}
		if ok {
			postgresLabelledPage, labelled = true, scope
		}
	}
	countFrom := " FROM catalog_titles t" + c.browseIndexHint(q.Filter) + " WHERE " + where
	countArgs := args
	if studioSource != "" {
		countFrom = studioSource + " CROSS JOIN catalog_titles t WHERE studio_matches.key=t.key AND " + where
		countArgs = append(append([]any{}, studioArgs...), args...)
	}
	var total int
	totalKnown, totalExact := false, true // known: the list's own total, from before a change
	switch {
	case q.NoTotal && !q.CheapTotal:
		// The page query alone; the total is set from the page below.
		total = offset + limit
		totalExact = false
	case hasCnt && cntEnt.gen == gen && cntEnt.minute == minBucket:
		total = cntEnt.total
	case q.NoTotal && q.CheapTotal:
		total, totalExact, err = c.countBrowseCheap(ctx, q.Filter, ckey, where, args, cacheable, q.TalliedTotalOnly)
		if err != nil {
			return core.Page{}, err
		}
		if !totalExact {
			total = offset + limit
			if localLibrarySource(q.Filter) != "" {
				// Let the next read pick up the background total.
				pageCacheable = false
			}
		}
	case boundedTotal && !sqliteLabelledMoviePage:
		total, totalExact, err = c.tallyTotal(ctx, q.Filter, where, args)
		if err == nil && !totalExact && q.AfterKey != 0 {
			// A page further on tells the number the first one told.
			total, totalExact, err = c.fewLabelledTotal(ctx, q)
		}
		if err == nil && !totalExact {
			if store.DialectOf(c.db) == store.Postgres && conditionFilter.Type == core.TypeMovie && len(conditionFilter.Genres) == 1 && studioSource == "" {
				// A genre's keys are unique and ordered by the (genre, key)
				// index. Drive this bounded count from that range so the
				// generic plan can stop when enough visible titles match.
				genre := conditionFilter.Genres[0]
				countFilter := conditionFilter
				countFilter.Genres = nil
				countConditions, filterArgs, countErr := c.browseConditions(ctx, countFilter, false, browseAllTiers, cfg, nowTS, false, countFilter.IncludeKeys != nil, resolvedStudios)
				if countErr != nil {
					return core.Page{}, countErr
				}
				countFrom = ` FROM (
					SELECT g.key FROM catalog_genres g WHERE g.genre = ? ORDER BY g.key OFFSET 0
				) genre_keys CROSS JOIN LATERAL (
					SELECT 1 FROM catalog_titles t WHERE t.key = genre_keys.key AND ` + strings.Join(countConditions, " AND ") + ` LIMIT 1 OFFSET 0
				) visible_genre_title`
				countArgs = append([]any{genre}, filterArgs...)
			}
			if postgresLabelledPage {
				countFrom, countArgs = " FROM ("+labelled.with+" SELECT 1"+labelled.from+labelled.where+") labelled_titles", labelled.args
			}
			total, err = cappedCount(ctx, func(ctx context.Context) (int, error) {
				return countItemMatches(ctx, c.metadataReader(ctx), countFrom, countArgs)
			})
			totalExact = total <= itemTotalCap
			if err == nil && !totalExact {
				state := ""
				if cacheable {
					state = fmt.Sprint(gen, "|", minBucket, "|", ckey)
				}
				exact, current, ok := c.itemTotals.Exact(ctx, c.keptTotalKey("list", q.Filter, nowTS), state, offset == 0 && q.AfterKey == 0, func(ctx context.Context) (int, error) {
					// The maintained totals less the few that differ, where they can tell it.
					if total, ok, err := c.tallyTotal(core.WithoutBoundedItemTotals(ctx), q.Filter, where, args); ok || err != nil {
						return total, err
					}
					every := countFrom // The page reads countFrom while this goes on behind it.
					if studioSource == "" && store.DialectOf(c.db) == store.SQLite {
						every = " FROM catalog_titles t" + c.countIndexHint(q.Filter, where) + " WHERE " + forManyTitles(where)
					}
					return countItems(ctx, c.metadataReader(ctx), every, countArgs)
				})
				if ok {
					total, totalKnown, totalExact = exact, true, current
				}
			}
		}
		if err != nil {
			return core.Page{}, err
		}
	case sqliteLabelledMoviePage:
		// Live label membership is outside the dimensions kept by the tally.
		if total, err = labelled.count(ctx, c.sqliteCatalogueReader(ctx)); err != nil {
			return core.Page{}, err
		}
	default:
		if !cacheable {
			// A viewer's state filter is never cached, but an unwatched
			// listing's total still comes from the tally (tallyTotal).
			var ok bool
			if total, ok, err = c.tallyTotal(ctx, q.Filter, where, args); err == nil && !ok {
				total, err = c.countTitles(ctx, c.sqliteCatalogueReader(ctx), q.Filter, where, args)
			}
		} else {
			total, err = c.countBrowse(ctx, q.Filter, ckey, where, args)
		}
		if err != nil {
			return core.Page{}, err
		}
	}
	if boundedTotal && !totalExact {
		pageCacheable = false
		pageLimit := limit
		limit++
		defer func() {
			if outErr == nil {
				pageTotal := total
				if q.AfterKey != 0 {
					// The experience layer adds the cursor's ordinal, except to the list's own number.
					if out.TotalCounted = totalKnown && len(out.Items) > pageLimit; !out.TotalCounted {
						pageTotal = 0
					}
				}
				out.Total = c.itemPageTotal(ctx, q.Filter.Type, pageTotal, totalKnown, offset, pageLimit, len(out.Items))
				out.TotalExact = q.AfterKey == 0 && len(out.Items) > 0 && len(out.Items) <= pageLimit
				out.Items = out.Items[:min(pageLimit, len(out.Items))]
			}
		}()
	}

	if totalExact && (total == 0 || offset >= total) {
		page := core.Page{Items: []core.Title{}, Total: total, TotalExact: true}
		if pageCacheable && !q.SortLastViewed && c.writeGen.Load() == gen {
			c.cacheMu.Lock()
			c.browseCache.Add(bkey, cachedBrowse{page: page, gen: gen, minute: minBucket})
			c.cacheMu.Unlock()
		}
		return page, nil
	}
	if len(q.SortTerms) != 0 {
		var items []core.Title
		if source := localAddedSortSource(q); source != "" {
			pageConds, pageArgs, whereErr := c.browseConditions(ctx, q.Filter, false, browseAllTiers, cfg, nowTS, true, q.Filter.IncludeKeys != nil, resolvedStudios)
			if whereErr != nil {
				return core.Page{}, whereErr
			}
			items, err = c.browseLocalAddedPage(ctx, source, q.SortTerms[0].Desc, strings.Join(pageConds, " AND "), pageArgs, offset, limit)
		} else {
			items, err = c.browseSortTermPage(ctx, q, "t", "catalog_titles t"+c.browseIndexHint(q.Filter), where, args, offset, limit)
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: totalExact}, err
	}
	if q.SortLastViewed {
		items, err := c.browseHistoryPage(ctx, q, where, args, "t", offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
	}
	checkpoint := ""
	seekOffset, after := offset, q.AfterKey
	sequential := indexedClientPage || core.BrowseScope(ctx) != ""
	if pageCacheable && rank == nil && q.AfterKey == 0 && q.Sort != core.SortPopularity && sequential && seekableBrowse(q) {
		checkpoint = fmt.Sprintf("client-page|%s|%s|%v|", ckey, q.Sort, q.Desc)
		if offset > 0 && after == 0 {
			c.cacheMu.Lock()
			if saved, ok := c.browseCache.Get(checkpoint + strconv.Itoa(offset)); ok && pageCursorLive(saved, gen, minBucket) {
				after, seekOffset = saved.page.Items[0].Key, 0
			}
			c.cacheMu.Unlock()
		}
	}
	if after > 0 && seekableBrowse(q) {
		seek := q
		seek.AfterKey = after
		items, err := c.seekPage(ctx, seek, where, args, seekOffset, limit, resolvedStudios != nil)
		if err == nil {
			if q.NoTotal && !totalExact {
				total = offset + len(items)
			}
			c.rememberClientBrowseEnd(checkpoint, offset, items, gen, minBucket)
			return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
		}
		if q.AfterKey != 0 || !errors.Is(err, core.ErrSeekUnavailable) {
			return core.Page{}, err
		}
	}

	if q.Sort != core.SortReleased && q.Sort != core.SortKey && q.Filter.CollectionMembers != 0 {
		// A collection library reads its page straight from the semi-join:
		// the cached page keys cannot promise to follow a rebuild, and the
		// count always comes from the predicates above.
		order := browseOrder(q)
		if q.Sort == core.SortAdded {
			dir := "ASC"
			if q.Desc {
				dir = "DESC"
			}
			switch q.Filter.Type {
			case core.TypeShow:
				order = "t.show_added_ts " + dir + browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
			case "":
				order = "CASE WHEN t.type='show' THEN t.show_added_ts ELSE t.released_ts END " + dir + browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
			}
		}
		from, scoped, fromArgs := c.collectionBrowseScope(q.Filter)
		if len(fromArgs) != 0 {
			conditions, args, err = c.browseConditions(ctx, scoped, false, browseAllTiers, cfg, nowTS, false, scoped.IncludeKeys != nil, resolvedStudios)
			if err != nil {
				return core.Page{}, err
			}
			where = strings.Join(conditions, " AND ")
		}
		pageArgs := append(append(fromArgs, args...), limit, offset)
		items, err := c.queryPagedTitles(ctx, `SELECT `+prefixedCols("t")+` FROM `+from+` WHERE `+where+` ORDER BY `+order+", t.key ASC"+` LIMIT ? OFFSET ?`, pageArgs...)
		if err != nil {
			return core.Page{}, err
		}
		if q.Sort == core.SortAdded {
			if err := c.applyBrowseAddedTimes(ctx, items, c.now()); err != nil {
				return core.Page{}, err
			}
		}
		if items == nil {
			items = []core.Title{}
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}

		return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
	}
	pageWhere, pageArgs := where, args
	// A title-sorted page probes a positive studio filter per row instead of
	// enumerating every matching title; the total (above) keeps the
	// studio-index-driven IN-list form.
	fewOfStudio := false
	if resolvedStudios == nil {
		pageWhere, fewOfStudio = c.studioProbe(ctx, pageWhere, q.Filter)
	}
	keysetHint := c.browseIndexHint(q.Filter)
	withoutLast := false
	// The few titles of a small studio are found by the studio and sorted. An index
	// named here would lead through the whole library, up to its end when the studio
	// has less than a page.
	if keysetHint == "" && !fewOfStudio && q.Filter.IncludeKeys == nil && (indexedClientPage || manyWithout(q) && wholeType(q.Filter)) {
		if index := plexClientCoverIndex(q); index != "" {
			keysetHint = c.indexedBy(index)
			withoutLast = manyWithout(q) && c.readsInOrder(index)
		}
	}
	if keysetHint == "" && !fewOfStudio && q.Sort == core.SortTitle && !q.SortLastViewed && len(q.SecondarySorts) == 0 && q.Filter.IncludeKeys == nil &&
		slices.Contains(conditions, "t.adult=0") && (titleUnionScopes{scopes: []titleUnionCountScope{{filter: q.Filter}}}).walkable() {
		// By name: without it a title that somebody plays, or a library with sources, had
		// SQLite find every title through other indexes and sort them.
		if index := plexClientCoverIndex(q); index != "" {
			keysetHint = c.indexedBy(index)
		}
	}
	if keysetHint == "" && q.Sort == core.SortAdded && q.Filter.KnownAddedDate &&
		q.Filter.IncludeKeys == nil && slices.Contains(conditions, "t.adult=0") {
		// Latest reads a typed DateCreated page. Use the existing
		// (type, adult, date, key) index to apply the limit in order.
		if index := plexClientCoverIndex(q); index != "" {
			keysetHint = c.indexedBy(index)
		}
	}

	if keysetHint == "" && q.Sort == core.SortContentRating && len(q.SecondarySorts) == 0 && q.Filter.IncludeKeys == nil {
		index := "catalog_titles_rating_order"
		if q.Filter.Type == "" {
			index = "catalog_root_rating_order"
		} else if slices.Contains(conditions, browsableTitlePredicate) {
			index = "catalog_browse_rating_order"
		}
		keysetHint = c.indexedBy(ratingOrderIndex(index, q.Desc))
	}
	ratingKeyOrder := q.Sort == core.SortKey && len(q.SecondarySorts) == 0
	if q.Sort == core.SortKey && q.AfterKey > 0 {
		op := ">"
		if q.Desc {
			op = "<"
		}
		pageWhere += " AND t.key" + op + "?"
		pageArgs = append(append([]any{}, args...), q.AfterKey)
		if q.Filter.Topic == "" && q.Filter.Type != "" && !ownedLibrarySource(q.Filter) {
			keysetHint = c.indexedBy(keysetIndex)
		}
	}
	if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
		pageWhere += " AND t.fetched_at>=?"
		pageArgs = append(append([]any{}, args...), int64(0))
	}
	order := browseOrder(q)
	indexedRelease := false
	if indexedClientPage && keysetHint == "" {
		// The latest first, without a date last: the index has the earliest first, and
		// read backwards those without a date come first. releasePage has another.
		if index, releaseOrder := plexReleasePageOrder(q); index != "" && !q.Desc {
			keysetHint, order = c.indexedBy(index), releaseOrder
			indexedRelease = true
		}
	}
	asOf := c.now()
	computedAdded := q.Sort == core.SortAdded && q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow
	// A movie's date added is its release date, and browseWhere keeps only
	// movies released by now, so browseOrder's t.released_ts gives the same
	// order from the (type, browsable, released_ts) index instead of a
	// computed expression sorted over the whole library.
	query := `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t` + keysetHint + ` WHERE ` + pageWhere + ` ORDER BY ` + order + browseKeyOrder("t", q) + ` LIMIT ? OFFSET ?`
	if indexedClientPage && !computedAdded && !ratingKeyOrder {
		// A random numeric jump has no saved boundary. Read the ordered
		// identities first and fetch title payloads only for the window.
		fullOrder := order + browseKeyOrder("t", q)
		query = `SELECT ` + prefixedCols("t") + ` FROM (SELECT t.key AS page_key FROM catalog_titles t` +
			keysetHint + ` WHERE ` + pageWhere + ` ORDER BY ` + fullOrder + ` LIMIT ? OFFSET ?) p` +
			c.orderedJoin() + `catalog_titles t ON t.key=p.page_key ORDER BY ` + fullOrder
	}
	if ratingKeyOrder {
		if keysetHint == "" {
			keysetHint = c.ratingKeyPageHint()
		}
		if q.Filter.Type == "" && store.DialectOf(c.db) == store.Postgres {
			// Walk the mixed root index in global key order. A correlated
			// probe keeps browsable and other filters from pulling the page
			// onto a type-first index that needs a sort across both types.
			probe := "candidate.adult=0 AND candidate.type IN ('movie','show') AND EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=candidate.key AND " +
				pageWhere + " LIMIT 1 OFFSET 0)"
			query = c.ratingKeyPageSQL("candidate", "catalog_titles candidate", probe, q.Desc)
		} else {
			query = c.ratingKeyPageSQL("t", "catalog_titles t"+keysetHint, pageWhere, q.Desc)
		}
	} else if !computedAdded && (ownedLibrarySource(q.Filter) || (q.Filter.LocalOnly && q.NoTotal && q.Filter.Type != "")) {
		hint := keysetHint
		if store.DialectOf(c.db) != store.Postgres && !consolePositiveEvidence(q.Filter) && !consoleHasSparseCandidates(q.Filter) {
			if len(q.Filter.Languages) == 1 && q.Filter.MinVotes > 0 {
				hint = c.indexedBy("catalog_titles_console_language_votes_page")
			} else if q.Sort == core.SortPopularity && len(q.SecondarySorts) == 0 {
				hint = c.indexedBy("catalog_titles_console_pop_page")
			}
			if q.Sort == core.SortYear && q.Desc && len(q.SecondarySorts) == 1 && q.SecondarySorts[0].Sort == core.SortTitle && !q.SecondarySorts[0].Desc {
				hint = c.indexedBy("catalog_titles_console_year_title_page")
			}
		}
		// Sort/filter only narrow covering-index keys, then hydrate the page.
		// This avoids reading large title payloads while rejecting candidates.
		query = `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (SELECT t.key AS page_key FROM catalog_titles t` + hint + ` WHERE ` + pageWhere + ` ORDER BY ` + order + ", t.key ASC" + ` LIMIT ? OFFSET ?) p ON t.key=p.page_key ORDER BY ` + order + ", t.key ASC"
	}
	if labelledMovieRankPage {
		query, pageArgs = c.postgresLabelledMovieRankPage(q.Filter, cfg, pageWhere, pageArgs)
	} else if rq, ok := c.rankPageQuery(ctx, q, pageWhere); ok && !computedAdded {
		query = rq
	}
	if computedAdded {
		// The computed date added has no index, so the whole filtered set is
		// sorted. Sort narrow (key, date) rows from the covering index and
		// read the full rows of the page only.
		dir := "ASC"
		if q.Desc {
			dir = "DESC"
		}
		secOrder := browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
		query = `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (SELECT t.key AS page_key, COALESCE(` + c.airAddedProjection() + `,0) AS page_added FROM catalog_titles t` + keysetHint + ` WHERE ` + pageWhere +
			` ORDER BY page_added ` + dir + secOrder + `, t.key ASC LIMIT ? OFFSET ?) p ON t.key=p.page_key ORDER BY p.page_added ` + dir + secOrder + `, p.page_key ASC`
	}
	queryArgs := append([]any{}, pageArgs...)
	if computedAdded {
		// The date expression comes before the filter in the narrow subquery.
		queryArgs = append(airAddedArgs(asOf), pageArgs...)
	}
	if rank != nil {
		ctx = withRankProjection(ctx, rank)
	}
	var items []core.Title
	years, byYear := yearMergeable(q, offset, limit)
	titleHint := ""
	if smallTitleWalkPage(q, limit) && slices.Contains(conditions, browsableTitlePredicate) {
		titleHint = c.indexedBy(titleBrowseIndex)
	}
	latestSource := ""
	if studioSource == "" && !indexedRelease {
		latestSource = c.localLatestSource(ctx, q)
	}
	switch {
	case sqliteLabelledMoviePage, postgresLabelledPage && !(q.Sort == core.SortReleased && q.Desc): // releasePage starts from the labels itself
		query := c.movieLabelPageSQL(labelled, q, cfg)
		pageArgs := append(labelled.args, limit, offset)
		items, err = readSQLiteMovieLabels(query, func(query string) ([]core.Title, error) {
			return c.queryPagedTitles(ctx, query, pageArgs...)
		})
		if err != nil {
			return core.Page{}, err
		}
	case labelledLatestMoviePage:
		query, args := c.postgresEmbyMovieLatest(q.Filter.IncludeCollectionNames, pageWhere, pageArgs, offset, limit)
		if items, err = c.queryPagedTitles(ctx, query, args...); err != nil {
			return core.Page{}, err
		}
	case studioSource != "":
		query := "SELECT " + prefixedCols("t") + countFrom + " ORDER BY " + order + browseKeyOrder("t", q) + " LIMIT ? OFFSET ?"
		if items, err = c.queryPagedTitles(ctx, query, append(countArgs, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	case latestSource != "":
		// The library's membership supplies the order; the predicates
		// apply to each candidate as the walk reaches it.
		latestConds, latestArgs, err := c.browseConditions(ctx, q.Filter, false, browseAllTiers, cfg, nowTS, true, q.Filter.IncludeKeys != nil, resolvedStudios)
		if err != nil {
			return core.Page{}, err
		}
		latestWhere := strings.Join(latestConds, " AND ")
		if resolvedStudios == nil {
			latestWhere, _ = c.studioProbe(ctx, latestWhere, q.Filter)
		}
		// A known date added excludes titles released after now. A
		// series' date added is its latest aired episode, or its premiere,
		// so neither passes now once the premiere has not.
		var notAfter int64
		if q.Filter.KnownAddedDate {
			notAfter = nowTS
		}
		if items, err = c.browseLocalLatestPage(ctx, latestSource, q.Filter.Type, notAfter, latestWhere, latestArgs, offset, limit); err != nil {
			return core.Page{}, err
		}
	case q.Sort == core.SortReleased && !indexedRelease:
		items, err = c.releasePage(ctx, q, "t", pageWhere, pageArgs, nil, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
	case byYear:
		keys, err := c.yearMergedKeys(ctx, pageWhere, pageArgs, q, years, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case c.usePostgresMovieTitlePage(q, conditions, indexedClientPage || core.BoundedItemTotals(ctx)):
		query := c.postgresMovieTitlePage(conditions)
		if items, err = c.queryPagedTitles(ctx, query, append(args, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	case titleHint != "":
		scope := titlePageScope{filter: ckey, viewer: q.Filter.CatalogViewerID, gen: gen, minute: minBucket}
		keys, err := c.smallTitlePageKeys(ctx, titleHint, c.genreProbe(pageWhere, q.Filter), pageArgs, offset, limit, scope, cacheable)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case titleWalkPage(q):
		keys, err := c.titlePageKeys(ctx, pageWhere, pageArgs, q, offset, limit, cfg, nowTS)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case q.Filter.LocalOnly && q.NoTotal && q.Filter.Type == "" && !q.SortLastViewed && !computedAdded && !ratingKeyOrder && q.Sort != core.SortContentRating && offset+limit <= mergedPageMax:
		keys, err := c.consoleMergedKeys(ctx, pageWhere, pageArgs, q, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		items, err = c.titlesInKeyOrder(ctx, keys)
		if err != nil {
			return core.Page{}, err
		}
	case q.Filter.Type == "" && !q.SortLastViewed && !computedAdded && len(q.SecondarySorts) == 0 && q.Sort != core.SortTitle && q.Sort != core.SortContentRating && !ratingKeyOrder && offset+limit <= mergedPageMax:
		// Movies and series together: no index orders both types, so the
		// sorted query reads every browsable title. Each type's page comes
		// from its own index and the two merge.
		keys, err := c.mergedTypeKeys(ctx, pageWhere, pageArgs, q, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case listRows:
		if items, err = c.queryListRows(ctx, q.ListRows, query, append(queryArgs, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	case len(resolvedStudios) > 0 && (q.Sort == core.SortTitle || q.Sort == core.SortContentRating):
		query, args, err := c.rareStudioPageSQL(ctx, q, cfg, nowTS, resolvedStudios)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.queryPagedTitles(ctx, query, append(args, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	case q.Sort == core.SortContentRating && q.Desc && len(q.SecondarySorts) == 0 && q.Filter.Type != "" && q.Filter.IncludeKeys == nil &&
		!ownedLibrarySource(q.Filter) && c.browseIndexHint(q.Filter) == "" && slices.Contains(conditions, "t.adult=0") && c.readsInOrder(ratingOrder):
		if items, err = c.strictestFirstPage(ctx, "t", pageWhere, pageArgs, offset, limit); err != nil {
			return core.Page{}, err
		}
	case withoutLast:
		if items, err = c.pageOfGroups(ctx, "catalog_titles t"+keysetHint, "t.key", pageWhere, pageArgs, highestFirst(seekColumn(q), "t.key"), offset, limit); err != nil {
			return core.Page{}, err
		}
	default:
		if items, err = c.queryPagedTitles(ctx, query, append(queryArgs, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	}
	if q.Sort == core.SortAdded {
		if err := c.applyBrowseAddedTimes(ctx, items, asOf); err != nil {
			return core.Page{}, err
		}
	}
	if items == nil {
		items = []core.Title{}
	}
	if q.NoTotal && !totalExact {
		total = offset + len(items)
	}
	c.rememberClientBrowseEnd(checkpoint, offset, items, gen, minBucket)
	key := bkey
	var partial []core.RatingKey
	if rank != nil && len(rank.partial) > 0 {
		key, partial = rkey, slices.Clone(rank.partial)
		cand.MarkPartial(partial)
	}
	if pageCacheable && !q.SortLastViewed && c.writeGen.Load() == gen && withoutLateCounts(items) {
		cachedItems := make([]core.Title, len(items))
		for i := range items {
			cachedItems[i] = cloneTitle(items[i])
		}
		c.cacheMu.Lock()
		c.browseCache.Add(key, cachedBrowse{page: core.Page{Items: cachedItems, Total: total, TotalExact: totalExact}, gen: gen, minute: minBucket, partial: partial})
		c.cacheMu.Unlock()
	}

	return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
}

func (c *Catalog) collectionBrowseScope(f core.Filter) (from string, scope core.Filter, args []any) {
	if f.CollectionMembers == 0 || f.IncludeKeys != nil {
		return "catalog_titles t" + c.browseIndexHint(f), f, nil
	}
	// A small collection sorted by date can lead PostgreSQL to walk the
	// catalogue in date order. Read its shared keys first, then fetch each
	// title by key. DISTINCT preserves the original semi-join's membership.
	from = `(SELECT DISTINCT key FROM collections_members WHERE spec_id=? AND shared=1) cm`
	if store.DialectOf(c.db) == store.Postgres {
		from += ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=cm.key LIMIT 1) t`
	} else {
		// CROSS JOIN fixes the loop order. NOT INDEXED keeps the title
		// lookup on the rowid even when browse filters match another index.
		from += ` CROSS JOIN catalog_titles t NOT INDEXED ON t.key=cm.key`
	}
	args = []any{f.CollectionMembers}
	f.CollectionMembers = 0
	return from, f, args
}

func prefixedCols(prefix string) string {
	parts := strings.Split(titleCols, ",")
	for i, p := range parts {
		parts[i] = prefix + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ",")
}

func sortColumn(alias string, so core.SortOrder) string {
	if so == core.SortKey {
		return alias + ".key"
	}
	switch so {
	case core.SortTitle:
		return alias + ".sort_title"
	case core.SortReleased, core.SortAdded:
		return alias + ".released_ts"
	case core.SortYear:
		return alias + ".year"
	case core.SortRating:
		// The vote-weighted rating (rating_weighted.go); the displayed
		// rating stays the plain average.
		return weightedRatingSQL(alias)
	case core.SortDuration:
		return alias + ".runtime_sec"
	case core.SortUpdated:
		return alias + ".fetched_at"
	case core.SortContentRating:
		return alias + ".content_rating_rank"
	default:
		return alias + ".popularity"
	}
}

// browseSortColumn uses the same release/air-date projection for Added in
// every sort position. Per-type walks can use the stored column directly.
func browseSortColumn(alias string, typ core.MediaType, sort core.SortOrder) string {
	// A season's or an episode's weighted rating is its rating; their
	// walks keep the plain column and its indexes.
	if sort == core.SortRating && (typ == core.TypeEpisode || typ == core.TypeSeason) {
		return alias + ".rating"
	}
	if sort == core.SortAdded {
		switch typ {
		case core.TypeShow:
			return alias + ".show_added_ts"
		case "":
			return "CASE WHEN " + alias + ".type='show' THEN " + alias + ".show_added_ts ELSE " + alias + ".released_ts END"
		}
	}
	return sortColumn(alias, sort)
}

func browseSecondaryOrder(alias string, typ core.MediaType, specs []core.SortSpec) string {
	if len(specs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range specs {
		dir := "ASC"
		if s.Desc {
			dir = "DESC"
		}
		b.WriteString(", ")
		if s.Sort == core.SortContentRating {
			b.WriteString(contentRatingOrder(alias, s.Desc))
			continue
		}
		b.WriteString(browseSortColumn(alias, typ, s.Sort))
		b.WriteString(" ")
		b.WriteString(dir)
	}
	return b.String()
}

// rareStudioPageSQL starts from exact studio postings. The lateral LIMIT keeps
// the title lookup parameterized by each distinct key, so PostgreSQL sorts the
// matches after the lookups instead of walking a catalogue-wide order index.
func (c *Catalog) rareStudioPageSQL(ctx context.Context, q core.BrowseQuery, cfg config.Catalog, nowTS int64, names []any) (string, []any, error) {
	f := q.Filter
	f.Studio, f.Studios = "", nil // The source already applies the positive any-of filter.
	conditions, args, err := c.browseConditions(ctx, f, false, browseAllTiers, cfg, nowTS, false, f.IncludeKeys != nil, nil)
	if err != nil {
		return "", nil, err
	}
	query := "SELECT " + prefixedCols("t") +
		" FROM (SELECT DISTINCT s.key FROM catalog_studios s WHERE s.studio IN (" + placeholders(len(names)) + ")) studio_matches" +
		" CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=studio_matches.key LIMIT 1) t" +
		" WHERE " + strings.Join(conditions, " AND ") +
		" ORDER BY " + browseOrder(q) + browseKeyOrder("t", q) + " LIMIT ? OFFSET ?"
	return query, append(slices.Clone(names), args...), nil
}

func browseOrder(q core.BrowseQuery) string {
	if q.Sort == core.SortContentRating {
		return contentRatingOrder("t", q.Desc) + browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
	}
	col := browseSortColumn("t", q.Filter.Type, q.Sort)
	if q.Sort == core.SortReleased {
		return core.ReleaseDateOrderSQL(col, q.Desc) + browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	// Zero-value query: most popular first is the only sensible default.
	if q.Sort == "" && !q.Desc {
		dir = "DESC"
	}
	return col + " " + dir + browseSecondaryOrder("t", q.Filter.Type, q.SecondarySorts)
}

// CountBrowsable reads the maintained library size behind a view list.
func (c *Catalog) CountBrowsable(ctx context.Context, typ core.MediaType) (int, error) {
	if c == nil || c.db == nil {
		return 0, fmt.Errorf("catalog: count unavailable")
	}
	if typ != core.TypeMovie && typ != core.TypeShow {
		return 0, fmt.Errorf("catalog: count: unsupported type %q", typ)
	}
	var total int
	err := store.ScanRead(ctx, c.metadataReader(ctx), `SELECT COALESCE(SUM(n),0) FROM catalog_browsable_counts WHERE type=?`, []any{string(typ)}, &total)
	return total, err
}

// Collage poster reads. Today's order is current popularity on
// catalog_titles; after the title index swap no index serves it for movies
// and shows, so the read sorts every browsable title of the type.
const postersByPopularity = `SELECT key, poster FROM catalog_titles WHERE type=? AND browsable=1 AND adult=0 AND poster<>'' ORDER BY popularity DESC LIMIT ?`

// postersByRank walks the rank's _pop index (popularity as of the last
// rebuild, ties in key order) and reads each title by key. CROSS JOIN keeps
// the rank as SQLite's outer loop. The title row's browsable and adult are
// checked too, with unary plus so they never pick a secondary index over the
// primary-key lookup: before the title index swap a plain t.browsable=1 let
// SQLite probe catalog_titles_browse_warm per rank row (8,000 movies: 0.05 ms
// to 15 ms), and after ANALYZE on poster-sparse tables a plain t.adult=0 lets
// SQLite scan catalog_titles_artwork_poster per rank row.
const postersByRank = `SELECT t.key, t.poster FROM catalog_rank r CROSS JOIN catalog_titles t WHERE t.key=r.key AND r.type=? AND r.browsable=1 AND r.adult=0 AND +t.browsable=1 AND +t.adult=0 AND t.poster<>'' ORDER BY r.rk ASC, r.key ASC LIMIT ?`

// LibraryPosters returns the first poster paths for a library collage
// without hydrating title rows. On SQLite, once the rank is built, it reads
// them in rank order. PostgreSQL keeps today's query: there a writer that
// began before a rebuild's swap can update the retired copy, reconciled
// only by the catch-up passes after it, so the rank's flags can briefly
// differ from the title's.
func (c *Catalog) LibraryPosters(ctx context.Context, typ core.MediaType, limit int) ([]core.Title, error) {
	if c == nil || c.db == nil {
		return nil, fmt.Errorf("catalog: posters unavailable")
	}
	if typ != core.TypeMovie && typ != core.TypeShow {
		return nil, fmt.Errorf("catalog: posters: unsupported type %q", typ)
	}
	if limit <= 0 || limit > 16 {
		limit = 16
	}
	q := postersByPopularity
	if c.rankReady.Load() && store.DialectOf(c.db) != store.Postgres {
		q = postersByRank
	}
	rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), q, string(typ), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.Title, 0, limit)
	for rows.Next() {
		var key int64
		var poster string
		if err = rows.Scan(&key, &poster); err != nil {
			return nil, err
		}
		out = append(out, core.Title{Key: core.RatingKey(key), Type: typ, PosterPath: poster})
	}
	return out, rows.Err()
}

// policyKeyFilter drops the viewer from a cache key when the viewer browses
// under the owner's rules: browseWhere reads the viewer only to pick those
// rules, so every such viewer's identical filter shares one cached page and
// total. A viewer with rules of their own keeps their id and revision.
func (c *Catalog) policyKeyFilter(f core.Filter) core.Filter {
	if f.CatalogViewerID == 0 || filterHasViewerState(f) {
		return f
	}
	c.viewerRules.RLock()
	v, ok := c.viewerRules.entries[f.CatalogViewerID]
	c.viewerRules.RUnlock()
	if ok && v.document.Mode != "inherit" && v.document.Mode != "" {
		return f
	}
	f.CatalogViewerID, f.CatalogRuleRevision = 0, 0
	return f
}

func (c *Catalog) browseCountKey(f core.Filter) string {
	return c.consoleAvailabilityCacheKey(f) + "|" + browseFilterKey(c.policyKeyFilter(f))
}

func browseFilterKey(f core.Filter) string {
	return core.BrowseFilterKey(normalizeGateCacheFilter(f))
}

func groupHasOwnState(g *core.FilterGroup) bool {
	return g.OnWatchlist != nil || g.Watchlist != nil || g.Favorite != nil || g.StateField != "" ||
		g.Watched != nil || g.Unwatched != nil || g.InProgress != nil || g.History != nil ||
		g.LastViewedAfter != 0 || g.LastViewedBefore != 0
}

func hasRestrictedCatalogueSources(sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, id := range sources {
		if id == "tmdb-movies" || id == "tmdb-tv" {
			return false
		}
	}
	return true
}

func filterHasViewerState(f core.Filter) bool {
	if len(f.RequireViewerTags)+len(f.ExcludeTags) > 0 {
		return true
	}
	return groupHasState(f.Group) ||
		libraryfilter.RulesHaveViewerState(f.TabRules) ||
		libraryfilter.RulesHaveViewerState(f.ExtraRules) ||
		libraryfilter.RulesHaveViewerState(f.PreviewRules)
}

func groupHasState(g *core.FilterGroup) bool {
	if g == nil {
		return false
	}
	if groupHasOwnState(g) {
		return true
	}
	if g.Filter != nil && groupHasState(g.Filter.Group) {
		return true
	}
	for i := range g.Children {
		if groupHasState(&g.Children[i]) {
			return true
		}
	}
	return false
}

// Browse filters share one SQL statement; their combined parameters remain subject
// to the database's statement-wide variable limit.
// flagInt converts a bool to the 0/1 form the Postgres driver uses for the
// BIGINT flag columns, so a query never leaves Postgres inferring boolean
// for a parameter the driver will send as an integer.
func flagInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TitleInFilter reports whether the title key is a member of the saved
// filter f (a filter library's predicate), using the same indexed SQL the
// library browse runs: one indexed read of catalog_titles by key, never a
// walk. The saved filter is used verbatim (type, genres, keywords, year,
// tags and any advanced group), with the runtime fields browse injects
// (viewer, date windows, rule preview, availability keys) left zero so
// membership is a property of the saved filter alone, not of who is asking.
func (c *Catalog) TitleInFilter(ctx context.Context, f core.Filter, key core.RatingKey) (bool, error) {
	members, err := c.TitlesInFilter(ctx, f, []core.RatingKey{key})
	return members[key], err
}

type pageTitleMembership struct {
	mu      sync.Mutex
	checked map[core.RatingKey]bool
}

type progressSeriesMembershipKey struct{}

// WithProgressSeriesMembership supplies the bounded show window before Plex
// starts selecting episodes. A stored child layout can fall back to individual
// show and season reads, which still consult their own library membership.
func (c *Catalog) WithProgressSeriesMembership(ctx context.Context, shows []core.RatingKey) context.Context {
	if len(shows) < 2 {
		return ctx
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	return context.WithValue(ctx, progressSeriesMembershipKey{}, uniqueRatingKeys(shows))
}

// TitlesInFilter checks a batch of candidate keys in one indexed query.
// A page's batch and its later point checks share positive and negative
// results for the same catalog snapshot and membership filter.
func (c *Catalog) TitlesInFilter(ctx context.Context, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	f = membershipFilter(f)
	read := func(keys []core.RatingKey, out map[core.RatingKey]bool) error {
		return c.readTitleMembership(ctx, f, keys, out)
	}
	var progressShows []core.RatingKey
	if shows, _ := ctx.Value(progressSeriesMembershipKey{}).([]core.RatingKey); len(shows) > 0 && f.Type == core.TypeShow && f.ManualLibraryID != 0 {
		where, args, err := c.browseWhereForCandidates(ctx, f, true, browseAllTiers, c.config(), c.now().Unix(), false, true)
		if err != nil {
			return nil, err
		}
		// Only this predicate is safe to preload for the progress walk. Rules
		// involving release dates, policy, or viewer state keep their usual reads.
		if where == manualLibraryPredicate+" AND t.type=?" {
			progressShows = shows
			read = func(keys []core.RatingKey, out map[core.RatingKey]bool) error {
				return c.queryTitleMembership(ctx, where, args, keys, out)
			}
		}
	}
	if !reqmemo.PageSnapshot(ctx) && len(progressShows) == 0 {
		if err := read(keys, out); err != nil {
			return nil, err
		}
		return out, nil
	}
	id := fmt.Sprintf("catalog:membership:%p:%p:%d:%s", c, c.sqliteCatalogueReader(ctx), c.WriteGeneration(), core.BrowseFilterKey(f))
	memo, err := reqmemo.Do(ctx, id, func() (*pageTitleMembership, error) {
		return &pageTitleMembership{checked: make(map[core.RatingKey]bool)}, nil
	})
	if err != nil {
		return nil, err
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	var missing []core.RatingKey
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if member, checked := memo.checked[key]; checked {
			if member {
				out[key] = true
			}
		} else if !seen[key] {
			missing = append(missing, key)
			seen[key] = true
		}
	}
	if len(missing) != 0 {
		probe := missing
		if slices.ContainsFunc(progressShows, func(key core.RatingKey) bool { return seen[key] }) {
			for _, key := range progressShows {
				if _, checked := memo.checked[key]; !checked && !seen[key] {
					probe = append(probe, key)
				}
			}
		}
		loaded := out
		if len(probe) > len(missing) {
			loaded = make(map[core.RatingKey]bool, len(probe))
		}
		err := read(probe, loaded)
		if err != nil && len(probe) > len(missing) && ctx.Err() == nil {
			// A failed preload must not change the caller's point lookup.
			probe = missing
			loaded = out
			err = read(probe, loaded)
		}
		if err != nil {
			return nil, err
		}
		for _, key := range probe {
			memo.checked[key] = loaded[key]
		}
		if len(probe) > len(missing) {
			for _, key := range missing {
				if loaded[key] {
					out[key] = true
				}
			}
		}
	}
	return out, nil
}

func membershipFilter(f core.Filter) core.Filter {
	f.LocalOnly = true
	// Membership protects direct lookup and playback. Discovery-only hides
	// affect browse pages, never whether a title belongs to an allowed source.
	if len(f.ExtraRules) > 0 {
		rules := make([]core.LibraryExclusion, 0, len(f.ExtraRules))
		for _, rule := range f.ExtraRules {
			if rule.Scope != core.VisibilityDiscovery {
				rules = append(rules, rule)
			}
		}
		f.ExtraRules = rules
	}
	if len(f.TabRules) > 0 {
		rules := make([]core.LibraryExclusion, 0, len(f.TabRules))
		for _, rule := range f.TabRules {
			if rule.Scope != core.VisibilityDiscovery {
				rules = append(rules, rule)
			}
		}
		f.TabRules = rules
	}
	f.IncludeKeys = nil
	f.ExcludeKeys = nil
	if !libraryfilter.RulesHaveViewerState(f.TabRules) && !libraryfilter.RulesHaveViewerState(f.ExtraRules) {
		f.CatalogViewerID = 0
	}
	f.RuleVisibility = ""
	f.PreviewRules = nil
	f.PreviewFallback = ""
	f.ApplyCanonicalInPreview = false
	f.CatalogCandidates = false
	f.HiddenMovieSeq, f.HiddenShowSeq, f.HiddenEpisodeSeq = 0, 0, 0
	f.AvailabilityKeepKeys = nil
	f.UpdatedAfter, f.UpdatedBefore, f.AddedAfter, f.AddedBefore = 0, 0, 0, 0
	f.DigitalDiscovery = false
	f.DigitalDateEvidence = false
	return f
}

func (c *Catalog) readTitleMembership(ctx context.Context, f core.Filter, keys []core.RatingKey, out map[core.RatingKey]bool) error {
	where, args, err := c.browseWhereForCandidates(ctx, f, true, browseAllTiers, c.config(), c.now().Unix(), false, true)
	if err != nil {
		return err
	}
	return c.queryTitleMembership(ctx, where, args, keys, out)
}

func (c *Catalog) queryTitleMembership(ctx context.Context, where string, args []any, keys []core.RatingKey, out map[core.RatingKey]bool) error {
	rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), keyedTitleRows(c.db, "t.key", "", where), append([]any{ratingKeyJSON(keys)}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k core.RatingKey
		if err := rows.Scan(&k); err != nil {
			return err
		}
		out[k] = true
	}
	return rows.Err()
}

func (c *Catalog) browseWhere(ctx context.Context, f core.Filter) (string, []any, error) {
	return c.browseWhereMode(ctx, f, false)
}

// Membership evaluates saved predicates independently of presentation/release gates.
func (c *Catalog) browseWhereMode(ctx context.Context, f core.Filter, membershipOnly bool) (string, []any, error) {
	return c.browseWhereTier(ctx, f, membershipOnly, browseAllTiers, c.config(), c.now().Unix())
}

type browseTier uint8

const (
	browseAllTiers browseTier = iota
	browseMirrored
	browseUpcomingOutsideMirror
)

func (c *Catalog) browseWhereTier(ctx context.Context, f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64) (string, []any, error) {
	return c.browseWhereTierWithMembership(ctx, f, membershipOnly, tier, cfg, nowTS, false)
}

func (c *Catalog) browseWhereTierWithMembership(ctx context.Context, f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64, joinedLocalMembership bool) (string, []any, error) {
	return c.browseWhereForCandidates(ctx, f, membershipOnly, tier, cfg, nowTS, joinedLocalMembership, f.IncludeKeys != nil)
}

func (c *Catalog) browseWhereForCandidates(ctx context.Context, f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64, joinedLocalMembership, probeMembership bool) (string, []any, error) {
	conditions, args, err := c.browseConditions(ctx, f, membershipOnly, tier, cfg, nowTS, joinedLocalMembership, probeMembership, nil)
	return strings.Join(conditions, " AND "), args, err
}

func countryExistsSQL(n int, limit string) string {
	return `EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key AND co.country IN (` + placeholders(n) + `)` + limit + `)`
}

const browsePersonSQL = "t.key IN (SELECT key FROM catalog_credits WHERE person_tmdb=?)"

func (c *Catalog) browseConditions(ctx context.Context, f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64, joinedLocalMembership, probeMembership bool, resolvedStudios []any) ([]string, []any, error) {
	return c.browseConditionsWithPerson(ctx, f, membershipOnly, tier, cfg, nowTS, joinedLocalMembership, probeMembership, resolvedStudios, true)
}

func (c *Catalog) browseConditionsWithPerson(ctx context.Context, f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64, joinedLocalMembership, probeMembership bool, resolvedStudios []any, includePerson bool) ([]string, []any, error) {
	f.MovieFilter, f.EpisodeFilter = nil, nil
	// Positive metadata flags retain their source meaning; absence is unknown.
	if f.Anime {
		f.Keywords = append(append([]string{}, f.Keywords...), "anime")
	}
	probeLimit := ""
	if probeMembership {
		probeLimit = " LIMIT 1 OFFSET 0"
	}
	var conds []string
	var args []any
	if f.Topic != "" {
		match, topicArgs := c.topicMatch(f.Topic)
		conds = append(conds, match)
		args = append(args, topicArgs...)
	}
	if len(f.Tags) > 0 {
		if probeMembership {
			conds = append(conds, "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE ot.key=t.key AND ot.tag IN ("+placeholders(len(f.Tags))+") LIMIT 1 OFFSET 0)")
		} else {
			conds = append(conds, "t.key IN (SELECT key FROM catalog_owner_tags WHERE tag IN ("+placeholders(len(f.Tags))+"))")
		}
		for _, tag := range f.Tags {
			args = append(args, strings.ToLower(strings.TrimSpace(tag)))
		}
	}
	tagConds, tagArgs := safetyTagConds(f, "t.key", "t.show_key")
	conds = append(conds, tagConds...)
	args = append(args, tagArgs...)
	gateConds, gateArgs := c.consoleGateConditions(f)
	conds = append(conds, gateConds...)
	args = append(args, gateArgs...)
	dateConds, dateArgs := consoleAddedDateConditions(f, nowTS)
	conds = append(conds, dateConds...)
	args = append(args, dateArgs...)
	resolution, resolutionArgs := c.playableResolutionSQL("t", f)
	if resolution != "" {
		conds = append(conds, resolution)
		args = append(args, resolutionArgs...)
	}
	evidenceConds, evidenceArgs := c.consoleAvailabilityConditions(f)
	conds = append(conds, evidenceConds...)
	args = append(args, evidenceArgs...)
	if f.Kids {
		conds = append(conds, "EXISTS (SELECT 1 FROM catalog_genres kg WHERE kg.key=t.key AND kg.genre='Kids'"+probeLimit+")")
	}
	arrSource := arrLibrarySource(f)
	localSource := localLibrarySource(f)
	gateStart, gateArgStart := len(conds), len(args)
	owned := arrSource != "" || localSource != ""
	child := f.Type == core.TypeEpisode || f.Type == core.TypeSeason
	childFilter := f
	if child && probeMembership && childFilter.IncludeKeys == nil {
		// The outer query already supplies the candidate keys.
		childFilter.IncludeKeys = []core.RatingKey{}
	}
	if arrSource != "" {
		downloaded := c.keySubqueryCondition("t.key", c.arrBrowseKeys(f))
		switch {
		case child:
			downloaded = c.arrStoredChildCondition("t", childFilter, f.Type)
		case probeMembership:
			downloaded = "EXISTS (SELECT 1 FROM arr_downloaded_titles d WHERE d.source_id=? AND d.kind=t.type AND d.key=t.key LIMIT 1 OFFSET 0)"
		}
		conds = append(conds, downloaded, "t.adult=0")
		args = append(args, arrSource)
	} else if localSource != "" {
		conds = append(conds, "t.adult=0")
		if child {
			matched, values, ok := c.localStoredChildCondition("t", childFilter, f.Type)
			if !ok {
				matched = "1=0"
			}
			conds = append(conds, matched)
			args = append(args, values...)
		}
	} else if !membershipOnly {
		if !f.SearchVisibility && tier != browseMirrored && cfg.ShowUpcomingMovies && f.RuleVisibility == "" && (f.Type == "" || f.Type == core.TypeMovie) {
			upcoming := "t.type='movie' AND t.release_known=1 AND t.released_ts>? AND ((CAST(? AS DOUBLE PRECISION)<=0 AND ?<=0) OR (CAST(? AS DOUBLE PRECISION)>0 AND t.popularity>=?) OR (?>0 AND t.vote_count>=?))"
			if tier == browseUpcomingOutsideMirror {
				conds = append(conds, "NOT "+c.orPlaybackPin(ctx, "t", browsableTitlePredicate), upcoming)
			} else {
				conds = append(conds, c.orPlaybackPin(ctx, "t", "(t.browsable=1 OR ("+upcoming+"))"))
			}
			args = append(args, nowTS, cfg.MinPopularity, cfg.MinVotes, cfg.MinPopularity, cfg.MinPopularity, cfg.MinVotes, cfg.MinVotes)
		} else if !f.SearchVisibility {
			conds = append(conds, c.orPlaybackPin(ctx, "t", browsableTitlePredicate))
		}
		conds = append(conds, "t.adult=0")
		// queryTitles keeps released titles, plus explicitly enabled upcoming
		// movies. Apply that same guard before counting and paging.
		// The Postgres driver binds Go bools as 0/1 for the BIGINT flag
		// columns; a bare `AND ?` would make Postgres infer boolean and reject
		// the int. Compare the flag numerically with an int argument instead.
		if f.SearchVisibility {
			released, values := c.searchRootReleaseSQL("t")
			conds = append(conds, c.orPlaybackPin(ctx, "t", released))
			args = append(args, values...)
		} else {
			conds = append(conds, c.orPlaybackPin(ctx, "t", "(t.release_known=1 AND (t.released_ts<=? OR (t.type='movie' AND ?<>0)))"))
			args = append(args, nowTS, flagInt(cfg.ShowUpcomingMovies))
		}
		if gc, ga := c.browseGateConds(f, nowTS); len(gc) > 0 {
			gate, ga := c.gateWithPlaybackPins(ctx, "t", "("+strings.Join(gc, " AND ")+")", f, nowTS, ga)
			conds = append(conds, gate)
			args = append(args, ga...)
		}
	}
	if !owned {
		for _, hidden := range []struct {
			kind string
			seq  int64
		}{
			{"movie", f.HiddenMovieSeq}, {"show", f.HiddenShowSeq},
		} {
			if hidden.seq != 0 {
				conds = append(conds, c.orPlaybackPin(ctx, "t", "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind=? AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.key"+probeLimit+")"))
				args = append(args, hidden.kind, hidden.seq, hidden.seq)
			}
		}
		// Facets query children directly rather than through storedEpisodesWhere.
		// They inherit their show's decision and episodes apply their own too.
		if (f.Type == core.TypeEpisode || f.Type == core.TypeSeason) && f.HiddenShowSeq != 0 {
			conds = append(conds, c.orPlaybackPin(ctx, "t", "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='show' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.show_key"+probeLimit+")"))
			args = append(args, f.HiddenShowSeq, f.HiddenShowSeq)
		}
		if f.Type == core.TypeEpisode && f.HiddenEpisodeSeq != 0 {
			clause := "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='episode' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.key" + probeLimit + ")"
			args = append(args, f.HiddenEpisodeSeq, f.HiddenEpisodeSeq)
			if len(f.AvailabilityKeepKeys) > 0 {
				clause = "(" + clause + " OR t.key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + "))"
				for _, key := range f.AvailabilityKeepKeys {
					args = append(args, key)
				}
			}
			conds = append(conds, c.orPlaybackPin(ctx, "t", clause))
		}
	}
	iptvOnly := len(f.CatalogueSources) > 0 && !slices.ContainsFunc(f.CatalogueSources, func(source string) bool {
		return !core.IsIPTVCatalogueSource(source)
	})
	var iptvMatches []string
	var iptvMatchArgs []any
	if !owned && !membershipOnly {
		// Owned files and indexed IPTV VOD stay visible through an attached source
		// even when the streamed catalogue would omit that title under availability gates.
		var matches []string
		var matchArgs []any
		for _, source := range f.CatalogueSources {
			switch {
			case core.IsLocalCatalogueSource(source):
				if child {
					if id, ok := parseLocalLibrarySource(source); ok {
						matches = append(matches, localChildMatched("t", f.Type))
						matchArgs = append(matchArgs, id)
					}
				} else {
					matches = append(matches, "EXISTS (SELECT 1 FROM libraries_catalogue_members m WHERE m.source_id=? AND m.key=t.key"+probeLimit+")")
					matchArgs = append(matchArgs, core.CatalogueSourceStorageKey(source))
				}
			case core.IsArrCatalogueSource(source):
				if child {
					matches = append(matches, arrChildDownloaded("t", "?", f.Type))
				} else {
					matches = append(matches, "EXISTS (SELECT 1 FROM arr_downloaded_titles d WHERE d.source_id=? AND d.kind=t.type AND d.key=t.key"+probeLimit+")")
				}
				matchArgs = append(matchArgs, source)
			case core.IsIPTVCatalogueSource(source):
				memberClause := "EXISTS (SELECT 1 FROM libraries_catalogue_members m WHERE m.source_id=? AND m.key=t.key" + probeLimit + ")"
				if child {
					memberClause = "EXISTS (SELECT 1 FROM libraries_catalogue_members m WHERE m.source_id=? AND m.key=t.show_key" + probeLimit + ")"
				}
				key := core.CatalogueSourceStorageKey(source)
				matches = append(matches, memberClause)
				matchArgs = append(matchArgs, key)
				iptvMatches = append(iptvMatches, memberClause)
				iptvMatchArgs = append(iptvMatchArgs, key)
			}
		}
		if len(matches) > 0 {
			gate := strings.Join(conds[gateStart:], " AND ")
			conds = append(conds[:gateStart], "((t.adult=0 AND ("+strings.Join(matches, " OR ")+")) OR ("+gate+"))")
			args = append(args[:gateArgStart], append(matchArgs, args[gateArgStart:]...)...)
		}
	}
	if f.KnownAddedDate {
		// Same membership as airAddedSQL IS NOT NULL. Browse already requires the
		// title's own premiere to be known and not in the future, and that
		// premiere is the date-added fallback, so the filter does not walk
		// episodes. The sort still uses airAddedSQL. released_ts>0 would drop
		// a pre-1970 premiere.
		conds = append(conds, "t.release_known=1 AND t.released_ts<=?")
		args = append(args, nowTS)
	}
	if f.RuleVisibility != "" {
		if f.ApplyCanonicalInPreview {
			if policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, false); policy != nil {
				clause, a := c.policySQLShownMode(f, policy, probeMembership)
				conds = append(conds, clause)
				args = append(args, a...)
			}
		}
		if f.RuleVisibility != "all" {
			policy, err := c.compileLibraryRulesModeForViewer(ctx, f.PreviewRules, f.PreviewFallback, false, f.CatalogViewerID)
			if err != nil {
				return nil, nil, err
			}
			previewPol := c.libraryBrowsePolicy(ctx, f, policy).ForDialect(store.DialectOf(c.db))
			if probeMembership {
				previewPol = previewPol.ForProbe()
			}
			clause, values := previewPol.SQLHidden()
			if f.RuleVisibility == "shown" {
				clause = "NOT (" + clause + ")"
			}
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	} else if !membershipOnly && !f.CatalogCandidates {
		rules, ruleArgs := c.browseViewerRulesMode(ctx, f, probeMembership)
		conds = append(conds, rules...)
		args = append(args, ruleArgs...)
	}
	if len(f.ExtraRules) > 0 || f.ExtraFallback != "" {
		extra, err := c.compileLibraryRulesModeForViewer(ctx, f.ExtraRules, f.ExtraFallback, membershipOnly, f.CatalogViewerID)
		if err != nil {
			return nil, nil, err
		}
		extra = c.libraryBrowsePolicy(ctx, f, extra)
		if !extra.Passive() {
			extraPol := extra.ForDialect(store.DialectOf(c.db))
			if probeMembership {
				extraPol = extraPol.ForProbe()
			}
			clause, values := extraPol.SQLShown()
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	}
	if len(f.TabRules) > 0 || f.TabFallback != "" {
		tabPolicy, err := c.compileLibraryRulesModeForViewer(ctx, f.TabRules, f.TabFallback, membershipOnly, f.CatalogViewerID)
		if err != nil {
			return nil, nil, err
		}
		tabPolicy = c.libraryBrowsePolicy(ctx, f, tabPolicy)
		if !tabPolicy.Passive() {
			tabPol := tabPolicy.ForDialect(store.DialectOf(c.db))
			if probeMembership {
				tabPol = tabPol.ForProbe()
			}
			clause, values := tabPol.SQLShown()
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	}
	// Rule browsing gates like everything else: its totals must match the
	// titles queryTitles hands back, which never include ungated movies.
	if !owned && !iptvOnly && !membershipOnly && cfg.ReleaseMode == config.ModeDigital && (f.SearchVisibility || !(f.DigitalDiscovery && f.HiddenMovieSeq != 0)) {
		// Bind in the order the placeholders appear: IPTV members, the
		// upcoming-movie window, then the shared home-release rule.
		gateSQL, gateArgs := homeReleaseSQL("t", c.now(), cfg.HomeReleaseOffsetDays)
		if cfg.ShowUpcomingMovies {
			gateSQL = "(t.type='movie' AND t.release_known=1 AND t.released_ts>? OR (" + gateSQL + "))"
			gateArgs = append([]any{nowTS}, gateArgs...)
		}
		if len(iptvMatches) > 0 {
			gateSQL = "(" + strings.Join(iptvMatches, " OR ") + " OR (" + gateSQL + "))"
			gateArgs = append(append([]any{}, iptvMatchArgs...), gateArgs...)
		}
		conds = append(conds, c.orPlaybackPin(ctx, "t", gateSQL))
		args = append(args, gateArgs...)
	}
	if !owned && !iptvOnly && f.DigitalDiscovery && f.HiddenMovieSeq == 0 {
		// Viewer discovery admits digital-mode movies by the catalogue's own
		// home-release rule. Local, IPTV VOD, upcoming and playing movies
		// bypass it, as they do in the availability service.
		digital, digitalArgs := c.digitalDiscoverySQL("t", f, c.now(), nowTS)
		if len(iptvMatches) > 0 {
			digital = "(" + digital + " OR " + strings.Join(iptvMatches, " OR ") + ")"
			digitalArgs = append(digitalArgs, iptvMatchArgs...)
		}
		conds = append(conds, c.orPlaybackPin(ctx, "t", digital))
		args = append(args, digitalArgs...)
	}
	if f.ManualLibraryID != 0 && !hasRestrictedCatalogueSources(f.CatalogueSources) {
		conds = append(conds, manualLibraryPredicate)
		args = append(args, f.ManualLibraryID)
	}
	if !joinedLocalMembership && hasRestrictedCatalogueSources(f.CatalogueSources) && !(owned && child) {
		marks := make([]string, len(f.CatalogueSources))
		for i, id := range f.CatalogueSources {
			marks[i] = "?"
			if id == string(core.MetadataManual) && f.ManualLibraryID != 0 {
				id = core.ManualMembershipSource(f.ManualLibraryID)
			}
			args = append(args, core.CatalogueSourceStorageKey(id))
		}
		sourceMembers := " FROM libraries_catalogue_members lcm WHERE lcm.source_id IN (" + strings.Join(marks, ",") + ")"
		memberKey := "t.key"
		if child && !owned {
			memberKey = "t.show_key"
		}
		clause := memberKey + " IN (SELECT lcm.key" + sourceMembers + ")"
		postgresLocal := localSource != "" && store.DialectOf(c.db) == store.Postgres
		switch {
		case probeMembership, postgresLocal && f.Person > 0 && len(f.Credits) == 0:
			// A key or credit lookup supplies candidates. Keep membership
			// correlated so PostgreSQL probes (source_id, key) for each title.
			clause = "EXISTS (SELECT 1" + sourceMembers + " AND lcm.key=" + memberKey + " LIMIT 1 OFFSET 0)"
		case arrSource != "":
			clause = "EXISTS (SELECT 1" + sourceMembers + " AND lcm.key=" + memberKey + ")"
		case postgresLocal:
			// A general listing needs the source's keys, including titles
			// outside the browsable mirror. Read them in primary-key order
			// within this one source and keep the array usable as a title
			// index condition, including inside a library union.
			clause = c.keySubqueryCondition(memberKey, "SELECT lcm.key"+sourceMembers+" ORDER BY lcm.key")
		}
		if f.ManualLibraryID == 0 && slices.Contains(f.CatalogueSources, string(core.MetadataManual)) {
			clause = "(" + clause + " OR t.manual_type<>'')"
		} else if f.ManualLibraryID != 0 {
			clause = "(" + clause + " OR t.manual_library=?)"
			args = append(args, f.ManualLibraryID)
		}
		conds = append(conds, clause)
	}
	if f.CollectionMembers != 0 {
		// Look up the collection's shared keys before reading catalogue rows.
		clause := c.keySubqueryCondition("t.key", "SELECT cm.key FROM collections_members cm WHERE cm.spec_id=? AND cm.shared=1")
		if probeMembership {
			clause = "EXISTS (SELECT 1 FROM collections_members cm WHERE cm.spec_id=? AND cm.key=t.key AND cm.shared=1 LIMIT 1 OFFSET 0)"
		}
		conds = append(conds, clause)
		args = append(args, f.CollectionMembers)
	}
	if f.IncludeKeys != nil {
		if len(f.IncludeKeys) == 0 {
			conds = append(conds, "1=0")
		} else {
			cond, include := c.keyMembership("t.key", false, f.IncludeKeys)
			conds = append(conds, cond)
			args = append(args, include...)
		}
	}
	if cond, a := c.stepAsideCondition("t.key", "t.key", f); cond != "" {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	if len(f.ExcludeKeys) > 0 {
		cond, a := c.keyMembership("t.key", true, f.ExcludeKeys)
		conds = append(conds, cond)
		args = append(args, a...)
	}
	switch {
	case f.Type == core.TypeMovie || f.Type == core.TypeShow || (membershipOnly && child):
		conds = append(conds, "t.type=?")
		args = append(args, string(f.Type))
	case f.Type == "":
		conds = append(conds, "t.type IN ('movie','show')")
	default:
		return nil, nil, fmt.Errorf("catalog: browse: unsupported type %q", f.Type)
	}
	if f.UpdatedAfter != 0 {
		conds = append(conds, "t.fetched_at>=?")
		args = append(args, f.UpdatedAfter)
	}
	if f.UpdatedBefore != 0 {
		conds = append(conds, "t.fetched_at<=? AND t.fetched_at>0")
		args = append(args, f.UpdatedBefore)
	}
	d := store.DialectOf(c.db)
	// The series date predicates below sit inside an OR. LIMIT 1 OFFSET 0
	// keeps each EXISTS a per-row probe on PostgreSQL, which otherwise
	// hashes it: reads every aired episode of the catalogue per request.
	// SQLite probes by key either way and needs the LIMIT for the OFFSET.
	if f.AddedAfter != 0 {
		if f.Type == core.TypeMovie {
			conds = append(conds, "t.released_ts>=?")
			args = append(args, f.AddedAfter)
		} else {
			conds = append(conds, `(t.released_ts>=? OR (t.type='show' AND EXISTS (SELECT 1 FROM catalog_titles ae WHERE ae.show_key=t.key AND ae.type='episode' AND `+c.knownAfterSQL("ae", f.AddedAfter)+`ae.adult=0 AND ae.released_ts>=? AND ae.released_ts<=? LIMIT 1 OFFSET 0)))`)
			args = append(args, f.AddedAfter, f.AddedAfter, nowTS)
		}
	}
	if f.AddedBefore != 0 {
		if f.Type == core.TypeMovie {
			conds = append(conds, "t.released_ts<=?")
			args = append(args, f.AddedBefore)
		} else {
			own := "t.released_ts<=?"
			if f.Type == core.TypeShow && d == store.SQLite {
				// Most series are older than most dates. By release date their rows
				// lie all over the table; the walk by key reads them in turn.
				own = "+" + own
			}
			args = append(args, f.AddedBefore)
			if f.AddedBefore >= nowTS && d == store.SQLite {
				// No episode has aired after a date that is still to come.
				conds = append(conds, own)
			} else {
				conds = append(conds, `(`+own+` AND (t.type<>'show' OR NOT EXISTS (SELECT 1 FROM catalog_titles ae WHERE ae.show_key=t.key AND ae.type='episode' AND `+c.knownAfterSQL("ae", f.AddedBefore)+`ae.adult=0 AND ae.released_ts>? AND ae.released_ts<=? LIMIT 1 OFFSET 0)))`)
				args = append(args, f.AddedBefore, nowTS)
			}
		}
	}
	if len(f.Genres) > 0 {
		if probeMembership {
			conds = append(conds, "EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=t.key AND g.genre IN ("+placeholders(len(f.Genres))+") LIMIT 1 OFFSET 0)")
		} else {
			conds = append(conds, genreExistsSQL(len(f.Genres)))
		}
		for _, g := range f.Genres {
			args = append(args, g)
		}
	}
	for _, k := range f.Keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if f.LocalOnly && !probeMembership {
			pred, fArgs := store.FoldShadowEqSQL(d, "keyword", "keyword_fold", k)
			conds = append(conds, `t.key IN (SELECT key FROM catalog_keywords WHERE `+pred+`)`)
			args = append(args, fArgs...)
		} else {
			pred, fArgs := store.FoldShadowEqSQL(d, "kw.keyword", "kw.keyword_fold", k)
			conds = append(conds, `EXISTS (SELECT 1 FROM catalog_keywords kw WHERE kw.key=t.key AND `+pred+probeLimit+`)`)
			args = append(args, fArgs...)
		}
	}
	if len(f.TagNames) > 0 {
		var folded []string
		for _, name := range f.TagNames {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				folded = append(folded, name)
			}
		}
		if len(folded) == 0 {
			conds = append(conds, "0=1")
		} else {
			pred, kwArgs := store.FoldShadowInSQL(d, "kw.keyword", "kw.keyword_fold", folded)
			conds = append(conds, "(EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE ot.key=t.key AND ot.tag IN ("+placeholders(len(folded))+")"+probeLimit+
				") OR EXISTS (SELECT 1 FROM catalog_keywords kw WHERE kw.key=t.key AND "+pred+probeLimit+"))")
			for _, name := range folded {
				args = append(args, name)
			}
			args = append(args, kwArgs...)
		}
	}
	if len(f.ExcludeGenres) > 0 {
		folded := make([]string, len(f.ExcludeGenres))
		for i, g := range f.ExcludeGenres {
			folded[i] = strings.ToLower(strings.TrimSpace(g))
		}
		pred, fArgs := store.FoldShadowInSQL(d, "g.genre", "g.genre_fold", folded)
		conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=t.key AND `+pred+probeLimit+`)`)
		args = append(args, fArgs...)
	}
	if len(f.ExcludeKeywords) > 0 {
		folded := make([]string, len(f.ExcludeKeywords))
		for i, k := range f.ExcludeKeywords {
			folded[i] = strings.ToLower(strings.TrimSpace(k))
		}
		pred, fArgs := store.FoldShadowInSQL(d, "k.keyword", "k.keyword_fold", folded)
		conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_keywords k WHERE k.key=t.key AND `+pred+probeLimit+`)`)
		args = append(args, fArgs...)
	}
	if f.YearFrom > 0 && f.YearFrom == f.YearTo {
		// One year is an equality, so a title-sorted page walks the
		// (year, sort_title) index in order: as a range, the planner reads
		// every title of the year and sorts them.
		conds = append(conds, "t.year=?")
		args = append(args, f.YearFrom)
	} else if f.YearFrom > 0 {
		conds = append(conds, "t.year>=?")
		args = append(args, f.YearFrom)
	}
	if f.YearTo > 0 && f.YearTo != f.YearFrom {
		conds = append(conds, "t.year<=? AND t.year>0")
		args = append(args, f.YearTo)
	}
	if len(f.Years) > 0 {
		conds = append(conds, "t.year IN ("+placeholders(len(f.Years))+")")
		for _, y := range f.Years {
			args = append(args, y)
		}
	}
	if len(f.ExcludeYears) > 0 {
		conds = append(conds, "t.year>0 AND t.year NOT IN ("+placeholders(len(f.ExcludeYears))+")")
		for _, y := range f.ExcludeYears {
			args = append(args, y)
		}
	}
	for _, bound := range []struct {
		column, op string
		value      any
		active     bool
	}{
		{"vote_count", ">=", f.MinVotes, f.MinVotes > 0}, {"vote_count", "<=", f.MaxVotes, f.MaxVotes > 0},
		{"popularity", ">=", f.MinPopularity, f.MinPopularity > 0}, {"popularity", "<=", f.MaxPopularity, f.MaxPopularity > 0},
		{"child_count", ">=", f.MinSeasons, f.MinSeasons > 0}, {"child_count", "<=", f.MaxSeasons, f.MaxSeasons > 0},
		{"leaf_count", ">=", f.MinEpisodes, f.MinEpisodes > 0}, {"leaf_count", "<=", f.MaxEpisodes, f.MaxEpisodes > 0},
	} {
		if bound.active {
			conds = append(conds, "t."+bound.column+bound.op+"?")
			args = append(args, bound.value)
		}
	}
	if f.EtherAddedFrom > 0 {
		conds = append(conds, "t.added_at>=?")
		args = append(args, f.EtherAddedFrom)
	}
	if f.EtherAddedTo > 0 {
		conds = append(conds, "t.added_at<=?")
		args = append(args, f.EtherAddedTo)
	}
	if len(f.Statuses) > 0 {
		conds = append(conds, "t.status IN ("+placeholders(len(f.Statuses))+")")
		for _, status := range f.Statuses {
			args = append(args, status)
		}
	}
	if f.MinRating > 0 {
		conds = append(conds, "t.rating>=?")
		args = append(args, f.MinRating)
	}
	if f.MaxRating > 0 {
		if f.MaxRatingExclusive {
			conds = append(conds, "t.rating>0 AND t.rating<?")
		} else {
			conds = append(conds, "t.rating>0 AND t.rating<=?")
		}
		args = append(args, f.MaxRating)
	}
	if len(f.ExcludeRatings) > 0 {
		conds = append(conds, "t.rating>0 AND t.rating NOT IN ("+placeholders(len(f.ExcludeRatings))+")")
		for _, r := range f.ExcludeRatings {
			args = append(args, r)
		}
	}
	if f.MaxRuntime > 0 {
		conds = append(conds, "t.runtime_sec>0 AND t.runtime_sec<=?")
		args = append(args, int64(f.MaxRuntime.Seconds()))
	}
	if f.MinRuntime > 0 {
		conds = append(conds, "t.runtime_sec>=?")
		args = append(args, int64(f.MinRuntime.Seconds()))
	}
	if len(f.ExcludeRuntimes) > 0 {
		conds = append(conds, "t.runtime_sec>0 AND t.runtime_sec NOT IN ("+placeholders(len(f.ExcludeRuntimes))+")")
		for _, d := range f.ExcludeRuntimes {
			args = append(args, int64(d.Seconds()))
		}
	}
	if len(f.Languages) > 0 {
		conds = append(conds, "t.language IN ("+placeholders(len(f.Languages))+")")
		for _, l := range f.Languages {
			args = append(args, l)
		}
	}
	if len(f.Countries) > 0 {
		conds = append(conds, countryExistsSQL(len(f.Countries), probeLimit))
		for _, v := range f.Countries {
			args = append(args, v)
		}
	}
	if len(f.ExcludeCountries) > 0 {
		conds = append(conds, "NOT "+countryExistsSQL(len(f.ExcludeCountries), probeLimit))
		for _, v := range f.ExcludeCountries {
			args = append(args, v)
		}
	}
	if len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 {
		conds = append(conds, sqlBlockUncertifiedAdult("t"))
	}
	if len(f.ContentRatings) > 0 {
		sql, vals := sharefilter.RatingsInSQL("LOWER(TRIM(t.content_rating))", "t.content_rating_rank", f.ContentRatings)
		conds = append(conds, sql)
		args = append(args, vals...)
	}
	if len(f.ExcludeContentRatings) > 0 {
		conds = append(conds, "t.content_rating NOT IN ("+placeholders(len(f.ExcludeContentRatings))+")")
		for _, v := range f.ExcludeContentRatings {
			args = append(args, v)
		}
		sql, vals := sharefilter.RatingsOutSQL("LOWER(TRIM(t.content_rating))", "t.content_rating_rank", f.ExcludeContentRatings)
		conds = append(conds, "NOT "+sql)
		args = append(args, vals...)
	}
	if f.MaxContentRating != "" {
		if level := contentrating.EnforceLevelOf(f.MaxContentRating); level != contentrating.Unrated {
			sql, vals := store.RatingRankSQL(store.DialectOf(c.db), "<=", int(level))
			conds = append(conds, sql)
			args = append(args, vals...)
			if f.SaferPlexRating && c.saferRating != nil {
				overlaySQL, overlayArgs := c.saferRating.HideExceeding("t.key", int(level))
				conds = append(conds, overlaySQL)
				args = append(args, overlayArgs...)
			}
		} else {
			conds = append(conds, "0=1")
		}
	}
	if f.MinContentRating != "" {
		if level := contentrating.EnforceLevelOf(f.MinContentRating); level != contentrating.Unrated {
			sql, vals := store.RatingRankSQL(store.DialectOf(c.db), ">=", int(level))
			conds = append(conds, sql)
			args = append(args, vals...)
		} else {
			conds = append(conds, "0=1")
		}
	}
	keySQL := ""
	if c.ownerCollectionLabels {
		keySQL = "CASE WHEN t.show_key<>0 THEN t.show_key ELSE t.key END"
	}
	denied := f
	denied.IncludeCollectionNames = nil
	labelConds, labelArgs := c.collectionLabelConds(denied, "t.collection_name", keySQL, "t.key", "t.show_key")
	conds = append(conds, labelConds...)
	args = append(args, labelArgs...)
	if len(f.IncludeCollectionNames) > 0 {
		// SQLite asks in this order. Few titles carry the label of a share, so
		// that question spares nearly all of them the longer ones.
		allowed := core.Filter{IncludeCollectionNames: f.IncludeCollectionNames}
		labelConds, labelArgs := c.collectionLabelConds(allowed, "t.collection_name", keySQL, "t.key", "t.show_key")
		conds = append(labelConds, conds...)
		args = append(labelArgs, args...)
	}
	if f.Collection > 0 && len(f.Collections) == 0 {
		conds = append(conds, "t.collection_id=?")
		args = append(args, f.Collection)
	}
	if len(f.Collections) > 0 {
		conds = append(conds, "t.collection_id IN ("+placeholders(len(f.Collections))+")")
		for _, id := range f.Collections {
			args = append(args, id)
		}
	}
	if len(f.ExcludeCollections) > 0 {
		conds = append(conds, "t.collection_id NOT IN ("+placeholders(len(f.ExcludeCollections))+")")
		for _, id := range f.ExcludeCollections {
			args = append(args, id)
		}
	}
	if includePerson && f.Person > 0 && len(f.Credits) == 0 {
		if probeMembership {
			conds = append(conds, `EXISTS (SELECT 1 FROM catalog_credits cc WHERE cc.key=t.key AND cc.person_tmdb=? LIMIT 1 OFFSET 0)`)
		} else {
			// IN, not a correlated EXISTS: a person's few titles drive the
			// query by key instead of a walk over every browsable title.
			conds = append(conds, browsePersonSQL)
		}
		args = append(args, f.Person)
	}
	for _, cf := range f.Credits {
		var matches []string
		var creditArgs []any
		if len(cf.People) > 0 {
			matches = append(matches, "person_tmdb IN ("+placeholders(len(cf.People))+")")
			for _, id := range cf.People {
				creditArgs = append(creditArgs, id)
			}
		}
		if len(cf.Names) > 0 {
			// Resolve names through the person-name index, then drive the
			// title lookup from the credit index, never through title scans.
			matches = append(matches, "person_tmdb IN (SELECT person_tmdb FROM catalog_person_names WHERE "+personNameExpression(store.DialectOf(c.db))+" IN ("+placeholders(len(cf.Names))+"))")
			for _, name := range cf.Names {
				creditArgs = append(creditArgs, asciiPersonName(name))
			}
		}
		if len(matches) == 0 {
			continue
		}
		predicate := "(" + strings.Join(matches, " OR ") + ")"
		if cf.Kind != "" {
			if cf.Kind == "composer" {
				predicate += " AND kind='crew' AND role='Composer'"
			} else {
				predicate += " AND kind=?"
				creditArgs = append(creditArgs, cf.Kind)
			}
		}
		op := " IN "
		if cf.Exclude {
			op = " NOT IN "
		}
		conds = append(conds, "t.key"+op+"(SELECT key FROM catalog_credits WHERE "+predicate+")")
		args = append(args, creditArgs...)
	}
	// Positive studio filters name their studios from the vocabulary
	// (studio_names.go) and find the titles from catalog_studios' (studio,
	// key) index, never asking every title for its studios. The count and
	// the seek drive from the studio index; a title-sorted page probes each
	// title it walks instead (studioProbe), so a dense studio does not
	// enumerate its whole matching set per request.
	byStudio := func(names string, nameArgs []any) {
		if probeMembership {
			conds = append(conds, `EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND s.studio IN (`+names+`) LIMIT 1 OFFSET 0)`)
		} else {
			conds = append(conds, studioINListSQL(names))
		}
		args = append(args, nameArgs...)
	}
	switch {
	case resolvedStudios != nil && len(resolvedStudios) == 0:
		conds = append(conds, "1=0")
	case len(resolvedStudios) > 0:
		// Resolve the posting keys once for predicate-only callers such as counts and seeks.
		keys := `SELECT s.key FROM catalog_studios s WHERE s.studio IN (` + placeholders(len(resolvedStudios)) + `)`
		conds = append(conds, c.keySubqueryCondition("t.key", keys))
		args = append(args, resolvedStudios...)
	case len(f.Studios) > 0:
		names, nameArgs, _ := c.positiveStudioNames(f)
		byStudio(names, nameArgs)
	case f.Studio != "" && len(f.StudioFilters) == 0:
		byStudio(`SELECT ?`, []any{f.Studio})
	}
	for _, sf := range f.StudioFilters {
		val := strings.ToLower(sf.Value)
		switch sf.Op {
		case "==":
			pred, fArgs := store.FoldShadowEqSQL(d, "n.studio", "n.studio_fold", val)
			byStudio(`SELECT n.studio FROM catalog_studio_names n WHERE n.titles>0 AND `+pred, fArgs)
		case "!==":
			pred, fArgs := store.FoldShadowEqSQL(d, "s.studio", "s.studio_fold", val)
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND `+pred+probeLimit+`)`)
			args = append(args, fArgs...)
		case "!=":
			pat := "%" + escapeLike(val) + "%"
			pred, fArgs := store.FoldShadowLikeSQL(d, "s.studio", "s.studio_fold", pat)
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND `+pred+probeLimit+`)`)
			args = append(args, fArgs...)
		case "<=":
			byStudio(c.studioNamesLike(escapeLike(val)+"%", val))
		case ">=":
			byStudio(c.studioNamesLike("%"+escapeLike(val), val))
		default: // "="
			byStudio(c.studioNamesLike("%"+escapeLike(val)+"%", val))
		}
	}
	if cond, condArgs := sortNameRangeOf(f).sql("t.sort_title"); cond != "" {
		conds = append(conds, cond)
		args = append(args, condArgs...)
	}
	if f.Query != "" {
		match, matchArgs, isID := c.titleIDMatch("t.", f.Query)
		if !isID {
			match, matchArgs = c.titleMatch("t.", f.Query)
		}
		conds = append(conds, match)
		args = append(args, matchArgs...)
	}
	for _, tf := range f.TitleFilters {
		val := strings.ToLower(tf.Value)
		switch tf.Op {
		case "==":
			pred, fArgs := store.FoldShadowEqSQL(d, "t.title", "t.title_fold", val)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		case "!==":
			pred, fArgs := store.FoldShadowEqSQL(d, "t.title", "t.title_fold", val)
			conds = append(conds, `NOT (`+pred+`)`)
			args = append(args, fArgs...)
		case "!=":
			pat := "%" + escapeLike(val) + "%"
			pred, fArgs := store.FoldShadowLikeSQL(d, "t.title", "t.title_fold", pat)
			conds = append(conds, `NOT (`+pred+`)`)
			args = append(args, fArgs...)
		case "<=":
			pat := escapeLike(val) + "%"
			pred, fArgs := store.FoldShadowLikeSQL(d, "t.title", "t.title_fold", pat)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		case ">=":
			pat := "%" + escapeLike(val)
			pred, fArgs := store.FoldShadowLikeSQL(d, "t.title", "t.title_fold", pat)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		default: // "="
			match, matchArgs := c.titleMatch("t.", tf.Value)
			conds = append(conds, match)
			args = append(args, matchArgs...)
		}
	}
	for _, rf := range f.ReleasedFilters {
		const day = 86400
		switch rf.Op {
		case "<<":
			conds = append(conds, "t.released_ts<?")
			args = append(args, rf.Unix)
		case "<=":
			end := rf.Unix
			if rf.SpanDay {
				end += day - 1
			}
			conds = append(conds, "t.released_ts<=?")
			args = append(args, end)
		case ">>":
			conds = append(conds, "t.released_ts>?")
			args = append(args, rf.Unix)
		case ">=":
			conds = append(conds, "t.released_ts>=?")
			args = append(args, rf.Unix)
		case "!=", "!==":
			if rf.SpanDay {
				conds = append(conds, "(t.released_ts<? OR t.released_ts>=?)")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, "t.released_ts<>?")
				args = append(args, rf.Unix)
			}
		default: // "=", "=="
			if rf.SpanDay {
				conds = append(conds, "t.released_ts>=? AND t.released_ts<?")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, "t.released_ts=?")
				args = append(args, rf.Unix)
			}
		}
	}
	if !owned && !membershipOnly && !f.SearchVisibility && f.RuleVisibility == "" {
		// The unary plus keeps "released by now" (nearly every title) from
		// steering the plan: without planner statistics SQLite took it as a
		// selective range on the release index and sorted the
		// whole type for every sorted page instead of walking its sort index.
		if cfg.ShowUpcomingMovies {
			conds = append(conds, c.orPlaybackPin(ctx, "t", "t.release_known=1 AND (t.type='movie' OR +t.released_ts<=?)"))
		} else {
			conds = append(conds, c.orPlaybackPin(ctx, "t", "t.release_known=1 AND +t.released_ts<=?"))
		}
		args = append(args, nowTS)
	}
	if f.Group != nil {
		clause, values, err := c.compileBrowseGroup(ctx, f.Group, "t", 0, f.Type)
		if err != nil {
			return nil, nil, err
		}
		conds = append(conds, "("+clause+")")
		args = append(args, values...)
	}
	return conds, args, nil
}

func (c *Catalog) browseViewerRules(ctx context.Context, f core.Filter) ([]string, []any) {
	return c.browseViewerRulesMode(ctx, f, false)
}

func (c *Catalog) browseViewerRulesMode(ctx context.Context, f core.Filter, probe bool) ([]string, []any) {
	policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, f.SearchVisibility)
	if policy == nil {
		return nil, nil
	}
	if probe {
		policy = policy.ForProbe()
	}
	clause, args := c.policySQLShownMode(f, policy, probe)
	conds := []string{clause}
	// Strict viewers cannot see rows whose missing facts make a rule undecidable.
	if !policy.Passive() && c.strictViewer(f.CatalogViewerID, f.MaxContentRating != "" || f.SearchRestricted) {
		if unknown := policy.SQLUndecidable(); unknown != "0=1" {
			known := "NOT (t.detail=0 AND " + unknown + ")"
			if included := c.ownerIncludeSQL(f.CatalogViewerID); included != "" {
				known = "(" + known + " OR " + included + ")"
			}
			conds = append(conds, known)
		}
	}
	return conds, args
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// staleCountMin is the total from which Browse serves a stale count while it
// recounts; a smaller count is cheap enough to take on the request.
const staleCountMin = 10000

// recountEvery spaces the background recounts of one stale total or facet.
var recountEvery = 30 * time.Second

// countBrowse counts a browse filter's matches and caches the total. Library
// listings are answered from the maintained tally (browse_tally.go); other
// filters count their matches.
// cheapCountableFilter reports whether counting f directly via SELECT COUNT(*)
// is bounded by an indexed small membership set rather than scaling with the
// full catalogue.
func cheapCountableFilter(f core.Filter) bool {
	return ownedLibrarySource(f) || f.IncludeKeys != nil || f.CollectionMembers != 0 || f.Collection > 0 || f.Person > 0 || (f.Group != nil && watchedOnly(*f.Group))
}

const manualLibraryPredicate = "(t.manual_type='' OR t.manual_library=?)"

func (c *Catalog) countBrowseCheap(ctx context.Context, f core.Filter, ckey, where string, args []any, cacheable, tallyOnly bool) (int, bool, error) {
	if f.IncludeKeys != nil && len(f.IncludeKeys) == 0 {
		return 0, true, nil
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	total, ok, err := c.tallyTotal(ctx, f, where, args)
	if err != nil {
		return 0, false, err
	}
	if !ok && tallyOnly {
		return 0, false, nil
	}
	if !ok && localLibrarySource(f) != "" {
		// A local library can contain any number of files. Reuse the console's
		// background count for a filter with no maintained tally.
		if !cacheable {
			return 0, false, nil
		}
		total, pending, err := c.ConsoleCount(ctx, f)
		return total, !pending, err
	}
	if !ok && core.ClientCatalogueCount(ctx) {
		const matchLimit = 1025
		if n := len(f.Countries); n > 0 && store.DialectOf(c.db) == store.Postgres {
			// Keep the country lookup correlated so the capped count can probe
			// the covering index by country and title key as it walks titles.
			where = strings.Replace(where, countryExistsSQL(n, ""), countryExistsSQL(n, " LIMIT 1 OFFSET 0"), 1)
		}
		// The browse count index covers ordinary movie rows except for the
		// manual override columns. Probe the sparse manual index by key so
		// only actual overrides need a random read of a wide title row.
		if f.Type == core.TypeMovie && f.ManualLibraryID != 0 {
			if hint := c.indexedBy("catalog_manual_titles"); hint != "" {
				where = strings.Replace(where, manualLibraryPredicate,
					`NOT EXISTS (SELECT 1 FROM catalog_titles mt`+hint+`WHERE mt.key=t.key AND mt.manual_type<>'' AND mt.manual_library<>?)`, 1)
			}
		}
		query := `SELECT COUNT(*) FROM (SELECT 1 FROM catalog_titles t` +
			c.browseIndexHint(f) + ` WHERE ` + where + ` LIMIT ?) matches`
		err := store.ScanRead(ctx, c.metadataReader(ctx), query, append(args[:len(args):len(args)], matchLimit), &total)
		return total, total < matchLimit, err
	}
	if !ok {
		if !ownedLibrarySource(f) && f.FirstCharacter != "" && (f.Type == core.TypeMovie || f.Type == core.TypeShow) {
			// A rule-group letter count may not have a maintained tally.
			// Prove the indexed title range is small before counting its
			// matches. Large ranges remain inexact.
			rangeSQL, rangeArgs := sortNameRangeOf(f).sql("t.sort_title")
			if rangeSQL != "" {
				const maxLetterCandidates = 2048
				var candidates int
				query := `WITH candidates AS MATERIALIZED (
					SELECT t.key FROM catalog_titles t WHERE ` + rangeSQL + `
					ORDER BY t.sort_title LIMIT ?
				)
				SELECT COUNT(*), COUNT(CASE WHEN ` + where + ` THEN 1 END)
				FROM candidates k JOIN catalog_titles t ON t.key=k.key`
				bind := append(append(rangeArgs, maxLetterCandidates+1), args...)
				err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), query, bind, &candidates, &total)
				if err != nil || candidates > maxLetterCandidates {
					return 0, false, err
				}
				ok = true
			}
		}

		if !ok && !cheapCountableFilter(f) {
			return 0, false, nil
		}
		if !ok {
			if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM catalog_titles t`+c.browseIndexHint(f)+` WHERE `+where, args, &total); err != nil {
				return 0, false, err
			}
		}
	}
	if cacheable {
		c.cacheMu.Lock()
		if len(c.countCache) >= 1024 {
			c.countCache = map[string]cachedCount{}
		}
		c.countCache[ckey] = cachedCount{total: total, gen: gen, minute: minBucket, counted: time.Now()}
		c.cacheMu.Unlock()
	}
	return total, true, nil
}

type browseCountRead struct {
	key    string
	gen    uint64
	minute int64
}

func (c *Catalog) countBrowse(ctx context.Context, f core.Filter, ckey, where string, args []any) (int, error) {
	read := browseCountRead{ckey, c.writeGen.Load(), c.minuteBucket()}
	count := func(ctx context.Context) (int, error) {
		c.cacheMu.RLock()
		entry, ok := c.countCache[ckey]
		c.cacheMu.RUnlock()
		if ok && entry.gen == read.gen && entry.minute == read.minute {
			return entry.total, nil
		}
		return c.readBrowseCount(ctx, f, read, where, args)
	}
	if store.BulkCatalogueRead(ctx) {
		return c.bulkCountReads.Do(ctx, read, count)
	}
	if core.PublishedAvailability(ctx) || store.CatalogueRead(ctx) {
		return count(ctx)
	}
	return c.countReads.Do(ctx, read, count)
}

// countTitles counts the titles of f, whose conditions are where.
func (c *Catalog) countTitles(ctx context.Context, db *sql.DB, f core.Filter, where string, args []any) (total int, err error) {
	if scope, ok, err := c.postgresLabelledMovies(ctx, f); err != nil {
		return 0, err
	} else if ok {
		return scope.count(ctx, db)
	}
	err = store.ScanRead(ctx, db, `SELECT COUNT(*) FROM catalog_titles t`+c.countIndexHint(f, where)+` WHERE `+forManyTitles(where), args, &total)
	return total, err
}

func (c *Catalog) readBrowseCount(ctx context.Context, f core.Filter, read browseCountRead, where string, args []any) (int, error) {
	total, ok, err := c.tallyTotal(ctx, f, where, args)
	if err != nil {
		return 0, err
	}
	if !ok {
		if total, err = c.countTitles(ctx, c.metadataReader(ctx), f, where, args); err != nil {
			return 0, err
		}
	}
	// Stamped with the generation it started at, so a write during the
	// count makes the next read recount; storing it even then keeps a busy
	// catalogue's stale total moving.
	c.cacheMu.Lock()
	if len(c.countCache) >= 1024 {
		c.countCache = map[string]cachedCount{}
	}
	c.countCache[read.key] = cachedCount{total: total, gen: read.gen, minute: read.minute, counted: time.Now()}
	c.cacheMu.Unlock()
	return total, nil
}

// MatchTitleKeys intersects an explicit title set with indexed browse filters.
func (c *Catalog) MatchTitleKeys(ctx context.Context, f core.Filter) (map[core.RatingKey]bool, error) {
	return c.matchTitleKeys(ctx, c.sqliteCatalogueReader(ctx), c.viewerPaging(ctx, f))
}

// matchTitleKeys takes a filter that names the viewer (viewerPaging, viewerScope).
func (c *Catalog) matchTitleKeys(ctx context.Context, db *sql.DB, f core.Filter) (map[core.RatingKey]bool, error) {
	matched := make(map[core.RatingKey]bool)
	if len(f.IncludeKeys) == 0 {
		return matched, nil
	}
	query := "SELECT t.key FROM catalog_titles t WHERE "
	var where string
	var args []any
	var err error
	switch {
	case localLibrarySource(f) != "" && f.Type == core.TypeEpisode:
		query = "SELECT e.key FROM catalog_titles e JOIN catalog_titles t ON t.key=e.show_key WHERE "
		where, args, err = c.storedEpisodesWhere(ctx, f)
	case localLibrarySource(f) != "" && f.Type == core.TypeSeason:
		query = "SELECT s.key FROM catalog_titles s WHERE "
		where, args, err = c.storedSeasonsWhere(ctx, f, true)
	default:
		if store.DialectOf(c.db) == store.SQLite {
			// This path always has an explicit key set. In particular,
			// SQLite can misestimate the size of a JSON-bound key list and
			// read a type or library range before checking membership.
			query = "SELECT t.key FROM catalog_titles t NOT INDEXED WHERE "
		}
		where, args, err = c.browseWhere(ctx, f)
	}
	if err != nil {
		return nil, err
	}
	rows, err := store.QueryRead(ctx, db, query+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		matched[key] = true
	}
	return matched, rows.Err()
}

// Facet returns value counts over the browsable set.
func (c *Catalog) Facet(ctx context.Context, t core.MediaType, facet string) ([]core.FacetValue, error) {
	return c.FacetFilter(ctx, core.Filter{Type: t}, facet)
}

// FacetFilter returns value counts over the browsable set matching f.
func (c *Catalog) FacetFilter(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f = c.viewerPaging(ctx, f)
	if facet == "firstCharacter" {
		c.requestSortTitleRepair()
		f.FirstCharacter = ""
	}
	if core.TallyOnlyFacetReads(ctx) {
		if facet != "firstCharacter" {
			return []core.FacetValue{}, nil
		}
		values, _, err := c.jumpTally(ctx, f)
		return values, err
	}
	if (facet == "genre" || facet == "studioAll") && !core.IndexedFacetReads(ctx) && c.cacheableLabelledFacet(f) {
		return c.labelledFacet(ctx, f, facet)
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	fkey := c.facetCacheKey(f, facet)
	// Viewer state can change independently of the catalogue generation.
	cacheable := !filterHasViewerState(f) && !c.hasLiveCollectionLabels(f)
	var ent cachedFacet
	var cached bool
	if cacheable {
		c.cacheMu.RLock()
		ent, cached = c.facetCache[fkey]
		c.cacheMu.RUnlock()
	}
	if cached && ent.gen == gen && ent.minute == minBucket {
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	if core.IndexedFacetReads(ctx) {
		base, args, err := c.browseWhere(ctx, f)
		if err != nil {
			return nil, err
		}
		if values, ok, err := c.facetFromTally(ctx, f, facet, base, args); err != nil || ok {
			return values, err
		}
		if cacheable {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
		}
		return []core.FacetValue{}, nil
	}
	if cached && facet == "firstCharacter" && time.Since(ent.counted) < jumpBarRecountEvery {
		// The jump bar's counts must match the listing, so they are not
		// served stale while a recount runs; but a catalogue writing
		// continuously would recount them on every read.
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	if cacheable && !cached && facet != "firstCharacter" {
		// Availability generations and session keep-keys move with the
		// catalogue's evidence, and each new value was a new key that
		// counted the whole browse set on the request. The same filter's
		// counts under the previous generation stand in while it recounts.
		c.cacheMu.RLock()
		ent, cached = c.facetCache[facetFamilyKey(f, facet)+c.consoleGateKey(f)]
		c.cacheMu.RUnlock()
		if cached {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
			return append([]core.FacetValue(nil), ent.vals...), nil
		}
	}
	if cached && facet != "firstCharacter" {
		// Library-wide counts walk every title. Serve the last counts and
		// recount behind the read, at most once per recountEvery.
		if time.Since(ent.counted) >= recountEvery {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
		}
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	if store.CatalogueRead(ctx) {
		vals, err := c.countFacet(ctx, f, facet)
		return slices.Clone(vals), err
	}
	vals, err := c.facetReads.Do(ctx, browseCountRead{fkey, gen, minBucket}, func(ctx context.Context) ([]core.FacetValue, error) {
		return c.countFacet(ctx, f, facet)
	})
	return slices.Clone(vals), err
}

// storedChildJumpSQL uses the same SQL membership as stored child browse.
func (c *Catalog) storedChildJumpSQL(ctx context.Context, f core.Filter) (string, []any, error) {
	alias := "e"
	var where string
	var args []any
	var err error
	if f.Type == core.TypeSeason {
		alias = "s"
		where, args, err = c.storedSeasonsWhere(ctx, f, false)
	} else {
		where, args, err = c.storedEpisodesProbeWhere(ctx, f)
	}
	if err != nil {
		return "", nil, err
	}
	from := " FROM catalog_titles " + alias
	if f.Type == core.TypeSeason {
		from += " JOIN catalog_titles t ON t.key=s.show_key"
	}
	return "SELECT " + c.firstCharacterBucket(alias) + ",COUNT(*)" + from + " WHERE " + where + " GROUP BY 1 ORDER BY 1", args, nil
}

func (c *Catalog) firstCharacterBucket(alias string) string {
	bucket := jumpBucketSQL(alias + ".")
	if store.DialectOf(c.db) == store.Postgres {
		bucket = "(" + bucket + `) COLLATE "C"`
	}
	return bucket
}

func (c *Catalog) facetCacheKey(f core.Filter, facet string) string {
	return browseFilterKey(f) + "|" + facet + c.consoleGateKey(f)
}

// facetFamilyKey is a facet's cache key without the fields that move with
// availability evidence rather than with the filter: hidden-set
// generations and the viewer's playing titles.
func facetFamilyKey(f core.Filter, facet string) string {
	clearGateFields(&f)
	f.HiddenMovieSeq, f.HiddenShowSeq, f.HiddenEpisodeSeq = 0, 0, 0
	f.AvailabilityKeepKeys = nil
	return "family|" + browseFilterKey(f) + "|" + facet
}

// jumpBarRecountEvery is the most a jump bar's counts lag the catalogue.
const jumpBarRecountEvery = 2 * time.Second

// facetCountSQL counts a facet's values directly over the titles base
// admits.
func (c *Catalog) facetCountSQL(facet, base string) (string, error) {
	return c.facetCountFrom(facet, " FROM catalog_titles t", base, func(table, alias string) string {
		return " FROM " + table + " " + alias + " JOIN catalog_titles t ON t.key=" + alias + ".key"
	})
}

// facetCountFrom counts over the titles of from. with adds the table that
// holds a facet's values, by title key.
func (c *Catalog) facetCountFrom(facet, from, base string, with func(table, alias string) string) (string, error) {
	base = forManyTitles(base)
	var q string
	switch facet {
	case "tag":
		q = `SELECT g.tag, COUNT(*)` + with("catalog_owner_tags", "g") + ` WHERE ` + base + ` GROUP BY g.tag ORDER BY COUNT(*) DESC,g.tag ASC LIMIT 200`
	case "language":
		q = `SELECT t.language,COUNT(*)` + from + ` WHERE ` + base + ` AND t.language<>'' GROUP BY t.language ORDER BY COUNT(*) DESC,t.language ASC LIMIT 200`
	case "genre":
		q = `SELECT g.genre, COUNT(*)` + with("catalog_genres", "g") + ` WHERE ` + base + ` AND g.genre<>'' GROUP BY g.genre ORDER BY COUNT(*) DESC, g.genre ASC`
	case "studio":
		q = `SELECT s.studio, COUNT(*)` + with("catalog_studios", "s") + ` WHERE ` + base + ` AND s.studio<>'' GROUP BY s.studio ORDER BY COUNT(*) DESC, s.studio ASC LIMIT 200`
	case "country":
		q = `SELECT co.country, COUNT(*)` + with("catalog_countries", "co") + ` WHERE ` + base + ` AND co.country<>'' GROUP BY co.country ORDER BY COUNT(*) DESC, co.country ASC LIMIT 200`
	case "studioAll":
		// Every studio, for clients that list and resolve them all.
		q = `SELECT s.studio, COUNT(*)` + with("catalog_studios", "s") + ` WHERE ` + base + ` AND s.studio<>'' GROUP BY s.studio ORDER BY s.studio ASC`
	case "countryAll":
		q = `SELECT co.country, COUNT(*)` + with("catalog_countries", "co") + ` WHERE ` + base + ` AND co.country<>'' GROUP BY co.country ORDER BY co.country ASC`
	case "year":
		q = `SELECT CAST(t.year AS TEXT), COUNT(*)` + from + ` WHERE ` + base + ` AND t.year>0 GROUP BY t.year ORDER BY t.year DESC`
	case "decade":
		q = `SELECT CAST((t.year/10)*10 AS TEXT), COUNT(*)` + from + ` WHERE ` + base + ` AND t.year>0 GROUP BY (t.year/10)*10 ORDER BY (t.year/10)*10 DESC`
	case "keyword":
		q = `SELECT k.keyword, COUNT(*)` + with("catalog_keywords", "k") + ` WHERE ` + base + ` GROUP BY k.keyword ORDER BY COUNT(*) DESC, k.keyword ASC LIMIT 200`
	case "contentRating":
		q = `SELECT t.content_rating, COUNT(*)` + from + ` WHERE ` + base + ` AND t.content_rating<>'' GROUP BY t.content_rating ORDER BY MIN(t.content_rating_rank) ASC, t.content_rating ASC`
	case "contentRatingLevel":
		// Titles per contentrating.Level ("0" is unrated), mildest first.
		q = `SELECT CAST(t.content_rating_rank AS TEXT), COUNT(*)` + from + ` WHERE ` + base + ` GROUP BY t.content_rating_rank ORDER BY t.content_rating_rank ASC`
	case "firstCharacter":
		q = `SELECT ` + c.firstCharacterBucket("t") + `, COUNT(*)` + from + ` WHERE ` + base + ` GROUP BY 1 ORDER BY 1 ASC`
	default:
		return "", fmt.Errorf("catalog: unknown facet %q", facet)
	}
	return q, nil
}

// countFacet computes a facet's value counts over the browsable set and
// caches counts for catalogue-only filters.
func (c *Catalog) countFacet(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	if facet == "firstCharacter" {
		f.FirstCharacter = ""
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	fkey := c.facetCacheKey(f, facet)
	var q string
	var args []any
	var tallied []core.FacetValue
	if facet == "firstCharacter" && (f.Type == core.TypeSeason || f.Type == core.TypeEpisode) {
		var err error
		q, args, err = c.storedChildJumpSQL(ctx, f)
		if err != nil {
			return nil, err
		}
	} else {
		base, values, err := c.browseWhere(ctx, f)
		if err != nil {
			return nil, err
		}
		args = values
		// Use maintained bucket counts when the selection is tallied.
		if values, ok, err := c.facetFromTally(ctx, f, facet, base, args); err != nil {
			return nil, err
		} else if ok {
			tallied = values
		}
		scope, labelled, err := c.labelledFacetScope(ctx, f)
		if err != nil {
			return nil, err
		}
		if labelled {
			args = scope.args
			q, err = c.facetCountFrom(facet, scope.from, strings.TrimPrefix(scope.where, " WHERE "), func(table, alias string) string {
				if store.DialectOf(c.db) == store.Postgres {
					return scope.from + " CROSS JOIN LATERAL (SELECT * FROM " + table + " WHERE key=t.key OFFSET 0) " + alias
				}
				return scope.from + " CROSS JOIN " + table + " " + alias + " ON " + alias + ".key=t.key"
			})
			q = scope.with + " " + q
		} else {
			q, err = c.facetCountSQL(facet, base)
		}
		if err != nil {
			return nil, err
		}
	}
	var out []core.FacetValue
	next := func() (core.FacetValue, bool, error) {
		if len(tallied) == 0 {
			return core.FacetValue{}, false, nil
		}
		v := tallied[0]
		tallied = tallied[1:]
		return v, true, nil
	}
	if tallied == nil {
		rows, err := readSQLiteMovieLabels(q, func(q string) (*store.ReadRows, error) {
			return store.QueryRead(ctx, c.metadataReader(ctx), q, args...)
		})
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		next = func() (core.FacetValue, bool, error) {
			var v core.FacetValue
			if !rows.Next() {
				return v, false, rows.Err()
			}
			err := rows.Scan(&v.Key, &v.Count)
			return v, err == nil, err
		}
	}
	for {
		v, ok, err := next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		v.Title = v.Key
		switch {
		case facet == "decade":
			v.Title = v.Key + "s"
		case facet == "firstCharacter" && v.Key == "~":
			v.Title = "#"
		}
		out = append(out, v)
	}
	if out == nil {
		out = []core.FacetValue{}
	}
	if filterHasViewerState(f) || c.hasLiveCollectionLabels(f) {
		return out, nil
	}
	// Stamped with the generation it started at, as countBrowse does: a
	// write during the count makes the next read recount, and storing it
	// even then keeps a busy catalogue from counting on every read.
	c.cacheMu.Lock()
	if len(c.facetCache) >= 512 {
		c.facetCache = map[string]cachedFacet{}
	}
	entry := cachedFacet{vals: append([]core.FacetValue(nil), out...), gen: gen, minute: minBucket, counted: time.Now()}
	c.facetCache[fkey] = entry
	if family := facetFamilyKey(f, facet) + c.consoleGateKey(f); family != fkey {
		c.facetCache[family] = entry
	}
	c.cacheMu.Unlock()
	return out, nil
}

// mergedPageMax is the deepest page end mergedTypeKeys reads: each type
// reads offset+limit rows.
const mergedPageMax = 1000

type sortedKey struct {
	key core.RatingKey
	val any
}

// mergedTypeKeys returns the keys of a movies-and-series page in the sorted
// query's order (browseOrder, then key), from one indexed page per type.
// The sort column is numeric: text would merge by the database's collation.
func (c *Catalog) mergedTypeKeys(ctx context.Context, where string, args []any, q core.BrowseQuery, offset, limit int) ([]core.RatingKey, error) {
	if q.Sort == core.SortReleased {
		return c.releasePageKeys(ctx, q, "t", where, args, nil, offset, limit)
	}
	if keys, ok, err := c.rankMergedKeys(ctx, where, args, q, offset, limit); ok || err != nil {
		return keys, err
	}
	order := browseOrder(q)
	col := sortColumn("t", q.Sort)
	desc := q.Desc || q.Sort == ""
	var all []sortedKey
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		hint := c.browseIndexHint(q.Filter)
		if q.Filter.LocalOnly && q.Sort == core.SortPopularity && len(q.SecondarySorts) == 0 && store.DialectOf(c.db) != store.Postgres && !consoleHasSparseCandidates(q.Filter) {
			hint = c.indexedBy("catalog_titles_console_pop_page")
		}
		rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT t.key, `+col+` FROM catalog_titles t`+hint+` WHERE `+where+` AND t.type=? ORDER BY `+order+", t.key ASC"+` LIMIT ?`, append(append([]any{}, args...), string(typ), offset+limit)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var val any
			if err := rows.Scan(&key, &val); err != nil {
				rows.Close()
				return nil, err
			}
			all = append(all, sortedKey{key: core.RatingKey(key), val: val})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(all, func(a, b sortedKey) int {
		if c := compareBrowseValue(a.val, b.val, core.SortSpec{Sort: q.Sort, Desc: desc}); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	if offset >= len(all) {
		return nil, nil
	}
	out := make([]core.RatingKey, 0, limit)
	for _, a := range all[offset:min(offset+limit, len(all))] {
		out = append(out, a.key)
	}
	return out, nil
}

func compareBrowseValue(a, b any, spec core.SortSpec) int {
	if spec.Sort == core.SortReleased {
		av, _ := a.(int64)
		bv, _ := b.(int64)
		return core.CompareReleaseDates(av, bv, spec.Desc)
	}
	if spec.Desc {
		return compareSQL(b, a)
	}
	return compareSQL(a, b)
}

// compareSQL orders two values of one numeric column as the database does:
// by value, NULL first; text, which does not occur, bytewise.
func compareSQL(a, b any) int {
	num := func(v any) (float64, bool) {
		switch x := v.(type) {
		case int64:
			return float64(x), true
		case float64:
			return x, true
		}
		return 0, false
	}
	if x, ok := num(a); ok {
		if y, ok := num(b); ok {
			return cmp.Compare(x, y)
		}
	}
	text := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case []byte:
			return string(x)
		}
		return ""
	}
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return strings.Compare(text(a), text(b))
}

// titlesInKeyOrder reads the titles of keys, in that order.
func (c *Catalog) titlesInKeyOrder(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	return c.titlesInKeyOrderMode(ctx, keys, true)
}

func (c *Catalog) titlesInKeyOrderMode(ctx context.Context, keys []core.RatingKey, sqlGated bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	at := make(map[core.RatingKey]int, len(keys))
	for i, k := range keys {
		args[i] = k
		at[k] = i
	}
	titles, err := c.queryTitlesMode(ctx, sqlGated, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE t.key IN (`+placeholders(len(keys))+`)`, args...)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(titles, func(a, b core.Title) int { return at[a.Key] - at[b.Key] })
	return titles, nil
}

// rankPageQuery is a popularity-ordered page of one type read off the rank
// (rank.go): a walk of a catalog_rank index, the title rows joined by key,
// then only the page's rows read in full. The order is rk then key, most
// popular first, deterministic for paging. Filters that make a rank walk
// long (people, keywords, collections and the other sparse console
// candidates) keep the filter-driven plan.
func (c *Catalog) rankPageQuery(ctx context.Context, q core.BrowseQuery, pageWhere string) (string, bool) {
	if q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow {
		return "", false
	}
	keys, dir, ok := c.rankKeysQuery(ctx, q, pageWhere, q.Filter.Type)
	if !ok {
		return "", false
	}
	return `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (` + keys + `) p ON t.key=p.page_key ORDER BY p.page_rk ` + dir + `, p.page_key ASC`, true
}

// rankKeysQuery selects (page_key, page_rk) of typ's titles matching where,
// in popularity order, with LIMIT ? OFFSET ? placeholders after where's
// arguments. dir is the rk direction.
func (c *Catalog) rankKeysQuery(ctx context.Context, q core.BrowseQuery, where string, typ core.MediaType) (string, string, bool) {
	if !c.canRankPage(q, typ) {
		return "", "", false
	}
	// Upcoming movies are listed without being browsable: walk every movie
	// of the type in rank order (the non-browsable ones of a library are
	// the few titles viewers touched below the bar).
	upcoming := c.config().ShowUpcomingMovies && q.Filter.RuleVisibility == ""
	// The walk is in rank order: a genre is a probe of each title passed.
	where = c.genreProbe(where, q.Filter)
	dir := "ASC" // rk is the negated popularity: ascending is most popular first
	if q.Sort == core.SortPopularity && !q.Desc {
		dir = "DESC"
	}
	// A page after a known title seeks on (rk, key) instead of skipping:
	// deep pages cost what the first one does.
	if q.AfterKey > 0 {
		var rk float64
		if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), rankByKey, []any{int64(q.AfterKey)}, &rk); err != nil {
			return "", "", false
		}
		op := ">"
		if dir == "DESC" {
			op = "<"
		}
		v := strconv.FormatFloat(rk, 'g', -1, 64)
		where = "(t.rk" + op + v + " OR (t.rk=" + v + " AND t.key>" + strconv.FormatInt(int64(q.AfterKey), 10) + ")) AND " + where
		if !rankOnly(where) {
			return "", "", false
		}
	}
	// Ties keep the catalogue's key order either way, as browseOrder's.
	// When every column the filter reads is a rank column, the filter runs
	// on the rank alone (no title row is read until the page's own).
	if rankOnly(where) && !upcoming {
		return `SELECT t.key AS page_key, CAST(t.rk AS DOUBLE PRECISION) AS page_rk FROM catalog_rank t WHERE t.type='` + string(typ) + `' AND ` + where +
			` ORDER BY t.rk ` + dir + `, t.key ASC LIMIT ? OFFSET ?`, dir, true
	}
	driver := " AND r.browsable=1"
	if upcoming || localLibrarySource(q.Filter) != "" {
		driver = ""
	}
	return `SELECT r.key AS page_key, CAST(r.rk AS DOUBLE PRECISION) AS page_rk FROM catalog_rank r` + c.orderedJoin() + `catalog_titles t ON t.key=r.key WHERE r.type='` + string(typ) + `'` + driver + ` AND r.adult=0 AND ` + where +
		` ORDER BY r.rk ` + dir + `, r.key ASC LIMIT ? OFFSET ?`, dir, true
}

func (c *Catalog) canRankPage(q core.BrowseQuery, typ core.MediaType) bool {
	return c.rankReady.Load() && !q.SortLastViewed && len(q.SecondarySorts) == 0 &&
		(q.Sort == core.SortPopularity || q.Sort == "") && (typ == core.TypeMovie || typ == core.TypeShow) &&
		!consoleHasSparseCandidates(q.Filter)
}

// rankMergedKeys is a movies-and-series popularity page from each type's
// rank walk, merged on rk then key.
func (c *Catalog) rankMergedKeys(ctx context.Context, where string, args []any, q core.BrowseQuery, offset, limit int) ([]core.RatingKey, bool, error) {
	var all []sortedKey
	desc := false
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		sqlQ, dir, ok := c.rankKeysQuery(ctx, q, where, typ)
		if !ok {
			return nil, false, nil
		}
		desc = dir == "DESC"
		rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), sqlQ, append(append([]any{}, args...), offset+limit, 0)...)
		if err != nil {
			return nil, true, err
		}
		for rows.Next() {
			var key int64
			var rk float64
			if err := rows.Scan(&key, &rk); err != nil {
				rows.Close()
				return nil, true, err
			}
			all = append(all, sortedKey{key: core.RatingKey(key), val: rk})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, true, err
		}
	}
	slices.SortStableFunc(all, func(a, b sortedKey) int {
		if c := compareSQL(a.val, b.val); c != 0 {
			if desc {
				return -c
			}
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	if offset >= len(all) {
		return nil, true, nil
	}
	out := make([]core.RatingKey, 0, limit)
	for _, a := range all[offset:min(offset+limit, len(all))] {
		out = append(out, a.key)
	}
	return out, true, nil
}

var rankRefs = regexp.MustCompile(`\bt\.([a-z_]+)`)

// rankOnly reports whether where reads only columns the rank carries.
func rankOnly(where string) bool {
	for _, m := range rankRefs.FindAllStringSubmatch(where, -1) {
		switch m[1] {
		case "key", "type", "browsable", "adult", "release_known", "released_ts", "year", "language", "runtime_sec", "status", "rk":
		default:
			return false
		}
	}
	return true
}
