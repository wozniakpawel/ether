package livetv

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// CatchUpTitleAdmission compiles the catalogue's viewer policy against the
// linked title key in a guide row. The caller handles unlinked programmes.
type CatchUpTitleAdmission func(context.Context, *core.User, string, string) (string, []any, error)

func (h liveTVHost) catchUpHomePage(ctx context.Context, viewer *core.User, q frontend.CatchUpQuery) (frontend.CatchUpPage, error) {
	var page frontend.CatchUpPage
	ctx, view, err := h.catchUpViewOf(ctx, viewer)
	if err != nil || view == nil {
		return page, err
	}
	now := h.s.clockNow()
	channels := make([]shelfChannel, 0, len(view.channels))
	byID := make(map[string]Channel, len(view.channels))
	for _, ch := range view.channels {
		if ch.GuideID == "" {
			continue
		}
		channels = append(channels, shelfChannel{ch.ID, guideSource(ch), ch.GuideID, now.Add(-time.Duration(min(ch.ArchiveDays(), 30)) * 24 * time.Hour).UnixMilli()})
		byID[ch.ID] = ch
	}
	if len(channels) == 0 {
		return page, nil
	}
	archive, err := json.Marshal(channels)
	if err != nil {
		return page, err
	}
	dialect := store.DialectOf(h.s.o.DB)
	key := "COALESCE(json_extract(p.data,'$.item.key'),0)"
	idCollation := ""
	if dialect == store.Postgres {
		key = "COALESCE(CAST(CAST(p.data AS json)->'item'->>'key' AS bigint),0)"
		idCollation = ` COLLATE "C"`
	}
	policy := "1=1"
	var policyArgs []any
	if h.s.o.CatchUpTitleAdmission != nil {
		policy, policyArgs, err = h.s.o.CatchUpTitleAdmission(ctx, viewer, view.policy.MaxRating, key)
		if err != nil {
			return page, err
		}
	} else if h.s.o.Catalog != nil {
		return page, core.ErrNotAvailable
	}
	policy = "(" + key + "=0 OR (" + policy + "))"
	form, err := h.s.guideForm(ctx)
	if err != nil {
		return page, err
	}
	window := form.join("a.source", "a.guide") + ` AND p.start_ms>=a.earliest`
	eligible := catchUpGuidePredicate(dialect) + " AND " + policy
	// The airings a page is chosen from, and what narrows them before the
	// viewer's policy does.
	airings, started := `archive a JOIN `+window, ""
	args := []any{string(archive)}
	if q.InProgress {
		channelID := `substr(w.programme_id,1,LENGTH(w.programme_id)-1-LENGTH(CAST(w.start_ms AS TEXT)))`
		airings = `livetv_catchup_watch w
			JOIN archive a ON a.id=` + channelID + `
			JOIN ` + window + ` AND p.start_ms=w.start_ms`
		started = `w.user_id=? AND w.offset_ms>0 AND `
		args = append(args, viewer.ID)
	}
	rating := guideItemRating(dialect)
	caps, capArgs, err := h.s.catchUpRatingCaps(ctx, rating, []string{viewer.MaxContentRating, view.policy.MaxRating}, func() ([]string, error) {
		return h.s.readGuideRatings(ctx, `WITH archive(id,source,guide,earliest) AS (`+shelfChannelRows(dialect)+`)
			SELECT DISTINCT `+rating+` FROM `+airings+` WHERE `+started+`p.end_ms<=? AND `+rating+`<>''`,
			append(slices.Clone(args), now.UnixMilli())...)
	})
	if err != nil {
		return page, err
	}
	eligible += caps
	policyArgs = append(policyArgs, capArgs...)
	if len(view.policy.blockedGenres) > 0 {
		blocked, blockedArgs := guideGenreIn(dialect, view.policy.blockedGenres)
		eligible += " AND NOT " + blocked
		policyArgs = append(policyArgs, blockedArgs...)
	}
	kind := frontend.TypeEpisode
	order := "start_ms DESC,airing" + idCollation
	var selected string
	switch {
	case q.InProgress:
		selected = `SELECT a.id,` + form.data() + ` AS data,w.last_viewed_ms,w.programme_id AS airing FROM ` + airings + `
			WHERE ` + started + eligible
		order = "last_viewed_ms DESC,airing DESC"
	case q.Recursive:
		selected = `SELECT a.id,` + form.data() + ` AS data,p.start_ms,a.id || '-' || CAST(p.start_ms AS TEXT) AS airing
			FROM ` + airings + ` WHERE ` + eligible
	default:
		kind = frontend.TypeShow
		// Apply viewer admission before selecting the newest airing of each
		// show. Older eligible airings can still represent a show.
		selected = `SELECT candidates.* FROM (
			SELECT eligible.*, ROW_NUMBER() OVER (PARTITION BY title_key ORDER BY ` + order + `) AS rank_in_show
			FROM (SELECT a.id,` + form.data() + ` AS data,p.start_ms,p.title_key,a.id || '-' || CAST(p.start_ms AS TEXT) AS airing
				FROM ` + airings + ` WHERE ` + eligible + `) eligible
		) candidates WHERE rank_in_show=1`
	}
	args = append(args, now.UnixMilli())
	args = append(args, policyArgs...)
	limit := min(max(q.Limit, 1), 1000)
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, h.s.o.DB),
		`WITH archive(id,source,guide,earliest) AS (`+shelfChannelRows(dialect)+`)
		SELECT id,data FROM (`+selected+`) home_catchup ORDER BY `+order+` LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			break
		}
		p, _, decodeErr := catchUpRow(byID[id], raw, now, "")
		if decodeErr != nil {
			err = decodeErr
			break
		}
		page.Total++
		if len(page.Items) < limit {
			page.Items = append(page.Items, catchUpLibraryItem(p, kind))
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return frontend.CatchUpPage{}, err
	}
	return page, h.s.fillCatchUpWatch(ctx, viewer, page.Items, nil)
}

// guideGenreIn matches guide rows (p) whose programme names one of the genres.
func guideGenreIn(dialect store.Dialect, genres []string) (string, []any) {
	folded := make([]string, len(genres))
	for i, genre := range genres {
		folded[i] = strings.ToLower(strings.TrimSpace(genre))
	}
	values := "json_each(p.data,'$.item.genres') g"
	if dialect == store.Postgres {
		item := "CAST(p.data AS json)->'item'->'genres'"
		values = "json_array_elements_text(CASE WHEN json_typeof(" + item + ")='array' THEN " + item + " ELSE '[]'::json END) g(value)"
	}
	match, args := store.FoldInSQL(dialect, "TRIM(g.value)", folded)
	return "EXISTS (SELECT 1 FROM " + values + " WHERE " + match + ")", args
}
