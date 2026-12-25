package livetv

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

type homeAiring struct {
	channel string
	start   time.Time
	score   float64
}

// HomeLiveRows reads the shortlists produced by the availability worker.
// Membership is rechecked against the current airing and viewer policy. When a
// programme they name is over, the rows are reported as pending while the next
// shortlist is made.
func (s *Service) HomeLiveRows(ctx context.Context, u *core.User, now, until time.Time, limit int, kinds ...string) (map[string]HomeLiveRow, error) {
	limit = min(max(limit, 1), homeChannelLimit)
	snapshot, err := s.homeAvailability(ctx, u)
	if err != nil {
		return nil, err
	}
	wanted := func(kind string) bool { return len(kinds) == 0 || slices.Contains(kinds, kind) }
	wantTrending := wanted(core.LiveHomeTrending) || !snapshot.liveHistory && wanted(core.LiveHomeForYou)
	include := func(kind string) bool {
		if kind == core.LiveHomeTrending {
			return wantTrending
		}
		return wanted(kind)
	}
	var favorites []string
	if wanted(core.LiveHomeFavourites) {
		var err error
		favorites, err = s.favoriteHomeIDs(ctx, u)
		if err != nil {
			return nil, err
		}
		favorites = favorites[:min(len(favorites), limit*2)]
	}
	out := make(map[string]HomeLiveRow, len(snapshot.liveRows)+1)
	ids := slices.Clone(favorites)
	seen := make(map[string]bool)
	for _, id := range ids {
		seen[id] = true
	}
	for kind, row := range snapshot.liveRows {
		if !include(kind) {
			continue
		}
		for _, a := range row[:min(limit, len(row))] {
			if !seen[a.channel] {
				seen[a.channel] = true
				ids = append(ids, a.channel)
			}
		}
	}
	cs, ps, err := s.OnNowForIDs(ctx, u, now, until, ids)
	if err != nil {
		return nil, err
	}
	channels := make(map[string]Channel, len(cs))
	programmes := make(map[string][]Programme, len(cs))
	current := make(map[string]time.Time, len(cs))
	for _, c := range cs {
		channels[c.ID] = c
	}
	for _, p := range ps {
		if p.Item.Slate != "" {
			continue
		}
		programmes[p.ChannelID] = append(programmes[p.ChannelID], p)
		if !p.Start.After(now) && p.End.After(now) {
			current[p.ChannelID] = p.Start
		}
	}
	over := false
	appendChannel := func(kind, id string, start time.Time) {
		nowStart, ok := current[id]
		if _, allowed := channels[id]; !allowed || !ok || !start.IsZero() && !nowStart.Equal(start) {
			over = over || allowed && !start.IsZero()
			return
		}
		row := out[kind]
		row.Channels = append(row.Channels, channels[id])
		row.Programmes = append(row.Programmes, programmes[id]...)
		out[kind] = row
	}
	for _, id := range favorites {
		appendChannel(core.LiveHomeFavourites, id, time.Time{})
		if len(out[core.LiveHomeFavourites].Channels) == limit {
			break
		}
	}
	for kind, row := range snapshot.liveRows {
		if !include(kind) {
			continue
		}
		for _, a := range row[:min(limit, len(row))] {
			appendChannel(kind, a.channel, a.start)
		}
	}
	if over && s.selectionPending(ctx, u, snapshot.liveRowsRevision) {
		core.ReportHomeWorkPending(ctx)
	}
	if wanted(core.LiveHomeForYou) && !snapshot.liveHistory && len(out[core.LiveHomeTrending].Channels) > 0 {
		row := out[core.LiveHomeTrending]
		row.TrendingFallback = true
		out[core.LiveHomeForYou] = row
	}
	if !wanted(core.LiveHomeTrending) {
		delete(out, core.LiveHomeTrending)
	}
	return out, nil
}

type HomeLiveRow struct {
	Channels         []Channel
	Programmes       []Programme
	TrendingFallback bool
}

func (s *Service) favoriteHomeIDs(ctx context.Context, u *core.User) ([]string, error) {
	if u == nil || u.ID <= 0 {
		return nil, nil
	}
	return reqmemo.Do(ctx, "livetv-home-favourites:"+strconv.FormatInt(u.ID, 10), func() ([]string, error) {
		return favorites.ChannelIDs(ctx, s.o.DB, u.ID, homeChannelLimit*2)
	})
}

// Live home ranking runs on the availability worker. It uses only the current
// programme from each channel and local, already matched metadata.
func (s *Service) rankLiveHome(ctx context.Context, u *core.User, channels []Channel, now time.Time, stage func(string)) (map[string][]homeAiring, bool, error) {
	personal, genres, trending := s.liveHomeScores(ctx, u.ID, now)
	stage("watched")
	active := s.activeWatchedChannels()
	rows := make(map[string][]homeAiring)
	add := func(kind string, p Programme, score float64) {
		if score > 0 {
			rows[kind] = append(rows[kind], homeAiring{p.ChannelID, p.Start, score})
		}
	}
	_, groups := s.getOwnerGroupCacheState()
	// Ranking considers the whole admitted lineup. The guide query already
	// accepts a set of keys in one bind, so read the current airings together.
	guideCtx, ready, err := s.withWarmVirtual(ctx, channels)
	if err != nil {
		return nil, false, err
	}
	for _, c := range channels {
		if c.Personal != nil && ready != nil {
			ready[c.ID] = true
		}
	}
	programmes, err := s.readProgrammesAt(guideCtx, channels, now, ready)
	if err != nil {
		return nil, false, err
	}
	for i, p := range programmes {
		if p.Start.After(now) || !p.End.After(now) || p.Item.Slate != "" {
			delete(programmes, i)
		}
	}
	stage("airings")
	metadata := s.liveHomeMetadata(ctx, programmes, len(channels))
	stage("titles")
	for index, c := range channels {
		p, ok := programmes[index]
		if !ok {
			continue
		}
		p.ChannelID = c.ID
		var groupNames []string
		if groups != nil {
			for _, g := range groups.memberships(c.SourceID, c.Group, c.ID) {
				groupNames = append(groupNames, g.Name)
			}
		}
		tags := liveHomeTags(c, &p, groupNames...)
		personalScore := personal[c.ID]
		genreScore := 0.0
		for _, tag := range tags {
			genreScore = max(genreScore, genres[tag])
		}
		add(core.LiveHomeForYou, p, personalScore+0.35*genreScore)
		trendScore := trending[c.ID]
		if active[c.ID] {
			trendScore += float64((30 * time.Minute).Milliseconds())
		}
		add(core.LiveHomeTrending, p, trendScore)
		if t, ok := metadata[liveHomeMetadataKey(p)]; ok && (t.IDs.TMDB != 0 || t.IDs.TVDB != 0) {
			add("live-popular", p, t.Popularity)
			if t.VoteCount > 0 {
				add("live-top-rated", p, t.Rating)
			}
		}
		if p.Item.Premiere || p.Item.Live {
			add("live-new", p, 1)
		}
		for _, tag := range tags {
			switch tag {
			case "news", "sports", "events", "kids", "music", "talk":
				add("live-"+tag, p, 1)
			}
		}
	}
	for kind, row := range rows {
		if (kind == "live-popular" || kind == "live-top-rated") && len(row) < 2 {
			delete(rows, kind)
			continue
		}
		slices.SortStableFunc(row, func(a, b homeAiring) int {
			switch {
			case a.score > b.score:
				return -1
			case a.score < b.score:
				return 1
			default:
				return strings.Compare(a.channel, b.channel)
			}
		})
		rows[kind] = slices.Clone(row[:min(homeChannelLimit, len(row))])
	}
	return rows, len(personal) > 0, nil
}

func (s *Service) liveHomeMetadata(ctx context.Context, programmes map[int]Programme, channelCount int) map[core.RatingKey]core.Title {
	cache, ok := s.o.Catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok || len(programmes) == 0 {
		return nil
	}
	keys := make(map[core.RatingKey]struct{})
	for _, p := range programmes {
		if key := liveHomeMetadataKey(p); key != 0 {
			keys[key] = struct{}{}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	metadata, err := cache.CachedGetMany(ctx, slices.Sorted(maps.Keys(keys)))
	// If the combined lookup fails, retain any evidence the original chunks
	// can still read independently.
	const fallbackChunk = 96
	if err == nil || ctx.Err() != nil || channelCount <= fallbackChunk {
		return metadata
	}
	if metadata == nil {
		metadata = make(map[core.RatingKey]core.Title)
	}
	for start := 0; start < channelCount && ctx.Err() == nil; start += fallbackChunk {
		var pending []core.RatingKey
		for i := start; i < min(start+fallbackChunk, channelCount); i++ {
			if key := liveHomeMetadataKey(programmes[i]); key != 0 {
				pending = append(pending, key)
			}
		}
		if len(pending) > 0 {
			found, _ := cache.CachedGetMany(ctx, pending)
			maps.Copy(metadata, found)
		}
	}
	return metadata
}

func liveHomeMetadataKey(p Programme) core.RatingKey {
	if p.Item.ShowKey != 0 {
		return p.Item.ShowKey
	}
	return p.Item.Key
}

type liveHomeHistory struct {
	channels, genres map[string]float64
}

func (s *Service) liveHomeScores(ctx context.Context, viewer int64, now time.Time) (map[string]float64, map[string]float64, map[string]float64) {
	if batch, _ := ctx.Value(appAvailabilityBatchKey{}).(*appAvailabilityBatch); batch != nil && now.Equal(batch.at) {
		batch.loadLiveHomeScores(ctx, s)
		if history, ok := batch.liveHistory[viewer]; ok {
			return history.channels, history.genres, batch.liveTrending
		}
	}
	histories, _ := s.liveHomeHistories(ctx, []int64{viewer}, now)
	history := histories[viewer]
	trending, _ := s.liveHomeTrending(ctx, now)
	return history.channels, history.genres, trending
}

func (s *Service) liveHomeHistories(ctx context.Context, viewers []int64, now time.Time) (map[int64]liveHomeHistory, error) {
	histories := make(map[int64]liveHomeHistory, len(viewers))
	for _, viewer := range viewers {
		histories[viewer] = liveHomeHistory{}
	}
	hour := now.Unix() / 3600
	hours, args, err := stats.LiveHomeHours(ctx, s.o.DB, hour-30*24+1, hour)
	if err != nil {
		return histories, err
	}
	marks := make([]string, len(viewers))
	for i, viewer := range viewers {
		marks[i] = "?"
		args = append(args, viewer)
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT user_id,channel_id,genres,hour,watched_ms FROM `+hours+`
		WHERE user_id IN (`+strings.Join(marks, ",")+`) AND watched_ms>0`, args...)
	if err != nil {
		return histories, err
	}
	defer rows.Close()
	for rows.Next() {
		var channel, tags string
		var viewer, bucket, watched int64
		if err := rows.Scan(&viewer, &channel, &tags, &bucket, &watched); err != nil {
			continue
		}
		history := histories[viewer]
		if history.channels == nil {
			history = liveHomeHistory{channels: make(map[string]float64), genres: make(map[string]float64)}
			histories[viewer] = history
		}
		score := float64(watched) * math.Exp2(-float64(hour-bucket)/(7*24))
		history.channels[channel] += score
		for _, tag := range strings.Split(tags, "\x1f") {
			if tag != "" {
				history.genres[tag] += score
			}
		}
	}
	return histories, rows.Err()
}

func (s *Service) liveHomeTrending(ctx context.Context, now time.Time) (map[string]float64, error) {
	trending := make(map[string]float64)
	hour := now.Unix() / 3600
	boundaryHour := hour - 7*24
	hours, args, err := stats.LiveHomeHours(ctx, s.o.DB, boundaryHour+1, hour)
	var rows *sql.Rows
	if err == nil {
		cutoff := now.Unix() - 7*24*3600
		boundaryEnd := `?`
		args = append(args, cutoff)
		// Before the Unix epoch, integer division can put this range in two buckets.
		if cutoff >= 0 {
			// An empty hour proves there are no qualifying plays only after the
			// rollup backfill. Check both in the same snapshot as the raw read.
			// A NULL upper bound makes the raw index range empty. Any rollup
			// cell keeps the exact raw cutoff, since the hour may straddle it.
			boundaryEnd = `(SELECT CASE WHEN EXISTS(SELECT 1 FROM stats_live_home WHERE hour=?)
                OR NOT EXISTS(SELECT 1 FROM schema_migrations WHERE component='stats_live_home_backfill' AND version=1)
                THEN CAST(? AS BIGINT) END)`
			args = append(args, boundaryHour)
		}
		args = append(args, (boundaryHour+1)*3600)
		plays, prefix := "stats_plays", ""
		if store.DialectOf(s.o.DB) == store.SQLite {
			// Keep the boundary lookup a time range seek at every history size.
			// A table scan can evaluate the cutoff as a per-row filter instead.
			plays += " INDEXED BY stats_plays_history_started"
			prefix = store.SQLiteOnly
		}
		rows, err = s.o.DB.QueryContext(ctx, prefix+`SELECT channel_id,SUM(watched_ms) FROM (
        SELECT channel_id,watched_ms FROM `+hours+`
        UNION ALL
        SELECT channel_id,watched_ms FROM `+plays+` WHERE started>=? AND started<`+boundaryEnd+`
            AND channel_id<>'' AND watched_ms>=30000 AND attempt_ms IS NULL
        ) AS recent GROUP BY channel_id HAVING SUM(watched_ms)>0`, args...)
	}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var channel string
			var watched int64
			if rows.Scan(&channel, &watched) == nil {
				trending[channel] = float64(watched)
			}
		}
		err = rows.Err()
	}
	return trending, err
}

func liveHomeTags(c Channel, p *Programme, groups ...string) []string {
	raw := append([]string{c.Group}, groups...)
	if p != nil {
		raw = append(raw, p.Item.Genres...)
	}
	out := make([]string, 0, len(raw))
	for _, genre := range raw {
		tag := strings.Join(strings.FieldsFunc(strings.ToLower(genre), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}), " ")
		if tag == "" || len(tag) > 80 {
			continue
		}
		out = append(out, tag)
		if strings.Contains(tag, "pay per view") {
			out = append(out, "sports")
		}
		for _, word := range strings.Fields(tag) {
			switch word {
			case "sport", "sports", "ppv", "football", "soccer", "basketball", "cricket", "hockey", "baseball", "rugby", "motorsport", "boxing", "mma", "deportes", "desporto", "sportif":
				out = append(out, "sports")
			case "news", "noticias", "nachrichten", "actualités":
				out = append(out, "news")
			case "event", "events", "événements", "eventos":
				out = append(out, "events")
			case "kids", "children", "childrens", "cartoons", "infantil", "jeunesse", "kinder":
				out = append(out, "kids")
			case "music", "musique", "musik", "música":
				out = append(out, "music")
			case "talk", "talkshow", "talkshows":
				out = append(out, "talk")
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
