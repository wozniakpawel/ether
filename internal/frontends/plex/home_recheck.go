package plex

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sync/errgroup"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A viewer with limits may lose a title with any change to any title, release or
// library, and on a server at work there is one every few seconds. Their Home is
// not built again for that: the titles it shows are asked for once more, all in
// one batch, with the limits and the libraries that hold now. If they may see all
// of them, it is still theirs.

// homeShows is what a screen shows that somebody may not be allowed to see.
type homeShows struct {
	titles      []frontend.RatingKey
	collections map[frontend.RatingKey]string   // their own names, which a row need not have
	cards       map[frontend.RatingKey][]string // the cards that show it: a title, a show with its episodes, a collection
	named       map[frontend.RatingKey][]string // the rows whose name may tell it
	live        []homeAiring
	liveRows    []string             // the rows they are on
	stored      []frontend.RatingKey // the cards that can be deleted
	playable    []frontend.RatingKey // the cards that could be played when it was built
	upNext      bool                 // the row of the next episodes is there
	// unknown is a row of which it cannot be told, such as one whose name was
	// written by an AI model.
	unknown string
	// collected is set once all of this is filled in. Nothing is known without it.
	collected bool
}

// homeAiring is a Live TV card: a channel, and from when to when what it shows is on
// (0 when it has no guide).
type homeAiring struct {
	channel    string
	start, end int64
	card       string // its rating key
	row        string // the row it is on
}

// rowsOver returns whether a Live TV row has nothing left once these cards are gone.
func (h homeShows) rowsOver(cards []string) bool {
	return slices.ContainsFunc(h.liveRows, func(id string) bool {
		on := slices.DeleteFunc(slices.Clone(h.live), func(airing homeAiring) bool { return airing.row != id })
		return len(on) > 0 && !slices.ContainsFunc(on, func(airing homeAiring) bool { return !slices.Contains(cards, airing.card) })
	})
}

// keysOf finds the titles and collections that an identifier or a path names. Only
// a whole part counts: a token in a link can have as many digits in a row.
func keysOf(of string) (keys []frontend.RatingKey) {
	path, _, _ := strings.Cut(of, "?")
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if key, err := frontend.ParseRatingKey(part); err == nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// size is about what it takes in memory.
func (h *homeShows) size() int64 {
	const slice, entry = 24, 64
	n := 8 * (len(h.titles) + len(h.stored) + len(h.playable))
	for _, name := range h.collections {
		n += entry + len(name)
	}
	for _, names := range []map[frontend.RatingKey][]string{h.cards, h.named} {
		for _, of := range names {
			n += entry + slice
			for _, name := range of {
				n += slice + len(name)
			}
		}
	}
	for _, airing := range h.live {
		n += entry + len(airing.channel) + len(airing.card)
	}
	return int64(n)
}

// isTitleKey tells titles from collections, playlists and channels.
func isTitleKey(key frontend.RatingKey) bool {
	switch key.Kind() {
	case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindEpisode, frontend.KindLocal:
		return true
	}
	return false
}

// add notes a title or collection that a card shows, or the name of the row.
func (h *homeShows) add(key frontend.RatingKey, row, card string) {
	switch kind := key.Kind(); {
	case key == 0 || kind == frontend.KindPlaylist: // the viewer's own
		return
	case kind == frontend.KindCollection || kind == frontend.KindSmart:
		if h.collections == nil {
			h.collections = map[frontend.RatingKey]string{}
		}
		h.collections[key] = ""
	case !isTitleKey(key):
		h.unknown = row
		return
	case h.cards[key] == nil && h.named[key] == nil:
		h.titles = append(h.titles, key)
	}
	where, name := &h.cards, card
	if card == "" {
		where, name = &h.named, row
	}
	if *where == nil {
		*where = map[frontend.RatingKey][]string{}
	}
	if !slices.Contains((*where)[key], name) {
		(*where)[key] = append((*where)[key], name)
	}
}

func (s *Server) liveHomeRow(row model.Hub) bool {
	return strings.HasPrefix(row.Context, "hub.livetv.") || strings.HasPrefix(row.Key, liveProviderPath) || row.HubIdentifier == liveHomeHubID
}

// addRow notes what one row shows: its cards, the shows of its episodes, the
// collection it comes from and the titles its name may tell ("Because You Watched
// …"). The identifier of such a row has their keys.
func (h *homeShows) addRow(s *Server, row model.Hub, source frontend.Hub) {
	id := row.HubIdentifier
	if s.liveHomeRow(row) {
		h.liveRows = append(h.liveRows, id)
		for _, item := range row.Metadata {
			if item.LiveChannel == "" {
				h.unknown = id
			}
			h.live = append(h.live, homeAiring{item.LiveChannel, item.LiveStart, item.LiveEnd, item.RatingKey, id})
		}
		return
	}
	if strings.Contains(id, "llm.") || strings.Contains(source.ID, "llm.") || len(row.Directory) > 0 {
		h.unknown = id
	}
	h.upNext = h.upNext || upNextRow(id)
	h.add(source.Key, id, "")
	for _, of := range []string{id, source.ID, row.Key} {
		for _, key := range keysOf(of) {
			h.add(key, id, "")
		}
	}
	for _, item := range row.Metadata {
		if item.Type == "playlist" {
			continue // the viewer's own
		}
		key, err := frontend.ParseRatingKey(item.RatingKey)
		if err != nil {
			h.unknown = id
			continue
		}
		h.add(key, id, item.RatingKey)
		if isTitleKey(key) {
			h.stored = append(h.stored, key)
		}
		for _, parent := range []string{item.ParentRatingKey, item.GrandparentRatingKey} {
			if key, err := frontend.ParseRatingKey(parent); err == nil {
				h.add(key, id, item.RatingKey)
			}
		}
	}
}

func (s *Server) homeScreenShows(mc *model.MediaContainer, served map[string]frontend.Hub) (all homeShows) {
	for _, row := range mc.Hub {
		all.addRow(s, row, served[row.HubIdentifier])
	}
	return all
}

// collectHomeShows lists what a finished screen shows, for the checks before it is
// shown again. The names of collections matter only to a viewer with limits.
func (s *Server) collectHomeShows(ctx context.Context, u *frontend.User, mc *model.MediaContainer, served map[string]frontend.Hub, limited bool) homeShows {
	shows := s.homeScreenShows(mc, served)
	for key := range shows.collections {
		if !limited {
			break
		}
		c, err := s.collectionRaw(ctx, u, key)
		if err != nil || c == nil {
			shows.unknown = "collection " + key.String()
			continue
		}
		shows.collections[key] = c.Title
	}
	// A row can have titles that are stored nowhere.
	stored, err := s.storedTitles(ctx, shows.stored)
	shows.stored = slices.DeleteFunc(shows.stored, func(key frontend.RatingKey) bool { return err == nil && !stored[key] })
	shows.collected = err == nil
	if !limited {
		cards := slices.Clone(shows.stored)
		for _, key := range shows.titles {
			if s.isExpKindKey(key) {
				cards = append(cards, key)
			}
		}
		playable, err := s.availableHomeTitles(ctx, u, cards)
		for _, key := range cards {
			if err == nil && playable[key] && !slices.Contains(shows.playable, key) {
				shows.playable = append(shows.playable, key)
			}
		}
		shows.collected = shows.collected && err == nil
	}
	return shows
}

// availableHomeTitles reads titles again and returns those that can be played now.
func (s *Server) availableHomeTitles(ctx context.Context, u *frontend.User, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	ctx = withStoredPolicy(s.exp().NoProviderWait(ctx))
	stored, available, err := s.pluginHomeTitles(ctx, u, keys)
	if err != nil || len(stored) == 0 {
		return available, err
	}
	reader, ok := s.catalog().(frontend.CachedTitleBatchReader)
	if !ok {
		return nil, frontend.ErrNotAvailable
	}
	rows, err := reader.CachedGetMany(ctx, stored)
	if err != nil {
		return nil, err
	}
	playable := make(map[frontend.RatingKey]bool, len(rows))
	for _, title := range s.visibilityCtx(ctx).Available(ctx, u, slices.Collect(maps.Values(rows))) {
		playable[title.Key] = true
	}
	for key, title := range rows { // a merged title answers under the key asked for
		available[key] = playable[title.Key]
	}
	return available, ctx.Err()
}

// pluginHomeTitles tells for each title of a plugin whether the viewer may see it now,
// and returns the other keys.
func (s *Server) pluginHomeTitles(ctx context.Context, u *frontend.User, keys []frontend.RatingKey) (others []frontend.RatingKey, allowed map[frontend.RatingKey]bool, err error) {
	allowed = make(map[frontend.RatingKey]bool, len(keys))
	var plugin []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			plugin = append(plugin, key)
		} else {
			others = append(others, key)
		}
	}
	if len(plugin) == 0 {
		return others, allowed, nil
	}
	reader, ok := s.exp().(frontend.TitleBatchReader)
	if !ok {
		return nil, nil, frontend.ErrNotAvailable
	}
	titles, err := reader.BatchTitles(ctx, u, plugin)
	for i := range titles {
		allowed[titles[i].Key] = s.canSeePluginTitle(ctx, u, &titles[i])
	}
	return others, allowed, err
}

func (s *Server) storedTitles(ctx context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	reader, ok := s.catalog().(frontend.StoredTitleKeys)
	if !ok {
		return nil, frontend.ErrNotAvailable
	}
	return reader.StoredTitleKeys(ctx, keys)
}

const (
	// homeStoredTime is how long after the question a stored screen is shown at the
	// latest to a viewer who may see all its titles. What was not told by then stays
	// as it is, and rows that have to be new are the last ones.
	homeStoredTime = 2500 * time.Millisecond
	// homeUnchecked is how long nobody asks whether the titles are still there,
	// for a viewer who may see them all.
	homeUnchecked = 6 * time.Hour
)

// shownNow returns what of a stored screen may be shown now, or nil when that is
// nothing. Its rights are those of now (homeEntry.use). Titles that are gone, or that a
// viewer with limits may not see any more, and programmes that are over are not on it,
// and once the viewer has watched something, Continue Watching and Up Next are new, as
// are the Live TV rows once a programme on them is over. If they are not ready in time,
// the last ones stay, checked like every other row: one episode behind is better than a
// row that is missing.
func (s *Server) shownNow(r *http.Request, pr *Request, e *homeEntry, now homeStamp) *homeEntry {
	limited := now.titles != ""
	whole := homeCutAfter
	if end, ok := r.Context().Deadline(); ok {
		whole = homeWholeWithin(time.Until(end))
	}
	left := min(whole, homeStoredTime)
	if at, ok := r.Context().Value(pluginHomeDeadlineKey{}).(time.Time); ok {
		left = min(left, time.Until(at.Add(homeStoredTime-pluginShelfHomeWait)))
	}
	rowsCtx, cancelRows := context.WithTimeout(r.Context(), left)
	defer cancelRows()
	liveCtx, cancelLive := context.WithTimeout(r.Context(), whole)
	defer cancelLive()
	ctx := rowsCtx
	if limited {
		// Nobody sees more than they may because a disk is slow. The check goes on
		// beside the build of the new screen, which is always the longer of the two.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(r.Context(), whole)
		defer cancel()
	}
	type newRows struct {
		of    func(id string) bool
		rows  []encodedRow
		ready bool
	}
	fresh := make(chan newRows, 3)
	building := 0
	build := func(rowsCtx context.Context, want func(id string) bool) {
		building++
		s.wg.Go(func() {
			for {
				rows, err := s.freshRows(r.WithContext(rowsCtx), e, want)
				if errors.Is(err, errHomeRowsPending) {
					select {
					case <-time.After(homeCheckPatience / 2):
						continue
					case <-rowsCtx.Done():
					}
				}
				if err != nil {
					s.log.DebugContext(ctx, "a row of a stored Plex Home could not be built", "err", err)
				}
				fresh <- newRows{want, rows, err == nil}
				return
			}
		})
	}
	changed := changedHomeInputs(e.hard, now, e.pluginItems)
	if changedAny(changed, watchedInputs) {
		build(rowsCtx, continueRow)
		if e.shows.upNext {
			build(rowsCtx, upNextRow)
		}
	}
	// The screen itself knows when a programme on it is over. New rows for it take as
	// long as the check does.
	live := func(id string) bool { return id == liveRowsID || slices.Contains(e.shows.liveRows, id) }
	clock := s.now().Unix()
	ended := slices.ContainsFunc(e.shows.live, func(airing homeAiring) bool { return airing.end > 0 && airing.end <= clock })
	if ended {
		build(liveCtx, live)
	}
	cut, over, ok := s.cutNow(ctx, pr, e, limited, changedAny(changed, lossHomeInputs))
	if !ok {
		return nil
	}
	if over && !ended {
		build(liveCtx, live)
	}
	var replaced []func(id string) bool
	missing := over || ended // new Live TV rows, although none is left of an old one
	limit := rowsCtx.Done()
	for ; building > 0; building-- {
		select {
		case done := <-fresh:
			// A page may be made without Live TV rows. What is still on stays then.
			if done.of(liveRowsID) {
				missing = !done.ready
			}
			if done.ready && (!done.of(liveRowsID) || len(done.rows) > 0) {
				cut.fresh = append(cut.fresh, done.rows...)
				replaced = append(replaced, done.of)
			}
			continue
		case <-limit:
		}
		// The old rows of the others stay. A Live TV row whose programmes are all over
		// would be missing, and nobody gets it before Home is opened again.
		if missing = missing && e.shows.rowsOver(cut.cards); !missing || limit == liveCtx.Done() {
			break
		}
		limit = liveCtx.Done()
		building++
	}
	missing = missing && e.shows.rowsOver(cut.cards)
	if r.Context().Err() != nil {
		return nil
	}
	if rows := cut.rows; len(replaced) > 0 {
		cut.rows = func(id string) bool {
			return rows != nil && rows(id) || slices.ContainsFunc(replaced, func(of func(string) bool) bool { return of(id) })
		}
	}
	shown := &homeEntry{body: e.body, gz: e.gz, offset: e.offset, total: e.total, partial: e.partial || missing,
		impressions: e.impressions, warm: e.warm, section: e.section}
	if len(cut.cards) == 0 && cut.rows == nil {
		return shown
	}
	body, went, err := cutHome(e.body, pr.Format, cut)
	if err != nil || body == nil {
		s.log.DebugContext(ctx, "nothing of the stored Plex Home can be shown", "err", err)
		return nil
	}
	shown.body, shown.gz, shown.impressions = body, gzipBody(body), impressionsWithout(e.impressions, went, cut.cards)
	return shown
}

// impressionsWithout leaves out the rows that went and the cards that were cut.
func impressionsWithout(all []homeImpression, went map[string]bool, cards []string) (left []homeImpression) {
	for _, row := range all {
		if slices.ContainsFunc(slices.Collect(maps.Keys(went)), func(id string) bool {
			return rowHubID(id) == row.id || id == movedContinueHubID && row.id == "home.continue"
		}) {
			continue
		}
		row.keys = slices.DeleteFunc(slices.Clone(row.keys), func(key frontend.RatingKey) bool { return slices.Contains(cards, key.String()) })
		left = append(left, row)
	}
	return left
}

// cutNow asks for what is on a stored screen again and says what has to go: for a
// viewer with limits everything that is not theirs now, for anybody else what was
// deleted from an old one, and with loss what cannot be played any more. A row whose
// name may tell of such a title goes with it. over reports programmes that ended.
func (s *Server) cutNow(ctx context.Context, pr *Request, e *homeEntry, limited, loss bool) (cut homeCut, over, ok bool) {
	ctx = reqmemo.With(reqmemo.Detach(ctx))
	// Whatever cannot be told is forbidden to a viewer with limits. For anybody else
	// the worst is one more opening with the card of a title that is gone.
	unread := func(err error) (homeCut, bool, bool) {
		s.log.DebugContext(ctx, "stored Plex Home could not be checked", "err", err)
		return homeCut{}, false, false
	}
	cards, rows := map[string]bool{}, map[string]bool{}
	leave := func(key frontend.RatingKey) {
		for _, card := range e.shows.cards[key] {
			cards[card] = true
		}
		for _, id := range e.shows.named[key] {
			rows[id] = true
		}
	}
	old := time.Since(e.builtAt) > homeUnchecked
	// On a cold disk each of these takes a second or more, and somebody waits.
	var titles, airings sync.WaitGroup
	var ended []homeAiring
	var read bool
	airings.Go(func() { ended, read = s.airingsOver(ctx, pr.User, e.shows.live) })
	defer airings.Wait()
	switch {
	case limited:
		var allowed map[frontend.RatingKey]bool
		var err error
		titles.Go(func() { allowed, err = s.allowedHomeTitles(ctx, pr, e.shows.titles) })
		var collections errgroup.Group
		collections.SetLimit(4)
		theirs := make(map[frontend.RatingKey]*bool, len(e.shows.collections))
		for key, name := range e.shows.collections {
			ok := new(bool)
			theirs[key] = ok
			collections.Go(func() error { *ok = s.allowedCollection(ctx, pr.User, key, name); return nil })
		}
		titles.Wait()
		_ = collections.Wait()
		if err != nil {
			return unread(err)
		}
		for _, key := range e.shows.titles {
			if !allowed[key] {
				leave(key)
			}
		}
		for key, ok := range theirs {
			if !*ok {
				leave(key)
			}
		}
	case old:
		stored, err := s.storedTitles(ctx, e.shows.stored)
		if err != nil {
			unread(err)
		}
		for _, key := range e.shows.stored {
			if err == nil && !stored[key] {
				cards[key.String()] = true
			}
		}
		for key := range e.shows.collections {
			if c, err := s.collectionRaw(ctx, pr.User, key); c == nil && (err == nil || errors.Is(err, frontend.ErrNotFound)) {
				leave(key)
			}
		}
	}
	if loss && !limited {
		playable, err := s.availableHomeTitles(ctx, pr.User, e.shows.playable)
		if err != nil {
			unread(err)
		}
		for _, key := range e.shows.playable {
			if err == nil && !playable[key] {
				cards[key.String()] = true
			}
		}
	}
	airings.Wait()
	if !read && (limited || old) {
		ended = e.shows.live
	}
	for _, airing := range ended {
		switch {
		case airing.card != "":
			cards[airing.card] = true
		case limited:
			return unread(nil)
		}
	}
	cut.cards = slices.Collect(maps.Keys(cards))
	if len(rows) > 0 {
		cut.rows = func(id string) bool { return rows[id] }
	}
	s.log.DebugContext(ctx, "stored Plex Home was checked", "cards", len(cards), "rows", len(rows), "over", len(ended))
	return cut, read && len(ended) > 0, !limited || ctx.Err() == nil
}

// airingsOver returns the airings that are over, or that the viewer may not see
// with the limits that hold now. ok is false when that cannot be told.
func (s *Server) airingsOver(ctx context.Context, u *frontend.User, airings []homeAiring) (over []homeAiring, ok bool) {
	if len(airings) == 0 {
		return nil, true
	}
	source, ok := s.svc().liveTV.(frontend.LiveOnNow)
	if !ok || !s.liveTVEnabled() {
		return nil, false
	}
	var ids []string
	for _, airing := range airings {
		if !slices.Contains(ids, airing.channel) {
			ids = append(ids, airing.channel)
		}
	}
	channels, programmes, err := source.LiveOnNow(ctx, u, s.now(), ids)
	if err != nil {
		return nil, false
	}
	on := map[string]int64{}
	for _, c := range channels {
		on[c.ID] = 0
	}
	for _, p := range programmes {
		if now := s.now(); p.ID != "" && !p.Start.After(now) && p.End.After(now) {
			on[p.ChannelID] = p.Start.Unix()
		}
	}
	for _, airing := range airings {
		if start, theirs := on[airing.channel]; !theirs || start != airing.start {
			over = append(over, airing)
		}
	}
	return over, true
}

// allowedCollection reports whether the viewer may see a collection, and it still
// has the name it had.
func (s *Server) allowedCollection(ctx context.Context, u *frontend.User, key frontend.RatingKey, name string) bool {
	c, err := s.collectionRaw(ctx, u, key)
	if err != nil || c == nil || c.Title != name || !s.visibilityCtx(ctx).CollectionAllowed(u, c) {
		return false
	}
	if labels, ok := s.policy().(frontend.CollectionShareLabels); ok && key.Kind() == frontend.KindSmart {
		excluded, err := labels.CollectionsExcludedByShareLabels(ctx, u, c.Type, []int64{key.TMDB()})
		return err == nil && !excluded[key.TMDB()]
	}
	return true
}

// allowedHomeTitles reads titles again, with the limits that hold now, and
// returns those the viewer may see.
func (s *Server) allowedHomeTitles(ctx context.Context, pr *Request, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	ctx = withStoredPolicy(s.exp().NoProviderWait(ctx)) // as while it was built
	stored, allowed, err := s.pluginHomeTitles(ctx, pr.User, keys)
	if err != nil {
		return nil, err
	}
	if len(stored) > 0 {
		reader, ok := s.catalog().(frontend.CachedTitleBatchReader)
		if !ok {
			return nil, frontend.ErrNotAvailable
		}
		rows, err := reader.CachedGetMany(ctx, stored)
		if err != nil {
			return nil, err
		}
		// That read leaves out what has a file of its own but no release yet.
		// The check below still asks whether this viewer may see it.
		if owned, ok := s.catalog().(frontend.SessionTitleCatalog); ok && len(rows) < len(stored) {
			more, err := owned.SessionTitles(ctx, slices.DeleteFunc(slices.Clone(stored), func(key frontend.RatingKey) bool {
				_, found := rows[key]
				return found
			}))
			if err != nil {
				return nil, err
			}
			rows = maps.Clone(rows)
			maps.Copy(rows, more)
		}
		keys := slices.Collect(maps.Keys(rows))
		titles := make([]frontend.Title, len(keys))
		for i, key := range keys {
			titles[i] = rows[key] // a merged title answers under the key asked for
		}
		ctx := s.withSeriesRows(s.withRatingBatch(ctx, pr.User, titles), pr.User, titles)
		ctx = s.visibilityCtx(ctx).PrepareTitles(ctx, pr.User, titles)
		for i, key := range keys {
			allowed[key] = s.playableTitle(ctx, pr.User, &titles[i])
		}
	}
	return allowed, nil
}

// dropForbiddenNames takes out the rows that are named after a title the viewer
// may not see, such as a show they watched while they still had its library.
func (s *Server) dropForbiddenNames(ctx context.Context, pr *Request, mc *model.MediaContainer, served map[string]frontend.Hub) error {
	shows := s.homeScreenShows(mc, served)
	named := slices.DeleteFunc(slices.Collect(maps.Keys(shows.named)), func(key frontend.RatingKey) bool { return !isTitleKey(key) })
	if len(named) == 0 {
		return nil
	}
	allowed, err := s.allowedHomeTitles(ctx, pr, named)
	if err != nil {
		return err
	}
	dropRowsNamed(mc, shows, allowed)
	return ctx.Err()
}

func dropRowsNamed(mc *model.MediaContainer, shows homeShows, allowed map[frontend.RatingKey]bool) {
	forbidden := map[string]bool{}
	for key, rows := range shows.named {
		for _, id := range rows {
			forbidden[id] = forbidden[id] || isTitleKey(key) && !allowed[key]
		}
	}
	all := len(mc.Hub)
	mc.Hub = slices.DeleteFunc(mc.Hub, func(hub model.Hub) bool { return forbidden[hub.HubIdentifier] })
	if mc.Size == all {
		mc.Size = len(mc.Hub)
	}
}

// dropForbiddenTitles takes out of a finished screen what the viewer may not see
// now: cards, and rows that are named after such a title.
func (s *Server) dropForbiddenTitles(ctx context.Context, pr *Request, mc *model.MediaContainer, served map[string]frontend.Hub) error {
	shows := s.homeScreenShows(mc, served)
	allowed, err := s.allowedHomeTitles(ctx, pr, shows.titles)
	if err != nil {
		return err
	}
	dropRowsNamed(mc, shows, allowed)
	hubs := mc.Hub[:0]
	for _, hub := range mc.Hub {
		kept := slices.DeleteFunc(slices.Clone(hub.Metadata), func(item model.Metadata) bool {
			key, err := frontend.ParseRatingKey(item.RatingKey)
			judged, known := allowed[key]
			return err == nil && isTitleKey(key) && (!known || !judged)
		})
		if gone := len(hub.Metadata) - len(kept); gone > 0 {
			if len(kept) == 0 {
				continue
			}
			hub.Metadata, hub.Size = kept, len(kept)
			if hub.TotalSize != nil {
				hub.TotalSize = model.Ptr(max(*hub.TotalSize-gone, len(kept)))
			}
		}
		hubs = append(hubs, hub)
	}
	if mc.Size == len(mc.Hub) {
		mc.Size = len(hubs)
	}
	mc.Hub = hubs
	return ctx.Err()
}
