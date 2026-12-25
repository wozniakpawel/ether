package plex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"iter"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const (
	liveGuideMinCategoryChannels = 3
	liveGuideMinGenreChannels    = 3
	liveGuideGenreCap            = 8
	liveGuideChannelGenreKeysMax = 32
	liveGuideProjectionChannels  = 32
)

type liveGuideBatch struct {
	channels   []frontend.LiveTVChannel
	programmes []frontend.LiveTVProgramme
}

// liveGuideBatches combines several guide reads while preserving the channel
// batches Plex uses to project its tabs and merge its shelves in lineup order.
func liveGuideBatches(ctx context.Context, live frontend.LiveTV, viewer *frontend.User, from, until time.Time, channels []frontend.LiveTVChannel) iter.Seq2[liveGuideBatch, error] {
	return func(yield func(liveGuideBatch, error) bool) {
		reader, combined := live.(frontend.LiveTVGuideBatchReader)
		readSize := liveGuideProjectionChannels
		if combined {
			readSize = frontend.MaxLiveGuideBatchChannels
		}
		for chunk := range slices.Chunk(channels, readSize) {
			if err := ctx.Err(); err != nil {
				yield(liveGuideBatch{}, err)
				return
			}
			var batches [][]string
			for group := range slices.Chunk(chunk, liveGuideProjectionChannels) {
				ids := make([]string, len(group))
				for i, c := range group {
					ids[i] = c.ID
				}
				batches = append(batches, ids)
			}
			var programmes [][]frontend.LiveTVProgramme
			var err error
			if combined {
				programmes, err = reader.GuideForChannelBatches(ctx, viewer, from, until, batches)
			} else {
				var rows []frontend.LiveTVProgramme
				rows, err = live.GuideForChannels(ctx, viewer, from, until, batches[0])
				programmes = [][]frontend.LiveTVProgramme{rows}
			}
			if err != nil {
				yield(liveGuideBatch{}, err)
				return
			}
			i := 0
			for group := range slices.Chunk(chunk, liveGuideProjectionChannels) {
				if err := ctx.Err(); err != nil {
					yield(liveGuideBatch{}, err)
					return
				}
				if !yield(liveGuideBatch{channels: group, programmes: programmes[i]}, nil) {
					return
				}
				i++
			}
		}
	}
}

type liveGuideGenre struct {
	id    string
	title string
	count int
}

type liveGuideDay struct {
	categoryCounts map[string]int
	genres         []liveGuideGenre
	channelGenres  map[string]model.StringList
}

type liveGuideDayEntry struct {
	key      string
	built    time.Time
	expires  time.Time
	snapshot *liveGuideDay
}

type liveGuideDayCache struct {
	mu               sync.Mutex
	closed, building bool
	entries          map[int64]liveGuideDayEntry
	ready            chan struct{}
	idleTimer        *time.Timer
}

func (c *liveGuideDayCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	c.entries = nil
}

// Provider categories are identities, not English classification heuristics.
func liveGenreID(genre string) string {
	return "genre-" + base64.RawURLEncoding.EncodeToString([]byte(strings.ToLower(strings.TrimSpace(genre))))
}

// foldLiveGuideName normalizes case, diacritics, and whitespace runs so tab
// names collide only on an exact match after folding, never by containment.
func foldLiveGuideName(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		r = unicode.ToLower(r)
		switch r {
		case 'ß':
			b.WriteString("ss")
		case 'æ':
			b.WriteString("ae")
		case 'œ':
			b.WriteString("oe")
		case 'ø':
			b.WriteRune('o')
		case 'ł':
			b.WriteRune('l')
		case 'đ':
			b.WriteRune('d')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(norm.NFC.String(b.String())), " ")
}

func liveGuideGenreThreshold(totalChannels int) int {
	return max(liveGuideMinGenreChannels, (totalChannels+19)/20)
}

func liveGuideDayWindow(now time.Time) (dayStart, dayEnd, queryFrom time.Time) {
	dayStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	dayEnd = dayStart.AddDate(0, 0, 1)
	queryFrom = dayStart
	if minFrom := now.Add(-23*time.Hour - 59*time.Minute); queryFrom.Before(minFrom) {
		queryFrom = minFrom
	}
	return dayStart, dayEnd, queryFrom
}

func normalizeLiveCategory(raw string) (string, bool) {
	switch raw {
	case "movies":
		raw = "movie"
	case "tv-shows":
		raw = "series"
	}
	switch raw {
	case "movie", "series", "sports", "news", "kids":
		return raw, true
	}
	if strings.HasPrefix(raw, "genre-") {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, "genre-"))
		return raw, err == nil && len(b) > 0 && len(b) <= 256
	}
	return "", false
}

func matchesLiveCategory(genres []string, category, mediaType string) bool {
	if strings.HasPrefix(category, "genre-") {
		for _, genre := range genres {
			if liveGenreID(genre) == category {
				return true
			}
		}
		return false
	}
	return frontend.LiveCategory(genres, category, mediaType)
}

func liveCategoryGuideFilters() []model.GridChannelFilter {
	out := []model.GridChannelFilter{}
	for _, c := range []struct{ id, title string }{{"movie", "Movies"}, {"series", "TV Shows"}, {"sports", "Sports"}, {"news", "News"}, {"kids", "Kids"}} {
		out = append(out, liveCategoryFilter(c.id, c.title))
	}
	return out
}

func liveCategoryFilter(id, title string) model.GridChannelFilter {
	return model.GridChannelFilter{Identifier: id, Key: liveProviderPath + "/lineups/dvr/channels?genre=" + url.QueryEscape(id), GenreRatingKey: "ether.category." + id, Title: title}
}

func (s *Server) liveGuideDayKey(viewer *frontend.User, now, dayStart time.Time) string {
	raw, _ := json.Marshal(viewer)
	return string(raw) + "|" + s.svc().liveTV.LineupChangedFor(viewer).String() + "|" + dayStart.Format("2006-01-02") + "|" + now.Location().String()
}

// builtLiveGuideDay returns today's snapshot if the guide was used already. It
// never starts a build.
func (s *Server) builtLiveGuideDay(viewer *frontend.User) *liveGuideDay {
	if viewer == nil {
		return nil
	}
	now := s.now()
	dayStart, _, _ := liveGuideDayWindow(now)
	key := s.liveGuideDayKey(viewer, now, dayStart)
	s.liveGuideDay.mu.Lock()
	defer s.liveGuideDay.mu.Unlock()
	if entry := s.liveGuideDay.entries[viewer.ID]; entry.key == key {
		return entry.snapshot
	}
	return nil
}

// liveGuideDaySnapshot derives category and genre channel memberships from the
// full calendar day's guide window so guide tabs stay stable across the day.
func (s *Server) liveGuideDaySnapshot(ctx context.Context, viewer *frontend.User) *liveGuideDay {
	if !s.liveTVEnabled() {
		return nil
	}
	id := int64(0)
	if viewer != nil {
		id = viewer.ID
	}
	now := s.now()
	dayStart, dayEnd, queryFrom := liveGuideDayWindow(now)
	key := s.liveGuideDayKey(viewer, now, dayStart)

	c := &s.liveGuideDay
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	if c.idleTimer == nil {
		c.idleTimer = time.AfterFunc(15*time.Minute, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.entries = nil
		})
	} else {
		c.idleTimer.Reset(15 * time.Minute)
	}
	entry := c.entries[id]
	if entry.key == key && (entry.snapshot != nil || (!now.Before(entry.built) && now.Before(entry.expires))) {
		c.mu.Unlock()
		return entry.snapshot
	}

	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	for {
		if c.closed {
			c.mu.Unlock()
			return nil
		}
		entry = c.entries[id]
		if entry.key == key && (entry.snapshot != nil || (!now.Before(entry.built) && now.Before(entry.expires))) {
			c.mu.Unlock()
			return entry.snapshot
		}
		if !c.building {
			c.building = true
			c.ready = make(chan struct{})
			var user *frontend.User
			if viewer != nil {
				copyViewer := *viewer
				user = &copyViewer
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				workerCtx, cancel := context.WithTimeout(frontend.CarryQueryStats(s.ctx, ctx), 2*time.Minute)
				defer cancel()
				snapshot, err := s.buildLiveGuideDay(workerCtx, user, dayStart, dayEnd, queryFrom)
				if err == nil {
					s.saveLiveTabs(workerCtx, user, snapshot)
				}
				c.mu.Lock()
				defer c.mu.Unlock()
				c.building = false
				if !c.closed {
					if c.entries == nil {
						c.entries = map[int64]liveGuideDayEntry{}
					}
					if _, exists := c.entries[id]; !exists && len(c.entries) >= 8 {
						var oldestID int64
						var oldest time.Time
						for uid, e := range c.entries {
							if oldest.IsZero() || e.built.Before(oldest) {
								oldestID, oldest = uid, e.built
							}
						}
						delete(c.entries, oldestID)
					}
					expires := dayEnd
					if err != nil {
						expires = now.Add(5 * time.Second)
					}
					c.entries[id] = liveGuideDayEntry{key: key, built: now, expires: expires, snapshot: snapshot}
				}
				close(c.ready)
			}()
		}
		ready := c.ready
		c.mu.Unlock()
		select {
		case <-ready:
			c.mu.Lock()
		case <-timer.C:
			c.mu.Lock()
			entry = c.entries[id]
			c.mu.Unlock()
			if entry.key == key {
				return entry.snapshot
			}
			return nil
		case <-ctx.Done():
			c.mu.Lock()
			entry = c.entries[id]
			c.mu.Unlock()
			if entry.key == key {
				return entry.snapshot
			}
			return nil
		}
	}
}

func (s *Server) buildLiveGuideDay(ctx context.Context, viewer *frontend.User, dayStart, dayEnd, queryFrom time.Time) (*liveGuideDay, error) {
	live := s.svc().liveTV
	if live == nil || !live.VisibleTo(ctx, viewer) {
		return nil, frontend.ErrNotAvailable
	}
	cs, err := live.AllowedChannels(ctx, viewer)
	if err != nil {
		return nil, err
	}
	builtin := liveCategoryGuideFilters()
	catChannels := make(map[string]map[string]struct{}, len(builtin))
	type genreAcc struct {
		id            string
		channels      map[string]struct{}
		titleChannels map[string]map[string]struct{}
	}
	genresByID := map[string]*genreAcc{}

	for batch, err := range liveGuideBatches(ctx, live, viewer, queryFrom, dayEnd, cs) {
		if err != nil {
			return nil, err
		}
		allowed := make(map[string]struct{}, len(batch.channels))
		for _, c := range batch.channels {
			allowed[c.ID] = struct{}{}
		}
		for _, p := range batch.programmes {
			if _, ok := allowed[p.ChannelID]; !ok || !p.End.After(dayStart) || !p.Start.Before(dayEnd) {
				continue
			}
			for _, f := range builtin {
				if matchesLiveCategory(p.Item.Genres, f.Identifier, p.Item.MediaType) {
					if catChannels[f.Identifier] == nil {
						catChannels[f.Identifier] = map[string]struct{}{}
					}
					catChannels[f.Identifier][p.ChannelID] = struct{}{}
				}
			}
			for _, genre := range p.Item.Genres {
				genre = strings.TrimSpace(genre)
				if genre == "" || len(genre) > 256 {
					continue
				}
				canonical := false
				for _, f := range builtin {
					if frontend.LiveCategory([]string{genre}, f.Identifier, "") {
						canonical = true
						break
					}
				}
				if canonical {
					continue
				}
				id := liveGenreID(genre)
				acc := genresByID[id]
				if acc == nil {
					acc = &genreAcc{
						id:            id,
						channels:      map[string]struct{}{},
						titleChannels: map[string]map[string]struct{}{},
					}
					genresByID[id] = acc
				}
				acc.channels[p.ChannelID] = struct{}{}
				if acc.titleChannels[genre] == nil {
					acc.titleChannels[genre] = map[string]struct{}{}
				}
				acc.titleChannels[genre][p.ChannelID] = struct{}{}
			}
		}
	}

	categoryCounts := make(map[string]int, len(builtin))
	for _, f := range builtin {
		categoryCounts[f.Identifier] = len(catChannels[f.Identifier])
	}

	threshold := liveGuideGenreThreshold(len(cs))
	genres := make([]liveGuideGenre, 0)
	var otherGenreIDs []string
	for id, acc := range genresByID {
		count := len(acc.channels)
		if count < threshold {
			otherGenreIDs = append(otherGenreIDs, id)
			continue
		}
		var bestTitle string
		bestCount := -1
		for title, chSet := range acc.titleChannels {
			n := len(chSet)
			if n > bestCount || (n == bestCount && title < bestTitle) {
				bestTitle = title
				bestCount = n
			}
		}
		genres = append(genres, liveGuideGenre{id: id, title: bestTitle, count: count})
	}
	sort.Slice(genres, func(i, j int) bool {
		if genres[i].count != genres[j].count {
			return genres[i].count > genres[j].count
		}
		fi, fj := foldLiveGuideName(genres[i].title), foldLiveGuideName(genres[j].title)
		if fi != fj {
			return fi < fj
		}
		if genres[i].title != genres[j].title {
			return genres[i].title < genres[j].title
		}
		return genres[i].id < genres[j].id
	})
	slices.Sort(otherGenreIDs)

	channelGenres := make(map[string]model.StringList)
	for _, f := range builtin {
		key := "ether.category." + f.Identifier
		for cid := range catChannels[f.Identifier] {
			channelGenres[cid] = append(channelGenres[cid], key)
		}
	}
	for _, g := range genres {
		key := "ether.category." + g.id
		for cid := range genresByID[g.id].channels {
			if len(channelGenres[cid]) < liveGuideChannelGenreKeysMax {
				channelGenres[cid] = append(channelGenres[cid], key)
			}
		}
	}
	for _, id := range otherGenreIDs {
		key := "ether.category." + id
		for cid := range genresByID[id].channels {
			if len(channelGenres[cid]) < liveGuideChannelGenreKeysMax {
				channelGenres[cid] = append(channelGenres[cid], key)
			}
		}
	}

	return &liveGuideDay{
		categoryCounts: categoryCounts,
		genres:         genres,
		channelGenres:  channelGenres,
	}, nil
}

// Owner groups are published as guide tabs on the single Live TV provider in
// owner order, ahead of data-driven category and genre filters.
func (s *Server) liveGuideFilters(ctx context.Context, u *frontend.User) []model.GridChannelFilter {
	out := []model.GridChannelFilter{}
	claimed := map[string]bool{}
	saved, guide := s.savedLiveTabs(ctx, u)
	day := s.builtLiveGuideDay(u)
	if day == nil && saved == nil {
		// Nobody has used the guide yet. The snapshot is built beside the
		// answer and its tabs are saved for the next one.
		if day = s.liveGuideDaySnapshot(ctx, u); day != nil {
			saved, guide = s.savedLiveTabs(ctx, u)
		}
	}
	groups, err := s.liveGuideGroups(ctx, u, saved, guide)
	if err != nil {
		s.log.Warn("live groups unavailable", "error", err)
	}
	for _, grp := range groups {
		out = append(out, model.GridChannelFilter{Identifier: "guide-" + grp.ID, Key: liveProviderPath + "/guides/" + url.PathEscape(grp.ID) + "/channels", GenreRatingKey: "ether.guide." + grp.ID, Title: grp.Name})
		if key := foldLiveGuideName(grp.Name); key != "" {
			claimed[key] = true
		}
	}
	var categories []liveTab
	if day != nil {
		categories = day.tabs()
	} else if saved != nil {
		categories = saved.Categories
	}
	genresAdded := 0
	for _, tab := range categories {
		key := foldLiveGuideName(tab.Title)
		genre := strings.HasPrefix(tab.ID, "genre-")
		if claimed[key] || genre && genresAdded >= liveGuideGenreCap {
			continue
		}
		out = append(out, liveCategoryFilter(tab.ID, tab.Title))
		if key != "" {
			claimed[key] = true
		}
		if genre {
			genresAdded++
		}
	}
	return out
}

// liveGuideGroups lists the viewer's group tabs. guide says that the groups
// follow what airs now, for which the whole TV guide would be read. The tabs
// are the ones known from the last use of the guide then.
func (s *Server) liveGuideGroups(ctx context.Context, u *frontend.User, saved *savedLiveTabs, guide bool) ([]frontend.LiveGroup, error) {
	if !guide {
		if g, ok := s.svc().liveTV.(frontend.LiveTVGroups); ok {
			return g.Groups(ctx, u)
		}
		return nil, nil
	}
	if saved == nil {
		return nil, nil
	}
	return s.svc().liveTV.(frontend.LiveGuideTabs).GroupsAmong(ctx, u, saved.Groups)
}

type liveTab struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// tabs are the day's categories and genres in the order in which they are shown.
func (d *liveGuideDay) tabs() []liveTab {
	var out []liveTab
	for _, f := range liveCategoryGuideFilters() {
		if d.categoryCounts[f.Identifier] >= liveGuideMinCategoryChannels {
			out = append(out, liveTab{f.Identifier, f.Title})
		}
	}
	for _, g := range d.genres {
		out = append(out, liveTab{g.id, g.title})
	}
	return out
}

// savedLiveTabs are a viewer's guide tabs from the last use of the guide. They
// survive a restart, so the first question of the app needs no TV guide.
type savedLiveTabs struct {
	Groups     []string  `json:"groups,omitempty"`
	Categories []liveTab `json:"categories,omitempty"`
}

const liveTabsStore = "plex-live-tabs"

// liveTabLimits is the store's key: tabs that were saved under other limits are
// never used.
func (s *Server) liveTabLimits(ctx context.Context, u *frontend.User) (key string, guide bool) {
	tabs, ok := s.svc().liveTV.(frontend.LiveGuideTabs)
	if !ok || u == nil {
		return "", false
	}
	limits, guide, err := tabs.GuideTabLimits(ctx, u)
	if err != nil {
		return "", false
	}
	return "1\n" + limits, guide
}

func (s *Server) savedLiveTabs(ctx context.Context, u *frontend.User) (saved *savedLiveTabs, guide bool) {
	key, guide := s.liveTabLimits(ctx, u)
	if key == "" || s.getHost().PersonalHomes == nil {
		return nil, false
	}
	body, err := s.getHost().PersonalHomes.LoadPersonalHome(ctx, liveTabsStore, u.ID, key)
	if err != nil || len(body) == 0 {
		return nil, guide
	}
	var tabs savedLiveTabs
	if json.Unmarshal(body, &tabs) != nil {
		return nil, guide
	}
	return &tabs, guide
}

// saveLiveTabs keeps the tabs of a snapshot that was just built. A group stays
// once it had something for this viewer: what airs changes by the hour.
func (s *Server) saveLiveTabs(ctx context.Context, u *frontend.User, day *liveGuideDay) {
	key, guide := s.liveTabLimits(ctx, u)
	if key == "" || s.getHost().PersonalHomes == nil {
		return
	}
	tabs := savedLiveTabs{Categories: day.tabs()}
	if guide {
		if before, _ := s.savedLiveTabs(ctx, u); before != nil {
			tabs.Groups = before.Groups
		}
		if g, ok := s.svc().liveTV.(frontend.LiveTVGroups); ok {
			groups, err := g.Groups(ctx, u)
			if err != nil {
				return
			}
			for _, group := range groups {
				if !slices.Contains(tabs.Groups, group.ID) {
					tabs.Groups = append(tabs.Groups, group.ID)
				}
			}
		}
	}
	body, err := json.Marshal(tabs)
	if err == nil {
		err = s.getHost().PersonalHomes.SavePersonalHome(ctx, liveTabsStore, u.ID, key, body)
	}
	if err != nil {
		s.log.Debug("guide tabs not saved", "error", err)
	}
}
