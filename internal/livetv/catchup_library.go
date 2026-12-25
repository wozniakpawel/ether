package livetv

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/store"
)

// Catch-up search can run before the lineup snapshot is built. Read archive
// channels through a partial index so search does not wait for that snapshot.
const (
	sqliteArchiveChannel   = `json_extract(data,'$.kind')='iptv' AND json_extract(data,'$.archive.days')>0`
	postgresArchiveChannel = `data::jsonb->>'kind'='iptv' AND (data::jsonb->'archive'->>'days')::integer>0`
)

func (s *Service) archiveChannelPredicate() string {
	if store.DialectOf(s.o.DB) == store.Postgres {
		return postgresStreamArchive
	}
	return sqliteStreamArchive
}

func (s *Service) searchArchiveChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT id,data FROM livetv_channels WHERE `+s.archiveChannelPredicate()+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	channels, err := decodeChannelRows(rows)
	sortChannels(channels)
	return channels, err
}

func (s *Service) catchUpChannels(ctx context.Context, u *core.User) (context.Context, []Channel, error) {
	ctx, pol, err := s.withPolicy(ctx, u)
	if err != nil || pol.Disabled {
		return ctx, nil, err
	}
	archived, err := s.searchArchiveChannels(ctx)
	if err != nil {
		return ctx, nil, err
	}
	var out []Channel
	for _, ch := range archived {
		if s.allowedWithLookup(ctx, u, ch, nil, nil, false) {
			out = append(out, ch)
		}
	}
	return ctx, out, nil
}

func (s *Service) archiveChannels(ctx context.Context) ([]Channel, error) {
	_, snap, err := s.channelSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	snap.mu.Lock()
	defer snap.mu.Unlock()
	return snap.archived, nil
}

// CatchUpMaxDays reports the archive window of the viewer's visible channels.
// Only IPTV sources can supply archives, so this capability read never needs
// to prepare a virtual channel or load guide data for the rest of the lineup.
func (s *Service) CatchUpMaxDays(ctx context.Context, u *core.User) (int, error) {
	archived, err := s.archiveChannels(ctx)
	if err != nil || len(archived) == 0 {
		return 0, err
	}
	ctx, pol, err := s.withPolicy(ctx, u)
	if err != nil {
		return 0, err
	}
	channels, err := s.filterAllowedChannels(ctx, u, pol, archived)
	days := 0
	for _, ch := range channels {
		days = max(days, ch.ArchiveDays())
	}
	return days, err
}

func (h liveTVHost) CatchUpLibraryVisible(ctx context.Context, u *frontend.Viewer) (bool, error) {
	if u == nil {
		return false, nil
	}
	s := h.s
	// Library discovery only needs one eligible archive channel. Use the
	// partial index and leave the full lineup snapshot to guide and tune reads.
	// Close each page before evaluating policy, which can read the database.
	const batch = 16
	query := `SELECT id,data FROM livetv_channels WHERE ` + s.archiveChannelPredicate() + ` AND id>? ORDER BY id LIMIT ?`
	var after string
	for {
		rows, err := s.o.DB.QueryContext(ctx, query, after, batch)
		if err != nil {
			return false, err
		}
		channels, err := decodeChannelRows(rows)
		if err != nil || len(channels) == 0 {
			return false, err
		}
		var pol Policy
		ctx, pol, err = s.withPolicy(ctx, u)
		if err != nil || pol.Disabled {
			return false, err
		}
		for _, ch := range channels {
			if s.allowedWithLookup(ctx, u, ch, nil, nil, false) {
				return true, nil
			}
		}
		if len(channels) < batch {
			return false, nil
		}
		after = channels[len(channels)-1].ID
	}
}

func catchUpLibraryItem(p Programme, kind frontend.MediaType) frontend.CatchUpItem {
	out := frontend.CatchUpItem{
		Type: kind, Programme: toFrontendProgramme(p),
		ShowID:   frontend.CatchUpGroupID(frontend.TypeShow, p.Item.Title),
		SeasonID: frontend.CatchUpGroupID(frontend.TypeSeason, p.Item.Title),
	}
	switch kind {
	case frontend.TypeShow:
		out.ID = out.ShowID
	case frontend.TypeSeason:
		out.ID = out.SeasonID
	case frontend.TypeEpisode:
		out.ID = frontend.CatchUpEpisodeID(p.ID)
	}
	return out
}

func (h liveTVHost) CatchUpItem(ctx context.Context, u *frontend.Viewer, id string) (frontend.CatchUpItem, error) {
	s := h.s
	if key, start, ok := frontend.CatchUpGUIDAiring(id); ok {
		_, snapshot, err := s.channelSnapshot(ctx)
		if err != nil {
			return frontend.CatchUpItem{}, err
		}
		snapshot.mu.Lock()
		channel := snapshot.archiveIDs[key]
		snapshot.mu.Unlock()
		if channel == "" {
			return frontend.CatchUpItem{}, core.ErrNotFound
		}
		id = frontend.CatchUpEpisodeID(fmt.Sprintf("%s-%d", channel, start.UnixMilli()))
	}
	_, groupKind := frontend.CatchUpGUIDGroup(id)
	if _, ok := frontend.CatchUpEpisodeRequest(id); ok {
		ctx, p, err := s.catchUpAiring(ctx, u, id)
		if err != nil {
			return frontend.CatchUpItem{}, err
		}
		item := []frontend.CatchUpItem{catchUpLibraryItem(p, frontend.TypeEpisode)}
		if err := s.fillCatchUpWatch(ctx, u, item, nil); err != nil {
			return frontend.CatchUpItem{}, err
		}
		return item[0], nil
	}
	if groupKind == "" && !strings.HasPrefix(id, "catchup-show-") && !strings.HasPrefix(id, "catchup-season-") {
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	// Every poster on a page of shows asks for its own show.
	newest, found, err := h.newestCatchUpAiring(ctx, u, id)
	if err != nil {
		return frontend.CatchUpItem{}, err
	}
	if found {
		kind := frontend.TypeShow
		if groupKind == frontend.TypeSeason || strings.HasPrefix(id, "catchup-season-") {
			kind = frontend.TypeSeason
		}
		return catchUpLibraryItem(newest, kind), nil
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return frontend.CatchUpItem{}, err
	}
	if form.lean { // every airing has its key
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	var unkeyed bool
	if err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_programmes WHERE title_key IS NULL)`).Scan(&unkeyed); err != nil {
		return frontend.CatchUpItem{}, err
	}
	if !unkeyed {
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	// Rows stored before the title key are only found by reading the archive.
	page, _, err := h.catchUpItems(ctx, u, frontend.CatchUpQuery{Limit: 1}, id)
	if err != nil {
		return frontend.CatchUpItem{}, err
	}
	if len(page.Items) == 0 {
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	return page.Items[0], nil
}

// CatchUpAiringForArtwork resolves an archive airing under current viewer policy
// without loading watch state. It retains the guide source used for image fetches.
func (s *Service) CatchUpAiringForArtwork(ctx context.Context, u *core.User, id string) (Programme, error) {
	_, p, err := s.catchUpAiring(ctx, u, id)
	return p, err
}

func (s *Service) catchUpAiring(ctx context.Context, u *core.User, id string) (context.Context, Programme, error) {
	req, ok := frontend.CatchUpEpisodeRequest(id)
	if !ok {
		return ctx, Programme{}, core.ErrNotFound
	}
	ctx, policy, err := s.withPolicy(ctx, u)
	if err != nil {
		return ctx, Programme{}, err
	}
	if policy.Disabled {
		return ctx, Programme{}, core.ErrNotFound
	}
	ch, err := s.Channel(ctx, req.ChannelID)
	if err != nil {
		return ctx, Programme{}, err
	}
	stamp, _ := strconv.ParseInt(strings.TrimPrefix(req.ProgrammeID, ch.ID+"-"), 10, 64)
	now := s.clockNow()
	if ch.ArchiveDays() <= 0 || time.UnixMilli(stamp).Before(now.Add(-time.Duration(ch.ArchiveDays())*24*time.Hour)) ||
		!s.allowedWithLookup(ctx, u, ch, nil, nil, false) {
		return ctx, Programme{}, core.ErrNotFound
	}
	p, found, err := s.programmeAt(ctx, ch, time.UnixMilli(stamp))
	if err != nil {
		return ctx, Programme{}, err
	}
	eligible, _ := frontend.ArchiveFlags(ch.ArchiveDays(), p.Start, p.End, now)
	if !found || p.ID != req.ProgrammeID || !eligible || !s.allowedProgramme(ctx, u, ch, &p) {
		return ctx, Programme{}, core.ErrNotFound
	}
	return ctx, p, nil
}

func (h liveTVHost) CatchUpItems(ctx context.Context, u *frontend.Viewer, q frontend.CatchUpQuery) (frontend.CatchUpPage, error) {
	if q.Home {
		return h.catchUpHomePage(ctx, u, q)
	}
	if q.InProgress {
		return h.catchUpInProgress(ctx, u, q.Offset, q.Limit)
	}
	page, view, err := h.catchUpItems(ctx, u, q, "")
	if err != nil {
		return page, err
	}
	// The roll-up reads the airings of the listed shows and seasons only. A
	// search lists only matching airings, so its counts would be partial; it
	// gets none.
	var members map[string][]string
	if q.Rollup && strings.TrimSpace(q.Search) == "" {
		var groups []string
		for _, item := range page.Items {
			if item.Type != frontend.TypeEpisode {
				groups = append(groups, item.ID)
			}
		}
		if members, err = h.catchUpMembers(ctx, u, view, groups); err != nil {
			return page, err
		}
	}
	return page, h.s.fillCatchUpWatch(ctx, u, page.Items, members)
}

// sortCatchUpItems reorders a newest-first listing. Equal titles keep their
// newest-first order.
func sortCatchUpItems(items []frontend.CatchUpItem, order frontend.CatchUpSort) {
	switch order {
	case frontend.CatchUpSortOldest:
		slices.Reverse(items)
	case frontend.CatchUpSortTitle, frontend.CatchUpSortTitleDesc:
		slices.SortStableFunc(items, func(a, b frontend.CatchUpItem) int {
			c := cmp.Compare(catchUpSortTitle(a), catchUpSortTitle(b))
			if order == frontend.CatchUpSortTitleDesc {
				c = -c
			}
			return c
		})
	}
}

func catchUpSortTitle(item frontend.CatchUpItem) string {
	title := item.Programme.Item.Title
	if item.Type == frontend.TypeEpisode && item.Programme.Item.EpisodeTitle != "" {
		title += " " + item.Programme.Item.EpisodeTitle
	}
	return strings.ToLower(title)
}

// catchUpItems lists one page. It also returns the viewer's catch-up view it
// read (nil when the listing had none), for a roll-up of the page.
func (h liveTVHost) catchUpItems(ctx context.Context, u *core.User, q frontend.CatchUpQuery, exact string) (frontend.CatchUpPage, *catchUpView, error) {
	var out frontend.CatchUpPage
	var search string
	if raw := strings.TrimSpace(q.Search); raw != "" {
		if utf8.RuneCountInString(raw) > 256 {
			return out, nil, nil
		}
		search = catchUpSearchKey(raw)
		if search == "" {
			return out, nil, nil
		}
	}
	ctx, view, err := h.catchUpViewOf(ctx, u)
	if err != nil || view == nil {
		return out, nil, err
	}
	channels, policy, ratings, maxDays := view.channels, view.policy, view.ratings, view.maxDays
	parent, parentKind := frontend.CatchUpGUIDGroup(q.Parent)
	exactGUID, exactKind := frontend.CatchUpGUIDGroup(exact)
	show := parentKind == frontend.TypeShow || strings.HasPrefix(q.Parent, "catchup-show-")
	season := parentKind == frontend.TypeSeason || strings.HasPrefix(q.Parent, "catchup-season-")
	if q.Parent != "" && q.Parent != frontend.CatchUpLibraryID && !show && !season {
		return out, nil, nil
	}
	kind := frontend.TypeShow
	switch {
	case q.Recursive || season:
		kind = frontend.TypeEpisode
	case show || exactKind == frontend.TypeSeason || strings.HasPrefix(exact, "catchup-season-"):
		kind = frontend.TypeSeason
	}
	limit := min(q.Limit, 1000)
	if limit < 1 && !(limit == -1 && kind == frontend.TypeEpisode && q.Parent != "") {
		limit = 100
	}
	// Sort the entire matching archive window before taking a page. Keep
	// newest-first browsing on the early-return path below.
	sortAll := q.Sort != frontend.CatchUpSortRecent
	offset := max(q.Offset, 0)
	now := h.s.clockNow()
	seen := map[string]bool{}
	visit := func(p Programme) bool {
		item := catchUpLibraryItem(p, kind)
		if exact != "" && item.ID != exact && (exactGUID == "" || frontend.CatchUpGroupGUID(item.ID) != exactGUID) ||
			show && item.ShowID != q.Parent && (parent == "" || frontend.CatchUpGroupGUID(item.ShowID) != parent) ||
			season && item.SeasonID != q.Parent && (parent == "" || frontend.CatchUpGroupGUID(item.SeasonID) != parent) {
			return false
		}
		if kind != frontend.TypeEpisode {
			if seen[item.ID] {
				return false
			}
			seen[item.ID] = true
		}
		if sortAll || out.Total >= offset && (limit < 0 || len(out.Items) < limit) {
			out.Items = append(out.Items, item)
		}
		out.Total++
		return !sortAll && (exact != "" || kind == frontend.TypeSeason && q.Parent != "" || len(out.Items) == limit && out.Total-offset > limit)
	}
	earliest := now.Add(-time.Duration(maxDays) * 24 * time.Hour)
	scan := ctx
	if search != "" {
		stopped, err := h.s.searchCatchUp(ctx, u, view, q.Search, search, now, visit)
		if stopped || err != nil || out.Total > 0 {
			if err == nil && sortAll {
				sortCatchUpItems(out.Items, q.Sort)
				out.Items = paging.Slice(out.Items, offset, limit)
			}
			return out, view, err
		}
		// Two words written as one are in no index. A small archive is read for
		// them, and of a large one only what fits in the time.
		var cancel context.CancelFunc
		scan, cancel = context.WithTimeout(ctx, catchUpScanWait)
		defer cancel()
	}
	// Each batch is a disjoint start-time interval. Process the newest
	// interval first so small pages do not read the entire archive.
	for until := now.Add(time.Millisecond); maxDays > 0 && until.After(earliest); {
		from := until.Add(-12 * time.Hour)
		if from.Before(earliest) {
			from = earliest
		}
		stopped, err := h.s.visitCatchUpWindow(scan, u, policy, channels, ratings, from, until, now, search, visit)
		if err != nil && scan.Err() != nil && ctx.Err() == nil {
			break
		}
		if err != nil {
			return frontend.CatchUpPage{}, nil, err
		}
		if stopped {
			return out, view, nil
		}
		until = from
	}
	if sortAll {
		sortCatchUpItems(out.Items, q.Sort)
		out.Items = paging.Slice(out.Items, offset, limit)
	}
	return out, view, nil
}

// catchUpSearchHits is the most airings a search looks at, the newest.
const catchUpSearchHits = 4000

// Somebody waits for the films and shows of a search. The archive has this long to
// add what it has, by its text index and then by reading. Variables, for the tests.
var (
	catchUpSearchWait = 500 * time.Millisecond
	catchUpScanWait   = 150 * time.Millisecond
)

// searchCatchUp visits the past airings that have the words of raw, the newest first. It
// asks the guide's text index once, however long the archive is: reading the archive
// took every search 11 seconds and more on a server with 1,600 such channels. What the
// index finds in a description only is left out, as before (catchUpRow).
func (s *Service) searchCatchUp(ctx context.Context, u *core.User, view *catchUpView, raw, search string, now time.Time, visit func(Programme) bool) (stopped bool, err error) {
	words := searchWords(raw)
	if len(words) == 0 || view.maxDays <= 0 {
		return false, nil
	}
	if err := s.demandSearchIndex(ctx); err != nil || !s.isSearchReady() {
		return false, err
	}
	byID := make(map[string]Channel, len(view.channels))
	ids := make([]string, 0, len(view.channels))
	for _, ch := range view.channels {
		if ch.GuideID != "" {
			byID[ch.ID] = ch
			ids = append(ids, ch.ID)
		}
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return false, err
	}
	pg := store.DialectOf(s.o.DB) == store.Postgres
	args := []any{searchMatch(words[:min(len(words), 6)], pg), now.UnixMilli(), now.Add(-time.Duration(view.maxDays) * 24 * time.Hour).UnixMilli(), string(payload), catchUpSearchHits}
	wait, cancel := context.WithTimeout(ctx, catchUpSearchWait)
	defer cancel()
	programmes, err := s.catchUpHits(wait, form.catchUpSearch(pg), args, byID, now, search)
	if err != nil && (wait.Err() == nil || ctx.Err() != nil) {
		return false, err
	}
	for batch := range slices.Chunk(programmes, 256) {
		allowed, err := s.catchUpAllowed(ctx, u, view.policy, view.ratings, byID, batch)
		if err != nil {
			return false, err
		}
		for _, p := range allowed {
			if visit(p) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Service) catchUpHits(ctx context.Context, query string, args []any, byID map[string]Channel, now time.Time, search string) ([]Programme, error) {
	rows, err := s.o.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Programme
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return out, err
		}
		p, ok, err := catchUpRow(byID[id], raw, now, search)
		if err != nil {
			return out, err
		}
		if ok {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// catchUpView is what every catch-up read checks airings against for one
// viewer: the archive channels they may watch, the policy, each channel's
// content rating when a rating limit applies, and the longest archive
// (capped at 30 days).
type catchUpView struct {
	channels []Channel
	policy   Policy
	ratings  map[string]string
	maxDays  int
}

// catchUpViewOf reads the viewer's catch-up view; it is nil when they have no
// archive channels.
func (h liveTVHost) catchUpViewOf(ctx context.Context, u *core.User) (context.Context, *catchUpView, error) {
	ctx, channels, err := h.s.catchUpChannels(ctx, u)
	if err != nil || len(channels) == 0 {
		return ctx, nil, err
	}
	_, policy, err := h.s.withPolicy(ctx, u)
	if err != nil {
		return ctx, nil, err
	}
	v := &catchUpView{channels: channels, policy: policy, ratings: make(map[string]string)}
	for _, ch := range channels {
		if ch.GuideID == "" {
			continue
		}
		v.maxDays = max(v.maxDays, min(ch.ArchiveDays(), 30))
		if u.MaxContentRating != "" || policy.MaxRating != "" {
			v.ratings[ch.ID] = h.s.channelContentRating(ctx, ch, nil)
		}
	}
	return ctx, v, nil
}

// catchUpGuidePredicate excludes untitled airings and entries that have
// not ended before taking a page. Callers also seek in the archive's time range.
func catchUpGuidePredicate(dialect store.Dialect) string {
	title := "json_extract(p.data,'$.item.title')"
	if dialect == store.Postgres {
		title = "(CAST(p.data AS json)->'item'->>'title')"
	}
	return "p.end_ms<=? AND p.end_ms>p.start_ms AND " + title + "<>''"
}

// visitCatchUpWindow seeks through a disjoint archive interval in newest-first
// order. A page can stop before decoding or probing policy for later batches.
func (s *Service) visitCatchUpWindow(ctx context.Context, u *core.User, policy Policy, channels []Channel, ratings map[string]string, from, until, now time.Time, search string, visit func(Programme) bool) (bool, error) {
	type archiveChannel struct {
		ID, Source, Guide string
		Earliest          int64
	}
	var archive []archiveChannel
	byID := make(map[string]Channel, len(channels))
	for _, ch := range channels {
		earliest := now.Add(-time.Duration(min(ch.ArchiveDays(), 30)) * 24 * time.Hour)
		if ch.GuideID == "" || !earliest.Before(until) {
			continue
		}
		archive = append(archive, archiveChannel{ch.ID, guideSource(ch), ch.GuideID, max(from.UnixMilli(), earliest.UnixMilli())})
		byID[ch.ID] = ch
	}
	if len(archive) == 0 {
		return false, nil
	}
	payload, err := json.Marshal(archive)
	if err != nil {
		return false, err
	}
	set := `SELECT json_extract(value,'$.ID'), json_extract(value,'$.Source'),
		json_extract(value,'$.Guide'), json_extract(value,'$.Earliest') FROM json_each(?)`
	collation := ""
	if store.DialectOf(s.o.DB) == store.Postgres {
		set = `SELECT value->>'ID', value->>'Source', value->>'Guide',
			(value->>'Earliest')::bigint FROM json_array_elements(CAST(? AS json))`
		collation = ` COLLATE "C"`
	}
	// Include the programme ID in the seek, including ties shared by
	// channels pointing at the same guide feed.
	identity := `(a.id || '-' || CAST(p.start_ms AS TEXT))` + collation
	form, err := s.guideForm(ctx)
	if err != nil {
		return false, err
	}
	query := `WITH archive(id, source, guide, earliest) AS (` + set + `)
		SELECT a.id, p.start_ms, ` + identity + `, ` + form.data() + `
		FROM archive a JOIN ` + form.join("a.source", "a.guide") + ` AND p.start_ms>=a.earliest
		WHERE p.start_ms<? AND ` + catchUpGuidePredicate(store.DialectOf(s.o.DB)) + `
		AND p.start_ms<=? AND (p.start_ms<? OR ` + identity + `>?)
		ORDER BY p.start_ms DESC, ` + identity + ` ASC LIMIT ?`
	const batchSize = 256
	at, after := until.UnixMilli(), ""
	for {
		rows, err := s.o.DB.QueryContext(ctx, query, string(payload), until.UnixMilli(), now.UnixMilli(), at, at, after, batchSize)
		if err != nil {
			return false, err
		}
		var candidates []Programme
		read := 0
		for rows.Next() {
			var id string
			var raw []byte
			if err = rows.Scan(&id, &at, &after, &raw); err != nil {
				break
			}
			read++
			p, ok, decodeErr := catchUpRow(byID[id], raw, now, search)
			if decodeErr != nil {
				err = decodeErr
				break
			}
			if ok {
				candidates = append(candidates, p)
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return false, err
		}
		allowed, err := s.catchUpAllowed(ctx, u, policy, ratings, byID, candidates)
		if err != nil {
			return false, err
		}
		for _, p := range allowed {
			if visit(p) {
				return true, nil
			}
		}
		if read < batchSize {
			return false, nil
		}
	}
}

// catchUpRow decodes one guide row of an archive channel into its airing,
// and reports whether it is a past airing the archive still holds (matching
// search, when set).
func catchUpRow(ch Channel, raw []byte, now time.Time, search string) (Programme, bool, error) {
	var p Programme
	if err := decodeAiring(raw, &p); err != nil {
		return p, false, err
	}
	eligible, _ := frontend.ArchiveFlags(ch.ArchiveDays(), p.Start, p.End, now)
	if !eligible || p.Item.Title == "" {
		return p, false, nil
	}
	if search != "" && !strings.Contains(catchUpSearchKey(p.Item.Title), search) &&
		!strings.Contains(catchUpSearchKey(p.Item.EpisodeTitle), search) {
		return p, false, nil
	}
	p.ChannelID = ch.ID
	p.ID = fmt.Sprintf("%s-%d", ch.ID, p.Start.UnixMilli())
	return p, true, nil
}

// catchUpAllowed keeps the airings this viewer may play (byID holds their
// channels), newest first.
func (s *Service) catchUpAllowed(ctx context.Context, u *core.User, policy Policy, ratings map[string]string, byID map[string]Channel, out []Programme) ([]Programme, error) {
	out, err := s.catchUpEligible(ctx, u, policy, ratings, byID, out)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Programme) int {
		if n := b.Start.Compare(a.Start); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (s *Service) catchUpEligible(ctx context.Context, u *core.User, policy Policy, ratings map[string]string, byID map[string]Channel, out []Programme) ([]Programme, error) {
	lookup, err := s.catchUpTitleFacts(ctx, out)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out, func(p Programme) bool {
		ch := byID[p.ChannelID]
		rating := resolveChannelRating(ch, &p, "", ratings[ch.ID], false)
		return !s.allowedProgrammeContent(ctx, u, ch, &p, policy, rating, lookup, s.o.Catalog != nil)
	}), nil
}

// Imported airings carry their own policy facts. A linked airing also needs
// its local title and parent facts, loaded in batches for the current window.
func (s *Service) catchUpTitleFacts(ctx context.Context, programmes []Programme) (func(context.Context, core.RatingKey) (*core.Title, error), error) {
	catalog, ok := s.o.Catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return nil, nil
	}
	var keys []core.RatingKey
	seen := make(map[core.RatingKey]bool)
	for _, p := range programmes {
		if p.Item.Key != 0 && !seen[p.Item.Key] {
			keys = append(keys, p.Item.Key)
			seen[p.Item.Key] = true
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	titles := make(map[core.RatingKey]core.Title, len(keys))
	fill := func(keys []core.RatingKey) error {
		for batch := range slices.Chunk(keys, 200) {
			found, err := catalog.CachedGetMany(ctx, batch)
			if err != nil {
				return err
			}
			for key, title := range found {
				titles[key] = title
			}
		}
		return nil
	}
	if err := fill(keys); err != nil {
		return nil, err
	}
	var parents []core.RatingKey
	for _, title := range titles {
		if title.ShowKey != 0 && !seen[title.ShowKey] {
			parents = append(parents, title.ShowKey)
			seen[title.ShowKey] = true
		}
	}
	if err := fill(parents); err != nil {
		return nil, err
	}
	return func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		title, ok := titles[key]
		if !ok {
			return nil, core.ErrNotFound
		}
		return &title, nil
	}, nil
}

func (h liveTVHost) FindCatchUp(ctx context.Context, viewer *frontend.Viewer, req CatchUpRequest, caps frontend.ClientCaps, clientSession string) (CatchUpInfo, bool) {
	// Explicit ranges can be clamped against the current archive window.
	// StartCatchUp resolves that range and checks access to its programmes.
	if viewer == nil || clientSession == "" || req.ProgrammeID == "" || req.StartOver {
		return CatchUpInfo{}, false
	}
	h.s.mu.Lock()
	var candidate CatchUpInfo
	for _, ss := range h.s.sessions {
		ss.mu.Lock()
		if !ss.closed && ss.catchUp != nil && ss.info.UserID == viewer.ID &&
			ss.info.ClientSessionID == clientSession && ss.caps.ClientID == caps.ClientID && ss.caps.Protocol == caps.Protocol {
			info := ss.catchUp.info
			if info.ChannelID == req.ChannelID && info.ProgrammeID == req.ProgrammeID && info.DASH == req.DASH && !info.StartOver {
				candidate = info
			}
		}
		ss.mu.Unlock()
		if candidate.ID != "" {
			break
		}
	}
	h.s.mu.Unlock()
	if candidate.ID == "" {
		return CatchUpInfo{}, false
	}
	_, err := h.s.getSession(ctx, candidate.ID, viewer)
	return candidate, err == nil
}

func (h liveTVHost) LibraryCatchUpSession(access frontend.SessionAccess, id string) (CatchUpInfo, bool) {
	if access.Viewer == nil {
		return CatchUpInfo{}, false
	}
	h.s.mu.Lock()
	ss := h.s.sessions[id]
	h.s.mu.Unlock()
	if ss == nil {
		return CatchUpInfo{}, false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.closed || ss.catchUp == nil || ss.info.UserID != access.Viewer.ID || ss.caps.Protocol != access.Protocol ||
		(access.Device.ID != "" && ss.caps.ClientID != access.Device.ID) {
		return CatchUpInfo{}, false
	}
	info := ss.catchUp.info
	if access.Protocol == "silo" && len(ss.catchUp.previous) > 0 {
		// Silo's plan names the first range in the combined playlist.
		info.MediaGeneration = ss.catchUp.previous[0].info.MediaGeneration
		info.Origin = ss.catchUp.previous[0].info.Origin
	}
	return info, true
}

// catchUpSearchKey folds a title or query to lower-case letters and digits,
// so "world news tonight", "World-News Tonight" and "worldnews" all match.
func catchUpSearchKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}
