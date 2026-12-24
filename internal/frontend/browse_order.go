package frontend

import (
	compare "cmp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// SortBrowseTitles orders an assembled set before the caller slices it.
func SortBrowseTitles(items []core.Title, q ItemQuery) {
	if q.Sort == core.SortEpisodeSequence {
		slices.SortStableFunc(items, core.CompareEpisodeSequence)
		return
	}
	if q.Sort == core.SortReleased {
		slices.SortStableFunc(items, func(a, b core.Title) int {
			return core.CompareTitleRelease(a, b, q.Desc)
		})
		return
	}
	now := time.Now()
	addedTime := func(t core.Title) time.Time {
		if t.Key.IsPluginKey() && t.PluginAddedAt > 0 {
			return time.Unix(t.PluginAddedAt, 0).UTC()
		}
		return t.DateAdded(now)
	}
	contentRatingRank := func(t core.Title) contentrating.Level {
		if strings.TrimSpace(t.EnforcementRating) == contentrating.UncertifiedAdult {
			return contentrating.Adult + 1
		}
		return max(contentrating.LevelOf(t.ContentRating), contentrating.EnforceLevelOf(t.EnforcementRating))
	}
	sortTitle := func(t core.Title) string {
		if q.SeriesTitleSort && t.Type == core.TypeEpisode && t.ShowTitle != "" {
			return core.EffectiveSortTitle(t.ShowTitle, "")
		}
		return core.EffectiveSortTitle(t.Title, t.SortTitle)
	}
	// A title missing the sorted value goes last in either direction; a
	// sort never drops it or floats it to the top of an ascending list.
	missing := func(t core.Title) bool {
		switch q.Sort {
		case core.SortAdded:
			return addedTime(t).IsZero()
		case core.SortYear:
			return t.Year == 0
		case core.SortRating:
			return t.Rating == 0
		case core.SortContentRating:
			return contentRatingRank(t) == contentrating.Unrated
		case core.SortPopularity:
			return t.Popularity == 0
		case core.SortDuration:
			return t.Runtime <= 0
		}
		return false
	}
	// Plugin tracks carry one indexed album/disc/position key; use it when
	// every item has one so browse, seek cursors and album expansion agree.
	tracksOrdered := q.Sort == core.SortIndex && !slices.ContainsFunc(items, func(title core.Title) bool {
		return title.TrackOrder == ""
	})
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if am, bm := missing(a), missing(b); am != bm {
			return bm
		}
		cmp := 0
		switch q.Sort {
		case core.SortKey:
			cmp = compare.Compare(a.Key, b.Key)
		case core.SortTitle:
			cmp = strings.Compare(sortTitle(a), sortTitle(b))
			if cmp == 0 && q.EpisodeTitleTieBreak {
				cmp = strings.Compare(core.EffectiveSortTitle(a.Title, a.SortTitle), core.EffectiveSortTitle(b.Title, b.SortTitle))
			}
		case core.SortAdded:
			ad, bd := addedTime(a), addedTime(b)
			if ad.Before(bd) {
				cmp = -1
			} else if ad.After(bd) {
				cmp = 1
			}
		case core.SortYear:
			if a.Year < b.Year {
				cmp = -1
			} else if a.Year > b.Year {
				cmp = 1
			}
		case core.SortRating:
			// The catalogue's vote-weighted rating; items without vote
			// counts keep their plain rating.
			cmp = compare.Compare(core.WeightedRating(a.Type, a.Rating, a.VoteCount), core.WeightedRating(b.Type, b.Rating, b.VoteCount))
		case core.SortPopularity:
			if a.Popularity < b.Popularity {
				cmp = -1
			} else if a.Popularity > b.Popularity {
				cmp = 1
			}
		case core.SortDuration:
			if a.Runtime < b.Runtime {
				cmp = -1
			} else if a.Runtime > b.Runtime {
				cmp = 1
			}
		case core.SortContentRating:
			cmp = compare.Compare(contentRatingRank(a), contentRatingRank(b))
		case core.SortUpdated:
			cmp = a.UpdatedAt.Compare(b.UpdatedAt)
		case core.SortPlayed, core.SortLastViewed:
			if (a.LastViewedSortAt <= 0) != (b.LastViewedSortAt <= 0) {
				return a.LastViewedSortAt > 0
			}
			cmp = compare.Compare(a.LastViewedSortAt, b.LastViewedSortAt)
		case core.SortIndex:
			if tracksOrdered {
				cmp = strings.Compare(a.TrackOrder, b.TrackOrder)
				if cmp == 0 {
					ar, br := string(a.ItemRef), string(b.ItemRef)
					if a.Key.IsPluginPartKey() {
						ar = a.Key.String()
					}
					if b.Key.IsPluginPartKey() {
						br = b.Key.String()
					}
					cmp = strings.Compare(ar, br)
				}
				break
			}
			if a.ParentKey != b.ParentKey && (a.ParentTitle != "" || b.ParentTitle != "") {
				cmp = strings.Compare(strings.ToLower(a.ParentTitle), strings.ToLower(b.ParentTitle))
			}
			if cmp == 0 && a.ParentKey != b.ParentKey {
				if a.ParentKey < b.ParentKey {
					cmp = -1
				} else {
					cmp = 1
				}
			}
			if cmp == 0 {
				da, db := a.Disc, b.Disc
				if da <= 0 {
					da = 1
				}
				if db <= 0 {
					db = 1
				}
				if da < db {
					cmp = -1
				} else if da > db {
					cmp = 1
				}
			}
			if cmp == 0 {
				if a.ItemIndex < b.ItemIndex {
					cmp = -1
				} else if a.ItemIndex > b.ItemIndex {
					cmp = 1
				}
			}
			if cmp == 0 {
				cmp = strings.Compare(core.EffectiveSortTitle(a.Title, a.SortTitle), core.EffectiveSortTitle(b.Title, b.SortTitle))
			}
		}
		if cmp == 0 {
			return a.Key < b.Key
		}
		if q.Desc {
			return cmp > 0
		}
		return cmp < 0
	})
}
