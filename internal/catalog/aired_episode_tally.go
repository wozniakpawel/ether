package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// AiredEpisodeTallies counts, for each show, the aired episodes
// CachedAiredEpisodes lists and how many of them userID has played (a
// watch row with a view), by season, without reading the episodes. Aired
// episodes released after settled, or named in judge, are not counted:
// their keys are returned for the caller to judge one by one. A zero
// settled counts every aired episode. One count statement covers all shows.
func (c *Catalog) AiredEpisodeTallies(ctx context.Context, userID int64, shows []core.RatingKey, settled time.Time, judge []core.RatingKey) (map[core.RatingKey]core.AiredEpisodeTally, error) {
	out := make(map[core.RatingKey]core.AiredEpisodeTally, len(shows))
	var keys []core.RatingKey
	for _, show := range shows {
		if show == 0 || show.Kind() != core.KindShow {
			return nil, errors.New("catalog: invalid aired episode query")
		}
		if _, ok := out[show]; !ok {
			out[show] = core.AiredEpisodeTally{Seasons: map[int]core.EpisodeTally{}}
			keys = append(keys, show)
		}
	}
	var named []core.RatingKey
	for _, key := range uniqueRatingKeys(judge) {
		if key.Kind() == core.KindEpisode {
			named = append(named, key)
		}
	}
	asOf := c.now().Unix()
	settle := asOf
	if !settled.IsZero() && settled.Unix() < settle {
		settle = settled.Unix()
	}
	if len(keys) > 0 {
		chosen, err := c.readShowOrders(ctx, keys)
		if err != nil {
			return nil, err
		}
		if settle >= asOf && len(named) == 0 {
			if keys, err = c.sharedEpisodeTallies(ctx, userID, asOf, keys, chosen, out); err != nil {
				return nil, err
			}
			if len(keys) == 0 {
				return out, nil
			}
		}
		query, args, err := c.airedEpisodeTallyQuery(ctx, keys, chosen, userID, asOf, settle, named)
		if err != nil {
			return nil, err
		}
		rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var show, key int64
			var season, n, played int
			if err := rows.Scan(&show, &season, &key, &n, &played); err != nil {
				rows.Close()
				return nil, err
			}
			tally, ok := out[core.RatingKey(show)]
			if !ok {
				continue
			}
			tally.Total += n
			if key != 0 {
				for range n {
					tally.Judge = append(tally.Judge, core.RatingKey(key))
				}
			} else {
				tally.Seasons[season] = core.EpisodeTally{Aired: n, Played: played}
			}
			out[core.RatingKey(show)] = tally
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sharedEpisodeTallies fills out for the shows in the catalogue's own order from
// what all viewers share, and returns the others: another order has other
// seasons, and its own dates.
func (c *Catalog) sharedEpisodeTallies(ctx context.Context, userID, asOf int64, shows []core.RatingKey, chosen map[core.RatingKey]showOrder, out map[core.RatingKey]core.AiredEpisodeTally) (rest []core.RatingKey, err error) {
	var own []core.RatingKey
	for _, show := range shows {
		if usesEpisodeLayout(chosen[show]) == 0 {
			own = append(own, show)
		} else {
			rest = append(rest, show)
		}
	}
	facts, err := c.showEpisodeFacts(ctx, time.Unix(asOf, 0), own)
	if err != nil {
		return nil, err
	}
	if facts == nil {
		return shows, nil
	}
	played, err := c.playedEpisodes(ctx, userID, asOf, own, facts)
	if err != nil {
		return nil, err
	}
	for _, show := range own {
		tally := out[show]
		for season, aired := range facts[show].tally {
			tally.Total += aired
			tally.Seasons[season] = core.EpisodeTally{Aired: aired, Played: played[airedSeasonID{show, season}]}
		}
		out[show] = tally
	}
	return rest, nil
}

func (c *Catalog) airedEpisodeTallyQuery(ctx context.Context, shows []core.RatingKey, chosen map[core.RatingKey]showOrder, userID, asOf, settle int64, named []core.RatingKey) (string, []any, error) {
	selected, args, err := episodeScopeSelection(store.DialectOf(c.metadataReader(ctx)), shows, chosen)
	if err != nil {
		return "", nil, err
	}
	// Counts only need the season number. Leaving out the canonical season
	// key keeps the episode lookup entirely within the children index.
	scope := episodeScopeProjectionSQL(selected, "0", c.indexedBy(titleChildrenIndex))
	judgeKey := "CAST(0 AS BIGINT)"
	if settle < asOf || len(named) > 0 {
		judge := scopedAirAfter
		args = append(args, settle, time.Unix(settle, 0).UTC().Format(time.DateOnly))
		if len(named) > 0 {
			listed, bind := c.keyMembership("e.key", false, named)
			judge += " OR " + listed
			args = append(args, bind...)
		}
		judgeKey = "CASE WHEN " + judge + " THEN e.key ELSE " + judgeKey + " END"
	}
	args = append(args, asOf, time.Unix(asOf, 0).UTC().Format(time.DateOnly), userID)
	// Group settled rows by season and rows to judge by episode key in the
	// same pass. Watch history is needed only for the settled group.
	return scope + `,
 aired_episodes AS (
 SELECT e.show_key,e.season,e.key,` + judgeKey + ` AS judge_key
 FROM scoped_episodes e WHERE e.adult=0 AND ` + scopedAired + `
 )
 SELECT e.show_key,e.season,e.judge_key,COUNT(*),COUNT(w.rating_key)
 FROM aired_episodes e LEFT JOIN state_watch w
 ON e.judge_key=0 AND w.user_id=? AND w.rating_key=e.key AND w.view_count>0
 GROUP BY e.show_key,e.season,e.judge_key`, args, nil
}
