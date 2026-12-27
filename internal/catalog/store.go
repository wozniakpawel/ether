package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

const titleCols = `key,type,tmdb_id,imdb,tvdb,show_key,show_tmdb,show_title,season_title,season,episode,
title,original_title,english_title,sort_title,tagline,summary,year,released_ts,release_epoch,runtime_sec,status,language,
content_rating,rating,vote_count,popularity,poster,backdrop,still,logo,collection_id,collection_name,
child_count,leaf_count,browsable,added_at,fetched_at,detail,adult,last_air_ts,content_rating_source,enforcement_rating,certifications,manual_type,manual_search,attached_source,manual_artwork,summary_language,tagline_language,poster_brand,played_credits_scene`

type storedTitle struct {
	t         core.Title
	browsable bool
	fetchedAt time.Time
	detail    bool
	// detailAt is when the detail payload was last fetched (zero if never).
	detailAt time.Time
	// metaKnown reports that browsable/fetchedAt/detail/detailAt were read
	// from catalog_titles rather than synthesized from a bare core.Title.
	metaKnown bool
}

// extraScan appends trailing columns to a titleCols scan.
type extraScan struct {
	s     scanner
	extra []any
}

func (e extraScan) Scan(dest ...any) error { return e.s.Scan(append(dest, e.extra...)...) }

func cloneTitle(t core.Title) core.Title {
	if t.PosterBrand != nil {
		brand := *t.PosterBrand
		t.PosterBrand = &brand
	}
	t.ContentRatings = maps.Clone(t.ContentRatings)
	t.Genres = append([]string(nil), t.Genres...)
	t.Keywords = append([]string(nil), t.Keywords...)
	t.AlternativeTitles = append([]string(nil), t.AlternativeTitles...)
	t.ShowAlternativeTitles = append([]string(nil), t.ShowAlternativeTitles...)
	t.Studios = append([]string(nil), t.Studios...)
	t.Countries = append([]string(nil), t.Countries...)
	t.Cast = append([]core.Person(nil), t.Cast...)
	t.Directors = append([]core.Person(nil), t.Directors...)
	t.Writers = append([]core.Person(nil), t.Writers...)
	t.Crew = append([]core.Person(nil), t.Crew...)
	return t
}

func cacheStoredTitle(kind core.KeyKind) bool {
	switch kind {
	case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
		return true
	default:
		return false
	}
}

func (c *Catalog) minuteBucket() int64 {
	if c.frozenMinute.Load() {
		return 0
	}
	return c.now().Unix() / 60
}

// FreezeCacheMinute keys the catalogue's caches by its write generation
// alone, without the wall-clock minute, so a measured replay hits and
// misses the same way whenever it crosses a minute (the performance gate).
// Production never calls it.
func (c *Catalog) FreezeCacheMinute() { c.frozenMinute.Store(true) }

type storedTitleRead struct {
	ctx context.Context
	db  *sql.DB
	key core.RatingKey
}

func (r storedTitleRead) Scan(dest ...any) error {
	return store.ScanRead(r.ctx, r.db, `SELECT `+titleCols+`,detail_at FROM catalog_titles WHERE key=?`, []any{int64(r.key)}, dest...)
}

func (c *Catalog) loadByKey(ctx context.Context, key core.RatingKey) (*storedTitle, error) {
	return c.loadStoredTitle(ctx, key, false)
}

func (c *Catalog) loadStoredTitle(ctx context.Context, key core.RatingKey, requireMetadata bool) (*storedTitle, error) {
	return c.readStoredTitle(ctx, key, requireMetadata, false)
}

func (c *Catalog) readStoredTitle(ctx context.Context, key core.RatingKey, requireMetadata, refresh bool) (*storedTitle, error) {
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	// Movies, shows, seasons and episodes are read again while a list builds
	// image grants and versions. The cache is generation-scoped, same as movies.
	if !refresh {
		if cached, ok := c.storedSnapshot(ctx, key, gen, minBucket); ok && (!requireMetadata || cached.metaKnown) {
			return &cached, nil
		}
	}
	row := storedTitleRead{ctx: ctx, db: c.metadataReader(ctx), key: key}
	var detailAt int64
	st, err := scanTitle(extraScan{row, []any{&detailAt}})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if detailAt != 0 {
		st.detailAt = time.Unix(detailAt, 0).UTC()
	}
	st.metaKnown = true
	items := []core.Title{st.t}
	// A cold local page will fetch its one minimum payload next. Do not
	// expand an undetailed summary into several redundant fact/count reads.
	minimum, _ := ctx.Value(minimumPageKey{}).(bool)
	if !minimum || st.detail {
		if err := c.hydrateSlice(ctx, items); err != nil {
			return nil, err
		}
	}
	st.t = items[0]
	deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool)
	if !deferred && !(minimum && !st.detail) && cacheStoredTitle(key.Kind()) {
		if !refresh {
			c.rememberStoredSnapshot(ctx, gen, minBucket, []storedTitle{*st})
			return st, nil
		}
		c.cacheMu.Lock()
		if c.writeGen.Load() == gen && c.minuteBucket() == minBucket {
			// Replace the entry only after the fresh read succeeds, so
			// concurrent readers can keep using the existing snapshot.
			delete(c.titleCache, key)
			cp := *st
			cp.t = cloneTitle(st.t)
			c.putSnapshotLocked(key, gen, minBucket, cp)
		}
		c.cacheMu.Unlock()
	}
	return st, nil
}

// PreloadStored reads in batches the mirrored titles loadByKey would read one
// at a time, and caches each exactly as loadByKey does (detail time
// included) for this generation and minute. A list of episodes checks
// every episode's series; later Get and CachedGet calls then hit the cache.
// Titles already cached, missing or unreadable are left to loadByKey.
//
// Within a request it also reads, in one batch, the episode orders the
// titles' series project with, so each later Get projects from the request
// memo instead of reading its own series order (readShowOrders).
func (c *Catalog) PreloadStored(ctx context.Context, keys []core.RatingKey) {
	stored, _ := c.readStoredBatch(ctx, keys)
	c.preloadStoredOrders(ctx, stored)
}

// PreloadResumeTitles prepares the stored titles Get reads when assembling a
// viewer's bounded Continue Watching window. Get still applies its normal
// refresh, episode order and admission rules to each title.
func (c *Catalog) PreloadResumeTitles(ctx context.Context, keys []core.RatingKey) {
	stored, err := c.readStoredBatch(ctx, keys)
	if err != nil {
		return
	}
	alternate := c.canProjectAlternateOrders()
	var parents []core.RatingKey
	for _, key := range keys {
		if (key.Kind() != core.KindEpisode && key.Kind() != core.KindSeason) || (!key.Allocated() && !alternate) {
			continue
		}
		var show core.RatingKey
		if st, ok := stored[key]; ok {
			show = st.t.ShowKey
		} else if !key.Allocated() {
			// Match orderForParent's fallback for a missing packed child.
			show = core.ShowKey(key.TMDB())
		}
		if show != 0 {
			parents = append(parents, show)
		}
	}
	// orderForParent loads the stored show with its full facts. Use the same
	// cache entries as that point read, including any canonical show aliases.
	if len(parents) > 0 {
		parents = uniqueRatingKeys(parents)
		if aliases, err := c.ResolveTitleAliases(ctx, parents); err == nil {
			for i, key := range parents {
				if canonical := aliases[key]; canonical != 0 {
					parents[i] = canonical
				}
			}
			_, _ = c.readStoredBatch(ctx, parents)
		}
	}
	c.preloadStoredOrders(ctx, stored)
}

func (c *Catalog) preloadStoredOrders(ctx context.Context, stored map[core.RatingKey]storedTitle) {
	if len(stored) == 0 || !reqmemo.Active(ctx) || ctx.Value(resolvingEpisodeDefault{}) != nil || !c.canProjectAlternateOrders() {
		return
	}
	shows := make([]core.RatingKey, 0, len(stored))
	for _, st := range stored {
		switch t := st.t; {
		case t.Type == core.TypeShow:
			shows = append(shows, t.Key)
		case t.Type == core.TypeSeason || t.Type == core.TypeEpisode:
			show := t.ShowKey
			if show == 0 && t.Type == core.TypeEpisode && t.Key.Kind() == core.KindEpisode && !t.Key.Allocated() {
				show = t.Key.Parent().Parent()
			}
			if show != 0 {
				shows = append(shows, show)
			}
		}
	}
	if len(shows) > 0 {
		_, _ = c.readShowOrders(ctx, shows)
	}
}

// readStoredBatch returns the batch directly. The shared snapshot is an
// optimization for later readers and may be invalidated during hydration.
func (c *Catalog) readStoredBatch(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]storedTitle, error) {
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	out := make(map[core.RatingKey]storedTitle, len(keys))
	var snapshot *searchTitleSnapshots
	if pageTitleSnapshotsEnabled(ctx) && len(keys) > 0 {
		snapshot = c.titleSnapshots(ctx, gen, minute)
		// Concurrent painters of one response can ask for overlapping sets.
		// Assemble each pending batch after the previous batch has published.
		snapshot.batchMu.Lock()
		defer snapshot.batchMu.Unlock()
	}
	seen := make(map[core.RatingKey]bool, len(keys))
	var missing []core.RatingKey
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		if st, ok := c.storedSnapshot(ctx, key, gen, minute); ok {
			out[key] = st
		} else if snapshot == nil || !snapshot.absent[key] {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	if fresh, _ := ctx.Value(freshPageTitleSnapshotsKey{}).(bool); snapshot != nil && !fresh {
		// A response takes the shared cache only when it holds the whole
		// batch, so a batch costs one read or none whatever earlier requests
		// happened to hydrate. Pinned titles stay for the rest of the response.
		if cached, ok := c.cachedStoredBatch(missing, gen, minute); ok {
			snapshot.mu.Lock()
			for key, st := range cached {
				if _, seen := snapshot.titles[key]; !seen {
					pinned := st
					pinned.t = cloneTitle(st.t)
					snapshot.titles[key] = pinned
				}
				out[key] = st
			}
			snapshot.mu.Unlock()
			return out, nil
		}
	}
	query := keyedTitleRows(c.db, qualifiedTitleCols("t")+",t.detail_at", "", "")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(missing))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored []storedTitle
	var items []core.Title
	for rows.Next() {
		var detailAt int64
		st, err := scanTitle(extraScan{rows, []any{&detailAt}})
		if err != nil {
			return nil, err
		}
		if detailAt != 0 {
			st.detailAt = time.Unix(detailAt, 0).UTC()
		}
		st.metaKnown = true
		stored = append(stored, *st)
		items = append(items, st.t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := c.hydrateSlice(ctx, items); err != nil {
		return nil, err
	}
	for i, item := range items {
		stored[i].t = item
		out[item.Key] = stored[i]
	}
	c.rememberStoredSnapshot(ctx, gen, minute, stored)
	if snapshot != nil {
		for _, key := range missing {
			if _, found := out[key]; !found {
				snapshot.absent[key] = true
			}
		}
	}
	return out, nil
}

func decodePosterBrand(raw string) *core.PosterBrand {
	if raw == "" {
		return nil
	}
	var brand core.PosterBrand
	if json.Unmarshal([]byte(raw), &brand) != nil {
		return nil
	}
	return &brand
}

type scanner interface{ Scan(dest ...any) error }

func scanTitle(s scanner, extra ...any) (*storedTitle, error) {
	var st storedTitle
	var key, showKey, attachedSource int64
	var typ, imdb, showTitle, seasonTitle, title, orig, english, sortT, tagline, summary, status, lang, crating, csource, erating, certsRaw string
	var tmdbID, tvdb, showTMDB int64
	var season, episode, year, voteCount, collID, child, leaf, browsable, detail, adult int
	var releasedTS, releaseEpoch, runtimeSec, addedAt, fetchedAt, lastAirTS int64
	var rating, pop float64
	var collName, poster, backdrop, still, logo, brandJSON, playedCreditsScene string
	dest := []any{&key, &typ, &tmdbID, &imdb, &tvdb, &showKey, &showTMDB, &showTitle, &seasonTitle, &season, &episode,
		&title, &orig, &english, &sortT, &tagline, &summary, &year, &releasedTS, &releaseEpoch, &runtimeSec, &status, &lang,
		&crating, &rating, &voteCount, &pop, &poster, &backdrop, &still, &logo, &collID, &collName,
		&child, &leaf, &browsable, &addedAt, &fetchedAt, &detail, &adult, &lastAirTS, &csource, &erating, &certsRaw, &st.t.ManualType, &st.t.ManualSearch, &attachedSource, &st.t.ManualArtwork, &st.t.SummaryLanguage, &st.t.TaglineLanguage, &brandJSON, &playedCreditsScene}
	if err := s.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	t := core.Title{
		Key: core.RatingKey(key), Type: core.MediaType(typ), ManualType: st.t.ManualType, ManualSearch: st.t.ManualSearch, AttachedSource: attachedSource != 0, ManualArtwork: st.t.ManualArtwork,
		IDs:     core.IDs{TMDB: tmdbID, IMDB: imdb, TVDB: tvdb},
		ShowKey: core.RatingKey(showKey), ShowTitle: showTitle, SeasonTitle: seasonTitle,
		Season: season, Episode: episode, Title: title, OriginalTitle: orig, EnglishTitle: english, SortTitle: sortT,
		Tagline: tagline, Summary: summary, SummaryLanguage: st.t.SummaryLanguage, TaglineLanguage: st.t.TaglineLanguage, Year: year, Runtime: time.Duration(runtimeSec) * time.Second,
		Status: status, Language: lang, ContentRating: crating, ContentRatings: decodeCertifications(certsRaw), EnforcementRating: erating, ContentRatingSource: csource, Adult: adult != 0, Rating: rating, VoteCount: voteCount,
		PlayedCreditsScene: playedCreditsScene, PosterBrand: decodePosterBrand(brandJSON), Popularity: pop, PosterPath: poster, BackdropPath: backdrop, StillPath: still, LogoPath: logo,
		CatalogAddedAt: addedAt, CollectionID: int64(collID), CollectionName: collName, ChildCount: child, LeafCount: leaf,
	}
	if t.Type == core.TypeSeason && detail == 0 && t.ManualType != "season" {
		t.SeasonSummaryOnly = true
		t.SeasonSummaryEpisodeCount = child
	}
	if showTMDB != 0 {
		t.ShowIDs.TMDB = showTMDB
	}
	if releasedTS != 0 || releaseEpoch == 1 {
		t.Released = time.Unix(releasedTS, 0).UTC()
		if t.Released.IsZero() {
			t.StoredReleaseTimestamp = releasedTS
		}
		if t.Type == core.TypeEpisode {
			t.EpisodeAirDate = t.Released
		}
	}
	if lastAirTS != 0 {
		t.LastAirDate = time.Unix(lastAirTS, 0).UTC()
	}
	if fetchedAt != 0 {
		t.UpdatedAt = time.Unix(fetchedAt, 0).UTC()
	}
	st.t = t
	st.browsable = browsable != 0
	st.detail = detail != 0
	if fetchedAt != 0 {
		st.fetchedAt = time.Unix(fetchedAt, 0).UTC()
	}
	// Fill ShowIDs imdb/tvdb lazily from the show row when needed by caller.
	return &st, nil
}

// hydrateSlice fills Genres/Studios/Countries/Cast/Directors/Writers/ShowIDs in place.
func (c *Catalog) hydrateSlice(ctx context.Context, items []core.Title) error {
	return c.hydrateTitleFacts(ctx, items, factsFull)
}

func (c *Catalog) hydrateTitleFacts(ctx context.Context, items []core.Title, facts factSet) error {
	if len(items) == 0 {
		return nil
	}
	if err := c.airedCounts(ctx, items); err != nil {
		return err
	}
	now, _ := c.snapshotTimeAndGeneration(ctx)
	if err := c.hydrateMetadataFacts(ctx, items, facts|factAirAdded); err != nil {
		return err
	}
	for i := range items {
		if items[i].Type == core.TypeMovie || items[i].Type == core.TypeEpisode {
			items[i].AddedAt = time.Time{}
			if released := items[i].Released; !released.IsZero() && !released.After(now) {
				items[i].AddedAt = released
			}
		}
	}
	return nil
}

func (c *Catalog) hydrateMetadataFacts(ctx context.Context, items []core.Title, facts factSet) error {
	// Same shape as hydrateHomeRelease: query once per distinct key, but
	// apply each row to EVERY occurrence of that key in the slice. A title
	// can appear on several shelves (in different chunks, too); mapping a
	// key to a single index would leave the other copies unhydrated, and
	// querying per occurrence would hydrate a copy once per chunk it
	// appears in.
	idx := map[core.RatingKey][]int{}
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
	}
	for i := range items {
		items[i].HomeReleaseChecked = false
		items[i].HomeReleased = time.Time{}
		items[i].HomeReleaseFallbackAdmitted = false
	}
	// Large key sets bind one JSON array, so full episode payloads need one
	// fact query rather than a new query for every 200 episodes.
	if err := c.hydrateFactBatch(ctx, items, idx, keys, facts); err != nil {
		return err
	}
	return c.hydrateShows(ctx, items)
}

// hydrateVisibilityFacts fills the facts visibility rules and the release
// gate read (factsVisibility), batched.
func (c *Catalog) hydrateVisibilityFacts(ctx context.Context, items []core.Title) error {
	return c.hydrateFacts(ctx, items, core.VisibilityFacts)
}

// hydrateFacts fills the requested facts in one key-set read. Facts it reads
// must not be on items already.
func (c *Catalog) hydrateFacts(ctx context.Context, items []core.Title, facts core.TitleFacts) error {
	return c.hydrateStoredFacts(ctx, items, factSet(facts))
}

func (c *Catalog) hydrateStoredFacts(ctx context.Context, items []core.Title, facts factSet) error {
	if facts == 0 || len(items) == 0 {
		return nil
	}
	idx := map[core.RatingKey][]int{}
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		if facts&factSet(core.FactHomeRelease) != 0 {
			items[i].HomeReleaseChecked = false
			items[i].HomeReleased = time.Time{}
			items[i].HomeReleaseFallbackAdmitted = false
		}
	}
	return c.hydrateFactBatch(ctx, items, idx, keys, facts)
}

// hydrateRankSlice is hydrateSlice for a ranking window
// (core.WithRankingCandidates): facts and the credits a ranking reads, no
// alternative titles or trailers. The titles are partial: never cache them.
func (c *Catalog) hydrateRankSlice(ctx context.Context, items []core.Title, facts core.TitleFacts) error {
	if len(items) == 0 {
		return nil
	}
	if err := c.airedCounts(ctx, items); err != nil {
		return err
	}
	idx := map[core.RatingKey][]int{}
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		items[i].HomeReleaseChecked = false
		items[i].HomeReleased = time.Time{}
		items[i].HomeReleaseFallbackAdmitted = false
	}
	if err := c.hydrateFactBatch(ctx, items, idx, keys, factSet(facts|core.FactHomeRelease)|factRankCredits); err != nil {
		return err
	}
	if err := c.hydrateShows(ctx, items); err != nil {
		return err
	}
	return c.applyHydratedAdded(ctx, items)
}

// hydrateListSlice is hydrateSlice for titles shown as list items
// (factsList, no trailers). The titles are partial: never cache them.
func (c *Catalog) hydrateListSlice(ctx context.Context, items []core.Title) error {
	if len(items) == 0 {
		return nil
	}
	if err := c.airedCounts(ctx, items); err != nil {
		return err
	}
	idx := map[core.RatingKey][]int{}
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		items[i].HomeReleaseChecked = false
		items[i].HomeReleased = time.Time{}
		items[i].HomeReleaseFallbackAdmitted = false
	}
	if err := c.hydrateFactBatch(ctx, items, idx, keys, factsList); err != nil {
		return err
	}
	if err := c.hydrateShows(ctx, items); err != nil {
		return err
	}
	return c.applyHydratedAdded(ctx, items)
}

type seriesIdentity struct {
	title, contentRating, enforcementRating string
	certifications                          map[string]string
	imdb, original, english                 string
	tvdb                                    int64
	year, episodeCount                      int
	keywords                                []string
	altTitles                               []string
	seasonCounts                            map[int]int
	seasonCountThrough                      int
}

type creditFact struct {
	person core.Person
	kind   string
	ord    int64
}

// factSet is which facts hydrateFactBatch reads: the visibility facts
// (core.TitleFacts, one bit each) plus credits and alternative titles.
// A search reads its candidate window's rows with only the facts the
// active policy decides by, and only the page that survives in full.
type factSet uint16

const (
	factCredits     factSet = 1 << (8 + iota) // every credit
	factListCredits                           // what a list item shows: three cast members, the directors and writers
	factAltTitles
	// factRowCredits is what an export row shows: the names of the
	// directors and the first three cast members, no people join.
	factRowCredits
	// factRankCredits is what a taste ranking reads (core.RankCast and
	// the others): every director and the first cast, writers and crew in
	// credit order, with every credit tied at the cut.
	factRankCredits
	factTrailers
	factEpisodeAirLoaded // episode air date was joined to the title row
	factAirAdded         // project container dates in the same query as title facts
)

const (
	factsVisibility = factSet(core.VisibilityFacts)
	factsFull       = factsVisibility | factCredits | factAltTitles | factTrailers
	// factsList is what a list item shows: no keywords or alternative titles.
	factsList = factSet(core.FactGenres|core.FactStudios|core.FactCountries|core.FactHomeRelease) | factListCredits
)

// listCast is the cast a list item shows (Plex: three).
const listCast = 3

const episodeAirStampSQL = "COALESCE(p.air_ts,CASE WHEN e.earliest_ts=t.released_ts THEN 0 ELSE t.released_ts END)"

func (c *Catalog) readTitleFactRows(ctx context.Context, items []core.Title, idx map[core.RatingKey][]int, args []any, set factSet, visit func(titleFactRow) error) error {
	var now time.Time
	if set&factAirAdded != 0 {
		now, _ = c.snapshotTimeAndGeneration(ctx)
	}
	return c.readTitleFactRowsAt(ctx, now, items, idx, args, set, visit)
}

func (c *Catalog) readTitleFactRowsAt(ctx context.Context, now time.Time, items []core.Title, idx map[core.RatingKey][]int, args []any, set factSet, visit func(titleFactRow) error) error {
	keys := args
	if set&factAirAdded != 0 {
		// Where all of them are known, the query has less to do.
		var containers []core.RatingKey
		late := false
		for _, arg := range keys {
			key, _ := arg.(int64)
			if at := idx[core.RatingKey(key)]; len(at) > 0 && items[at[0]].CountsLate {
				late = true // its episodes would have to be read now
			} else if len(at) > 0 && (items[at[0]].Type == core.TypeShow || items[at[0]].Type == core.TypeSeason) {
				containers = append(containers, core.RatingKey(key))
			}
		}
		aired, rest, err := c.showAddedTimes(ctx, containers, now)
		if err != nil {
			return err
		}
		if late && len(rest) > 0 {
			times, err := readAirAddedTimes(ctx, c.metadataReader(ctx), c.airAddedProjection(), rest, now)
			if err != nil {
				return err
			}
			for _, key := range rest {
				aired[key] = times[key]
			}
			rest = nil
		}
		if len(rest) == 0 {
			set &^= factAirAdded
			for show, date := range aired {
				stamp := ""
				if !date.IsZero() {
					stamp = strconv.FormatInt(date.Unix(), 10)
				}
				if err := visit(titleFactRow{key: show, tag: "air_added", a: stamp}); err != nil {
					return err
				}
			}
		}
	}
	pg := store.DialectOf(c.db) == store.Postgres
	var ph string
	if pg {
		ph, args = c.hydrationKeys(keys)
	} else {
		_, args = c.jsonHydrationKeys(keys)
	}
	const sqliteKeys = "requested AS r"
	// The first part names the columns the outer select reads.
	var parts []string
	part := func(key, tag, a, b, c, d, e, f, g, extra, from string, theatrical ...string) {
		cinema := "''"
		if len(theatrical) != 0 {
			cinema = theatrical[0]
		}
		if len(parts) == 0 {
			parts = append(parts, `SELECT `+key+`, `+tag+` AS tag, `+a+` AS a, `+b+` AS b, `+c+` AS c, `+d+` AS d, `+e+` AS e, `+f+` AS f, `+g+` AS g, `+extra+` AS extra, `+cinema+` AS cinema FROM `+from)
			return
		}
		parts = append(parts, `SELECT `+key+`, `+tag+`, `+a+`, `+b+`, `+c+`, `+d+`, `+e+`, `+f+`, `+g+`, `+extra+`, `+cinema+` FROM `+from)
	}
	var batchKeys []core.RatingKey
	if pg {
		batchKeys = make([]core.RatingKey, len(keys))
		for i, key := range keys {
			batchKeys[i] = core.RatingKey(key.(int64))
		}
	}
	batchJSON := ""
	if pg {
		batchJSON = ratingKeyJSON(batchKeys)
	}
	keyedParts := make(map[int][]any)
	// An array of keys supplies a single index condition, without turning
	// the JSON values into a join that can scan an entire fact table.
	keyedWhere := func(col string, keyList []core.RatingKey) string {
		keyedParts[len(parts)] = []any{ratingKeyJSON(keyList)}
		return col + " = ANY(ARRAY(SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))))"
	}

	const airJoins = ` LEFT JOIN catalog_episode_provider_air p ON p.key=t.key LEFT JOIN catalog_episode_release e ON e.key=t.key`
	const airStamp = "CAST(" + episodeAirStampSQL + " AS TEXT)"
	const sqliteTitles = sqliteKeys + ` CROSS JOIN catalog_titles t NOT INDEXED ON t.key=r.key`
	episodeAir := set&factEpisodeAirLoaded == 0
	added := set&factAirAdded != 0
	if !pg && episodeAir && added {
		// A full hydration needs both projections, on disjoint title
		// types. Reuse the title lookup and evaluate only its projection.
		keyedParts[len(parts)] = airAddedArgs(now)
		addedStamp := "COALESCE(CAST((" + c.airAddedProjection() + ") AS TEXT),'')"
		tag := "CASE WHEN t.type='episode' THEN 'episode_air' ELSE 'air_added' END"
		stamp := "CASE WHEN t.type='episode' THEN " + airStamp + " ELSE " + addedStamp + " END"
		part("t.key", tag, stamp, "''", "''", "''", "''", "''", "''", "''",
			sqliteTitles+airJoins+` WHERE t.type IN ('episode','show','season')`)
		episodeAir, added = false, false
	}
	if episodeAir {
		if pg {
			var episodes []core.RatingKey
			for _, arg := range keys {
				key := core.RatingKey(arg.(int64))
				if items[idx[key][0]].Type == core.TypeEpisode {
					episodes = append(episodes, key)
				}
			}
			if len(episodes) > 0 {
				part("t.key", "'episode_air'", airStamp, "''", "''", "''", "''", "''", "''", "''",
					`catalog_titles t`+airJoins+` WHERE t.type='episode' AND `+keyedWhere("t.key", episodes))
			}
		} else {
			// Force rowid probes for the page keys. SQLite can otherwise
			// prefer a type index and walk every episode in the catalogue.
			part("t.key", "'episode_air'", airStamp, "''", "''", "''", "''", "''", "''", "''",
				sqliteTitles+airJoins+` WHERE t.type='episode'`)
		}
	}
	if added {
		stamp := "COALESCE(CAST((" + c.airAddedProjection() + ") AS TEXT),'')"
		from := sqliteTitles + ` WHERE t.type IN ('show','season')`
		bind := airAddedArgs(now)
		if pg {
			from = pgKeySource + ` CROSS JOIN LATERAL (
				SELECT key, type, show_key, season, release_known, released_ts
				FROM catalog_titles WHERE key=keys.key OFFSET 0
			) t WHERE t.type IN ('show','season')`
			bind = append(bind, batchJSON)
		}
		keyedParts[len(parts)] = bind
		part("t.key", "'air_added'", stamp, "''", "''", "''", "''", "''", "''", "''", from)
	}
	if set&factTrailers != 0 {
		from := sqliteKeys + ` CROSS JOIN catalog_remote_trailers ON catalog_remote_trailers.key=r.key`
		if pg {
			from = `catalog_remote_trailers WHERE ` + keyedWhere("key", batchKeys)
		}
		part("catalog_remote_trailers.key", "'trailer'", "name", "url", "''", "''", "''", "''", "''", "''", from)
	}
	array, tuple := "json_group_array", "json_array"
	if pg {
		array, tuple = "json_agg", "json_build_array"
	}
	// Pack one indexed key range at a time. A batch-wide GROUP BY can sort
	// or scan the fact table; the existence probe skips empty aggregates.
	sqliteGroup := func(tag, packed, from, exists string) {
		part("r.key", tag, "(SELECT "+packed+" FROM "+from+")", "''", "''", "''", "''", "''", "''", "''",
			sqliteKeys+" WHERE EXISTS (SELECT 1 FROM "+exists+")")
	}
	group := func(tag, col, table string) {
		packed := "CAST(" + array + "(" + col + ") AS TEXT)"
		if pg {
			// Keep the aggregation inside each indexed key lookup. An IN
			// semi-join can scan and hash the entire fact table.
			keyedParts[len(parts)] = []any{batchJSON}
			from := pgKeySource + " CROSS JOIN LATERAL (SELECT " + packed +
				" AS value FROM " + table + " WHERE key=keys.key GROUP BY key) fact"
			part("keys.key", tag, "fact.value", "''", "''", "''", "''", "''", "''", "''", from)
			return
		}
		from := table + " WHERE key=r.key"
		sqliteGroup(tag, packed, from, from)
	}
	if set&factSet(core.FactGenres) != 0 {
		group("'genres'", "genre", "catalog_genres")
	}
	if set&factSet(core.FactStudios) != 0 {
		group("'studios'", "studio", "catalog_studios")
	}
	if set&factSet(core.FactCountries) != 0 {
		group("'countries'", "country", "catalog_countries")
	}
	if set&factSet(core.FactHomeRelease) != 0 {
		from := sqliteKeys + ` CROSS JOIN catalog_home_release h ON h.key=r.key CROSS JOIN catalog_titles t ON t.key=h.key`
		if pg {
			// Drive both primary-key lookups from the request keys. A plain
			// IN filter lets PostgreSQL scan the release table for a batch.
			from = pgKeySource + `
				CROSS JOIN LATERAL (
					SELECT key, checked, earliest_ts, fallback_admitted, theatrical
					FROM catalog_home_release WHERE key=keys.key OFFSET 0
				) h
				CROSS JOIN LATERAL (
					SELECT released_ts, year, primary_released_ts
					FROM catalog_titles WHERE key=h.key OFFSET 0
				) t`
			keyedParts[len(parts)] = []any{batchJSON}
		}
		part("h.key", "'home'", "CAST(h.checked AS TEXT)", "CAST(h.earliest_ts AS TEXT)", "CAST(h.fallback_admitted AS TEXT)", "CAST(t.released_ts AS TEXT)", "CAST(t.year AS TEXT)", "CAST("+firstScreeningSQL+" AS TEXT)", "CAST("+homeVideoSQL+" AS TEXT)", "CAST(t.primary_released_ts AS TEXT)", from, "CAST(h.theatrical AS TEXT)||'|'||CAST(COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=h.key AND kind=3),0) AS TEXT)||'|'||CAST(COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=h.key AND kind="+strconv.Itoa(homeListedKind)+"),0) AS TEXT)")
	}
	if set&factSet(core.FactKeywords) != 0 {
		group("'keywords'", "keyword", "catalog_keywords")
	}
	if set&factAltTitles != 0 {
		group("'alternatives'", "title", "catalog_alt_titles")
	}
	creditColumns := "key, person_tmdb, name, role, kind, ord, thumb, provider_id"
	creditFilter := ""
	if set&factListCredits != 0 && set&factCredits == 0 {
		// A list item names no other crew (plex convert: Director, Writer, Role).
		creditFilter = `(c.kind IN ('director','writer') OR (c.kind='cast' AND c.ord<` + strconv.Itoa(listCast) + `))`
	}
	if set&(factCredits|factListCredits|factRankCredits) != 0 {
		rank := set&(factCredits|factListCredits) == 0
		if rank {
			// Keep every credit tied at the cut. The same credit ordering
			// below is used for full titles and ranking candidates.
			creditColumns += ", RANK() OVER (PARTITION BY key, kind ORDER BY ord) AS rk"
			creditFilter = `c.kind='director' OR (c.kind='writer' AND c.rk<=` + strconv.Itoa(core.RankWriters) + `) OR (c.kind='crew' AND c.rk<=` + strconv.Itoa(core.RankCrew) + `) OR (c.kind NOT IN ('director','writer','crew') AND c.rk<=` + strconv.Itoa(core.RankCast) + `)`
		}
		// A list item names nobody's IMDb number. Each would be a page of another table.
		numbers := rank || set&factCredits != 0
		imdb := "''"
		if numbers {
			imdb = "COALESCE(p.imdb,'')"
		}
		fields := tuple + "(c.kind,c.name,c.role,c.thumb,CAST(c.person_tmdb AS TEXT)," + imdb + ",CAST(c.ord AS TEXT),c.provider_id)"
		if pg {
			// Probe credits by title and people by ID, keeping both lookups
			// correlated so planning stays bounded by the requested keys.
			keyedParts[len(parts)] = []any{batchJSON}
			creditFrom := pgKeySource + " CROSS JOIN LATERAL (SELECT " + creditColumns + `
				FROM catalog_credits WHERE key=keys.key OFFSET 0) c`
			if numbers {
				creditFrom += ` LEFT JOIN LATERAL (
						SELECT imdb FROM catalog_people WHERE person_tmdb=c.person_tmdb OFFSET 0
					) p ON TRUE`
			}
			if creditFilter != "" {
				creditFrom += " WHERE " + creditFilter
			}
			packed := "CAST(" + array + "(" + fields + " ORDER BY c.kind,c.ord,c.person_tmdb,c.role,c.name,c.thumb,c.provider_id) AS TEXT)"
			part("c.key", "'credits'", packed, "''", "''", "''", "''", "''", "''", "''", creditFrom+" GROUP BY c.key")
		} else {
			creditFrom := `catalog_credits c WHERE c.key=r.key`
			if numbers {
				creditFrom = `catalog_credits c LEFT JOIN catalog_people p ON p.person_tmdb=c.person_tmdb WHERE c.key=r.key`
			}
			exists := `catalog_credits c WHERE c.key=r.key`
			if rank {
				// Rank only this title's credits and keep all ties at the cut.
				creditFrom = "(SELECT " + creditColumns + ` FROM catalog_credits WHERE key=r.key)
					c LEFT JOIN catalog_people p ON p.person_tmdb=c.person_tmdb WHERE ` + creditFilter
			} else if creditFilter != "" {
				creditFrom += " AND " + creditFilter
				exists += " AND " + creditFilter
			}
			// The decoder already orders the credits per title.
			sqliteGroup("'credits'", array+"("+fields+")", creditFrom, exists)
		}
	} else if set&factRowCredits != 0 {
		from := sqliteKeys + ` CROSS JOIN catalog_credits ON catalog_credits.key=r.key WHERE `
		if pg {
			from = `catalog_credits WHERE key IN (` + ph + `) AND `
		}
		from += `(kind='director' OR (kind='cast' AND ord<` + strconv.Itoa(listCast) + `))`
		part("catalog_credits.key", "'credit'", "kind", "name", "''", "''", "CAST(person_tmdb AS TEXT)", "''", "CAST(ord AS TEXT)", "''", from)
	}
	if len(parts) == 0 {
		return nil
	}
	q := "SELECT key, tag, a, b, c, d, e, f, g, extra, cinema FROM (\n" + strings.Join(parts, "\nUNION ALL\n") + "\n) AS facts"
	bound := make([]any, 0, len(args)*len(parts))
	if !pg {
		// All SQLite arms reuse the same distinct request keys and one bind.
		q = "WITH requested(key) AS MATERIALIZED (SELECT value FROM json_each(?))\n" + q
		bound = append(bound, args...)
	}
	for i := range parts {
		partArgs, keyed := keyedParts[i]
		if !keyed && pg {
			partArgs = args
		}
		bound = append(bound, partArgs...)
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), q, bound...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var fact titleFactRow
		if err := rows.Scan(&fact.key, &fact.tag, &fact.a, &fact.b, &fact.c, &fact.d, &fact.e, &fact.f, &fact.g, &fact.extra, &fact.cinema); err != nil {
			return err
		}
		if err := visit(fact); err != nil {
			return err
		}
	}
	return rows.Err()
}

type titleFactRow struct {
	key                                     core.RatingKey
	tag, a, b, c, d, e, f, g, extra, cinema string
}

func (c *Catalog) hydrateFactBatch(ctx context.Context, items []core.Title, idx map[core.RatingKey][]int, args []any, set factSet) error {
	credits := map[core.RatingKey][]creditFact{}
	touched := map[core.RatingKey]bool{}
	// Share immutable strings within this batch. The map dies with the
	// batch, so it cannot keep strings from evicted snapshots alive.
	stringsByValue := make(map[string]string)
	intern := func(value string) string {
		if shared, ok := stringsByValue[value]; ok {
			return shared
		}
		stringsByValue[value] = value
		return value
	}
	visit := func(fact titleFactRow) error {
		k, tag := fact.key, fact.tag
		a, b, ccol, d, e, f, g, extra, cinema := fact.a, fact.b, fact.c, fact.d, fact.e, fact.f, fact.g, fact.extra, fact.cinema
		touched[k] = true
		switch tag {
		case "air_added":
			var date time.Time
			if stamp, err := strconv.ParseInt(a, 10, 64); err == nil {
				date = time.Unix(stamp, 0).UTC()
			}
			for _, i := range idx[k] {
				items[i].AddedAt = date
			}
		case "episode_air":
			stamp, _ := strconv.ParseInt(a, 10, 64)
			var date time.Time
			if stamp != 0 {
				date = time.Unix(stamp, 0).UTC()
			}
			for _, i := range idx[k] {
				items[i].EpisodeAirDate = date
			}
		case "trailer":
			for _, i := range idx[k] {
				items[i].RemoteTrailerName, items[i].RemoteTrailerURL = a, b
			}
		case "genres", "keywords", "alternatives", "studios", "countries":
			var values []string
			if err := json.Unmarshal([]byte(a), &values); err != nil {
				return err
			}
			for i := range values {
				values[i] = intern(values[i])
			}
			for _, i := range idx[k] {
				switch tag {
				case "genres":
					items[i].Genres = append(items[i].Genres, values...)
				case "keywords":
					items[i].Keywords = append(items[i].Keywords, values...)
				case "alternatives":
					items[i].AlternativeTitles = append(items[i].AlternativeTitles, values...)
				case "studios":
					items[i].Studios = append(items[i].Studios, values...)
				case "countries":
					items[i].Countries = append(items[i].Countries, values...)
				}
			}
		case "credits":
			var packed [][8]string
			if err := json.Unmarshal([]byte(a), &packed); err != nil {
				return err
			}
			for _, fields := range packed {
				pid, _ := strconv.ParseInt(fields[4], 10, 64)
				ord, _ := strconv.ParseInt(fields[6], 10, 64)
				credits[k] = append(credits[k], creditFact{kind: fields[0], ord: ord, person: core.Person{
					TMDB: pid, IMDB: intern(fields[5]), ID: intern(fields[7]), Name: intern(fields[1]), Role: intern(fields[2]), ThumbPath: intern(fields[3]),
				}})
			}
		case "credit":
			pid, _ := strconv.ParseInt(e, 10, 64)
			ord, _ := strconv.ParseInt(g, 10, 64)
			credits[k] = append(credits[k], creditFact{kind: a, ord: ord, person: core.Person{TMDB: pid, IMDB: intern(f), ID: intern(extra), Name: intern(b), Role: intern(ccol), ThumbPath: intern(d)}})
		case "home":
			checked, _ := strconv.Atoi(a)
			earliest, _ := strconv.ParseInt(b, 10, 64)
			admitted, _ := strconv.Atoi(ccol)
			released, _ := strconv.ParseInt(d, 10, 64)
			year, _ := strconv.Atoi(e)
			screening, _ := strconv.ParseInt(f, 10, 64)
			homeVideo, _ := strconv.ParseInt(g, 10, 64)
			primary, _ := strconv.ParseInt(extra, 10, 64)
			theatrical, dates, _ := strings.Cut(cinema, "|")
			ordinary, listed, _ := strings.Cut(dates, "|")
			for _, i := range idx[k] {
				if primary != 0 {
					items[i].PrimaryReleased = time.Unix(primary, 0).UTC()
				}
				items[i].HomeVideoReleased = time.Time{}
				items[i].TheatricalReleaseKnown, items[i].NoCinemaRelease = theatrical == "1", theatrical == "0"
				items[i].CinemaReleased, items[i].HomeListedAt = unixDate(ordinary), unixDate(listed)
				if homeVideo != 0 {
					items[i].HomeVideoReleased = time.Unix(homeVideo, 0).UTC()
				}
				if screening != 0 {
					items[i].FirstPublicScreening = time.Unix(screening, 0).UTC()
				}
				items[i].Released = time.Time{}
				if released != 0 {
					items[i].Released = time.Unix(released, 0).UTC()
				}
				items[i].Year = year
				items[i].HomeReleaseChecked = checked != 0
				items[i].HomeReleaseFallbackAdmitted = admitted != 0
				if earliest != 0 {
					items[i].HomeReleased = time.Unix(earliest, 0).UTC()
				}
			}
		}
		return nil
	}
	args, err := c.applyProgressReleaseFacts(ctx, items, idx, args, set, visit)
	if err != nil {
		return err
	}
	if len(args) > 0 {
		if err := c.readPageLibraryFacts(ctx, items, idx, args, set, visit); err != nil {
			return err
		}
	}
	for key := range touched {
		for _, i := range idx[key] {
			items[i].Genres = uniqueStrings(items[i].Genres)
			items[i].Keywords = uniqueStrings(items[i].Keywords)
			sort.Strings(items[i].Genres)
			sort.Strings(items[i].Keywords)
			sort.Strings(items[i].AlternativeTitles)
			sort.Strings(items[i].Studios)
			sort.Strings(items[i].Countries)
		}
	}
	for key, list := range credits {
		// Credits tied on order keep the credit key's order (person, then
		// role): SQLite reads one title's credits in it, and a ranking
		// window cuts its lists the same way on either database.
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].kind != list[j].kind {
				return list[i].kind < list[j].kind
			}
			if list[i].ord != list[j].ord {
				return list[i].ord < list[j].ord
			}
			if list[i].person.TMDB != list[j].person.TMDB {
				return list[i].person.TMDB < list[j].person.TMDB
			}
			return list[i].person.Role < list[j].person.Role
		})
		for _, fact := range list {
			for _, i := range idx[key] {
				switch fact.kind {
				case "director":
					items[i].Directors = append(items[i].Directors, fact.person)
				case "writer":
					items[i].Writers = append(items[i].Writers, fact.person)
				case "crew":
					items[i].Crew = append(items[i].Crew, fact.person)
				default:
					items[i].Cast = append(items[i].Cast, fact.person)
				}
			}
		}
	}
	return nil
}

func (c *Catalog) hydrateShows(ctx context.Context, items []core.Title) error {
	shows := map[core.RatingKey]*seriesIdentity{}
	seasonCountThrough := map[core.RatingKey]int{}
	var showArgs []any
	for i := range items {
		if k := items[i].ShowKey; k != 0 && shows[k] == nil {
			shows[k] = &seriesIdentity{}
			showArgs = append(showArgs, int64(k))
		}
		if items[i].Type == core.TypeEpisode && items[i].Season > 1 && items[i].Episode > 0 {
			key := items[i].ShowKey
			seasonCountThrough[key] = max(seasonCountThrough[key], items[i].Season)
		}
		if items[i].Type == core.TypeEpisode && items[i].Season == 1 && items[i].Episode > 0 {
			items[i].AbsoluteEpisode = items[i].Episode
		}
	}
	if len(shows) == 0 {
		return nil
	}
	if err := c.loadSeriesIdentities(ctx, showArgs, seasonCountThrough, shows); err != nil {
		return err
	}
	for i := range items {
		show := shows[items[i].ShowKey]
		if show == nil {
			continue
		}
		if len(items[i].Keywords) == 0 && len(show.keywords) > 0 && (items[i].Type == core.TypeSeason || items[i].Type == core.TypeEpisode) {
			items[i].Keywords = uniqueStrings(append([]string(nil), show.keywords...))
		}
		if items[i].ShowTitle == "" && show.title != "" {
			items[i].ShowTitle = show.title
		}
		// Seasons and episodes take their series' rating, so a rating cap
		// (content_rating_rank) admits them as it admits the series.
		if items[i].ContentRating == "" && show.contentRating != "" && (items[i].Type == core.TypeEpisode || items[i].Type == core.TypeSeason) {
			items[i].ContentRating = show.contentRating
		}
		if len(items[i].ContentRatings) == 0 && len(show.certifications) > 0 && (items[i].Type == core.TypeEpisode || items[i].Type == core.TypeSeason) {
			items[i].ContentRatings = maps.Clone(show.certifications)
		}
		if items[i].EnforcementRating == "" && (items[i].Type == core.TypeEpisode || items[i].Type == core.TypeSeason) {
			if enf := contentrating.EffectiveEnforcement(show.enforcementRating, items[i].ContentRating, items[i].Adult, show.keywords); enf != "" {
				items[i].EnforcementRating = enf
			}
		}
		if items[i].Type == core.TypeEpisode && show.episodeCount > 0 {
			items[i].ShowEpisodeCount = show.episodeCount
		}
		if items[i].ShowYear == 0 {
			items[i].ShowYear = show.year
		}
		if len(show.altTitles) > 0 {
			items[i].ShowAlternativeTitles = append([]string(nil), show.altTitles...)
		}
		if show.original != "" {
			items[i].ShowOriginalTitle = show.original
		}
		if show.english != "" {
			items[i].ShowEnglishTitle = show.english
		}
		if items[i].ShowIDs.IMDB == "" {
			items[i].ShowIDs.IMDB = show.imdb
		}
		if items[i].ShowIDs.TVDB == 0 {
			items[i].ShowIDs.TVDB = show.tvdb
		}
		// Number episodes from the series start. An episode stays unnumbered
		// when an earlier season is missing or has no known count.
		seasons := show.seasonCounts
		t := &items[i]
		if t.Type != core.TypeEpisode {
			continue
		}
		if t.Season > 1 && t.Episode > 0 && seasons != nil {
			total := 0
			for s := 1; s < t.Season; s++ {
				if seasons[s] <= 0 {
					total = -1
					break
				}
				total += seasons[s]
			}
			// TMDB splits some anime into story-arc seasons that keep absolute
			// episode numbers ("One Piece" season 18 = episodes 749-803). There
			// the in-season number is already counted from the series start: it
			// exceeds the season's own episode count, so adding the prior
			// seasons' total again double-counts it (749 -> 1497). A normal
			// per-season index never exceeds its season's count, and requiring
			// it to pass the prior seasons' total too keeps an airing season
			// whose count lags (E9 of 8 listed) on the per-season path.
			if own := seasons[t.Season]; own > 0 && t.Episode > own && t.Episode > total {
				t.AbsoluteEpisode = t.Episode
			} else if total >= 0 {
				t.AbsoluteEpisode = total + t.Episode
			}
		}
		if t.ShowEpisodeCount > 0 && t.AbsoluteEpisode > t.ShowEpisodeCount {
			t.ShowEpisodeCount = t.AbsoluteEpisode
		}
	}
	return nil
}

type seriesIdentityMemo struct {
	mu    sync.Mutex
	shows map[core.RatingKey]*seriesIdentity
}

func (c *Catalog) loadSeriesIdentities(ctx context.Context, showArgs []any, seasonCountThrough map[core.RatingKey]int, shows map[core.RatingKey]*seriesIdentity) error {
	showArgs = c.applyProgressSeriesIdentities(ctx, showArgs, seasonCountThrough, shows)
	if len(showArgs) == 0 {
		return ctx.Err()
	}
	if !reqmemo.Active(ctx) {
		return c.querySeriesIdentities(ctx, showArgs, seasonCountThrough, shows)
	}
	_, generation := c.snapshotTimeAndGeneration(ctx)
	if ctx.Value(searchLeafFactsKey{}) != nil {
		// A write during fallback can change both season counts and safety
		// facts. Do not reuse the preloaded series across that write.
		generation = c.WriteGeneration()
	}
	memo, err := reqmemo.Snapshot(ctx, fmt.Sprintf("catalog:series-identity:%p:%d", c, generation), func() (*seriesIdentityMemo, error) {
		return &seriesIdentityMemo{shows: make(map[core.RatingKey]*seriesIdentity)}, nil
	})
	if err != nil {
		return err
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	missing := showArgs[:0]
	for _, arg := range showArgs {
		key := core.RatingKey(arg.(int64))
		if previous := memo.shows[key]; previous != nil && previous.seasonCountThrough >= seasonCountThrough[key] {
			shows[key] = previous
		} else {
			missing = append(missing, arg)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := c.querySeriesIdentities(ctx, missing, seasonCountThrough, shows); err != nil {
		return err
	}
	for _, arg := range missing {
		key := core.RatingKey(arg.(int64))
		if previous := memo.shows[key]; previous == nil || previous.seasonCountThrough < shows[key].seasonCountThrough {
			memo.shows[key] = shows[key]
		}
	}
	return nil
}

func (c *Catalog) querySeriesIdentities(ctx context.Context, showArgs []any, seasonCountThrough map[core.RatingKey]int, shows map[core.RatingKey]*seriesIdentity) error {
	array, tuple := "json_group_array", "json_array"
	if store.DialectOf(c.db) == store.Postgres {
		array, tuple = "json_agg", "json_build_array"
	}
	snapshot := func(values, source string) string {
		return "COALESCE(CAST((SELECT " + array + "(" + values + ") FROM " + source + ") AS TEXT),'[]')"
	}
	wanted := make([][2]int64, 0, len(showArgs))
	for _, arg := range showArgs {
		key := core.RatingKey(arg.(int64))
		wanted = append(wanted, [2]int64{int64(key), int64(seasonCountThrough[key])})
	}
	encoded, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	showSource := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		showSource = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
	}
	seasonRows := "catalog_titles s" + c.indexedBy("catalog_titles_show_seasons")
	// Absolute numbering only needs the current season and its predecessors.
	// Read that indexed prefix once for each distinct series on the page.
	seasonCounts := "CASE WHEN wanted.through_season>0 THEN " +
		snapshot(tuple+"(s.key,s.season,s.child_count)", seasonRows+" WHERE s.type='season' AND s.season>0 AND s.season<=wanted.through_season AND s.show_key=wanted.key AND (wanted.key>=5000000000000000 OR s.key<5000000000000000)") +
		" ELSE '[]' END"
	// Recover a show's total episodes from its canonical season rows when
	// leaf_count is 0 (e.g. wiped by an earlier non-TMDB provider refresh),
	// ignoring allocated alternate-order seasons and zero-count TVDB manifest
	// stubs while still treating incomplete/gapped season sets as unknown (0).
	canonicalSeason := "s.type='season' AND s.season>0 AND s.show_key=wanted.key AND (wanted.key>=5000000000000000 OR (s.key<5000000000000000 AND NOT (s.tmdb_id=0 AND s.tvdb>0 AND s.child_count<=0)))"
	leafTotal := "CASE WHEN COALESCE(t.leaf_count,0)>0 THEN t.leaf_count " +
		"WHEN NOT EXISTS (SELECT 1 FROM " + seasonRows + " WHERE " + canonicalSeason + " AND s.child_count<=0) " +
		"THEN COALESCE((SELECT SUM(s.child_count) FROM " + seasonRows + " WHERE " + canonicalSeason + "),0) ELSE 0 END"
	q := `WITH wanted(key,through_season) AS (` + showSource + `)
SELECT wanted.key,COALESCE(t.imdb,''),COALESCE(t.tvdb,0),COALESCE(t.year,0),COALESCE(t.original_title,''),
	COALESCE(t.title,''),COALESCE(t.content_rating,''),COALESCE(t.english_title,''),COALESCE(t.enforcement_rating,''),COALESCE(t.certifications,''),` + leafTotal + `,
	` + snapshot("keyword", "catalog_keywords WHERE key=wanted.key") + ", " +
		snapshot("title", "catalog_alt_titles WHERE key=wanted.key") + ", " + seasonCounts +
		" FROM wanted LEFT JOIN catalog_titles t ON t.key=wanted.key"
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), q, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var row seriesIdentity
		var certs string
		var keywords, alternatives, seasons []byte
		if err = rows.Scan(&key, &row.imdb, &row.tvdb, &row.year, &row.original, &row.title, &row.contentRating,
			&row.english, &row.enforcementRating, &certs, &row.episodeCount, &keywords, &alternatives, &seasons); err != nil {
			return err
		}
		row.certifications = decodeCertifications(certs)
		if err = json.Unmarshal(keywords, &row.keywords); err != nil {
			return err
		}
		if err = json.Unmarshal(alternatives, &row.altTitles); err != nil {
			return err
		}
		row.seasonCountThrough = seasonCountThrough[key]
		if row.seasonCountThrough > 0 {
			var pairs [][3]int64
			if err = json.Unmarshal(seasons, &pairs); err != nil {
				return err
			}
			if len(pairs) != 0 {
				row.seasonCounts = make(map[int]int, len(pairs))
				// The old ordered aggregate kept the highest key for a
				// duplicate season number. Keep that tie break in this
				// keyed batch without sorting catalog_titles in SQL.
				bestKey := make(map[int]int64, len(pairs))
				for _, pair := range pairs {
					season := int(pair[1])
					if previous, ok := bestKey[season]; !ok || pair[0] > previous {
						bestKey[season] = pair[0]
						row.seasonCounts[season] = int(pair[2])
					}
				}
			}
		}
		sort.Strings(row.keywords)
		sort.Strings(row.altTitles)
		shows[key] = &row
	}
	return rows.Err()
}

func (c *Catalog) applyHydratedAdded(ctx context.Context, items []core.Title) error {
	now, generation := c.snapshotTimeAndGeneration(ctx)
	needsAir := false
	for i := range items {
		switch items[i].Type {
		case core.TypeShow, core.TypeSeason:
			needsAir = true
		default:
			if !items[i].Released.IsZero() && !items[i].Released.After(now) {
				items[i].AddedAt = items[i].Released
			}
		}
	}
	if !needsAir {
		return nil
	}
	return c.applyAirAddedTimes(ctx, items, now, generation)
}

// scanPairs applies each (key, value) row to every slice index registered
// for that key in idx, so duplicated titles are hydrated exactly once per
// occurrence.
func (c *Catalog) scanPairs(ctx context.Context, q string, args []any, apply func(i int, v string), idx map[core.RatingKey][]int) error {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		var v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		for _, i := range idx[core.RatingKey(k)] {
			apply(i, v)
		}
	}
	return rows.Err()
}

func keyArgs(items []core.Title) []any {
	args := make([]any, len(items))
	for i := range items {
		args[i] = int64(items[i].Key)
	}
	return args
}
func placeholders(n int) string {
	return store.Placeholders(n)
}

type upsertOpts struct {
	softcore bool
	// An import stamps detail freshness when it changes the title. A live
	// metadata fetch also renews freshness when it confirms existing data.
	detailImport  bool
	checkIdentity bool // provider records must agree with existing standard IDs
	ownerWrite    bool
	deferShortFTS bool
	postgres      bool
	// preserveDetailed keeps a delayed source snapshot from overwriting details
	// that completed after the snapshot was queued. Enforced by the UPSERT.
	preserveDetailed bool

	browsable bool // request browsable (added_at set if newly browsable)
	detail    bool
	// airDates: the payload is authoritative for the title's air date even
	// though it is not a detail fetch. Season and episode air dates come
	// only from TMDB's show and season payloads, so a date that is added,
	// moved or withdrawn must replace the stored one, including on rows an
	// earlier detail upsert marked (which otherwise keep their date).
	airDates        bool
	releaseDates    *tmdb.ReleaseDates
	replaceMetadata bool
	// preserveCounts keeps stored non-zero child_count/leaf_count when a
	// provider detail payload (such as TVDB series extended) carries no
	// series-wide season/episode totals.
	preserveCounts bool
	// ratingCuts, set by upsertMany, limits rating, vote and popularity
	// wobbles to the writes rating_drift.go keeps.
	ratingCuts *ratingCuts
	// stored, set by upsertMany, holds the batch's keys that already had a
	// row; a key it lacks is inserted by this upsert, so the probes for
	// what an existing row holds (ratings, release names) are skipped.
	stored map[int64]bool
	// rowWritten reports whether the main upsert wrote a row.
	rowWritten *bool
	// changed records a row or facet update for a tracked sync write.
	changed *bool
	// joins, set by upsertItems, collects the batch's facet and credit
	// writes (join_batch.go).
	joins *joinBatch
	// orderedCredits receives this title's credits for replay in caller
	// order after PostgreSQL has acquired its title locks in key order.
	orderedCredits *core.Title
	// region is the owner's catalogue region; upsertMany sets it. A TMDB
	// rating from the region or the US outranks a provider rating.
	region string
}

// UpsertCollectionTitles mirrors one source refresh.
// Call for bounded source refreshes (collection workers or an opened
// catalogue-source library), never a library-wide sweep on a serving path.
func (c *Catalog) UpsertCollectionTitles(ctx context.Context, titles []core.Title) error {
	return c.UpsertCollectionTitlesAt(ctx, titles, c.now())
}

// UpsertCollectionTitlesAt uses the collection evaluation clock for publication.
//
// A list can have thousands of titles, and is stored in parts. On PostgreSQL a transaction
// holds up to three advisory locks for each new title until it commits (titleLockRows). On
// SQLite it holds the only writer: a whole list never got done between two saves, so it was
// rolled back time and again and then held the writer to its end, 22 s on a slow disk, while
// settings were refused. A part that fails leaves those before it, which the next refresh
// finds unchanged.
func (c *Catalog) UpsertCollectionTitlesAt(ctx context.Context, titles []core.Title, now time.Time) error {
	if len(titles) == 0 {
		return nil
	}
	titles = append([]core.Title(nil), titles...)
	sort.Slice(titles, func(i, j int) bool { return titles[i].Key < titles[j].Key })
	items := make([]upsertItem, len(titles))
	for i, t := range titles {
		items[i] = upsertItem{t: t, o: upsertOpts{browsable: t.IsReleased(now), preserveDetailed: true}}
	}
	if store.DialectOf(c.db) != store.Postgres {
		return c.writeSummaryChunks(ctx, len(items), func(ctx context.Context, start, end int) {
			c.readItemsAhead(ctx, items[start:end])
		}, func(ctx context.Context, start, end int) error {
			err := c.upsertTxAt(ctx, items[start:end], now, true)
			if err == nil {
				core.NoteProgress(ctx, end-start)
			}
			return err
		})
	}
	for part := range slices.Chunk(items, collectionWriteRows) {
		if err := c.upsertTxAt(ctx, part, now, true); err != nil {
			return err
		}
		core.NoteProgress(ctx, len(part))
	}
	return nil
}

// UpsertTitle stores a title (exported for tests/seeders and other components that
// need to insert known titles). Browsable/added_at are preserved once set.
// The row is not a fresh detail record, so a later Get may refresh it.
func (c *Catalog) UpsertTitle(ctx context.Context, t core.Title, browsable bool) error {
	err := c.upsert(ctx, t, upsertOpts{browsable: browsable})
	if err == nil && browsable && c.onTitlesAdded != nil {
		c.onTitlesAdded([]core.Title{t})
	}
	return err
}

// UpsertDetailedTitle stores a title as a fresh detail record. A later Get
// serves the row without a metadata refresh until it is stale. The scorecard
// fixture uses this: its seed is the source of truth, and a failed refresh
// must not be repeated for every library row.
func (c *Catalog) UpsertDetailedTitle(ctx context.Context, t core.Title) error {
	return c.upsert(ctx, t, upsertOpts{browsable: true, detail: true})
}

// UpsertDetailedTitles stores fixture or import metadata in bounded batches.
func (c *Catalog) UpsertDetailedTitles(ctx context.Context, titles []core.Title) error {
	return c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true, detailImport: true})
}

func (c *Catalog) upsert(ctx context.Context, t core.Title, o upsertOpts) error {
	return c.upsertMany(ctx, []core.Title{t}, o)
}

func (c *Catalog) upsertMany(ctx context.Context, titles []core.Title, o upsertOpts) error {
	items := make([]upsertItem, len(titles))
	for i, t := range titles {
		items[i] = upsertItem{t: t, o: o}
	}
	return c.upsertSummaryChunks(ctx, items)
}

// upsertSummaryChunks stores independently retryable chunks. The final
// callbacks commit with the last chunk, after all their titles are visible.
func (c *Catalog) upsertSummaryChunks(ctx context.Context, items []upsertItem, after ...func(context.Context, *sql.Tx) error) error {
	if len(items) == 0 {
		return c.upsertItems(ctx, nil, after...)
	}
	return c.writeSummaryChunks(ctx, len(items), func(ctx context.Context, start, end int) {
		c.readItemsAhead(ctx, items[start:end])
	}, func(ctx context.Context, start, end int) error {
		var then []func(context.Context, *sql.Tx) error
		if end == len(items) {
			then = after
		}
		return c.upsertItems(ctx, items[start:end], then...)
	})
}

func (c *Catalog) readItemsAhead(ctx context.Context, items []upsertItem) {
	titles := make([]savedTitle, 0, len(items))
	for _, it := range items {
		titles = append(titles, savedAs(it.t))
	}
	c.readTitlesAhead(ctx, titles)
}

// upsertItem is one title and its write options.
type upsertItem struct {
	t         core.Title
	o         upsertOpts
	committed func(core.Title, refreshOutcome, bool)
}

// upsertItems stores items in one transaction, each with its own options,
// then runs after (more writes of the same transaction).
func (c *Catalog) upsertItems(ctx context.Context, items []upsertItem, after ...func(context.Context, *sql.Tx) error) error {
	return c.upsertTxAt(ctx, items, c.now(), false, after...)
}

func (c *Catalog) upsertTxAt(ctx context.Context, items []upsertItem, at time.Time, collection bool, after ...func(context.Context, *sql.Tx) error) error {
	if len(items) == 0 && len(after) == 0 {
		return nil
	}
	region := c.config().Region
	cuts := c.ratingCuts()
	dialect := store.DialectOf(c.db)
	postgres := dialect == store.Postgres
	var writeOrder []int
	if postgres && len(items) > 1 {
		// Acquire distinct title keys in a consistent order. Stable sorting
		// preserves the order of title writes to the same key.
		writeOrder = make([]int, len(items))
		for i := range writeOrder {
			writeOrder[i] = i
		}
		sort.SliceStable(writeOrder, func(i, j int) bool {
			return items[writeOrder[i]].t.Key < items[writeOrder[j]].t.Key
		})
	}
	titles := make([]core.Title, len(items))
	for i := range items {
		titles[i] = items[i].t
	}
	// Prepare inputs before writer admission. The transaction reads the
	// current keys and keeps the row, facet and search-index updates atomic.
	now := at.Unix()
	anyCredits, anyShows := false, false
	exportFill := ctx.Value(exportFillWriteKey{}) != nil && len(after) == 0
	for i := range titles {
		anyCredits = anyCredits || hasCredits(&titles[i])
		anyShows = anyShows || titles[i].Type == core.TypeShow
	}
	var fresh []int64
	var visible map[int64]bool
	var outcomes []refreshOutcome
	var added []bool
	var changed []bool
	var aliases []sourceAliasWrite
	var aliasLocks sourceAliasLocks
	packedKeys := packedWriteKeys(titles)
	texts := titleTextRows(titles)
	var textWrote titleTextWrite
	const networkBatchMin = 4
	tryNetworkBatch := anyShows && len(items) >= networkBatchMin
	// A tracked chunk classifies each write from the rows it read first.
	// It runs at READ COMMITTED (#1729): on PostgreSQL lockUpsertShows
	// reserves every key and locks the stored rows before storedKeys reads
	// them, so no other writer can change a stored row the chunk read, and
	// a key another writer inserts meanwhile is caught by the upsert itself
	// (errTitleInsertRaced). REPEATABLE READ also failed the chunk at
	// COMMIT for any row another writer had committed since it began,
	// including counters every catalogue writer shares.
	for _, item := range items {
		if item.committed != nil {
			visible = make(map[int64]bool, len(items))
			outcomes = make([]refreshOutcome, len(items))
			added = make([]bool, len(items))
			changed = make([]bool, len(items))
			break
		}
	}
	reserveXtream := c.xtreamBatch && len(titles) > 0
	var xtreamItems xtreamItemReservation
	if reserveXtream {
		var err error
		xtreamItems, err = c.reserveXtreamItems(ctx, titles)
		if err != nil {
			return err
		}
	}
	leave, err := c.enterShowTurn(ctx, items)
	if err != nil {
		return err
	}
	defer leave()
	var marked func()
	wrote := c.writingRows()
	err = c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if postgres {
			if err := lockUpsertShows(ctx, tx, items, aliasLocks); err != nil {
				return err
			}
		}
		fresh = fresh[:0]
		clear(visible)
		clear(outcomes)
		clear(added)
		clear(changed)
		stored, err := storedKeys(ctx, tx, titles, visible)
		if err != nil {
			return err
		}
		// Fold the new rows into the title search index (fts_fold.go).
		seen := map[int64]bool{}
		for _, t := range titles {
			if k := int64(t.Key); !stored[k] && !seen[k] {
				seen[k] = true
				fresh = append(fresh, k)
			}
		}
		// A distinct, all-new export chunk can account for its tallies once
		// from the final rows. Mixed chunks retain the ordinary triggers.
		foldTallies := exportFill && len(fresh) > 1 && len(fresh) == len(items)
		if foldTallies {
			if err := beginFillTally(ctx, tx, fresh); err != nil {
				return err
			}
		}
		batchShortFTS := !postgres && len(items) > 1
		batchPresence := !postgres && anyShows && len(items) > 1
		if batchPresence {
			if err := networkindex.BeginSQLitePresenceBatch(ctx, tx); err != nil {
				return err
			}
		}
		batchNetwork := tryNetworkBatch && !postgres
		var batchKeys []int64
		if batchNetwork {
			seen := make(map[int64]bool, len(items))
			for _, t := range titles {
				key := int64(t.Key)
				if !seen[key] {
					seen[key] = true
					batchKeys = append(batchKeys, key)
				}
			}
			if err := networkindex.BeginSQLiteTitleBatch(ctx, tx, len(fresh) == len(batchKeys)); err != nil {
				return err
			}
		}
		// A bulk transaction (two or more new titles, or credits) sets the
		// marker the search-index triggers check, and folds instead.
		// The marker is a write, so it is set only when a fold will run: up
		// front for new titles, and around the credit inserts themselves for
		// person names (join_batch.go), so an unchanged refresh writes nothing.
		bulk := c.ftsFold && len(fresh) >= ftsFoldMin
		if bulk {
			if err := beginBulk(ctx, tx); err != nil {
				return err
			}
		}
		if reserveXtream {
			if _, err := tx.ExecContext(ctx, `SET LOCAL ether.defer_xtream_items = 'on'`); err != nil {
				return err
			}
		}
		joins := &joinBatch{personFold: c.personFold && anyCredits, bulk: bulk, postgres: postgres}
		var orderedCredits []core.Title
		if writeOrder != nil && anyCredits {
			orderedCredits = make([]core.Title, len(items))
		}
		for i := range items {
			if writeOrder != nil {
				i = writeOrder[i]
			}
			it := items[i]
			o := it.o
			c.applyMark(&it.t, &o)
			o.joins = joins
			if orderedCredits != nil {
				o.orderedCredits = &orderedCredits[i]
			}
			if !collection {
				o.region, o.ratingCuts, o.stored = region, &cuts, stored
			}
			o.postgres = postgres
			o.deferShortFTS = batchShortFTS
			key := int64(it.t.Key)
			existed, wasVisible := stored[key], visible[key]
			var rowWritten bool
			if it.committed != nil {
				o.rowWritten, o.changed = &rowWritten, &changed[i]
			}
			if err := upsertOne(ctx, tx, it.t, o, now); err != nil {
				return err
			}
			if it.committed != nil {
				added[i] = rowWritten && o.browsable && !wasVisible
				if added[i] {
					visible[key] = true
				}
				switch {
				case rowWritten && !existed:
					outcomes[i] = refreshInserted
				case added[i]:
					outcomes[i] = refreshPromoted
				default:
					outcomes[i] = refreshUnchanged
				}
			}
		}
		if err := joins.flush(ctx, tx, now); err != nil {
			return err
		}
		// The last nonempty credit name wins. Replay in caller order so
		// PostgreSQL's title lock order cannot change that name.
		for i, t := range orderedCredits {
			if t.Key == 0 {
				continue
			}
			var creditChanged *bool
			if items[i].committed != nil {
				creditChanged = &changed[i]
			}
			if err := joins.add(ctx, tx, t, now, creditChanged); err != nil {
				return err
			}
		}
		if orderedCredits != nil {
			if err := joins.flush(ctx, tx, now); err != nil {
				return err
			}
		}
		if batchShortFTS {
			keys := make([]any, len(titles))
			for i, title := range titles {
				keys[i] = int64(title.Key)
			}
			if err := shortLiteralTitle.indexKeys(ctx, tx, keys...); err != nil {
				return err
			}
		}
		if foldTallies {
			if err := finishFillTally(ctx, tx); err != nil {
				return err
			}
		}
		if batchNetwork {
			if err := networkindex.FinishSQLiteTitleBatch(ctx, tx, batchKeys, len(fresh) == len(batchKeys)); err != nil {
				return err
			}
		}
		if reserveXtream {
			if _, err := tx.ExecContext(ctx, `SET LOCAL ether.defer_xtream_items = 'off'`); err != nil {
				return err
			}
		}
		if bulk {
			// With the marker set, the title trigger skipped every new row.
			if err := foldTitleSearch(ctx, tx, fresh); err != nil {
				return err
			}
			if err := endBulk(ctx, tx); err != nil {
				return err
			}
		}
		if len(texts) > 0 {
			kept, err := syncedTitleTexts(ctx, tx, texts)
			if err != nil {
				return err
			}
			if textWrote, err = writeTitleTexts(ctx, tx, kept, now); err != nil {
				return err
			}
		}
		for _, f := range after {
			if err := f(ctx, tx); err != nil {
				return err
			}
		}
		if marked, err = c.storeMarks(ctx, tx, itemMarkKeys(items)); err != nil {
			return err
		}
		aliases, err = c.reconcilePackedWrites(ctx, tx, packedKeys, &aliasLocks)
		if err != nil {
			return err
		}
		if reserveXtream {
			// Callbacks may write titles and use the trigger allocator.
			// Finish any counter writes before taking reserved mapping locks.
			if err := xtreamItems.publish(ctx, tx); err != nil {
				return err
			}
		}
		if batchPresence {
			return networkindex.EndSQLitePresenceBatch(ctx, tx)
		}
		return nil
	})
	leave()
	if err == nil {
		marked()
		wrote(itemMarkKeys(items)...)
	}
	if err != nil {
		return err
	}
	for i, it := range items {
		if it.committed != nil {
			outcome := outcomes[i]
			if outcome == refreshUnchanged && changed[i] {
				outcome = refreshUpdated
			}
			it.committed(it.t, outcome, added[i])
		}
	}
	c.writeGen.Add(1)
	c.noteSlowTitle(ctx, titles)
	if textWrote.text {
		c.titleTextChanged(textWrote.names)
	}
	c.publishSourceAliases(ctx, aliases, titles)
	if len(fresh) > 0 {
		const plannerGrowthBatch = 4096
		added := uint64(len(fresh))
		total := c.plannerStatsRows.Add(added)
		// A new library has no statistics at all, and SQLite then reads one
		// series' episodes through all of them: look sooner at first.
		batch := uint64(plannerGrowthBatch)
		if total <= plannerGrowthBatch {
			batch = 1024
		}
		if total/batch != (total-added)/batch {
			c.wakePlannerStats()
		}
		c.notifyStatus(true)
	}
	return nil
}

// materialTitleChangeSQL is true when an upsert changes a user-visible column on
// catalog_titles (excluding TMDB popularity/vote jitter), so fetched_at
// (UpdatedAt) stays stable across no-op background refreshes.
const materialTitleChangeSQL = `(
 (excluded.poster_brand<>'' AND catalog_titles.poster_brand<>excluded.poster_brand) OR
 catalog_titles.fetched_at=0 OR
 catalog_titles.type<>excluded.type OR
 catalog_titles.tmdb_id<>excluded.tmdb_id OR
 catalog_titles.adult<>excluded.adult OR
 (excluded.imdb<>'' AND catalog_titles.imdb<>excluded.imdb) OR
 (excluded.tvdb<>0 AND catalog_titles.tvdb<>excluded.tvdb) OR
 catalog_titles.show_key<>excluded.show_key OR
 catalog_titles.show_tmdb<>excluded.show_tmdb OR
 catalog_titles.show_title<>excluded.show_title OR
 catalog_titles.season_title<>excluded.season_title OR
 catalog_titles.season<>excluded.season OR
 catalog_titles.episode<>excluded.episode OR
 (excluded.title<>'' AND catalog_titles.title<>excluded.title) OR
 (excluded.original_title<>'' AND catalog_titles.original_title<>excluded.original_title) OR
 ((excluded.detail=1 OR excluded.english_title<>'') AND catalog_titles.english_title<>excluded.english_title) OR
 (excluded.sort_title<>'' AND catalog_titles.sort_title<>excluded.sort_title) OR
 (excluded.tagline<>'' AND catalog_titles.tagline<>excluded.tagline) OR
 (excluded.summary<>'' AND catalog_titles.summary<>excluded.summary) OR
 (excluded.summary<>'' AND excluded.summary_language<>'' AND catalog_titles.summary_language<>excluded.summary_language) OR
 (excluded.tagline<>'' AND excluded.tagline_language<>'' AND catalog_titles.tagline_language<>excluded.tagline_language) OR
 ((excluded.detail=1 OR (catalog_titles.detail=0 AND excluded.year<>0)) AND catalog_titles.year<>excluded.year) OR
 ((excluded.detail=1 OR (catalog_titles.detail=0 AND (excluded.released_ts<>0 OR excluded.release_epoch=1))) AND (catalog_titles.released_ts<>excluded.released_ts OR catalog_titles.release_epoch<>excluded.release_epoch)) OR
 (catalog_titles.runtime_before_consensus_sec=0 AND excluded.runtime_sec<>0 AND catalog_titles.runtime_sec<>excluded.runtime_sec) OR
 (excluded.status<>'' AND catalog_titles.status<>excluded.status) OR
 (excluded.last_air_ts<>0 AND catalog_titles.last_air_ts<>excluded.last_air_ts) OR
 (excluded.language<>'' AND catalog_titles.language<>excluded.language) OR
 (excluded.certifications<>'' AND catalog_titles.certifications<>excluded.certifications) OR
 (excluded.poster<>'' AND catalog_titles.poster<>excluded.poster) OR
 (excluded.backdrop<>'' AND catalog_titles.backdrop<>excluded.backdrop) OR
 (excluded.still<>'' AND catalog_titles.still<>excluded.still) OR
 (excluded.logo<>'' AND catalog_titles.logo<>excluded.logo) OR
 (excluded.collection_id<>0 AND catalog_titles.collection_id<>excluded.collection_id) OR
 (excluded.collection_name<>'' AND catalog_titles.collection_name<>excluded.collection_name) OR
 (excluded.child_count<>0 AND catalog_titles.child_count<>excluded.child_count) OR
 (excluded.leaf_count<>0 AND catalog_titles.leaf_count<>excluded.leaf_count) OR
 excluded.browsable>catalog_titles.browsable OR
 excluded.detail>catalog_titles.detail
)`

type noRows struct{}

func (noRows) LastInsertId() (int64, error) { return 0, nil }
func (noRows) RowsAffected() (int64, error) { return 0, nil }

// storedKeys reads which of titles' keys already have a row, 500 a statement.
func storedKeys(ctx context.Context, tx *sql.Tx, titles []core.Title, visible map[int64]bool) (map[int64]bool, error) {
	out := make(map[int64]bool, len(titles))
	for start := 0; start < len(titles); start += 500 {
		part := titles[start:min(start+500, len(titles))]
		args := make([]any, len(part))
		for i, t := range part {
			args[i] = int64(t.Key)
		}
		columns := "key"
		if visible != nil {
			columns += ", browsable"
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM catalog_titles WHERE key IN (`+placeholders(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k int64
			var browsable int
			dest := []any{&k}
			if visible != nil {
				dest = append(dest, &browsable)
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = true
			if browsable != 0 {
				visible[k] = true
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

type preparedTitleUpsert struct {
	t                      core.Title
	releasedTS             int64
	releaseEpoch           int
	detailInt, preserveInt int
	args                   []any
}

func prepareTitleUpsert(t core.Title, o upsertOpts, now int64) (preparedTitleUpsert, error) {
	if t.Key == 0 {
		return preparedTitleUpsert{}, fmt.Errorf("catalog: upsert title with zero key")
	}
	t.SortTitle = core.EffectiveSortTitle(t.Title, t.SortTitle)
	showTMDB := t.ShowIDs.TMDB
	if showTMDB == 0 && t.ShowKey != 0 {
		showTMDB = t.ShowKey.TMDB()
	}
	// For episodes/seasons, IDs.TMDB is their own TMDB id. show_tmdb stored separately.
	var releasedTS int64
	var releaseEpoch int
	if t.ManualType != "" && t.Released.IsZero() {
		// The indexed release predicate admits owner-created videos with no release date.
		releasedTS = t.Released.Unix()
	}
	var lastAirTS int64
	if !t.LastAirDate.IsZero() {
		lastAirTS = t.LastAirDate.Unix()
	}
	if !t.Released.IsZero() {
		releasedTS = t.Released.Unix()
		if releasedTS == 0 {
			releaseEpoch = 1
		}
		if t.Year == 0 {
			t.Year = t.Released.Year()
		}
	}
	// A movie summary's release_date is the primary date. Remember it so
	// the year correction does not fetch the movie. A detailed row keeps
	// its own source: the summary date must not close the queue while the
	// stored year is still the theatrical year.
	if t.Type == core.TypeMovie && !o.detail && t.YearSource == "" && !t.Released.IsZero() {
		t.YearSource = yearSourcePrimary
		t.PrimaryReleased = t.Released
	}
	browsableInt := 0
	if o.browsable {
		browsableInt = 1
	}
	detailInt := 0
	if o.detail {
		detailInt = 1
	}

	t.EnforcementRating = contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult && !o.softcore, t.Keywords)
	rank := titleRatingRank(t.ContentRating, t.EnforcementRating)

	homeInt := 0
	if homeRating(t.ContentRating, t.ContentRatingSource, o.region) {
		homeInt = 1
	}
	preserveInt := 0
	if o.preserveDetailed {
		preserveInt = 1
	}
	// A new movie row takes its year source at insert (what
	// saveMovieYearSource would write to a row that has none); the
	// conflict path leaves both columns to saveMovieYearSource.
	insertYearSource, insertPrimary := "", int64(0)
	if t.Type == core.TypeMovie && t.YearSource != "" {
		insertYearSource = t.YearSource
		if !t.PrimaryReleased.IsZero() {
			insertPrimary = t.PrimaryReleased.Unix()
		}
	}
	certsJSON := encodeCertifications(t.ContentRatings)
	// Empty means this source did not provide the fact. An empty object
	// means TMDB explicitly supplied no network or production company.
	var brandJSON string
	if t.PosterBrand != nil {
		raw, _ := json.Marshal(t.PosterBrand)
		brandJSON = string(raw)
	}
	// Keep richer existing fields when a summary upsert would blank them:
	// handled per-field with CASE in ON CONFLICT for a few detail-only fields.
	args := []any{int64(t.Key), string(t.Type), t.IDs.TMDB, t.IDs.IMDB, t.IDs.TVDB, int64(t.ShowKey), showTMDB, t.ShowTitle, t.SeasonTitle, t.Season, t.Episode,
		t.Title, t.OriginalTitle, t.EnglishTitle, t.SortTitle, t.Tagline, t.Summary, t.Year, releasedTS, releaseEpoch, int64(t.Runtime.Seconds()), t.Status, t.Language,
		t.ContentRating, rank, t.ContentRatingSource, t.EnforcementRating, certsJSON, t.Rating, t.VoteCount, t.Popularity, t.PosterPath, t.BackdropPath, t.StillPath, t.LogoPath,
		t.CollectionID, t.CollectionName, t.ChildCount, t.LeafCount, browsableInt, addedAtFor(browsableInt, now), now, detailInt, t.Adult, detailAtFor(detailInt, now), lastAirTS,
		insertYearSource, insertPrimary, t.SummaryLanguage, t.TaglineLanguage, brandJSON}
	if !o.postgres {
		args = append(args, store.FoldColumnValue(t.Title), store.FoldColumnValue(t.OriginalTitle))
	}
	args = append(args, homeInt, homeInt, homeInt, homeInt, homeInt, homeInt, homeInt, homeInt, homeInt, homeInt, preserveInt)
	return preparedTitleUpsert{t: t, releasedTS: releasedTS, releaseEpoch: releaseEpoch, detailInt: detailInt, preserveInt: preserveInt, args: args}, nil
}

func titleUpsertSQL(postgres bool) string {
	return titleUpsertSQLWithShowSort(postgres, false)
}

func titleUpsertSQLWithShowSort(postgres, showSort bool) string {
	foldCols, foldVals, foldUpdate, derivedChange := "", "", "", ""
	if !postgres {
		foldCols = ",title_fold,original_title_fold"
		foldVals = ",?,?"
		foldUpdate = `
 title_fold=CASE WHEN excluded.title<>'' THEN excluded.title_fold ELSE catalog_titles.title_fold END,
 original_title_fold=CASE WHEN excluded.original_title<>'' THEN excluded.original_title_fold ELSE catalog_titles.original_title_fold END,`
		derivedChange = `
 OR (excluded.title<>'' AND catalog_titles.title_fold IS DISTINCT FROM excluded.title_fold)
 OR (excluded.original_title<>'' AND catalog_titles.original_title_fold IS DISTINCT FROM excluded.original_title_fold)`
	}
	if showSort {
		foldCols += ",episode_show_sort_title"
		foldVals += ",?"
		foldUpdate += "\n episode_show_sort_title=excluded.episode_show_sort_title,"
		derivedChange += " OR catalog_titles.episode_show_sort_title IS DISTINCT FROM excluded.episode_show_sort_title"
	}
	return `
INSERT INTO catalog_titles (key,type,tmdb_id,imdb,tvdb,show_key,show_tmdb,show_title,season_title,season,episode,
 title,original_title,english_title,sort_title,tagline,summary,year,released_ts,release_epoch,runtime_sec,status,language,
 content_rating,content_rating_rank,content_rating_source,enforcement_rating,certifications,rating,vote_count,popularity,poster,backdrop,still,logo,
 collection_id,collection_name,child_count,leaf_count,browsable,added_at,fetched_at,detail,adult,detail_at,last_air_ts,
 year_source,primary_released_ts,summary_language,tagline_language,poster_brand` + foldCols + `)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?` + foldVals + `)
ON CONFLICT(key) DO UPDATE SET
 type=excluded.type, tmdb_id=excluded.tmdb_id, adult=excluded.adult,
 imdb=CASE WHEN excluded.imdb<>'' THEN excluded.imdb ELSE catalog_titles.imdb END,
 tvdb=CASE WHEN excluded.tvdb<>0 THEN excluded.tvdb ELSE catalog_titles.tvdb END,
 show_key=excluded.show_key, show_tmdb=excluded.show_tmdb, show_title=excluded.show_title,
 season_title=excluded.season_title, season=excluded.season, episode=excluded.episode,
 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE catalog_titles.title END,
 original_title=CASE WHEN excluded.original_title<>'' THEN excluded.original_title ELSE catalog_titles.original_title END,` + foldUpdate + `
 english_title=CASE WHEN excluded.detail=1 OR excluded.english_title<>'' THEN excluded.english_title ELSE catalog_titles.english_title END,
 sort_title=CASE WHEN excluded.sort_title<>'' THEN excluded.sort_title ELSE catalog_titles.sort_title END,
 tagline=CASE WHEN excluded.tagline<>'' THEN excluded.tagline ELSE catalog_titles.tagline END,
 summary=CASE WHEN excluded.summary<>'' THEN excluded.summary ELSE catalog_titles.summary END,
 summary_language=CASE WHEN excluded.summary<>'' AND (excluded.summary<>catalog_titles.summary OR excluded.summary_language<>'') THEN excluded.summary_language ELSE catalog_titles.summary_language END,
 tagline_language=CASE WHEN excluded.tagline<>'' AND (excluded.tagline<>catalog_titles.tagline OR excluded.tagline_language<>'') THEN excluded.tagline_language ELSE catalog_titles.tagline_language END,
 year=CASE WHEN excluded.detail=1 OR (catalog_titles.detail=0 AND excluded.year<>0) THEN excluded.year ELSE catalog_titles.year END,
 released_ts=CASE WHEN excluded.detail=1 OR (catalog_titles.detail=0 AND (excluded.released_ts<>0 OR excluded.release_epoch=1)) THEN excluded.released_ts ELSE catalog_titles.released_ts END,
 release_epoch=CASE WHEN excluded.detail=1 OR (catalog_titles.detail=0 AND (excluded.released_ts<>0 OR excluded.release_epoch=1)) THEN excluded.release_epoch ELSE catalog_titles.release_epoch END,
 runtime_sec=CASE WHEN catalog_titles.runtime_before_consensus_sec=0 AND excluded.runtime_sec<>0 THEN excluded.runtime_sec ELSE catalog_titles.runtime_sec END,
 status=CASE WHEN excluded.status<>'' THEN excluded.status ELSE catalog_titles.status END,
 last_air_ts=CASE WHEN excluded.last_air_ts<>0 THEN excluded.last_air_ts ELSE catalog_titles.last_air_ts END,
 language=CASE WHEN excluded.language<>'' THEN excluded.language ELSE catalog_titles.language END,
 content_rating=` + ratingPrecedence("content_rating") + `,
 content_rating_rank=` + ratingPrecedence("content_rating_rank") + `,
 content_rating_source=` + ratingPrecedence("content_rating_source") + `,
 enforcement_rating=` + enforcementPrecedence() + `,
 certifications=CASE WHEN excluded.certifications<>'' THEN excluded.certifications ELSE catalog_titles.certifications END,
 rating=excluded.rating, vote_count=excluded.vote_count, popularity=excluded.popularity,
 poster=CASE WHEN excluded.poster<>'' THEN excluded.poster ELSE catalog_titles.poster END,
 backdrop=CASE WHEN excluded.backdrop<>'' THEN excluded.backdrop ELSE catalog_titles.backdrop END,
 still=CASE WHEN excluded.still<>'' THEN excluded.still ELSE catalog_titles.still END,
 poster_brand=CASE WHEN excluded.poster_brand<>'' THEN excluded.poster_brand ELSE catalog_titles.poster_brand END,
 logo=CASE WHEN excluded.logo<>'' THEN excluded.logo ELSE catalog_titles.logo END,
 collection_id=CASE WHEN excluded.collection_id<>0 THEN excluded.collection_id ELSE catalog_titles.collection_id END,
 collection_name=CASE WHEN excluded.collection_name<>'' THEN excluded.collection_name ELSE catalog_titles.collection_name END,
 child_count=CASE WHEN excluded.child_count<>0 THEN excluded.child_count ELSE catalog_titles.child_count END,
 leaf_count=CASE WHEN excluded.leaf_count<>0 THEN excluded.leaf_count ELSE catalog_titles.leaf_count END,
 browsable=CASE WHEN excluded.browsable>catalog_titles.browsable THEN excluded.browsable ELSE catalog_titles.browsable END,
 added_at=CASE WHEN catalog_titles.added_at<>0 THEN catalog_titles.added_at
               WHEN excluded.browsable=1 THEN excluded.added_at ELSE 0 END,
 fetched_at=CASE WHEN ` + materialTitleChangeSQL + ` OR catalog_titles.content_rating<>(` + ratingPrecedence("content_rating") + `) OR catalog_titles.enforcement_rating<>(` + enforcementPrecedence() + `) THEN excluded.fetched_at ELSE catalog_titles.fetched_at END,
 detail=CASE WHEN excluded.detail>catalog_titles.detail THEN excluded.detail ELSE catalog_titles.detail END,
 detail_at=CASE WHEN excluded.detail=1 THEN excluded.detail_at ELSE catalog_titles.detail_at END
 WHERE (` + materialTitleChangeSQL + ` OR
 (catalog_titles.added_at=0 AND excluded.browsable=1 AND excluded.added_at<>0) OR
 (catalog_titles.detail_at=0 AND excluded.detail=1 AND excluded.detail_at<>0) OR
 catalog_titles.content_rating<>(` + ratingPrecedence("content_rating") + `) OR
 catalog_titles.content_rating_rank<>(` + ratingPrecedence("content_rating_rank") + `) OR
 catalog_titles.content_rating_source<>(` + ratingPrecedence("content_rating_source") + `) OR
 catalog_titles.enforcement_rating<>(` + enforcementPrecedence() + `)` + derivedChange + `) AND (catalog_titles.detail=0 OR excluded.detail=1 OR ?=0)`
}

// errTitleInsertRaced aborts a write that read a key as new when another
// writer, which does not reserve title keys, inserted it before this
// write's own insert. The upsert waited for that writer to commit, so the
// retry reads the row at once.
var errTitleInsertRaced = errors.New("catalog: another writer inserted the title first")

// insertFreshPostgresTitle runs the upsert of a key storedKeys did not find
// and proves the row is this write's insert: xmax is 0 only on a row the
// statement inserted. Everything after it (the outcome, the fresh release
// names, the skipped rating update) relies on that.
func insertFreshPostgresTitle(ctx context.Context, tx *sql.Tx, key core.RatingKey, args []any) (sql.Result, error) {
	var inserted bool
	err := tx.QueryRowContext(ctx, titleUpsertSQL(true)+` RETURNING xmax::text='0'`, args...).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !inserted {
		return nil, fmt.Errorf("catalog: upsert %d: %w", key, errTitleInsertRaced)
	}
	if err != nil {
		return nil, err
	}
	return insertedRow{}, nil
}

type insertedRow struct{}

func (insertedRow) LastInsertId() (int64, error) { return 0, nil }
func (insertedRow) RowsAffected() (int64, error) { return 1, nil }

func upsertOne(ctx context.Context, tx *sql.Tx, t core.Title, o upsertOpts, now int64) error {
	if !o.ownerWrite && (t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindShow || t.Key.Kind() == core.KindEpisode) && (o.checkIdentity || o.stored == nil || o.stored[int64(t.Key)]) {
		return upsertProviderTitle(ctx, tx, t, o, now)
	}
	return upsertTitleRow(ctx, tx, t, o, now)
}

func upsertTitleRow(ctx context.Context, tx *sql.Tx, t core.Title, o upsertOpts, now int64) error {
	prepared, err := prepareTitleUpsert(t, o, now)
	if err != nil {
		return err
	}
	t = prepared.t
	releasedTS, detailInt, preserveInt := prepared.releasedTS, prepared.detailInt, prepared.preserveInt
	var ratings sqliteRatingWrite
	if !o.postgres {
		if err := inheritNewSQLiteChildRank(ctx, tx, t, prepared.args); err != nil {
			return err
		}
		ratings.add(t)
		if ratings.shows, err = newSQLiteShows(ctx, tx, []core.Title{t}); err != nil {
			return err
		}
	}
	// One statement writes every title, new or stored. A second, smaller
	// statement for new keys (INSERT ... ON CONFLICT DO NOTHING, without the
	// UPDATE triggers) took turns with this one in the connection's
	// statement cache whenever a write mixed new and stored titles (a
	// series and its new episodes), and SQLite compiled one of the two
	// again for nearly every title.
	fresh := o.stored != nil && !o.stored[int64(t.Key)]
	var result sql.Result
	if fresh && o.postgres {
		result, err = insertFreshPostgresTitle(ctx, tx, t.Key, prepared.args)
	} else {
		result, err = tx.ExecContext(ctx, titleUpsertSQL(o.postgres), prepared.args...)
	}
	if err != nil {
		return fmt.Errorf("catalog: upsert %d: %w", t.Key, err)
	}
	if err := ratings.apply(ctx, tx); err != nil {
		return fmt.Errorf("catalog: inherit rating %d: %w", t.Key, err)
	}
	if !o.postgres && !o.deferShortFTS {
		if err := shortLiteralTitle.indexKeys(ctx, tx, int64(t.Key)); err != nil {
			return fmt.Errorf("catalog: index literal title %d: %w", t.Key, err)
		}
	}
	if o.replaceMetadata {
		// Ordinary summary writes preserve blank fields. An explicit provider
		// refresh can also withdraw an overview or an image. Providers without
		// series-level counts (TVDB) preserve existing non-zero counts.
		preserveCounts := 0
		if o.preserveCounts {
			preserveCounts = 1
		}
		_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET tagline=?, summary=?, tagline_language=?, summary_language=?, poster=?, backdrop=?, still=?, logo=?,
		 child_count=CASE WHEN ?=0 OR ?<>0 THEN ? ELSE child_count END,
		 leaf_count=CASE WHEN ?=0 OR ?<>0 THEN ? ELSE leaf_count END,
		 collection_id=?, collection_name=?, fetched_at=?,
		 detail_at=CASE WHEN ?=1 THEN ? ELSE detail_at END WHERE key=?`,
			t.Tagline, t.Summary, t.TaglineLanguage, t.SummaryLanguage, t.PosterPath, t.BackdropPath, t.StillPath, t.LogoPath,
			preserveCounts, t.ChildCount, t.ChildCount,
			preserveCounts, t.LeafCount, t.LeafCount,
			t.CollectionID, t.CollectionName, now, detailInt, now, int64(t.Key))
		if err != nil {
			return err
		}
	}

	// TMDB's rating, votes and popularity move on nearly every sync. When
	// nothing else changed, update only those three columns: the upsert
	// above assigns every column, and SQLite rewrites the entry of every
	// index on a column an UPDATE assigns (37 on catalog_titles), which made
	// a popularity-only refresh 33 WAL pages a title. After a full upsert
	// the values match and this matches no row.
	if o.stored != nil {
		o.stored[int64(t.Key)] = true // a repeat in the batch updates it
	}
	// Small wobbles are written only per rating_drift.go. A row this upsert
	// inserted already holds the exact values.
	drift, driftArgs := "", []any(nil)
	if !o.detail && o.ratingCuts != nil && !ratingExact(t.Key, time.Unix(now, 0)) {
		drift, driftArgs = ratingDriftSQL(*o.ratingCuts, t.Popularity, t.VoteCount, t.Rating)
		drift = " AND " + drift
	}
	var jitter sql.Result = noRows{}
	if !fresh {
		jitter, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET rating=?,vote_count=?,popularity=? WHERE key=? AND (rating<>? OR vote_count<>? OR popularity<>?) AND (detail=0 OR ?=1 OR ?=0)`+drift,
			append([]any{t.Rating, t.VoteCount, t.Popularity, int64(t.Key), t.Rating, t.VoteCount, t.Popularity, detailInt, preserveInt}, driftArgs...)...)
		if err != nil {
			return fmt.Errorf("catalog: upsert %d ratings: %w", t.Key, err)
		}
	}
	if o.rowWritten != nil {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		m, err := jitter.RowsAffected()
		if err != nil {
			return err
		}
		*o.rowWritten, *o.changed = n > 0, n+m > 0
	}
	if o.preserveDetailed {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		m, err := jitter.RowsAffected()
		if err != nil {
			return err
		}
		if n+m == 0 {
			var detailed int
			if err := tx.QueryRowContext(ctx, `SELECT detail FROM catalog_titles WHERE key=?`, int64(t.Key)).Scan(&detailed); err != nil {
				return err
			}
			if detailed != 0 {
				// Search can promote an existing detail row without replacing its facts.
				if o.browsable {
					_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET browsable=1,added_at=CASE WHEN added_at=0 THEN ? ELSE added_at END WHERE key=? AND browsable=0`, now, int64(t.Key))
				}
				return err
			}
		}
	}
	// A successful detail fetch renews freshness even when its content is
	// unchanged. Keep this out of the UPSERT predicate: updating only this
	// unindexed column avoids the content-column triggers and index churn.
	// Summary writes never renew details, and the same timestamp writes nothing.
	if o.detail && !o.detailImport {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET detail_at=? WHERE key=? AND detail_at<>?`, now, int64(t.Key), now); err != nil {
			return fmt.Errorf("catalog: detail freshness %d: %w", t.Key, err)
		}
	}
	updateNames := updateReleaseNames
	if fresh {
		updateNames = func(ctx context.Context, tx *sql.Tx, key int64, typ core.MediaType) error {
			return insertFreshReleaseNames(ctx, tx, key, typ, t.Title, t.OriginalTitle, t.EnglishTitle)
		}
	}
	if err := updateNames(ctx, tx, int64(t.Key), t.Type); err != nil {
		return fmt.Errorf("catalog: index release name: %w", err)
	}
	if t.RemoteTrailerURL != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_remote_trailers(key, name, url) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET name=excluded.name, url=excluded.url WHERE catalog_remote_trailers.name<>excluded.name OR catalog_remote_trailers.url<>excluded.url`, int64(t.Key), t.RemoteTrailerName, t.RemoteTrailerURL); err != nil {
			return err
		}
	}
	if err := saveTitledBackdrop(ctx, tx, t, o); err != nil {
		return err
	}
	if o.releaseDates != nil && t.Type == core.TypeMovie {
		if err := saveHomeReleases(ctx, tx, t, o.releaseDates, now); err != nil {
			return err
		}
	}
	if o.airDates && !o.detail {
		// The UPDATE assigns three indexed columns, so SQLite compiles 550 KiB
		// of index and trigger code for it: with the title upsert, more than
		// a connection's statement cache holds, and every episode of a
		// season write prepared both again. Nearly all of them already hold
		// these dates, so SQLite asks first and prepares the UPDATE only for
		// a row it will change.
		changed := o.postgres
		if !changed {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles WHERE key=? AND (released_ts<>? OR release_epoch<>? OR year<>?))`,
				int64(t.Key), releasedTS, prepared.releaseEpoch, t.Year).Scan(&changed); err != nil {
				return fmt.Errorf("catalog: upsert %d air date: %w", t.Key, err)
			}
		}
		if changed {
			if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=CASE WHEN released_ts<>? OR release_epoch<>? OR year<>? THEN ? ELSE fetched_at END, released_ts=?, release_epoch=?, year=? WHERE key=? AND (released_ts<>? OR release_epoch<>? OR year<>?)`, releasedTS, prepared.releaseEpoch, t.Year, now, releasedTS, prepared.releaseEpoch, t.Year, int64(t.Key), releasedTS, prepared.releaseEpoch, t.Year); err != nil {
				return fmt.Errorf("catalog: upsert %d air date: %w", t.Key, err)
			}
		}
	}
	if !fresh {
		if err := saveMovieYearSource(ctx, tx, t, detailInt); err != nil {
			return err
		}
	}
	if t.Type == core.TypeEpisode || t.Type == core.TypeSeason || t.Type == core.TypeShow && (t.Released.IsZero() || t.Released.Unix() > now) {
		if err := applyEpisodeRelease(ctx, tx, t.Key); err != nil {
			return err
		}
	}
	// Replace join rows only when the incoming title carries that facet, so
	// summary upserts don't wipe detail-fetched genres/credits. A batch
	// writes them together after its titles (join_batch.go).
	if o.orderedCredits != nil && hasCredits(&t) {
		*o.orderedCredits = core.Title{Key: t.Key, Cast: t.Cast, Directors: t.Directors, Writers: t.Writers, Crew: t.Crew}
		t.Cast, t.Directors, t.Writers, t.Crew = nil, nil, nil, nil
	}
	if o.joins != nil {
		return o.joins.add(ctx, tx, t, now, o.changed)
	}
	one := &joinBatch{postgres: o.postgres}
	if err := one.add(ctx, tx, t, now, o.changed); err != nil {
		return err
	}
	return one.flush(ctx, tx, now)
}

func detailAtFor(detail int, now int64) int64 {
	if detail != 0 {
		return now
	}
	return 0
}

func addedAtFor(browsable int, now int64) int64 {
	if browsable != 0 {
		return now
	}
	return 0
}

func appendUnique(dst []string, v string) []string {
	if v == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == v {
			return dst
		}
	}
	return append(dst, v)
}

func uniqueStrings(in []string) []string {
	if len(in) < 2 {
		return in
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = appendUnique(out, v)
	}
	return out
}

// valueRows is n parenthesised rows of cols placeholders: "(?,?),(?,?)".
func valueRows(n, cols int) string {
	row := "(" + placeholders(cols) + ")"
	var b strings.Builder
	b.Grow(n * (len(row) + 1))
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(row)
	}
	return b.String()
}

func (c *Catalog) queryTitles(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	return c.queryTitlesMode(ctx, false, q, args...)
}

// queryPagedTitles is for queries whose SQL already applies all catalogue
// release and adult guards before LIMIT and OFFSET.
func (c *Catalog) queryPagedTitles(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	return c.queryTitlesMode(ctx, true, q, args...)
}

// queryListRows reads a SQL-gated export page (core.ListRows): the titles
// rows.Detail reports in full, the others with rows.Facts, the facts the
// catalogue's policy reads for ctx's viewer, and their row credits. The
// partial titles never enter the title cache; exportCache keeps the page
// for its image signer.
func (c *Catalog) queryListRows(ctx context.Context, lr *core.ListRows, q string, args ...any) ([]core.Title, error) {
	gen := c.writeGen.Load()
	minute := c.minuteBucket()
	rows, err := store.WorkDB(ctx, c.db).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, st.t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var partial, full []core.Title
	var partialAt, fullAt []int
	for i := range out {
		if lr.Detail != nil && lr.Detail(out[i]) {
			full, fullAt = append(full, out[i]), append(fullAt, i)
		} else {
			partial, partialAt = append(partial, out[i]), append(partialAt, i)
		}
	}
	need := factSet(lr.Facts | c.policyFacts(c.visibilityFor(ctx)) | c.viewerPolicyFacts(ctx))
	if !lr.OmitCredits {
		need |= factRowCredits
	}
	if err := c.hydrateRows(ctx, partial, need, !lr.OmitAddedTime); err != nil {
		return nil, err
	}
	if len(full) > 0 {
		if lr.OmitAddedTime {
			// These projections need the evidence matcher's metadata, but
			// do not display aired counts or "date added".
			if err := c.hydrateMetadataFacts(ctx, full, factsFull); err != nil {
				return nil, err
			}
		} else {
			if err := c.hydrateSlice(ctx, full); err != nil {
				return nil, err
			}
			c.rememberTitles(gen, minute, full)
		}
	}
	for j, i := range partialAt {
		out[i] = partial[j]
	}
	for j, i := range fullAt {
		out[i] = full[j]
	}
	if !lr.OmitCredits {
		c.rememberExportTitles(ctx, gen, minute, core.TitleFacts(need)&core.VisibilityFacts, out)
	}
	return out, nil
}

// exportFactSplit is the fewest keys worth a second fact reader.
const exportFactSplit = 64

// hydrateRows reads set's facts of an export page's partial titles. The
// page is read while the one before it is signed and encoded: its facts
// come from two readers at once, over disjoint halves of its keys (and so
// of the items they fill).
func (c *Catalog) hydrateRows(ctx context.Context, items []core.Title, set factSet, addedTime bool) error {
	if len(items) == 0 {
		return nil
	}
	// No aired counts: an export row shows no season or episode count, and
	// counting them reads every episode of every listed series.
	idx := map[core.RatingKey][]int{}
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		if set&factSet(core.FactHomeRelease) != 0 {
			items[i].HomeReleaseChecked = false
			items[i].HomeReleased = time.Time{}
			items[i].HomeReleaseFallbackAdmitted = false
		}
	}
	if core.ExplicitSearch(ctx) || len(keys) <= 2*exportFactSplit {
		if err := c.hydrateFactBatch(ctx, items, idx, keys, set); err != nil {
			return err
		}
	} else {
		// Large export pages read the two disjoint halves concurrently.
		half := (len(keys) + 1) / 2
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for j, part := range [][]any{keys[:half], keys[half:]} {
			wg.Go(func() {
				errs[j] = c.hydrateFactBatch(ctx, items, idx, part, set)
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
	if err := c.hydrateShows(ctx, items); err != nil {
		return err
	}
	if !addedTime {
		return nil
	}
	return c.applyHydratedAdded(ctx, items)
}

// exportCacheMax bounds exportCache: a few export pages, enough for
// concurrent exports to find their own page when they sign it.
const exportCacheMax = 4096

// exportCacheKey is a title as one viewer's export read it: what it
// carries is what that viewer's policy reads.
type exportCacheKey struct {
	viewer int64
	key    core.RatingKey
}

type cachedExportTitle struct {
	title  core.Title
	facts  core.TitleFacts
	gen    uint64
	minute int64
}

func (c *Catalog) rememberExportTitles(ctx context.Context, gen uint64, minute int64, facts core.TitleFacts, items []core.Title) {
	viewer := core.CatalogViewerID(ctx)
	if viewer == 0 {
		return
	}
	if snapshot := c.titleSnapshots(ctx, gen, minute); snapshot != nil {
		snapshot.mu.Lock()
		if snapshot.exports == nil {
			snapshot.exports = make(map[exportCacheKey]cachedExportTitle)
		}
		for _, item := range items {
			if cacheStoredTitle(item.Key.Kind()) {
				snapshot.exports[exportCacheKey{viewer, item.Key}] = cachedExportTitle{title: cloneTitle(item), facts: facts, gen: gen, minute: minute}
			}
		}
		snapshot.mu.Unlock()
	}
	if pageTitleSnapshotsEnabled(ctx) || c.writeGen.Load() != gen {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.exportCache == nil || len(c.exportCache)+len(items) > exportCacheMax {
		c.exportCache = make(map[exportCacheKey]cachedExportTitle, exportCacheMax)
	}
	for i := range items {
		if cacheStoredTitle(items[i].Key.Kind()) {
			c.exportCache[exportCacheKey{viewer, items[i].Key}] = cachedExportTitle{title: cloneTitle(items[i]), facts: facts, gen: gen, minute: minute}
		}
	}
}

// exportTitle is key as ctx's viewer's current export page read it.
func (c *Catalog) exportTitle(ctx context.Context, key core.RatingKey, gen uint64, minute int64, facts core.TitleFacts) (core.Title, bool) {
	viewer := core.CatalogViewerID(ctx)
	if viewer == 0 {
		return core.Title{}, false
	}
	if snapshot := c.titleSnapshots(ctx, gen, minute); snapshot != nil {
		snapshot.mu.Lock()
		title, ok := snapshot.exports[exportCacheKey{viewer, key}]
		snapshot.mu.Unlock()
		if ok && facts&^title.facts == 0 {
			return cloneTitle(title.title), true
		}
	}
	if pageTitleSnapshotsEnabled(ctx) {
		return core.Title{}, false
	}
	c.cacheMu.RLock()
	ent, ok := c.exportCache[exportCacheKey{viewer, key}]
	c.cacheMu.RUnlock()
	if !ok || ent.gen != gen || ent.minute != minute || facts&^ent.facts != 0 {
		return core.Title{}, false
	}
	return cloneTitle(ent.title), true
}

func (c *Catalog) queryTitlesMode(ctx context.Context, sqlGated bool, q string, args ...any) ([]core.Title, error) {
	items, err := c.queryTitlesRows(ctx, sqlGated, false, q, args...)
	if err != nil {
		return nil, err
	}
	if deferredLibraryRowFacts(ctx, items) {
		return items, nil
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

// queryHistoryTitles reads an extra history column. Keep the viewer's sort
// value out of the shared title cache, including when hydration hits that cache.
func (c *Catalog) queryHistoryTitles(ctx context.Context, sqlGated bool, q string, args ...any) ([]core.Title, error) {
	viewedAt := make(map[core.RatingKey]int64)
	items, err := c.queryTitlesRowsWithHistory(ctx, sqlGated, false, viewedAt, q, args...)
	if err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}
	for i := range items {
		items[i].LastViewedSortAt = viewedAt[items[i].Key]
	}
	return items, nil
}

type listDisplayFactsKey struct{}
type voteCountSampleKey struct{}

// queryTitlesRows hydrates titles before the caller projects episode orders.
// With rowsOnly, movies and shows stay as rows for candidate search to
// filter and complete. Results keep the query's order.
func (c *Catalog) queryTitlesRows(ctx context.Context, sqlGated, rowsOnly bool, q string, args ...any) ([]core.Title, error) {
	return c.queryTitlesRowsWithHistory(ctx, sqlGated, rowsOnly, nil, q, args...)
}

func (c *Catalog) queryTitlesRowsWithHistory(ctx context.Context, sqlGated, rowsOnly bool, viewedAt map[core.RatingKey]int64, q string, args ...any) ([]core.Title, error) {
	gen := c.writeGen.Load()
	minute := c.minuteBucket()
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	var lastViewed int64
	var extra []any
	if viewedAt != nil {
		extra = []any{&lastViewed}
	}
	for rows.Next() {
		st, err := scanTitle(rows, extra...)
		if err != nil {
			return nil, err
		}
		if viewedAt != nil {
			viewedAt[st.t.Key] = lastViewed
		}
		// Let hydration establish an undated season premiere from aired
		// children; the final release gate still excludes unknown dates.
		undatedSeason := st.t.Type == core.TypeSeason && st.t.Released.IsZero()
		if sqlGated || (!st.t.Adult && (st.t.IsReleased(c.now()) || c.HasPlaybackPin(st.t.Key) || c.upcomingMovie(&st.t) || undatedSeason)) {
			out = append(out, st.t)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if sqlGated && ctx.Value(voteCountSampleKey{}) == true {
		return out, nil
	}
	if sqlGated && !rowsOnly && viewedAt == nil && deferLibraryRowFacts(ctx, out) {
		return out, nil
	}
	return c.hydrateTitleRows(ctx, out, gen, minute, sqlGated, rowsOnly)
}

func (c *Catalog) hydrateTitleRows(ctx context.Context, out []core.Title, gen uint64, minute int64, sqlGated, rowsOnly bool) ([]core.Title, error) {
	asRow := func(t *core.Title) bool {
		return rowsOnly && (t.Type == core.TypeMovie || t.Type == core.TypeShow)
	}
	needAt := make([]int, 0, len(out))
	for i := range out {
		if asRow(&out[i]) {
			continue
		}
		if cached, ok := c.snapshotTitle(ctx, out[i].Key, gen, minute); ok {
			out[i] = cached
			continue
		}
		needAt = append(needAt, i)
	}
	rank := rankProjectionFrom(ctx)
	displayFacts, listDisplay := ctx.Value(listDisplayFactsKey{}).(factSet)
	partial := map[core.RatingKey]bool{}
	if len(needAt) > 0 && rank != nil {
		// A ranking window's titles: the projection, then in full each one
		// the caller judges on its full facts.
		need := make([]core.Title, len(needAt))
		for j, i := range needAt {
			need[j] = out[i]
		}
		if err := c.hydrateRankSlice(ctx, need, rank.facts); err != nil {
			return nil, err
		}
		var fullAt []int
		for j, i := range needAt {
			if rank.detail != nil && rank.detail(need[j]) {
				fullAt = append(fullAt, i)
				continue
			}
			out[i] = need[j]
			partial[out[i].Key] = true
		}
		needAt = fullAt
	}
	if len(needAt) > 0 {
		need := make([]core.Title, len(needAt))
		for j, i := range needAt {
			need[j] = out[i]
		}
		facts := factsFull
		if listDisplay {
			facts = displayFacts
		}
		var err error
		if listDisplay && core.SearchSummaryFacts(ctx) {
			// Summary cards need a season premiere and inherited policy,
			// but do not display a series' absolute episode numbering.
			var seasons []*core.Title
			for i := range need {
				if need[i].Type == core.TypeSeason {
					seasons = append(seasons, &need[i])
				}
			}
			if len(seasons) > 0 {
				err = applyAiredCounts(ctx, c.db, c.now(), seasons, c, gen)
			}
			if err == nil {
				err = c.hydrateFacts(ctx, need, core.TitleFacts(facts))
			}
			if candidate := core.SearchCandidatesFrom(ctx); err == nil && candidate != nil && candidate.Detail != nil && factsVisibility&^facts != 0 {
				var details []core.Title
				var positions []int
				for i, title := range need {
					if candidate.Detail(title) {
						details = append(details, title)
						positions = append(positions, i)
					}
				}
				err = c.hydrateFacts(ctx, details, core.TitleFacts(factsVisibility&^facts))
				for i, at := range positions {
					need[at] = details[i]
				}
			}
			if err == nil {
				err = c.hydrateShowPolicy(ctx, need)
			}
		} else {
			err = c.hydrateTitleFacts(ctx, need, facts)
		}
		if err != nil {
			return nil, err
		}
		for j, i := range needAt {
			out[i] = need[j]
		}
	}
	visible := out
	if !sqlGated {
		visible = out[:0]
		for _, t := range out {
			// A row's release gate is the caller's, once its facts are read.
			if asRow(&t) || c.HasPlaybackPin(t.Key) || c.upcomingMovie(&t) || (t.IsReleased(c.now()) && (!(c.config().ReleaseMode == config.ModeDigital) || c.homeVisible(&t))) {
				visible = append(visible, t)
			}
		}
	}
	full := visible
	if rowsOnly || len(partial) > 0 {
		full = make([]core.Title, 0, len(visible))
		for _, t := range visible {
			if !asRow(&t) && !partial[t.Key] {
				full = append(full, t)
			}
		}
	}
	if len(partial) > 0 {
		for _, t := range visible {
			if partial[t.Key] {
				rank.partial = append(rank.partial, t.Key)
			}
		}
	}
	if deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool); !deferred && !listDisplay {
		c.rememberTitleSnapshots(ctx, gen, minute, full)
	}
	return visible, nil
}

// rankProjection is a browse's ranking window (core.WithRankingCandidates)
// as its title reads see it: the facts to read, the titles to read in full
// instead, and the titles read partial.
type rankProjection struct {
	facts   core.TitleFacts
	detail  func(core.Title) bool
	partial []core.RatingKey
}

type rankProjectionKey struct{}

func withRankProjection(ctx context.Context, p *rankProjection) context.Context {
	return context.WithValue(ctx, rankProjectionKey{}, p)
}

func rankProjectionFrom(ctx context.Context) *rankProjection {
	p, _ := ctx.Value(rankProjectionKey{}).(*rankProjection)
	return p
}

func (c *Catalog) getMeta(ctx context.Context, k string) string {
	var v string
	_ = store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, k).Scan(&v)
	return v
}

// setMeta records a sync or sweep marker. No cached read depends on one,
// so it leaves the write generation, which every title, page and count
// cache is stamped with, alone.
func (c *Catalog) setMeta(ctx context.Context, k, v string) error {
	return c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		_, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
		return err
	})
}

const (
	sortTitleFoldedKey     = "sort_title_folded"
	sortTitleFoldedVersion = "2"
	sortTitleFoldBatchSize = 128
	sortTitleRest          = 10 * time.Millisecond // between two writes, at least
)

type sortTitleUpdate struct {
	key                  int64
	title, before, after string
}

func (c *Catalog) requestSortTitleRepair() {
	if c.sortTitleDemand != nil {
		c.sortTitleDemandOnce.Do(func() { close(c.sortTitleDemand) })
	}
}

// RunSortTitleRepair waits for title ordering or alphabet navigation to be
// requested before scanning older sort titles.
func (c *Catalog) RunSortTitleRepair(ctx context.Context) {
	ctx = store.WithSQLiteBackgroundWriter(ctx)
	select {
	case <-ctx.Done():
	case <-c.sortTitleDemand:
		c.FinishStartup(ctx)
	}
}

// ensureSortTitlesFolded normalizes any pre-existing catalog_titles.sort_title
// rows once in keyset-paged batches so /all (ORDER BY sort_title) and
// /firstCharacter bucket counts share the same folded collation on existing
// databases without holding the write lock across the whole table.
func (c *Catalog) ensureSortTitlesFolded(ctx context.Context) {
	if c.getMeta(ctx, sortTitleFoldedKey) == sortTitleFoldedVersion {
		return
	}
	// Keep the upgrade's reads off SQLite's single writer, and off the
	// reserved catalogue pool used by foreground requests.
	reader := c.db
	if c.metadataReadDB != nil {
		reader = c.metadataReadDB
	}
	var total int
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`).Scan(&total); err != nil {
		return
	}
	done := 0
	store.WorkProgress(ctx, "sort_titles", done, total)
	var updates []sortTitleUpdate
	var pace summaryPace
	lastKey := int64(math.MinInt64)
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := reader.QueryContext(ctx,
			`SELECT key, title, sort_title FROM catalog_titles WHERE key > ? ORDER BY key ASC LIMIT ?`,
			lastKey, sortTitleFoldBatchSize)
		if err != nil {
			return
		}
		updates = updates[:0]
		pageRows := 0
		for rows.Next() {
			var key int64
			var title, stored string
			if err := rows.Scan(&key, &title, &stored); err != nil {
				rows.Close()
				return
			}
			lastKey = key
			pageRows++
			if want := foldedSortTitleForRow(title, stored); want != stored {
				updates = append(updates, sortTitleUpdate{key: key, title: title, before: stored, after: want})
			}
		}
		closeErr := rows.Close()
		if rows.Err() != nil || closeErr != nil {
			return
		}
		if err := c.applySortTitleBatch(ctx, updates, &pace); err != nil {
			return
		}
		done += pageRows
		store.WorkProgress(ctx, "sort_titles", done, total)
		if pageRows < sortTitleFoldBatchSize {
			break
		}
	}
	_ = c.setMeta(ctx, sortTitleFoldedKey, sortTitleFoldedVersion)
}

// applySortTitleBatch writes updates in chunks. Each waits while the write-ahead log is
// over its budget, gives way to a save and is made smaller where the disk is slow. It ends
// once it has held the writer for its time, and what it has written stays: the size of the
// last chunk says nothing once something else begins to use the disk.
// After it the writer rests for as long as it worked.
func (c *Catalog) applySortTitleBatch(ctx context.Context, updates []sortTitleUpdate, pace *summaryPace) error {
	for start, end := 0, 0; start < len(updates); start = end {
		most := 2 * pace.limit(sortTitleFoldBatchSize)
		var held time.Duration
		if err := c.retryCatalogWrite(ctx, func(ctx context.Context) error {
			most = max(most/2, 1) // half of a run that gave way
			return store.RunChunkTx(ctx, c.db, func(tx *sql.Tx) error {
				began := time.Now()
				defer func() { held += time.Since(began) }() // a run that gave way counts too
				written, err := writeSortTitles(ctx, tx, store.DialectOf(c.db), updates[start:min(start+most, len(updates))], func() bool {
					return time.Since(began) >= syncWriteHold
				})
				end = start + written
				return err
			})
		}); err != nil {
			return err
		}
		c.writeGen.Add(1)
		pace.note(end-start, held)
		if !waitGap(ctx, max(sortTitleRest, held)) {
			return ctx.Err()
		}
	}
	return nil
}

// writeSortTitles writes updates until enough says so, at least one, and returns how many.
func writeSortTitles(ctx context.Context, tx *sql.Tx, dialect store.Dialect, updates []sortTitleUpdate, enough func() bool) (int, error) {
	if dialect == store.Postgres {
		keys := make([]core.RatingKey, 0, len(updates))
		for _, update := range updates {
			keys = append(keys, core.RatingKey(update.key))
		}
		if err := lockTitleBatchShows(ctx, tx, keys); err != nil {
			return 0, err
		}
	}
	stmt, err := tx.PrepareContext(ctx, `UPDATE catalog_titles SET sort_title=? WHERE key=? AND title=? AND sort_title=?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for i, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.after, u.key, u.title, u.before); err != nil {
			return 0, err
		}
		if enough() {
			return i + 1, nil
		}
	}
	return len(updates), nil
}

// hydrationKeys uses the same bounded binding representation as catalogue
// membership filters, preserving integer rating keys across both dialects.
func (c *Catalog) hydrationKeys(args []any) (string, []any) {
	if len(args) <= inlineKeyLimit {
		return placeholders(len(args)), args
	}
	keys := make([]core.RatingKey, len(args))
	for i, key := range args {
		keys[i] = core.RatingKey(key.(int64))
	}
	where, bound := c.keyMembership("key", false, keys)
	return strings.TrimSuffix(strings.TrimPrefix(where, "key IN ("), ")"), bound
}

func (c *Catalog) jsonHydrationKeys(args []any) (string, []any) {
	keys := make([]core.RatingKey, len(args))
	for i, key := range args {
		keys[i] = core.RatingKey(key.(int64))
	}
	return jsonIntegerRows(c.db), []any{ratingKeyJSON(keys)}
}

func unixDate(text string) time.Time {
	if at, _ := strconv.ParseInt(text, 10, 64); at != 0 {
		return time.Unix(at, 0).UTC()
	}
	return time.Time{}
}
