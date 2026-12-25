package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) searchOrderProjection(ctx context.Context, order core.SearchPageOrder, now time.Time) (number, secondary, title, secondaryTitle string, args []any, err error) {
	number, secondary, title, secondaryTitle = "0.0", "0", "''", "''"
	switch order.Sort {
	case core.SortTitle:
		title = "t.sort_title"
		if order.SeriesTitleSort {
			// An upgrade copies the series titles after the server listens;
			// an episode not reached yet reads its series row.
			title = `CASE WHEN t.type='episode' THEN COALESCE(NULLIF(t.episode_show_sort_title,''),
				NULLIF((SELECT s.sort_title FROM catalog_titles s WHERE s.key=t.show_key AND s.type='show'),''),t.sort_title)
				ELSE t.sort_title END`
		}
		if order.EpisodeTitleTieBreak {
			secondaryTitle = "t.sort_title"
		}
	case core.SortYear, core.SortRating, core.SortPopularity, core.SortReleased, core.SortContentRating:
		number = sortColumn("t", order.Sort)
	case core.SortAdded:
		number = "COALESCE(" + c.airAddedProjection() + ",0)"
		args = airAddedArgs(now)
	case core.SortDuration:
		number = "CASE WHEN t.runtime_sec>0 THEN t.runtime_sec ELSE 0 END"
	case core.SortRandom:
		number = shuffleRank("t")
	case core.SortIndex:
		number = "CASE t.type WHEN 'episode' THEN t.episode WHEN 'season' THEN t.season ELSE t.key END"
	case core.SortEpisodeSequence:
		number, secondary = "t.season", "t.episode"
	}
	if order.EpisodeOrder != nil && c.canProjectAlternateOrders() &&
		(order.Sort == core.SortIndex || order.Sort == core.SortEpisodeSequence) {
		choice := order.EpisodeOrder.OrderChoices
		season, seasonArgs, err := c.searchProjectedCoordinate(ctx, "s", "season_number", choice)
		if err != nil {
			return "", "", "", "", nil, err
		}
		episode, episodeArgs, err := c.searchProjectedCoordinate(ctx, "e", "episode_number", choice)
		if err != nil {
			return "", "", "", "", nil, err
		}
		if order.Sort == core.SortIndex {
			number = "CASE t.type WHEN 'episode' THEN " + episode + " WHEN 'season' THEN " + season + " ELSE t.key END"
			args = append(episodeArgs, seasonArgs...)
		} else {
			episodeSeason, bind, err := c.searchProjectedCoordinate(ctx, "e", "season_number", choice)
			if err != nil {
				return "", "", "", "", nil, err
			}
			number = "CASE t.type WHEN 'episode' THEN " + episodeSeason + " WHEN 'season' THEN " + season + " ELSE t.season END"
			secondary = "CASE t.type WHEN 'episode' THEN " + episode + " ELSE t.episode END"
			args = append(append(bind, seasonArgs...), episodeArgs...)
		}
	}
	return number, secondary, title, secondaryTitle, args, nil
}

func (c *Catalog) searchProjectedCoordinate(ctx context.Context, alias, column string, choices []core.IndexedEpisodeOrderChoice) (string, []any, error) {
	projection, args, err := c.indexedSeasonCoordinates(ctx, alias, choices)
	if err != nil {
		return "", nil, err
	}
	return "(SELECT (" + projection + "SELECT " + column + " FROM coordinates) FROM catalog_titles " + alias +
		" WHERE " + alias + ".key=t.key)", args, nil
}

// A random search has a stable start in the catalogue's indexed shuffle
// order. Derive it from the request identity so a new page or a restart
// preserves the same order without retaining per-request state.
func searchShuffleOrder(order core.SearchPageOrder, identity string) (pivot int64, desc bool) {
	sum := sha256.Sum256([]byte(identity))
	return shuffleStart(int64(binary.BigEndian.Uint64(sum[:8])), order.Desc)
}

func randomPivot(pivot int64, desc bool) int64 {
	if desc {
		return pivot + 1
	}
	return pivot
}

// A key sort is an identity order, including around live anchors. Name
// relevance still precedes the other search sorts.
func rankedSearchOrderSQL(order core.SearchPageOrder, dialect store.Dialect) string {
	rank := searchPageOrderSQL(order, dialect)
	if order.Sort == core.SortKey {
		return rank
	}
	if order.Sort == "" {
		// All names that answer the query are one group (sameNameGroup).
		return "CASE WHEN name_rank>0 THEN 0 ELSE 1 END," + rank
	}
	return "name_rank DESC," + rank
}

func searchPageOrderSQL(order core.SearchPageOrder, dialect store.Dialect) string {
	dir := " ASC"
	if order.Desc {
		dir = " DESC"
	}
	switch order.Sort {
	case core.SortKey:
		return "key" + dir
	case core.SortRandom:
		return "sort_num" + dir + ",key" + dir
	case core.SortIndex:
		collation := " COLLATE BINARY"
		if dialect == store.Postgres {
			collation = ` COLLATE "C"`
		}
		return "sort_title" + collation + dir + ",sort_num" + dir + ",key"
	case core.SortEpisodeSequence:
		return "sort_num,sort_secondary,key"
	case core.SortTitle:
		collation := " COLLATE BINARY"
		if dialect == store.Postgres {
			collation = ` COLLATE "C"`
		}
		terms := "sort_title" + collation + dir
		if order.EpisodeTitleTieBreak || order.CollectionTitleOrder {
			terms += ",sort_title_secondary" + collation + dir
		}
		return terms + ",key"
	case core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration, core.SortAdded, core.SortContentRating, core.SortLastViewed:
		return "CASE WHEN sort_num=0 THEN 1 ELSE 0 END,sort_num" + dir + ",key"
	case core.SortReleased:
		keys := "key DESC"
		if order.Desc {
			keys = "key ASC"
		}
		return core.ReleaseDateOrderSQL("sort_num", order.Desc) + "," + keys
	default:
		return "score DESC,popularity DESC,key"
	}
}

func (r *rootSearchRank) liveSortValues(order core.SearchPageOrder, now time.Time) {
	t := r.live
	switch order.Sort {
	case core.SortTitle:
		r.sortTitle = core.EffectiveSortTitle(t.Title, t.SortTitle)
		if order.EpisodeTitleTieBreak {
			r.sortTitleSecondary = r.sortTitle
		}
		if order.SeriesTitleSort && t.Type == core.TypeEpisode && t.ShowTitle != "" {
			r.sortTitle = core.EffectiveSortTitle(t.ShowTitle, "")
		}
	case core.SortYear:
		r.sortNumber = float64(t.Year)
	case core.SortRating:
		r.sortNumber = core.WeightedRating(t.Type, t.Rating, t.VoteCount)
	case core.SortContentRating:
		r.sortNumber = float64(titleRatingRank(t.ContentRating, t.EnforcementRating))
	case core.SortLastViewed:
		r.sortNumber = float64(t.LastViewedSortAt)
	case core.SortRandom:
		key := int64(r.key)
		r.sortNumber = float64(((key%shuffleRange)*1103515245 + (key/shuffleRange)*48271) % shuffleRange)
	case core.SortIndex:
		if t.Key.IsPluginKey() {
			r.sortTitle = core.SearchPluginIndexOrder(*t)
			break
		}
		switch t.Type {
		case core.TypeEpisode:
			r.sortNumber = float64(t.Episode)
		case core.TypeSeason:
			r.sortNumber = float64(t.Season)
		default:
			r.sortNumber = float64(r.key)
		}
	case core.SortEpisodeSequence:
		r.sortNumber, r.sortSecondary = float64(t.Season), t.Episode
	case core.SortPopularity:
		r.sortNumber = t.Popularity
	case core.SortDuration:
		r.sortNumber = max(0, t.Runtime.Seconds())
	case core.SortAdded:
		date := t.DateAdded(now)
		if t.Key.IsPluginKey() && t.PluginAddedAt > 0 {
			date = time.Unix(t.PluginAddedAt, 0)
		}
		if !date.IsZero() {
			r.sortNumber = float64(date.Unix())
		}
	case core.SortReleased:
		r.sortNumber = float64(t.StoredReleaseTimestamp)
		if !t.Released.IsZero() {
			r.sortNumber = float64(t.Released.Unix())
		}
	}
}

func compareSearchOrder(order core.SearchPageOrder, a, b rootSearchRank) int {
	if a.leadPosition != b.leadPosition {
		if a.leadPosition == 0 {
			return 1
		}
		if b.leadPosition == 0 {
			return -1
		}
		return cmp.Compare(a.leadPosition, b.leadPosition)
	}
	if order.Sort == "" {
		return compareRootSearchRank(a, b)
	}
	if tier := cmp.Compare(b.nameRank, a.nameRank); order.Sort != core.SortKey && tier != 0 {
		return tier
	}
	var value int
	switch order.Sort {
	case core.SortKey:
		value = cmp.Compare(a.key, b.key)
	case core.SortTitle:
		value = cmp.Or(strings.Compare(a.sortTitle, b.sortTitle), strings.Compare(a.sortTitleSecondary, b.sortTitleSecondary))
	case core.SortRandom:
		value = cmp.Compare(a.sortNumber, b.sortNumber)
		if value == 0 {
			value = cmp.Compare(a.key, b.key)
		}
	case core.SortIndex:
		value = cmp.Or(strings.Compare(a.sortTitle, b.sortTitle), cmp.Compare(a.sortNumber, b.sortNumber))
	case core.SortEpisodeSequence:
		return cmp.Or(cmp.Compare(a.sortNumber, b.sortNumber), cmp.Compare(a.sortSecondary, b.sortSecondary), cmp.Compare(a.key, b.key))
	case core.SortReleased:
		if value := core.CompareReleaseDates(int64(a.sortNumber), int64(b.sortNumber), order.Desc); value != 0 {
			return value
		}
		return core.CompareReleaseKeys(a.key, b.key, order.Desc)
	default:
		if (a.sortNumber == 0) != (b.sortNumber == 0) {
			if a.sortNumber == 0 {
				return 1
			}
			return -1
		}
		value = cmp.Compare(a.sortNumber, b.sortNumber)
	}
	if value == 0 {
		return cmp.Compare(a.key, b.key)
	}
	if order.Desc {
		return -value
	}
	return value
}
