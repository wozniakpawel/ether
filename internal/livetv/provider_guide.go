package livetv

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv/guideprovider"
	"github.com/braedonsaunders/ether/internal/store"
)

// Persisted source identity; this is an upstream provider, not the requesting frontend.
const providerGuideKindID = "plex"

func init() {
	store.Register("livetv", 5, `CREATE TABLE livetv_plex_guide_gate (id INTEGER PRIMARY KEY, holder TEXT NOT NULL, locked_until BIGINT NOT NULL, next_at BIGINT NOT NULL, status INTEGER NOT NULL DEFAULT 0);`)
}
func (s *Service) GuideLineups(ctx context.Context, country, postal string) ([]guideprovider.Lineup, error) {
	if s.o.GuideProvider == nil {
		return nil, fmt.Errorf("guide provider is unavailable")
	}
	return s.o.GuideProvider.Lineups(ctx, country, postal)
}

// guideGridDates covers the requested UTC window, tomorrow's UTC grid, and
// the server-local date when it differs. Plex grids overlap across dates.
func guideGridDates(now, from, until time.Time) []time.Time {
	dates := map[string]time.Time{}
	add := func(t time.Time) {
		date := t.Format("2006-01-02")
		if _, ok := dates[date]; !ok {
			dates[date], _ = time.Parse("2006-01-02", date)
		}
	}
	utc := now.UTC()
	add(utc)
	add(utc.AddDate(0, 0, 1))
	add(now)
	first := from.UTC()
	first = time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
	for d := first; d.Before(until.UTC()); d = d.AddDate(0, 0, 1) {
		add(d)
	}
	out := make([]time.Time, 0, len(dates))
	for _, d := range dates {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// Provider grids group airings by metadata, so present resolved slots in time order.
func sortGuideProgrammes(out []Programme) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Start.Equal(out[j].Start) {
			return out[i].ChannelID < out[j].ChannelID
		}
		return out[i].Start.Before(out[j].Start)
	})
}

func (s *Service) guideGrids(ctx context.Context, key string, dates []time.Time, budget *int) ([]Programme, error) {
	programmes, err := s.fetchGuideGrids(ctx, key, dates, budget)
	if err != nil {
		return nil, err
	}
	programmes = dedupeProgrammes(programmes)
	sortGuideProgrammes(programmes)
	return programmes, nil
}

func (s *Service) fetchGuideGrids(ctx context.Context, key string, dates []time.Time, budget *int) ([]Programme, error) {
	if s.o.GuideProvider == nil {
		return nil, fmt.Errorf("guide provider is unavailable")
	}
	var programmes []Programme
	for _, date := range dates {
		raw, err := s.o.GuideProvider.Grid(ctx, key, date, budget)
		if err != nil {
			return nil, err
		}
		for _, p := range raw {
			programmes = append(programmes, Programme{ChannelID: p.ChannelID, Start: p.Start, End: p.End, Item: p.Item, GuideRepeat: p.Repeat})
		}
	}
	return programmes, nil
}

type providerGuideKind struct{}

func (providerGuideKind) ID() string              { return providerGuideKindID }
func (providerGuideKind) Matches(src Source) bool { return src.Kind == providerGuideKindID }
func (providerGuideKind) Describe() SourceDescribe {
	return SourceDescribe{Label: extend.T("Plex guide"), Icon: "calendar-range", Editor: "guide", YieldsGuide: true, Order: 31}
}
func (providerGuideKind) Fetch(ctx context.Context, s *Service, src *Source) (Fetched, error) {
	if s.o.GuideProvider == nil {
		return Fetched{}, fmt.Errorf("guide provider is unavailable")
	}
	budget := 80
	channels, err := s.o.GuideProvider.Channels(ctx, src.LineupID, &budget)
	if err != nil {
		return Fetched{}, err
	}
	g := XMLGuide{Channels: map[string]Channel{}, Names: map[string][]string{}}
	for _, c := range channels {
		g.Channels[c.ID] = Channel{Name: c.Name, Logo: c.Logo}
		g.Names[c.ID] = c.Aliases
	}
	cs, err := s.Channels(ctx)
	if err != nil {
		return Fetched{}, err
	}
	// Several IPTV channels can share a station. An enabled mapping wins.
	used := map[string]bool{}
	for _, c := range cs {
		if c.Kind == "iptv" && guideSource(c) == src.ID && c.GuideID != "" {
			if _, ok := g.Channels[c.GuideID]; ok {
				used[c.GuideID] = used[c.GuideID] || c.Enabled
			}
		}
	}
	var enabled, disabled []string
	for key, active := range used {
		if active {
			enabled = append(enabled, key)
		} else {
			disabled = append(disabled, key)
		}
	}
	sort.Strings(enabled)
	sort.Strings(disabled)

	now := s.o.Now()
	old, err := s.unexpiredGuideProgrammes(ctx, src.ID, now, used)
	if err != nil {
		return Fetched{}, err
	}
	covered := make(map[string]bool, len(enabled))
	for _, p := range old {
		covered[p.ChannelID] = true
	}

	dates := guideGridDates(now, now, now.UTC().AddDate(0, 0, 1))
	replaced := make(map[string]bool)
	var refreshed []Programme
	retry := make(map[string]bool, len(src.PlexGridRetries))
	for _, key := range src.PlexGridRetries {
		if used[key] {
			retry[key] = true
		}
	}

	// Reserve enough budget for all dates of a station. Persist rotation
	// independently of failures so a bad station cannot block later ones.
	fetch := func(keys []string, cursor *int, slots int, active bool) error {
		if len(keys) == 0 {
			*cursor = 0
			return nil
		}
		start := max(*cursor, 0) % len(keys)
		for i := 0; i < min(len(keys), slots) && budget >= len(dates); i++ {
			k := keys[(start+i)%len(keys)]
			ps, err := s.guideGrids(ctx, k, dates, &budget)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if active {
					retry[k] = true
				}
				var unavailable *guideprovider.UnavailableError
				if errors.As(err, &unavailable) {
					return err
				}
				s.o.Logger.Warn("Live TV guide station refresh failed", "sourceId", src.ID, "station", k, "error", err)
			} else {
				replaced[k] = true
				delete(retry, k)
				refreshed = append(refreshed, ps...)
			}
			*cursor = (start + i + 1) % len(keys)
		}
		return nil
	}
	slots := budget / len(dates)
	// Once all enabled stations have listings, allow a disabled station to
	// rotate even when the enabled lineup would use the full budget.
	if slots > 1 && len(enabled) >= slots && len(disabled) > 0 {
		allCovered := true
		for _, key := range enabled {
			allCovered = allCovered && covered[key] && !retry[key]
		}
		if allCovered {
			slots--
		}
	}
	err = fetch(enabled, &src.PlexCursor, slots, true)
	if err == nil {
		err = fetch(disabled, &src.PlexDisabledCursor, budget/len(dates), false)
	}
	if err != nil {
		if ctx.Err() != nil || len(replaced) == 0 {
			return Fetched{}, err
		}
		s.o.Logger.Warn("Live TV guide refresh stopped", "sourceId", src.ID, "error", err)
	}

	// A successful empty grid is a valid schedule. Replace the covered
	// dates as a unit after merging the overlapping upstream responses.
	from, until := dates[0], dates[len(dates)-1].AddDate(0, 0, 1)
	for _, p := range old {
		if !replaced[p.ChannelID] || !p.Start.Before(until) || !p.End.After(from) {
			g.Programmes = append(g.Programmes, p)
		}
	}
	src.PlexGridRetries = nil
	for key := range retry {
		src.PlexGridRetries = append(src.PlexGridRetries, key)
	}
	sort.Strings(src.PlexGridRetries)
	g.Programmes = dedupeProgrammes(append(g.Programmes, refreshed...))
	sortGuideProgrammes(g.Programmes)
	return Fetched{Guide: g}, nil
}

func (s *Service) unexpiredGuideProgrammes(ctx context.Context, sourceID string, now time.Time, used map[string]bool) ([]Programme, error) {
	if len(used) == 0 {
		return nil, nil
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT `+form.guide()+`,`+form.data()+` FROM `+form.sourceRows()+` AND p.end_ms>?`, sourceID, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var programmes []Programme
	for rows.Next() {
		var b []byte
		var guide string
		if err := rows.Scan(&guide, &b); err != nil {
			return nil, err
		}
		var p Programme
		if decodeAiring(b, &p) == nil {
			p.ChannelID = guide
			if _, ok := used[p.ChannelID]; ok {
				programmes = append(programmes, p)
			}
		}
	}
	return programmes, rows.Err()
}

type guidePreviewEntry struct {
	generation int64
	at         time.Time
	programmes []Programme
}

func (s *Service) previewProgrammes(ctx context.Context, c Channel, from, until time.Time) ([]Programme, error) {
	src, err := s.storedSourceByID(ctx, guideSource(c))
	if err != nil {
		return s.programmes(ctx, c, from, until)
	}
	if !s.sourceGuideFeatures(src).Remote || c.GuideID == "" {
		return s.programmes(ctx, c, from, until)
	}
	// The epoch changes in the guide write transaction, including on
	// other nodes and when consecutive refreshes share the same clock.
	var generation int64
	err = s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1
		AND EXISTS(SELECT 1 FROM livetv_guide_channels WHERE source_id=`+guideStorageParam()+` AND guide_id=?)`, src.ID, c.GuideID).Scan(&generation)
	if err != nil {
		return nil, fmt.Errorf("unknown Plex guide channel")
	}
	dates := guideGridDates(s.o.Now(), from, until)
	dateKey := make([]string, 0, len(dates))
	for _, date := range dates {
		dateKey = append(dateKey, date.Format("2006-01-02"))
	}
	key := src.ID + "/" + c.GuideID + "/" + strings.Join(dateKey, ",")
	s.guidePreviewMu.Lock()
	defer s.guidePreviewMu.Unlock()
	entry, ok := s.guidePreview[key]
	if !ok || entry.generation != generation || time.Since(entry.at) > 10*time.Minute {
		budget := len(dates)
		ps, e := s.guideGrids(ctx, c.GuideID, dates, &budget)
		if e != nil {
			return nil, e
		}
		if s.guidePreview == nil || len(s.guidePreview) >= 1000 {
			s.guidePreview = map[string]guidePreviewEntry{}
		}
		entry = guidePreviewEntry{generation: generation, at: time.Now(), programmes: ps}
		s.guidePreview[key] = entry
	}
	out := []Programme{}
	for _, p := range entry.programmes {
		if p.End.After(from) && p.Start.Before(until) {
			p.ChannelID = c.ID
			p.ID = fmt.Sprintf("%s-%d", c.ID, p.Start.UnixMilli())
			out = append(out, p)
		}
	}
	return out, nil
}
