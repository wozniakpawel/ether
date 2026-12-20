package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const postgresSearchRootGuard = "t.adult=0 AND CAST(t.key AS NUMERIC)>0"

// searchRootAdmission compiles the ordinary catalogue predicates against a
// key-driven relation of search hits. A root can match any granted library.
// Grouping clauses by t.type in a CASE expression ensures each candidate only
// evaluates its own media type's subqueries rather than a cross-type OR.
func (c *Catalog) searchRootAdmission(ctx context.Context, filters []core.Filter, rankedKey string) (string, []any, error) {
	if len(filters) == 0 {
		return "1=0", nil, nil
	}
	cfg, now := c.config(), c.now().Unix()
	type typeBucket struct {
		typ     core.MediaType
		clauses []string
		args    []any
	}
	order := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	buckets := make([]typeBucket, len(order))
	for i, typ := range order {
		buckets[i].typ = typ
	}
	bucketIndex := func(typ core.MediaType) int {
		for i, candidate := range order {
			if candidate == typ {
				return i
			}
		}
		return -1
	}
	var fallbackClauses []string
	var fallbackArgs []any

	addFilter := func(requested core.Filter) error {
		f := c.viewerPaging(ctx, requested)
		f.SearchVisibility = true
		f.SearchRestricted = core.CatalogViewerRestricted(ctx)
		switch f.Type {
		case core.TypeEpisode, core.TypeSeason:
			condition, values, err := c.searchChildAdmission(ctx, f, rankedKey)
			if err != nil {
				return err
			}
			idx := bucketIndex(f.Type)
			buckets[idx].clauses = append(buckets[idx].clauses, condition)
			buckets[idx].args = append(buckets[idx].args, values...)
			return nil
		}
		// Search credit-name conditions use the displayed credit. Browse's
		// person-wide name index can admit credits under other names.
		credits := f.Credits
		if len(credits) > 0 {
			f.Credits = nil
			f.Person = 0
		}
		where, values, err := c.browseWhereForCandidates(ctx, f, false, browseAllTiers, cfg, now, false, true)
		if err != nil {
			return err
		}
		conds := []string{where}
		for _, credit := range credits {
			predicate, bind := c.searchCreditFilter(credit)
			if predicate != "" {
				conds = append(conds, predicate)
				values = append(values, bind...)
			}
		}
		clause := "(" + strings.Join(conds, " AND ") + ")"
		if idx := bucketIndex(f.Type); idx >= 0 {
			buckets[idx].clauses = append(buckets[idx].clauses, clause)
			buckets[idx].args = append(buckets[idx].args, values...)
		} else {
			fallbackClauses = append(fallbackClauses, clause)
			fallbackArgs = append(fallbackArgs, values...)
		}
		return nil
	}

	for _, requested := range filters {
		if requested.Type == "" {
			movie := requested
			movie.Type = core.TypeMovie
			if err := addFilter(movie); err != nil {
				return "", nil, err
			}
			show := requested
			show.Type = core.TypeShow
			if err := addFilter(show); err != nil {
				return "", nil, err
			}
			continue
		}
		if err := addFilter(requested); err != nil {
			return "", nil, err
		}
	}

	var active []typeBucket
	for _, b := range buckets {
		if len(b.clauses) > 0 {
			active = append(active, b)
		}
	}
	if len(active) == 0 && len(fallbackClauses) == 0 {
		return "1=0", nil, nil
	}

	prefix := "t.adult=0"
	if store.DialectOf(c.db) == store.Postgres {
		prefix = postgresSearchRootGuard
	}
	prefix += " AND " + searchWithoutAlias("t.key")

	var args []any
	var body string
	if len(active) == 1 && len(fallbackClauses) == 0 {
		b := active[0]
		body = "t.type='" + string(b.typ) + "' AND (" + strings.Join(b.clauses, " OR ") + ")"
		args = append(args, b.args...)
	} else if len(fallbackClauses) == 0 {
		var sb strings.Builder
		sb.WriteString("CASE t.type")
		for _, b := range active {
			sb.WriteString(" WHEN '")
			sb.WriteString(string(b.typ))
			sb.WriteString("' THEN CASE WHEN ")
			sb.WriteString(strings.Join(b.clauses, " OR "))
			sb.WriteString(" THEN 1 ELSE 0 END")
			args = append(args, b.args...)
		}
		sb.WriteString(" ELSE 0 END=1")
		body = sb.String()
	} else {
		var parts []string
		for _, b := range active {
			parts = append(parts, "(t.type='"+string(b.typ)+"' AND ("+strings.Join(b.clauses, " OR ")+"))")
			args = append(args, b.args...)
		}
		parts = append(parts, fallbackClauses...)
		args = append(args, fallbackArgs...)
		body = "(" + strings.Join(parts, " OR ") + ")"
	}
	return prefix + " AND " + body, args, nil
}

// searchChildAdmission uses the same parent split, inherited visibility,
// source membership and child watch-state compiler as episode/season browse,
// compiled as correlated predicates on the child and its parent show_key.
func (c *Catalog) searchChildAdmission(ctx context.Context, f core.Filter, rankedKey string) (string, []any, error) {
	if f.ChildVisibility == nil {
		policy := f
		f.ChildVisibility = &policy
	}
	alias := "e"
	var where string
	var args []any
	var err error
	if f.Type == core.TypeEpisode {
		where, args, err = c.storedEpisodesProbeWhere(ctx, f)
	} else {
		alias = "s"
		where, args, err = c.storedSeasonsWhere(ctx, f, true)
	}
	if err != nil {
		return "", nil, err
	}
	if store.DialectOf(c.db) == store.Postgres {
		// The outer candidate already supplies the child row and passes the
		// adult and key guards. Give the browse predicate its usual alias
		// without fetching the same child again for each grant.
		return "EXISTS (SELECT 1 FROM LATERAL (SELECT t.*) AS " + alias + " WHERE " + where + " LIMIT 1 OFFSET 0)", args, nil
	}
	head := alias + ".key=" + rankedKey
	return "EXISTS (SELECT 1 FROM catalog_titles " + alias + " WHERE " + head + " AND " + where + " LIMIT 1 OFFSET 0)", args, nil
}

func (c *Catalog) searchRootKeySourceSQL() string {
	if store.DialectOf(c.db) == store.Postgres {
		return `SELECT CAST(value->>0 AS BIGINT) AS key, CAST(value->>1 AS INTEGER) AS name_rank,
			CAST(value->>2 AS DOUBLE PRECISION) AS score FROM json_array_elements(CAST(? AS JSON))`
	}
	return "SELECT value->>0 AS key,value->>1 AS name_rank,value->>2 AS score FROM json_each(?)"
}

// readSearchRootPage applies admission to ranked keys before reading any
// display metadata. Native and credited rows share one key and one rank.
func (c *Catalog) readSearchRootPage(ctx context.Context, query string, keys []core.TitleSearchKey, live []core.Title, filters []core.Filter, pluginRanks []core.StoredPluginSearchRank, order core.SearchPageOrder, offset, limit int, leading core.SearchLeadingResults) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	anchor := order.StartAt
	if order.AdjacentTo != 0 {
		anchor = order.AdjacentTo
	}
	if len(filters) == 0 && len(pluginRanks) == 0 && len(live) == 0 {
		if anchor != 0 {
			return page, core.ErrNotFound
		}
		return page, nil
	}
	perftrace.CatalogueBranchPhase(ctx, "admission")
	postgres := store.DialectOf(c.db) == store.Postgres
	where, policyArgs, err := c.searchRootAdmission(ctx, filters, "r.key")
	if err != nil {
		return page, err
	}
	matches := titleMatchesFrom(ctx)
	var viewer *admission
	var credits *creditMatches
	var admit func([]uint32, func(uint32)) error
	if matches != nil {
		if viewer, err = c.admissionOf(ctx, matches, filters); err != nil {
			return page, err
		}
		perftrace.CatalogueBranchPhase(ctx, "credit_candidates")
		types := make([]core.MediaType, 0, len(filters))
		for _, filter := range filters {
			types = append(types, filter.Type)
		}
		inFull := false
		if order.NoTotal && order.Sort == "" && anchor == 0 && limit > 0 && len(keys) == 0 && len(parseSearchQuery(query).words) == 1 {
			// Where titles of that name fill the page and nobody counts, only the
			// people of exactly that name can still be on it.
			hits, err := matches.all(ctx)
			if err != nil {
				return page, err
			}
			window := pagePrefix(offset, limit)
			first, _, err := c.firstMatches(ctx, matches, hits, nil, viewer, window)
			if err != nil {
				return page, err
			}
			_, _, _, partial := personSearchBand(personTierWord)
			inFull = creditFloor(first, window) > partial+creditAffinity
		}
		found, year, err := c.matchCredits(ctx, matches, query, types, inFull)
		if err != nil {
			return page, err
		}
		admit = func(ords []uint32, take func(uint32)) error { return viewer.ask(ctx, ords, take) }
		// Like a search for people alone, prefer the requested year only when
		// the viewer may see one of its titles.
		if err := found.ofYear(year, admit); err != nil {
			return page, err
		}
		if found != nil && len(found.hits) > 0 {
			credits = found
		}
		if len(matches.arms) == 0 && credits == nil {
			matches = nil
		}
	}
	perftrace.CatalogueBranchPhase(ctx, "rank_setup")
	hasCredits := credits != nil
	if !order.MatchEpisodeParents && leading == nil && matches == nil && len(keys) == 0 && credits == nil && len(live) == 0 && len(pluginRanks) == 0 {
		if anchor != 0 {
			return page, core.ErrNotFound
		}
		return page, nil
	}
	// The shows of the episodes that a show-only search names exactly.
	var parents []core.TitleSearchKey
	if order.MatchEpisodeParents {
		if parents, err = c.episodeParentMatches(ctx, query, filters); err != nil {
			return page, err
		}
	}
	// rankSQL joins the titles found by name with those found by their people.
	var credited []creditMatch
	rankSQL := func(source titleRankSource) (string, []any, error) {
		prefix := "WITH native AS (" + source.sql + ")"
		bind := slices.Clone(source.args)
		union := "SELECT key,name_rank,score,CAST(NULL AS INTEGER) AS tier,CAST(NULL AS DOUBLE PRECISION) AS ceiling FROM native"
		if len(credited) > 0 {
			ranks, rankArgs, err := c.creditSource(credits, credited)
			if err != nil {
				return "", nil, err
			}
			prefix += ", " + ranks
			union += " UNION ALL SELECT key,name_rank,score,tier,ceiling FROM credit_ranks"
			bind = append(bind, rankArgs...)
		}
		prefix += ", hits AS (" + union + "), ranks AS (SELECT key,MAX(name_rank) AS name_rank," +
			"MAX(CASE WHEN tier IS NULL THEN score END) AS native_score,MAX(CASE WHEN tier IS NOT NULL THEN score END) AS credit_score," +
			"MAX(ceiling) AS credit_ceiling FROM hits GROUP BY key) "
		return prefix, bind, nil
	}
	given := append(slices.Clone(keys), parents...)
	source, err := c.rankSource(given)
	if err != nil {
		return page, err
	}
	prefix, args, err := rankSQL(source)
	if err != nil {
		return page, err
	}
	nativeAdmitted := false
	// Beside films and shows a plugin's items (a music library's songs) do
	// not lead by their name either; their score has its own discount. The
	// count still says that such a name answers the query.
	mixed := slices.ContainsFunc(filters, func(f core.Filter) bool { return f.Type == core.TypeMovie || f.Type == core.TypeShow })
	pluginName := "p.name_rank"
	if mixed {
		pluginName = fmt.Sprintf("CASE WHEN p.name_rank>0 THEN %d ELSE 0 END", core.NearTitleName)
	}
	countedPluginName := pluginName
	var known titleSet // what the viewer may see of the titles found, once they are counted
	setPageRank := func(bounded bool, extra int) error {
		if mixed {
			pluginName = "0"
		}
		if matches == nil {
			return nil
		}
		// The titles found are in the order of relevance. Explicit sorts and an
		// arbitrary anchor need all that are admitted, to compare the stored
		// sort fields.
		var found []core.TitleSearchKey
		asked := false
		window := 0
		if bounded && order.Sort == "" && anchor == 0 && limit > 0 {
			window = pagePrefix(offset, min(limit, math.MaxInt-extra)+extra)
			var err error
			hits, err := matches.all(ctx)
			if err != nil {
				return err
			}
			if found, asked, err = c.firstMatches(ctx, matches, hits, known, viewer, window); err != nil {
				return err
			}
		} else if known != nil {
			hits, err := matches.all(ctx)
			if err != nil {
				return err
			}
			found = matches.searchKeys(admittedHits(hits, known))
		} else {
			hits, err := c.allMatches(ctx, matches, viewer)
			if err != nil {
				return err
			}
			found = matches.searchKeys(hits)
		}
		var err error
		if credited, err = c.firstCredits(ctx, credits, window, creditFloor(found, window), nil, viewer.out, admit); err != nil {
			return err
		}
		source, err := c.rankSource(append(found, given...))
		if err != nil {
			return err
		}
		// The database has said of each of these now that the viewer may see it, but
		// not of the given ones, and not of those that come from an answer about
		// all titles.
		nativeAdmitted = len(given) == 0 && asked
		prefix, args, err = rankSQL(source)
		return err
	}
	now := c.now()
	admitted := func(popularity, sortNumber, sortSecondary, sortTitle, sortTitleSecondary, affinity string, applyPolicy, postingRelevance bool) string {
		key, year := "t.key", "t.year"
		nativeFrom := " FROM ranks r JOIN catalog_titles t ON t.key=r.key"
		if postgres {
			nativeFrom = " FROM ranks r CROSS JOIN LATERAL (SELECT t.* FROM catalog_titles t WHERE t.key=r.key OFFSET 0) AS t"
		}
		if applyPolicy {
			if postgres {
				// The exact total needs every matched key, but the broad
				// admission rule only needs to run for those keys. Keep its
				// predicates inside the point lookup so PostgreSQL can use
				// the partial search admission index.
				policy := where
				if nativeAdmitted {
					// A posting rank proves admission in this statement.
					// Credit-only keys still need the full admission rule.
					policy = postgresSearchRootGuard + " AND CASE WHEN r.native_score IS NOT NULL THEN TRUE ELSE (" + where + ") END"
				}
				nativeFrom = " FROM ranks r CROSS JOIN LATERAL (SELECT t.* FROM catalog_titles t" +
					" WHERE t.key=r.key AND (" + policy + ") OFFSET 0) AS t"
				if postingRelevance {
					// The posting walk has already admitted these titles and
					// supplies their full relevance rank. Only credited keys
					// need a row for credit policy, affinity, or year.
					nativeOnly := "(r.native_score IS NOT NULL AND r.credit_score IS NULL)"
					key = "r.key"
					nativeFrom = " FROM ranks r LEFT JOIN LATERAL (SELECT t.* FROM catalog_titles t" +
						" WHERE NOT " + nativeOnly + " AND t.key=r.key AND (" + policy + ") OFFSET 0) AS t ON TRUE" +
						" WHERE " + nativeOnly + " OR t.key IS NOT NULL"
				}
			} else {
				nativeFrom += " WHERE " + where
			}
		} else if postingRelevance {
			key, year, popularity = "r.key", "0", "CAST(0 AS DOUBLE PRECISION)"
			nativeFrom = " FROM ranks r"
		}
		union := "SELECT " + key + ",r.name_rank,r.native_score,r.credit_score," + popularity + " AS popularity," + sortNumber +
			" AS sort_num," + sortSecondary + " AS sort_secondary," + sortTitle + " AS sort_title," + sortTitleSecondary + " AS sort_title_secondary," + affinity + " AS affinity,r.credit_ceiling," + year + " AS year,CAST(0 AS BIGINT) AS collection_library" + nativeFrom
		if len(pluginRanks) > 0 {
			var sources []string
			for _, source := range pluginRanks {
				title, identity, number, secondary := "''", "''", "0.0", "0"
				if source.TitleOrder {
					title, identity = "p.sort_title", "p.member_ref"
				}
				if source.SortFacts {
					title, identity, number, secondary = "p.search_sort_title", "p.search_sort_title_secondary", "p.search_sort_number", "p.search_sort_secondary"
				}
				if order.Sort == core.SortRandom {
					number = strings.ReplaceAll(sortNumber, "t.key", "p.key")
				}
				sources = append(sources, "SELECT p.key,p.name_rank,p.score,p.popularity,"+title+" AS sort_title,"+
					identity+" AS member_ref,"+number+" AS sort_num,"+secondary+" AS sort_secondary,CAST("+
					fmt.Sprint(source.CollectionLibrary)+" AS BIGINT) AS collection_library FROM ("+source.SQL+") p")
			}
			plugins := strings.Join(sources, " UNION ALL ")
			if len(sources) > 1 {
				// Multiple published views can admit the same backing plugin
				// item. Retain the first rank for its stable item key.
				plugins = "SELECT key,name_rank,score,popularity,sort_title,member_ref,sort_num,sort_secondary,collection_library FROM (SELECT matches.*," +
					"ROW_NUMBER() OVER (PARTITION BY key ORDER BY name_rank DESC,score DESC,popularity DESC,collection_library,sort_title,member_ref) AS pick FROM (" +
					plugins + ") matches) ranked WHERE pick=1"
			}
			union += " UNION ALL SELECT p.key," + pluginName + ",p.score,NULL,p.popularity,p.sort_num,p.sort_secondary,p.sort_title,p.member_ref,0,NULL,0,p.collection_library FROM (" + plugins + ") p"
		}
		sql := prefix + ", admitted AS (" + union + ")"
		return sql + ", eligible AS (SELECT admitted.*,credit_score AS eligible_credit_score FROM admitted) "
	}
	// fromMemory puts the titles found by name and by their people in order
	// without the database, where nothing else is asked for: then only titles that
	// are shown are read. The first title is number start.
	fromMemory := func(start, count int) (_ []rootSearchRank, ok bool, _ error) {
		if matches == nil || order.Sort != "" || anchor != 0 || len(given)+len(pluginRanks) != 0 || count <= 0 {
			return nil, false, nil
		}
		hits, err := matches.all(ctx)
		if err != nil {
			return nil, true, err
		}
		window := start + min(count, math.MaxInt-start)
		found, asked, err := c.firstMatches(ctx, matches, hits, known, viewer, window)
		if err != nil {
			return nil, true, err
		}
		// What a viewer has watched goes before its equals.
		watched := map[core.RatingKey]int{}
		gain := func(credits []*creditMatch) {
			affinity := core.SearchAffinity(ctx)
			if affinity != nil && core.CatalogViewerID(ctx) > 0 {
				keys := make([]core.RatingKey, len(credits))
				for i, credit := range credits {
					keys[i] = core.RatingKey(matches.snapshot.Key(credit.ord))
				}
				maps.Copy(watched, affinity(ctx, keys))
			}
			for _, credit := range credits {
				credit.gain, credit.sure = watchedGain(watched[core.RatingKey(matches.snapshot.Key(credit.ord))]), true
			}
		}
		people, err := c.firstCredits(ctx, credits, window, creditFloor(found, window), gain, viewer.out, admit)
		if err != nil {
			return nil, true, err
		}
		ranks := matches.joinCredits(found, people, watched)
		slices.SortFunc(ranks, compareRootSearchRank)
		ranks = ranks[min(start, len(ranks)):min(window, len(ranks))]
		if !asked {
			// They come from an answer about all titles: ask about these now.
			ranks, err = c.stillSeen(ctx, viewer, ranks)
		}
		return ranks, true, err
	}
	match := " FROM eligible r"
	db := c.metadataReader(ctx)
	var pivot int64
	if order.Sort == core.SortRandom {
		identity := fmt.Sprintf("%d:%q:%q:%q", core.CatalogViewerID(ctx), core.SearchClientFrom(ctx), core.BrowseScope(ctx), strings.ToLower(query))
		pivot, order.Desc = searchShuffleOrder(order, identity)
	}
	// Where nobody counts, a title from outside the library is looked up in the
	// database only once it stands on the page or before it.
	var later *unchecked
	if order.NoTotal && anchor == 0 && order.Sort == "" {
		later = &unchecked{}
	}
	liveRanks, err := c.rankLiveSearchRoots(ctx, query, live, order, now, pivot, 0, mixed, later)
	if err != nil {
		return page, err
	}
	if anchor != 0 && leading == nil {
		perftrace.CatalogueBranchPhase(ctx, "page_rank")
		if err := setPageRank(false, 0); err != nil {
			return page, err
		}
		scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, nativeAdmitted, hasCredits, args, policyArgs, pluginRanks)
		if err != nil {
			return page, err
		}
		return c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
	}

	pluginsOnly := len(filters) == 0 && len(pluginRanks) > 0
	if order.NoTotal && anchor == 0 && order.Sort == "" && limit > 0 && (matches != nil || pluginsOnly) && len(keys) == 0 {
		perftrace.CatalogueBranchPhase(ctx, "page_rank")
		page.NoTotal = true
		start := max(0, offset)
		more := min(limit, math.MaxInt-1) + 1
		sqlOffset, sqlLimit := start, more
		// The stored index also ranks titles that are stored but not in the
		// library, as if they were. Their live rank places them.
		var outside map[core.RatingKey]bool
		joinLive := func() {
			outside = make(map[core.RatingKey]bool)
			for _, row := range liveRanks {
				page.Named = page.Named || row.named || row.score >= 0.83
				if row.outside {
					outside[row.key] = true
				}
			}
			if len(liveRanks) > 0 {
				sqlOffset, sqlLimit = 0, more+min(start+len(outside), math.MaxInt-more)
			}
		}
		joinLive()
		ranks := false
		readPage := func() ([]rootSearchRank, error) {
			if stored, ok, err := fromMemory(sqlOffset, sqlLimit); ok {
				return mergeSearchRanks(stored, liveRanks, outside, order, offset, more), err
			}
			if !ranks {
				if err := setPageRank(true, len(outside)+1); err != nil {
					return nil, err
				}
				ranks = true
			}
			scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, nativeAdmitted, hasCredits, args, policyArgs, pluginRanks)
			if err != nil {
				return nil, err
			}
			stored, err := c.readScoredSearchRanks(ctx, scoredSQL, bind, order, sqlLimit, sqlOffset)
			if err != nil {
				return nil, err
			}
			return mergeSearchRanks(stored, liveRanks, outside, order, offset, more), nil
		}
		var ranked []rootSearchRank
		full := false
		if plugins := pluginRanks; mixed && len(plugins) > 0 {
			// Beside films and shows a plugin's item leads no group and scores at
			// most the discount. Where the catalogue fills the page above that, the
			// plugins' matches need not be read, however many a word like "the" has.
			pluginRanks = nil
			ranked, err = readPage()
			pluginRanks = plugins
			if err != nil {
				return page, err
			}
			full = len(ranked) == more && (sameNameGroup(ranked[more-1].nameRank) || ranked[more-1].score > core.PluginSearchDiscount)
		}
		if !full {
			if ranked, err = readPage(); err != nil {
				return page, err
			}
		}
		for {
			var last *rootSearchRank
			if len(ranked) == more {
				last = &ranked[more-1]
			}
			if !later.before(liveRanks, last, order) {
				break
			}
			if liveRanks, err = c.rankLiveSearchRoots(ctx, query, live, order, now, pivot, 0, mixed, later); err != nil {
				return page, err
			}
			joinLive()
			if ranked, err = readPage(); err != nil {
				return page, err
			}
		}
		for _, row := range ranked {
			// Above this only a name that answers the query scores: the score of a
			// credit adds less than the difference to 0.83.
			page.Named = page.Named || sameNameGroup(row.nameRank) || row.score >= 0.831
		}
		if pluginsOnly && offset == 0 {
			// Names lead and the best score is first, so the page would show it.
			page.Named = page.Named || len(ranked) > 0 && ranked[0].score >= 0.83
		}
		if !page.Named && !(pluginsOnly && offset == 0) {
			// The best of each list that holds names which answer the query is
			// enough to know whether there is one.
			pluginName = countedPluginName
			var named []core.TitleSearchKey
			if matches != nil {
				hits, err := matches.all(ctx)
				if err != nil {
					return page, err
				}
				hits = slices.DeleteFunc(slices.Clone(hits), func(hit titleHit) bool { return !hit.named })
				if named, _, err = c.firstMatches(ctx, matches, hits, nil, viewer, 1); err != nil {
					return page, err
				}
				for i := range named {
					named[i].Score = 1
				}
			}
			page.Named = len(named) > 0
			if credits != nil && !page.Named {
				var ords []uint32
				for _, credit := range credits.hits {
					if credit.tier >= personTierNearExact {
						ords = append(ords, credit.ord)
					}
				}
				if err := admit(ords, func(uint32) { page.Named = true }); err != nil {
					return page, err
				}
			}
			source, err := c.rankSource(append(named, given...))
			if err != nil {
				return page, err
			}
			if prefix, args, err = rankSQL(source); err != nil {
				return page, err
			}
			probeArgs := append(slices.Clone(args), policyArgs...)
			for _, source := range pluginRanks {
				probeArgs = append(probeArgs, source.Args...)
			}
			probe := admitted("CAST(0 AS DOUBLE PRECISION)", "0.0", "0", "''", "''", "0", true, false) +
				"SELECT CASE WHEN EXISTS(SELECT 1" + match +
				" WHERE r.name_rank>0 OR r.native_score>=0.83 OR r.eligible_credit_score>=0.83) THEN 1 ELSE 0 END"
			if found := 0; !page.Named && len(given)+len(pluginRanks) > 0 {
				if err := store.ScanReadWithoutJIT(ctx, db, store.PlanOnce(db, probe), probeArgs, &found); err != nil {
					return page, err
				}
				page.Named = found != 0
			}
		}
		if leading != nil {
			perftrace.CatalogueBranchPhase(ctx, "leading_results")
			items, err := leading(ctx, page.Named, start+len(ranked))
			if err != nil {
				return page, err
			}
			if len(items) > 0 {
				// Results that lead the list change where every other one stands.
				order.NoTotal = false
				return c.readSearchRootPage(ctx, query, keys, live, filters, pluginRanks, order, offset, limit,
					func(context.Context, bool, int) ([]core.Title, error) { return items, nil })
			}
			perftrace.CatalogueBranchPhase(ctx, "title_details")
		}
		if len(ranked) == 0 {
			page.NoTotal = start > 0
			return page, nil
		}
		page.Total = start + len(ranked)
		page.NoTotal = len(ranked) > limit
		ranked = ranked[:min(limit, len(ranked))]
		exact := 0
		for _, row := range ranked {
			if row.nameRank == core.ExactTitleName {
				exact++
			}
		}
		if exact > 0 {
			page.ExactTitlePrefix = start + exact
		}
		return c.hydrateSearchRanks(ctx, query, page, ranked)
	}

	members := make(map[core.RatingKey]core.TitleNameRank)
	perftrace.CatalogueBranchPhase(ctx, "exact_total")
	if matches != nil {
		var wait time.Duration
		if anchor == 0 && order.Sort == "" && limit > 0 && len(given) == 0 && leading == nil {
			wait = cmp.Or(order.TotalWait, viewerSetWait)
		}
		count, err := c.countMatches(ctx, matches, given, credits, viewer, wait, &page)
		if errors.Is(err, errTotalLater) {
			// The page now, and that there are more of them.
			order.NoTotal = true
			core.SearchPendingFrom(ctx).Mark()
			return c.readSearchRootPage(ctx, query, keys, live, filters, pluginRanks, order, offset, limit, leading)
		}
		if err != nil {
			return page, err
		}
		known = count.admitted
		if len(pluginRanks) > 0 {
			// The items of plugins alone: they are counted by the database.
			none, err := c.rankSource(nil)
			if err != nil {
				return page, err
			}
			shown := credited
			credited = nil
			if prefix, args, err = rankSQL(none); err != nil {
				return page, err
			}
			credited = shown
			countArgs := append(slices.Clone(args), policyArgs...)
			for _, source := range pluginRanks {
				countArgs = append(countArgs, source.Args...)
			}
			if err := c.countPluginItems(ctx, admitted("CAST(0 AS DOUBLE PRECISION)", "0.0", "0", "''", "''", "0", true, false), countArgs, &page); err != nil {
				return page, err
			}
		}
		for _, row := range liveRanks {
			if name, ok := count.name(row.key); ok {
				members[row.key] = name
			}
		}
	} else {
		countArgs := append(slices.Clone(args), policyArgs...)
		for _, source := range pluginRanks {
			countArgs = append(countArgs, source.Args...)
		}
		countArgs = append(countArgs, int(core.ExactTitleName))
		countSQL := "SELECT COUNT(*),COUNT(CASE WHEN r.name_rank=? THEN 1 END)," +
			"CASE WHEN COUNT(CASE WHEN r.name_rank>0 OR r.native_score>=0.83 OR r.eligible_credit_score>=0.83 THEN 1 END)>0 THEN 1 ELSE 0 END"
		var matchedLive []byte
		var named int
		dest := []any{&page.Total, &page.ExactTitlePrefix, &named}
		if len(liveRanks) > 0 {
			keys := make([]core.RatingKey, len(liveRanks))
			for i, row := range liveRanks {
				keys[i] = row.key
			}
			in, bound := c.keyMembership("r.key", false, keys)
			aggregate := "json_group_array(json_array(r.key,r.name_rank))"
			if store.DialectOf(c.db) == store.Postgres {
				aggregate = "CAST(json_agg(json_build_array(r.key,r.name_rank)) FILTER (WHERE " + in + ") AS TEXT)"
			} else {
				aggregate += " FILTER (WHERE " + in + ")"
			}
			countSQL += ",COALESCE(" + aggregate + ",'[]')"
			countArgs = append(countArgs, bound...)
			dest = append(dest, &matchedLive)
		}
		countQuery := forManyTitles(admitted("CAST(0 AS DOUBLE PRECISION)", "0.0", "0", "''", "''", "0", true, false) + countSQL + match)
		if err := store.ScanReadWithoutJIT(ctx, db, store.PlanOnce(db, countQuery), countArgs, dest...); err != nil {
			return page, err
		}
		page.Named = page.Named || named != 0
		if len(matchedLive) > 0 {
			var found [][2]int64
			if err := json.Unmarshal(matchedLive, &found); err != nil {
				return page, err
			}
			for _, row := range found {
				key := core.RatingKey(row[0])
				members[key] = max(members[key], core.TitleNameRank(row[1]))
			}
		}
	}
	// The stored index also ranks titles that are stored but not in the library,
	// as if they were. Their live rank places them.
	outside := make(map[core.RatingKey]bool)
	for _, row := range liveRanks {
		page.Named = page.Named || row.named || row.score >= 0.83
		if existing, ok := members[row.key]; ok && row.outside && order.Sort == "" {
			outside[row.key] = true
			if existing == core.ExactTitleName {
				page.ExactTitlePrefix--
			}
		} else if !ok {
			page.Total++
			if row.nameRank == core.ExactTitleName {
				page.ExactTitlePrefix++
			}
		} else if row.nameRank == core.ExactTitleName && existing != core.ExactTitleName {
			page.ExactTitlePrefix++
		}
	}
	if leading != nil {
		perftrace.CatalogueBranchPhase(ctx, "leading_results")
		items, err := leading(ctx, page.Named, page.Total)
		if err != nil {
			return page, err
		}
		if len(items) > 0 {
			perftrace.CatalogueBranchPhase(ctx, "page_rank")
			liveRanks, err := c.rankLiveSearchRoots(ctx, query, append(slices.Clone(items), live...), order, now, pivot, len(items), mixed, nil)
			if err != nil {
				return page, err
			}
			if err := setPageRank(false, 0); err != nil {
				return page, err
			}
			scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, nativeAdmitted, hasCredits, args, policyArgs, pluginRanks)
			if err != nil {
				return page, err
			}
			merged, err := c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
			merged.Named = page.Named
			return merged, err
		}
	}

	if anchor != 0 {
		perftrace.CatalogueBranchPhase(ctx, "page_rank")
		if err := setPageRank(false, 0); err != nil {
			return page, err
		}
		scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, nativeAdmitted, hasCredits, args, policyArgs, pluginRanks)
		if err != nil {
			return page, err
		}
		return c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
	}
	if limit <= 0 || offset >= page.Total {
		return page, nil
	}
	perftrace.CatalogueBranchPhase(ctx, "page_rank")
	sqlOffset, sqlLimit := max(0, offset), limit
	if len(liveRanks) > 0 {
		sqlOffset, sqlLimit = 0, limit+min(max(0, offset)+len(outside), math.MaxInt-limit)
	}
	if stored, ok, err := fromMemory(sqlOffset, sqlLimit); ok {
		if err != nil {
			return page, err
		}
		return c.hydrateSearchRanks(ctx, query, page, mergeSearchRanks(stored, liveRanks, outside, order, offset, limit))
	}
	if err := setPageRank(true, len(outside)); err != nil {
		return page, err
	}
	scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, nativeAdmitted, hasCredits, args, policyArgs, pluginRanks)
	if err != nil {
		return page, err
	}
	stored, err := c.readScoredSearchRanks(ctx, scoredSQL, bind, order, sqlLimit, sqlOffset)
	if err != nil {
		return page, err
	}
	ranked := mergeSearchRanks(stored, liveRanks, outside, order, offset, limit)
	return c.hydrateSearchRanks(ctx, query, page, ranked)
}

func (c *Catalog) readScoredSearchRanks(ctx context.Context, scoredSQL string, bind []any, order core.SearchPageOrder, limit, offset int) ([]rootSearchRank, error) {
	db := c.metadataReader(ctx)
	pageSQL := scoredSQL + `SELECT * FROM stored_scored
		ORDER BY ` + rankedSearchOrderSQL(order, store.DialectOf(c.db)) + ` LIMIT ? OFFSET ?`
	rows, err := store.QueryReadWithoutJIT(ctx, db, store.PlanOnce(db, pageSQL), append(bind, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored []rootSearchRank
	for rows.Next() {
		var row rootSearchRank
		if err := rows.Scan(&row.key, &row.nameRank, &row.popularity, &row.sortNumber, &row.sortSecondary, &row.sortTitle, &row.sortTitleSecondary, &row.collectionLibrary, &row.score); err != nil {
			return nil, err
		}
		stored = append(stored, row)
	}
	return stored, rows.Err()
}

// mergeSearchRanks places live results among the stored ones and cuts the page.
// With live results stored starts at the first rank, without at offset.
func mergeSearchRanks(stored, live []rootSearchRank, outside map[core.RatingKey]bool, order core.SearchPageOrder, offset, limit int) []rootSearchRank {
	ranked := slices.DeleteFunc(stored, func(row rootSearchRank) bool { return outside[row.key] })
	if len(live) == 0 {
		return ranked
	}
	ranked = append(ranked, live...)
	slices.SortStableFunc(ranked, func(a, b rootSearchRank) int { return compareSearchOrder(order, a, b) })
	seen := make(map[core.RatingKey]bool, len(ranked))
	ranked = slices.DeleteFunc(ranked, func(row rootSearchRank) bool {
		if seen[row.key] {
			return true
		}
		seen[row.key] = true
		return false
	})
	start := min(len(ranked), max(0, offset))
	return ranked[start:min(len(ranked), start+min(limit, math.MaxInt-start))]
}

func (c *Catalog) storedSearchScored(ctx context.Context, order core.SearchPageOrder, now time.Time, pivot int64,
	admitted func(string, string, string, string, string, string, bool, bool) string, nativeAdmitted, hasCredits bool, args, policyArgs []any, pluginRanks []core.StoredPluginSearchRank,
) (string, []any, error) {
	viewer := int64(0)
	if core.SearchAffinity(ctx) != nil {
		viewer = core.CatalogViewerID(ctx)
	}
	nativeAffinity := `CASE WHEN native_score<=0 THEN 0 ELSE CASE affinity WHEN 2 THEN 0.06 WHEN 1 THEN 0.04 ELSE 0 END END`
	matches := titleMatchesFrom(ctx)
	ranked := matches != nil && len(matches.arms) > 0
	if ranked {
		// Impact ranks are the index order. Viewer affinity still applies
		// to credited and live results as those sources are merged.
		nativeAffinity = "0"
		if !hasCredits {
			viewer = 0
		}
	}
	affinitySQL, affinityArgs := searchPageAffinitySQL(viewer)
	if viewer > 0 && ranked && store.DialectOf(c.db) == store.Postgres {
		affinitySQL = "CASE WHEN r.credit_score IS NULL THEN 0 ELSE " + affinitySQL + " END"
	}
	score := `CASE WHEN native_score IS NULL THEN credited WHEN eligible_credit_score IS NULL THEN native
		WHEN native>credited THEN native ELSE credited END`
	minimum := "MIN"
	if store.DialectOf(c.db) == store.Postgres {
		minimum = "LEAST"
	}
	sortNumber, sortSecondary, sortTitle, sortTitleSecondary, sortArgs, err := c.searchOrderProjection(ctx, order, now)
	if err != nil {
		return "", nil, err
	}
	if order.Sort == core.SortRandom {
		sortNumber = fmt.Sprintf("((%s)-%d+%d)%%%d", sortNumber, randomPivot(pivot, order.Desc), shuffleRange, shuffleRange)
	}
	// Equal scores of titles found by name are in key order (matchArm);
	// credited-only titles keep popularity.
	popularity := "t.popularity"
	if ranked {
		popularity = "CASE WHEN r.native_score IS NULL THEN t.popularity ELSE 0 END"
	}
	applyPolicy := !nativeAdmitted || hasCredits
	postingRelevance := store.DialectOf(c.db) == store.Postgres && nativeAdmitted && ranked && order.Sort == ""
	scoredSQL := admitted(popularity, sortNumber, sortSecondary, sortTitle, sortTitleSecondary, affinitySQL, applyPolicy, postingRelevance) + `, scored AS (
			SELECT key,name_rank,popularity,native_score,eligible_credit_score,sort_num,sort_secondary,sort_title,sort_title_secondary,collection_library,
			native_score+` + nativeAffinity + ` AS native,
			CASE WHEN eligible_credit_score IS NOT NULL THEN ` + minimum + `(credit_ceiling,
				eligible_credit_score+CASE affinity WHEN 2 THEN 0.0006 WHEN 1 THEN 0.0003 ELSE 0 END) END AS credited
			FROM eligible
		), stored_scored AS (
			SELECT key,name_rank,popularity,sort_num,sort_secondary,sort_title,sort_title_secondary,collection_library,` + score + ` AS score FROM scored
		) `
	bind := slices.Clone(args)
	bind = append(bind, sortArgs...)
	bind = append(bind, affinityArgs...)
	if applyPolicy {
		bind = append(bind, policyArgs...)
	}
	for _, source := range pluginRanks {
		bind = append(bind, source.Args...)
	}

	return scoredSQL, bind, nil
}

func (c *Catalog) hydrateSearchRanks(ctx context.Context, query string, page core.CanonicalSearchPage, ranked []rootSearchRank) (core.CanonicalSearchPage, error) {
	perftrace.CatalogueBranchPhase(ctx, "title_details")
	selected := make([]core.RatingKey, 0, len(ranked))
	for _, row := range ranked {
		if row.live == nil && !row.key.IsPluginKey() {
			selected = append(selected, row.key)
		}
	}
	if m := titleMatchesFrom(ctx); m != nil {
		began := time.Now()
		defer func() { m.cost.rows += time.Since(began) }()
	}
	byKey, err := c.readAdmittedSearchTitles(ctx, selected)
	if err != nil {
		return page, err
	}
	var exact map[core.RatingKey]core.TitleNameRank
	if matches := titleMatchesFrom(ctx); matches != nil && len(matches.arms) > 0 {
		exact, err = c.pageNameRanks(ctx, matches, query, byKey)
		if err != nil {
			return page, err
		}
	}
	for _, row := range ranked {
		title, ok := byKey[row.key]
		if row.live != nil {
			title, ok = *row.live, true
		} else if row.key.IsPluginKey() {
			title, ok = core.Title{Key: row.key, LibraryID: row.collectionLibrary}, true
		}
		if ok && !title.Adult {
			if row.nameRank == ExactTitleName || exact[row.key] == ExactTitleName {
				title.SearchExactName = strings.Join(core.FoldSearchWords(query), " ")
			}
			title.SearchScore = row.score
			page.Items = append(page.Items, title)
		}
	}
	return page, nil
}

// These keys already passed the SQL admission policy. Use the projection
// requested by the client without applying discovery listability again.
func (c *Catalog) readAdmittedSearchTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	candidates := core.SearchCandidatesFrom(ctx)
	list := core.SearchListFacts(ctx) && candidates != nil
	card := core.SearchCardFacts(ctx)
	summary := core.SearchSummaryFacts(ctx)
	if !list && !card && !summary {
		return c.cachedProjectedTitles(ctx, keys, func(*core.Title) bool { return true })
	}
	byKey := make(map[core.RatingKey]core.Title, len(keys))
	if len(keys) == 0 {
		return byKey, nil
	}
	facts := c.viewerPolicyFacts(ctx) | c.policyFacts(c.visibilityFor(ctx))
	if candidates != nil {
		facts |= candidates.Facts
	}
	if card {
		facts |= core.FactGenres | core.FactKeywords | core.FactStudios
	}
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = int64(key)
	}
	items, err := c.readVisibilityRowFacts(ctx, args, facts, true, true)
	if err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}
	if list {
		// Plex enriches these rows after selecting its per-hub output.
		candidates.MarkPartial(keys)
	}
	for _, title := range items {
		byKey[title.Key] = title
	}
	return byKey, nil
}

type rootSearchRank struct {
	key                core.RatingKey
	collectionLibrary  core.LibraryID
	nameRank           core.TitleNameRank
	popularity         float64
	sortNumber         float64
	sortSecondary      int
	sortTitle          string
	sortTitleSecondary string
	score              float64
	leadPosition       int
	named              bool // a live title's name answers the query
	outside            bool // a live title the library does not hold
	live               *core.Title
}

// sameNameGroup reports whether a title's name answers the query: it is the
// title or that of its series, give or take an article or a letter. Those come first, and among them
// the score decides, which weighs how well the name fits and how well known the
// title is: "matrix" means The Matrix before four films called just "Matrix".
func sameNameGroup(rank core.TitleNameRank) bool { return rank > UnmatchedTitleName }

func compareRootSearchRank(a, b rootSearchRank) int {
	if named := sameNameGroup(a.nameRank); named != sameNameGroup(b.nameRank) {
		if named {
			return -1
		}
		return 1
	}
	if value := cmp.Compare(b.score, a.score); value != 0 {
		return value
	}
	if value := cmp.Compare(b.popularity, a.popularity); value != 0 {
		return value
	}
	return cmp.Compare(a.key, b.key)
}

func (c *Catalog) rankLiveSearchRoots(ctx context.Context, query string, live []core.Title, order core.SearchPageOrder, now time.Time, pivot int64, leadingCount int, mixed bool, later *unchecked) ([]rootSearchRank, error) {
	keys, err := c.liveSearchKeys(ctx, live, later)
	if err != nil {
		return nil, err
	}
	ranks := make([]rootSearchRank, 0, len(live))
	match := titleNameRanks(query)
	for i := range live {
		nameRank, evidence := match(live[i])
		rank := rootSearchRank{key: keys[i], nameRank: nameRank, score: live[i].SearchScore,
			popularity: live[i].Popularity, live: &live[i], named: evidence > UnmatchedTitleName, outside: live[i].SearchOutside}
		if live[i].SearchOutside || mixed && live[i].Key.IsPluginKey() {
			// The name rank leads the order, so it would put every long-tail
			// namesake ("Button", "The Button", "Buttons") above the library's
			// titles. Its score places it (searchOutsideMargin).
			rank.nameRank = UnmatchedTitleName
		}
		if i < leadingCount {
			rank.leadPosition = i + 1
		}
		rank.liveSortValues(order, now)
		if order.Sort == core.SortRandom {
			rank.sortNumber = float64((int64(rank.sortNumber) - randomPivot(pivot, order.Desc) + shuffleRange) % shuffleRange)
		}
		ranks = append(ranks, rank)
	}
	slices.SortStableFunc(ranks, func(a, b rootSearchRank) int { return compareSearchOrder(order, a, b) })
	seen := make(map[core.RatingKey]bool, len(ranks))
	return slices.DeleteFunc(ranks, func(row rootSearchRank) bool {
		if seen[row.key] {
			return true
		}
		seen[row.key] = true
		return false
	}), nil
}

// StoredRootSearchPage merges ranked catalogue keys with admitted plugin
// sources before reading display metadata for a single page.
// It does not hide anything from a viewer by itself: the caller's check decides
// about every stored title, also one outside the browsable catalogue.
func (c *Catalog) StoredRootSearchPage(ctx context.Context, query string, types []core.MediaType, filters []core.Filter, order core.SearchPageOrder, offset, limit int,
	pluginRanks []core.StoredPluginSearchRank, pluginLive []core.Title, leading core.SearchLeadingResults, authorizeLive func(context.Context, []core.Title) ([]core.Title, error)) (core.CanonicalSearchPage, bool, error) {
	ix := c.searchFile.index.Load()
	page, handled, err := c.storedRootSearchPage(ctx, query, types, filters, order, offset, limit, pluginRanks, pluginLive, leading, authorizeLive)
	if err != nil && ctx.Err() == nil && (errors.Is(err, errSearchNotReady) || ix != nil && c.searchFile.index.Load() != ix) {
		// The file was given up meanwhile: the disk is full, or it is damaged.
		return core.CanonicalSearchPage{}, false, nil
	}
	return page, handled, err
}

func (c *Catalog) storedRootSearchPage(ctx context.Context, query string, types []core.MediaType, filters []core.Filter, order core.SearchPageOrder, offset, limit int,
	pluginRanks []core.StoredPluginSearchRank, pluginLive []core.Title, leading core.SearchLeadingResults, authorizeLive func(context.Context, []core.Title) ([]core.Title, error)) (page core.CanonicalSearchPage, handled bool, _ error) {
	began := time.Now()
	perftrace.CatalogueBranchPhase(ctx, "index_candidates")
	if c.searchFileInPart() {
		// It answers with what is in the file so far: more is coming, also where that is
		// nothing yet.
		order.NoTotal = true
		core.SearchPendingFrom(ctx).Mark()
		defer func() { page.NoTotal = true }()
	}
	var live []core.Title
	if len(filters) > 0 {
		if IsStoredTitleIDSearch(query) || IsPersonIDSearch(query) {
			hits, err := c.searchByTitleID(ctx, parseSearchTitleID(query),
				slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow))
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			for i := range hits {
				hits[i].SearchScore = 1
			}
			live = c.FilterVisibility(ctx, hits)
		} else {
			joined, tail, handled, err := c.searchJoinedRanks(ctx, query, types, filters, authorizeLive)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			if handled {
				// Its people are found beside it.
				people, err := c.matchTitles(ctx, searchQuery{}, types, false, false)
				if err != nil {
					return core.CanonicalSearchPage{}, true, err
				}
				ctx := context.WithValue(ctx, titleMatchesKey{}, people)
				page, err := c.viewerSearchPage(ctx, query, order, offset, limit, func(offset, limit int) (core.CanonicalSearchPage, error) {
					return c.readSearchRootPage(ctx, query, joined, append(tail, pluginLive...), filters, pluginRanks, order, offset, limit, nil)
				})
				return page, true, err
			}
			matches, err := c.matchTitles(ctx, parseSearchQuery(query), types, false, false)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			ctx = context.WithValue(ctx, titleMatchesKey{}, matches)
			perftrace.CatalogueBranchPhase(ctx, "discovery_candidates")
			live, err = c.liveSearchRoots(ctx, query, types, filters)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
		}
	}
	var err error
	if len(live) > 0 && authorizeLive != nil {
		perftrace.CatalogueBranchPhase(ctx, "live_policy")
		live, err = authorizeLive(ctx, live)
		if err != nil {
			return core.CanonicalSearchPage{}, true, err
		}
	}
	live = append(live, pluginLive...)
	defer func() { c.noteSlowSearch(titleMatchesFrom(ctx), began, page.Total) }()
	personID := IsPersonIDSearch(query)
	if personID {
		limit = min(limit, max(0, PersonSearchLimit-offset))
	}
	read := func(ctx context.Context) (core.CanonicalSearchPage, error) {
		page := func(offset, limit int) (core.CanonicalSearchPage, error) {
			return c.readSearchRootPage(ctx, query, nil, live, filters, pluginRanks, order, offset, limit, leading)
		}
		if personID {
			return page(offset, limit)
		}
		return c.viewerSearchPage(ctx, query, order, offset, limit, page)
	}
	page, err = read(ctx)
	if m := titleMatchesFrom(ctx); err == nil && m != nil && len(m.arms) > 0 && page.Total == 0 && len(page.Items) == 0 && core.CatalogViewerRestricted(ctx) {
		// What the query means as it was typed is hidden from this viewer. It may
		// still be a misspelt title that they may see.
		m, err := c.matchTitlesAs(ctx, parseSearchQuery(query), types, false, matchBuilder{unseen: true})
		if err != nil {
			return page, true, err
		}
		page, err = read(context.WithValue(ctx, titleMatchesKey{}, m))
		return page, true, err
	}
	if personID {
		page.Total = min(page.Total, PersonSearchLimit)
		page.ExactTitlePrefix = min(page.ExactTitlePrefix, page.Total)
	}
	return page, true, err
}

// searchPageAffinitySQL uses the watch-state indexes for the same affinity
// tiers as Familiar. A show inherits activity from its packed or allocated
// episodes, not from its own title key.
func searchPageAffinitySQL(viewer int64) (string, []any) {
	if viewer <= 0 {
		return "0", nil
	}
	packedShow := fmt.Sprintf("t.type='show' AND t.key>=%d AND t.key<%d",
		core.ShowKey(0), core.ShowKey(100_000_000))
	episodeStart := fmt.Sprintf("(%d+(CASE WHEN %s THEN t.key-%d ELSE 0 END)*%d)",
		core.EpisodeKey(0, 0, 0), packedShow, core.ShowKey(0), core.EpisodeKey(1, 0, 0)-core.EpisodeKey(0, 0, 0))
	episodeStride := core.EpisodeKey(1, 0, 0) - core.EpisodeKey(0, 0, 0)
	touched := "(w.view_count>0 OR w.view_offset_ns>0 OR w.user_rating>0)"
	activity := func(viewerOnly bool) string {
		filter := ""
		if viewerOnly {
			filter = " AND w.user_id=?"
		}
		return fmt.Sprintf(`EXISTS (SELECT 1 FROM state_watch w WHERE ((t.type='movie' AND w.rating_key=t.key)
			OR (%s AND w.rating_key>=%s AND w.rating_key<%s+%d))
			AND %s%s
			UNION ALL
			SELECT 1 FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
			WHERE t.type='show' AND a.show_key=t.key AND a.kind=%d AND %s%s LIMIT 1 OFFSET 0)`,
			packedShow, episodeStart, episodeStart, episodeStride,
			touched, filter, core.KindEpisode, touched, filter)
	}
	return "CASE WHEN " + activity(true) + " THEN 2 WHEN " + activity(false) + " THEN 1 ELSE 0 END", []any{viewer, viewer}
}
