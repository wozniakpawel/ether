package livetv

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	_ "github.com/braedonsaunders/ether/internal/viewerpolicy" // registers the durable source-policy epoch
)

const (
	MaxGuideWindowChannels   = frontend.MaxLiveGuideWindowChannels
	MaxGuideWindowDuration   = time.Duration(frontend.MaxLiveGuideWindowMinutes) * time.Minute
	MaxGuideWindowProgrammes = frontend.MaxLiveGuideWindowProgrammes
)

type GuideWindowState = frontend.LiveGuideWindowState

const (
	GuideWindowReady       = frontend.LiveGuideWindowReady
	GuideWindowUnavailable = frontend.LiveGuideWindowUnavailable
)

type GuideWindowChannel struct {
	ArchiveDays int
	ChannelID   string
	State       GuideWindowState
	Programmes  []Programme
}

type GuideWindow struct {
	From, Until time.Time
	ValidUntil  time.Time
	Channels    []GuideWindowChannel
}

type guideWindowSourceInfo struct {
	exists              bool
	failed              bool
	hasAnyGuideChannels bool
	src                 Source
	auth                authEntry
}

// Source policy changes advance viewer_policy_generation on every node. Cache
// source metadata at that generation because inline uploads can contain the
// entire playlist and XMLTV feed in the stored source row.
type guideWindowSourceCache struct {
	mu         sync.Mutex
	generation int64
	entries    map[string]guideWindowSourceInfo
}

func (c *guideWindowSourceCache) get(ids []string) (int64, map[string]guideWindowSourceInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached := make(map[string]guideWindowSourceInfo, len(ids))
	for _, id := range ids {
		if info, ok := c.entries[id]; ok {
			cached[id] = info
		}
	}
	return c.generation, cached
}

func (c *guideWindowSourceCache) put(gen int64, id string, info guideWindowSourceInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen < c.generation {
		return
	}
	if gen > c.generation || c.entries == nil {
		c.generation = gen
		c.entries = make(map[string]guideWindowSourceInfo)
	}
	if len(c.entries) < 512 {
		c.entries[id] = info
	}
}

// Keep the presence of uploaded content for source kind classification.
func inlineSourceMarker(content string) string {
	if strings.TrimSpace(content) != "" {
		return "inline"
	}
	return ""
}

type guideWindowChannelMeta struct {
	hasGuideChannel bool
	maxEnd          sql.NullInt64
}

func authEntryFromSource(src Source, now time.Time) authEntry {
	if src.Disabled {
		return authEntry{at: now, disabled: true}
	}
	e := authEntry{
		playbackMode:    src.PlaybackMode,
		name:            src.Name,
		playlistHost:    providerHost(src.PlaylistURL),
		origin:          sourceOrigin(src),
		guideOrigin:     urlOrigin(src.GuideURL),
		auth:            src.Auth,
		at:              now,
		archiveTimezone: src.ArchiveTimezone,
		perHour:         max(src.TunesPerHour, 0),
		unratedRating:   src.UnratedRating,
		adultGroups:     map[string]bool{},
	}
	for _, g := range src.Groups {
		if g.Adult {
			e.adultGroups[normGroup(g.Name)] = true
		}
	}
	if src.LoginPool || len(src.Logins) > 0 {
		e.pool = &Source{
			ID:          src.ID,
			LoginPool:   src.LoginPool,
			Auth:        src.Auth,
			PlaylistURL: src.PlaylistURL,
			Account:     src.Account,
			Logins:      src.Logins,
		}
	}
	if src.Account != nil {
		e.limit = src.Account.MaxConnections
		acct := *src.Account
		if acct.ExpiresAt != nil {
			exp := *acct.ExpiresAt
			acct.ExpiresAt = &exp
		}
		e.account = &acct
	}
	if src.LoginPool || len(src.Logins) > 0 {
		e.limit = loginLimit(src.Account)
		for _, l := range src.Logins {
			if l.Error == "" {
				e.limit += loginLimit(l.Account)
			}
		}
	}
	e.slotWait = time.Duration(min(max(src.SlotWaitSeconds, 0), 10)) * time.Second
	if src.MaxConnections > 0 {
		if e.limit == 0 {
			e.limit = src.MaxConnections
		} else {
			e.limit = min(e.limit, src.MaxConnections)
		}
	}
	switch {
	case src.TuneGapSeconds > 0:
		e.gap = time.Duration(src.TuneGapSeconds) * time.Second
	case src.TuneGapSeconds == 0 && e.limit > 0:
		e.gap = defaultTuneGap
	}
	return e
}

func guideSourceFailed(src Source) bool {
	if src.Disabled || src.LastError != "" || src.RefreshFailures > 0 {
		return true
	}
	if src.LastErrorAt != nil && !src.LastErrorAt.Before(src.UpdatedAt) {
		return true
	}
	return false
}

func stepAfter(anchor, now time.Time, step time.Duration) time.Time {
	anchor = anchor.UTC()
	now = now.UTC()
	if step <= 0 {
		return now.Add(time.Minute)
	}
	if anchor.After(now) {
		return anchor
	}
	steps := now.Sub(anchor)/step + 1
	return anchor.Add(steps * step)
}

func newTooDenseError(channels int, dur time.Duration, total int) *frontend.LiveGuideWindowTooDenseError {
	if total <= MaxGuideWindowProgrammes {
		total = MaxGuideWindowProgrammes + 1
	}
	maxCh := max(1, min(MaxGuideWindowChannels, (channels*MaxGuideWindowProgrammes)/total))
	maxMin := max(1, min(frontend.MaxLiveGuideWindowMinutes, int((dur*MaxGuideWindowProgrammes)/(time.Duration(total)*time.Minute))))
	return &frontend.LiveGuideWindowTooDenseError{
		MaxChannels:      maxCh,
		MaxWindowMinutes: maxMin,
	}
}

func normalizeWindowProgrammes(ps []Programme) []Programme {
	if len(ps) == 0 {
		return []Programme{}
	}
	sort.Slice(ps, func(i, j int) bool {
		if !ps[i].Start.Equal(ps[j].Start) {
			return ps[i].Start.Before(ps[j].Start)
		}
		return ps[i].ID < ps[j].ID
	})
	out := ps[:0]
	for _, p := range ps {
		if len(out) > 0 && out[len(out)-1].ID == p.ID {
			continue
		}
		out = append(out, p)
	}
	return out
}

// guideWindowChannels reads only the requested rows. It does not borrow the
// decoded lineup snapshot when that happens to be current: background work
// (the availability check, the guide worker) loads the snapshot on its own
// schedule, so a request reading it opportunistically would issue a
// different set of statements from one run to the next.
func (s *Service) guideWindowChannels(ctx context.Context, ids []string) (map[string]Channel, int64, error) {
	var epoch int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return nil, 0, err
	}
	selected, err := s.readChannelsByIDs(ctx, ids, make(map[string]Channel, len(ids)))
	return selected, epoch, err
}

// GuideWindowForChannels returns complete overlap coverage of [from, until) for
// up to 128 unique channels in exact request order, using bounded indexed reads.
// Hidden, unknown, unmapped, or failed-source channels are reported as
// "unavailable" with an empty programme list and never reveal listings.
func (s *Service) GuideWindowForChannels(ctx context.Context, u *core.User, from, until time.Time, ids []string) (GuideWindow, error) {
	if !until.After(from) || until.Sub(from) > MaxGuideWindowDuration {
		return GuideWindow{}, fmt.Errorf("guide window must be positive and at most %s", MaxGuideWindowDuration)
	}
	if len(ids) == 0 || len(ids) > MaxGuideWindowChannels {
		return GuideWindow{}, fmt.Errorf("guide window requires 1..%d channels", MaxGuideWindowChannels)
	}
	seenIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			return GuideWindow{}, fmt.Errorf("empty channel id")
		}
		if _, dup := seenIDs[id]; dup {
			return GuideWindow{}, fmt.Errorf("duplicate channel id %q", id)
		}
		seenIDs[id] = struct{}{}
	}

	now := time.Now().UTC()
	if s != nil && s.o.Now != nil {
		now = s.o.Now().UTC()
	}

	out := GuideWindow{
		From:     from,
		Until:    until,
		Channels: make([]GuideWindowChannel, len(ids)),
	}
	for i, id := range ids {
		out.Channels[i] = GuideWindowChannel{
			ChannelID:  id,
			State:      GuideWindowUnavailable,
			Programmes: []Programme{},
		}
	}
	if s == nil || !s.Enabled() || u == nil {
		out.ValidUntil = now.Add(60 * time.Second).Truncate(time.Second)
		return out, nil
	}

	var pol Policy
	var err error
	ctx, pol, err = s.withPolicy(ctx, u)
	if err != nil {
		return GuideWindow{}, err
	}

	selected, epoch, err := s.guideWindowChannels(ctx, ids)
	if err != nil {
		return GuideWindow{}, err
	}

	present := make([]Channel, 0, len(selected))
	presentIdx := make([]int, 0, len(selected))
	for i, id := range ids {
		if c, ok := selected[id]; ok {
			present = append(present, c)
			presentIdx = append(presentIdx, i)
		}
	}

	sources, err := s.loadGuideWindowSources(ctx, present, now)
	if err != nil {
		return GuideWindow{}, err
	}

	auth := make(map[string]authEntry, len(sources))
	for id, info := range sources {
		if info.exists {
			auth[id] = info.auth
		}
	}
	ctx = context.WithValue(ctx, exportSourcesKey{}, auth)

	var virtualChannels []Channel
	var virtualPositions []int
	var iptvChannels []Channel
	var iptvPositions []int
	for k, c := range present {
		if !s.audienceAllowed(ctx, u, c) {
			continue
		}
		reqIdx := presentIdx[k]
		if c.Kind == "virtual" {
			virtualChannels = append(virtualChannels, c)
			virtualPositions = append(virtualPositions, reqIdx)
		} else {
			iptvChannels = append(iptvChannels, c)
			iptvPositions = append(iptvPositions, reqIdx)
		}
	}

	rated := pol.needsProgramme(u)
	var virtualEntries map[string]*virtualGuideSnapshot
	var currentPersonal context.Context
	var virtualPreparing bool
	if len(virtualChannels) > 0 {
		virtualEntries = s.guideWindowVirtualEntries(virtualChannels, epoch)
		// The existing demand-driven maintenance loop publishes the shared
		// guide. Window reads never wait for it or build a multi-day schedule.
		for _, c := range virtualChannels {
			if c.Enabled {
				s.noteVirtualGuideDemand(c.ID, false)
			}
		}
		if rated {
			currentPersonal, err = s.withExportPersonalGuide(ctx, u, virtualChannels, now, now.Add(time.Second))
			if err != nil {
				return GuideWindow{}, err
			}
		}
		ctx, err = s.withExportPersonalGuide(ctx, u, virtualChannels, from, until)
		if err != nil {
			return GuideWindow{}, err
		}
	}

	policy := newSearchPolicyCache(s)
	if rated {
		if len(iptvChannels) > 0 {
			airing, err := s.programmesAt(ctx, iptvChannels, now)
			if err != nil {
				return GuideWindow{}, err
			}
			if err := policy.preloadProgrammes(ctx, airing); err != nil {
				return GuideWindow{}, err
			}
			keptC := iptvChannels[:0]
			keptP := iptvPositions[:0]
			for i, c := range iptvChannels {
				var current *Programme
				if p, ok := airing[i]; ok {
					p.ChannelID = c.ID
					p.ID = fmt.Sprintf("%s-%d", c.ID, p.Start.UnixMilli())
					current = &p
				}
				if s.allowedProgrammeWithLookup(ctx, u, c, current, policy.lookup(c)) {
					keptC = append(keptC, c)
					keptP = append(keptP, iptvPositions[i])
				}
			}
			iptvChannels = keptC
			iptvPositions = keptP
		}
		if len(virtualChannels) > 0 {
			keptC := virtualChannels[:0]
			keptP := virtualPositions[:0]
			current := make(map[int]Programme, len(virtualChannels))
			for i, c := range virtualChannels {
				var ps []Programme
				if c.Personal != nil {
					ps, err = s.personalProgrammes(currentPersonal, c, u, now, now.Add(time.Second))
					if err != nil && currentPersonal.Err() != nil {
						return GuideWindow{}, currentPersonal.Err()
					}
				} else if entry := virtualEntries[c.ID]; entry != nil && !now.Before(entry.from) && !now.Add(time.Second).After(entry.until) {
					ps = s.readyProgrammes(c, entry.guide.slice(c.ID, now, now.Add(time.Second)))
				}
				if len(ps) > 0 {
					current[i] = ps[0]
				}
			}
			if err := policy.preloadProgrammes(ctx, current); err != nil {
				return GuideWindow{}, err
			}
			for i, c := range virtualChannels {
				if c.Personal == nil {
					entry := virtualEntries[c.ID]
					if entry == nil || now.Before(entry.from) || now.Add(time.Second).After(entry.until) {
						virtualPreparing = true
						continue
					}
				}
				var airing *Programme
				if p, ok := current[i]; ok {
					airing = &p
				}
				if s.allowedProgrammeWithLookup(ctx, u, c, airing, policy.lookup(c)) {
					keptC = append(keptC, c)
					keptP = append(keptP, virtualPositions[i])
				}
			}
			virtualChannels = keptC
			virtualPositions = keptP
		}
	}
	for n, c := range iptvChannels {
		out.Channels[iptvPositions[n]].ArchiveDays = c.ArchiveDays()
	}

	var earliestNext time.Time
	noteNext := func(candidate time.Time) {
		if candidate.IsZero() {
			return
		}
		if earliestNext.IsZero() || candidate.Before(earliestNext) {
			earliestNext = candidate
		}
	}

	totalProgrammes := 0
	dur := until.Sub(from)

	type virtualWindow struct {
		programmes []Programme
		nextChange time.Time
	}
	virtualWindows := make(map[string]virtualWindow, len(virtualChannels))
	var virtualKeys []core.RatingKey
	for _, c := range virtualChannels {
		var raw []Programme
		var nextChange time.Time
		if c.Personal != nil {
			guide, _ := ctx.Value(exportPersonalGuideKey{}).(exportPersonalGuide)
			if _, prepared := guide.channels[c.ID]; !prepared {
				virtualPreparing = true
				continue
			}
			ps, err := s.personalProgrammes(ctx, s.personalChannel(ctx, c, u), u, from, until)
			if err != nil {
				return GuideWindow{}, err
			}
			raw = ps
			anchor := time.Unix(0, 0).UTC()
			if entry := virtualEntries[c.ID]; entry != nil && !entry.built.IsZero() {
				anchor = entry.built
			}
			nextChange = stepAfter(anchor, now, virtualGuideIdleWindow)
		} else {
			entry := virtualEntries[c.ID]
			if entry == nil {
				virtualPreparing = true
				continue
			}
			if from.Before(entry.from) || until.After(entry.until) {
				continue
			}
			raw = s.readyProgrammes(c, entry.guide.slice(c.ID, from, until))
			s.mu.Lock()
			s.demandReadinessLocked(c.ID, 24*time.Hour)
			s.mu.Unlock()
			nextChange = stepAfter(entry.built, now, time.Hour)
		}
		virtualWindows[c.ID] = virtualWindow{programmes: raw, nextChange: nextChange}
		for _, p := range raw {
			if p.policyTag == nil && p.Item.Key != 0 {
				virtualKeys = append(virtualKeys, p.Item.Key)
			}
		}
	}
	if err := policy.preload(ctx, virtualKeys); err != nil {
		return GuideWindow{}, err
	}
	for i, c := range virtualChannels {
		window, ok := virtualWindows[c.ID]
		if !ok {
			continue
		}
		raw := window.programmes
		filtered := make([]Programme, 0, len(raw))
		for _, p := range raw {
			if !p.End.After(from) || !p.Start.Before(until) {
				continue
			}
			if s.allowedProgrammeWithLookup(ctx, u, c, &p, policy.lookup(c)) {
				filtered = append(filtered, p)
			}
		}
		filtered = normalizeWindowProgrammes(filtered)
		totalProgrammes += len(filtered)
		if totalProgrammes > MaxGuideWindowProgrammes {
			return GuideWindow{}, newTooDenseError(len(ids), dur, totalProgrammes)
		}
		out.Channels[virtualPositions[i]] = GuideWindowChannel{
			ChannelID:  c.ID,
			State:      GuideWindowReady,
			Programmes: filtered,
		}
		noteNext(window.nextChange)
	}

	type channelSlot struct {
		reqIdx int
		ch     Channel
	}
	byKey := make(map[guideKey][]channelSlot, len(iptvChannels))
	var keyOrder []guideKey
	for i, c := range iptvChannels {
		srcID := guideSource(c)
		if c.GuideID == "" || srcID == "" {
			continue
		}
		k := guideKey{source: srcID, guide: c.GuideID}
		if _, ok := byKey[k]; !ok {
			keyOrder = append(keyOrder, k)
		}
		byKey[k] = append(byKey[k], channelSlot{reqIdx: iptvPositions[i], ch: c})
	}

	if len(keyOrder) > 0 {
		meta, err := s.loadGuideWindowChannelMeta(ctx, keyOrder)
		if err != nil {
			return GuideWindow{}, err
		}

		readyKeys := make([]guideKey, 0, len(keyOrder))
		readySet := make(map[guideKey]bool, len(keyOrder))
		horizons := make(map[string]int64)
		uncovered := make(map[string]bool)
		readySources := make(map[string]bool)

		for _, k := range keyOrder {
			srcInfo := sources[k.source]
			if srcInfo.exists && srcInfo.failed {
				continue
			}
			chMeta := meta[k]
			if !chMeta.hasGuideChannel && (srcInfo.exists || srcInfo.hasAnyGuideChannels || !chMeta.maxEnd.Valid) {
				continue
			}
			readyKeys = append(readyKeys, k)
			readySet[k] = true
			readySources[k.source] = true
			if !chMeta.maxEnd.Valid || chMeta.maxEnd.Int64 <= now.UnixMilli() {
				uncovered[k.source] = true
			}
			if srcInfo.exists && chMeta.maxEnd.Valid && chMeta.maxEnd.Int64 > srcInfo.src.UpdatedAt.UnixMilli() {
				if prev, ok := horizons[k.source]; !ok || chMeta.maxEnd.Int64 < prev {
					horizons[k.source] = chMeta.maxEnd.Int64
				}
			}
		}

		for srcID := range readySources {
			var horizon *time.Time
			if h, ok := horizons[srcID]; ok {
				horizon = msTime(h)
			}
			noteNext(s.guideSourceNextChange(sources[srcID], horizon, uncovered[srcID], now))
		}

		if len(readyKeys) > 0 {
			type keyProgramme struct {
				key guideKey
				p   Programme
			}
			perChannel := make(map[int][]Programme, len(iptvChannels))
			fromMS := from.UnixMilli()
			untilMS := ceilMillis(until)
			rawDelivered := 0
			for start := 0; start < len(readyKeys); start += guideBatch {
				end := min(start+guideBatch, len(readyKeys))
				marks := make([]string, 0, end-start)
				args := make([]any, 0, (end-start)*2+2)
				for _, k := range readyKeys[start:end] {
					marks = append(marks, "(CAST(? AS TEXT),CAST(? AS TEXT))")
					args = append(args, k.source, k.guide)
				}
				args = append(args, fromMS, untilMS)
				form, err := s.guideForm(ctx)
				if err != nil {
					return GuideWindow{}, err
				}
				rows, err := s.o.DB.QueryContext(ctx, `WITH ch(source_id, channel_id) AS (VALUES `+strings.Join(marks, ",")+`)
					SELECT ch.source_id, ch.channel_id, `+form.data()+` FROM ch CROSS JOIN `+form.rows("ch.source_id", "ch.channel_id")+`
					AND `+form.endsAfter(fmt.Sprintf("?%d", len(args)-1))+` AND p.start_ms<?`, args...)
				if err != nil {
					return GuideWindow{}, err
				}
				var scanned []keyProgramme
				for rows.Next() {
					var k guideKey
					var b []byte
					if err = rows.Scan(&k.source, &k.guide, &b); err != nil {
						rows.Close()
						return GuideWindow{}, err
					}
					if !readySet[k] {
						continue
					}
					slots := byKey[k]
					if rawDelivered+len(scanned) > MaxGuideWindowProgrammes*4 {
						extra := len(slots)
						for extra < 100000 && rows.Next() {
							extra += max(1, len(slots))
						}
						rows.Close()
						return GuideWindow{}, newTooDenseError(len(ids), dur, totalProgrammes+rawDelivered+len(scanned)+extra)
					}
					var p Programme
					if err = decodeAiring(b, &p); err != nil {
						rows.Close()
						return GuideWindow{}, err
					}
					if !p.End.After(from) || !p.Start.Before(until) {
						continue
					}
					scanned = append(scanned, keyProgramme{key: k, p: p})
				}
				if err = rows.Err(); err != nil {
					rows.Close()
					return GuideWindow{}, err
				}
				rows.Close()

				var keys []core.RatingKey
				for _, entry := range scanned {
					if entry.p.Item.Key != 0 {
						keys = append(keys, entry.p.Item.Key)
					}
				}
				if err := policy.preload(ctx, keys); err != nil {
					return GuideWindow{}, err
				}
				for _, entry := range scanned {
					for _, slot := range byKey[entry.key] {
						q := entry.p
						q.ChannelID = slot.ch.ID
						q.ID = fmt.Sprintf("%s-%d", slot.ch.ID, q.Start.UnixMilli())
						if s.allowedProgrammeWithLookup(ctx, u, slot.ch, &q, policy.lookup(slot.ch)) {
							perChannel[slot.reqIdx] = append(perChannel[slot.reqIdx], q)
							rawDelivered++
						}
					}
				}
			}

			for _, k := range readyKeys {
				for _, slot := range byKey[k] {
					ps := normalizeWindowProgrammes(perChannel[slot.reqIdx])
					totalProgrammes += len(ps)
					out.Channels[slot.reqIdx] = GuideWindowChannel{
						ChannelID:   slot.ch.ID,
						ArchiveDays: slot.ch.ArchiveDays(),
						State:       GuideWindowReady,
						Programmes:  ps,
					}
				}
			}
			if totalProgrammes > MaxGuideWindowProgrammes {
				return GuideWindow{}, newTooDenseError(len(ids), dur, totalProgrammes)
			}
		}
	}

	hasUnavailable := false
	for _, ch := range out.Channels {
		if ch.State != GuideWindowReady {
			hasUnavailable = true
			break
		}
	}
	if virtualPreparing {
		noteNext(now.Add(errVirtualGuidePreparing.RetryAfter))
	}
	validUntil := earliestNext
	if hasUnavailable {
		retryCap := now.Add(60 * time.Second).Truncate(time.Second)
		if validUntil.IsZero() || retryCap.Before(validUntil) {
			validUntil = retryCap
		}
	}
	if validUntil.IsZero() {
		validUntil = stepAfter(time.Unix(0, 0).UTC(), now, defaultRefreshInterval)
	}
	out.ValidUntil = validUntil.UTC().Truncate(time.Second)
	return out, nil
}

func (s *Service) guideSourceNextChange(info guideWindowSourceInfo, horizon *time.Time, uncovered bool, now time.Time) time.Time {
	if !info.exists {
		return stepAfter(time.Unix(0, 0).UTC(), now, defaultRefreshInterval)
	}
	src := info.src
	if next, ok := nextRefresh(src, horizon); ok {
		if s.sourceGuideFeatures(src).Remote && (src.LastErrorAt == nil || !src.LastErrorAt.After(src.UpdatedAt)) && uncovered {
			if earlier := src.UpdatedAt.Add(minRefreshInterval); earlier.Before(next) {
				next = earlier
			}
		}
		if src.ActivityRefreshMinutes > 0 {
			cooldown := time.Duration(max(30, src.ActivityRefreshMinutes)) * time.Minute
			if act := src.UpdatedAt.Add(cooldown); act.Before(next) {
				next = act
			}
		}
		if !next.After(now) {
			return stepAfter(next, now, time.Minute)
		}
		return next.UTC()
	}
	anchor := src.UpdatedAt
	if anchor.IsZero() {
		anchor = time.Unix(0, 0).UTC()
	}
	return stepAfter(anchor, now, defaultRefreshInterval)
}

func (s *Service) loadGuideWindowSources(ctx context.Context, cs []Channel, now time.Time) (map[string]guideWindowSourceInfo, error) {
	seen := make(map[string]bool, len(cs))
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, c := range cs {
		add(c.SourceID)
		add(guideSource(c))
		for _, stream := range c.StreamSources {
			add(stream.AuthSourceID)
		}
	}
	out := make(map[string]guideWindowSourceInfo, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	s.authCache.mu.Lock()
	authGen := s.authCache.gen
	s.authCache.mu.Unlock()

	for start := 0; start < len(ids); start += channelPageChunk {
		batch := ids[start:min(start+channelPageChunk, len(ids))]
		gen, cached := s.guideWindowSources.get(batch)
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		for i, id := range batch {
			values[i] = "(?,0)"
			if _, ok := cached[id]; ok {
				values[i] = "(?,1)"
			}
			args = append(args, id)
		}
		args = append(args, gen)
		rows, err := s.o.DB.QueryContext(ctx, `WITH src(id, cached) AS (VALUES `+strings.Join(values, ",")+`),
requested AS (
	SELECT src.id, e.generation, (src.cached=1 AND e.generation=?) AS hit
	FROM src CROSS JOIN viewer_policy_generation e WHERE e.id=1
)
SELECT q.id, q.generation, q.hit, s.data, r.updated_ms,
	EXISTS(SELECT 1 FROM livetv_guide_channels g WHERE g.source_id=`+guideStorageFor("q.id")+`)
FROM requested q
LEFT JOIN livetv_sources s ON s.id=q.id AND NOT q.hit
LEFT JOIN livetv_source_refresh r ON r.id=q.id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var generation int64
			var hit, hasGuide bool
			var raw []byte
			var updatedMS sql.NullInt64
			if err = rows.Scan(&id, &generation, &hit, &raw, &updatedMS, &hasGuide); err != nil {
				rows.Close()
				return nil, err
			}

			info := cached[id]
			if !hit {
				info = guideWindowSourceInfo{auth: authEntry{adultGroups: map[string]bool{}}}
				if raw != nil {
					src, _, derr := s.decodeSource(raw)
					if derr != nil {
						rows.Close()
						return nil, derr
					}
					if src.ID == "" {
						src.ID = id
					}
					src.Playlist = inlineSourceMarker(src.Playlist)
					src.Guide = inlineSourceMarker(src.Guide)
					info.exists = true
					info.src = src
					info.auth = authEntryFromSource(src, now)
				}
				s.guideWindowSources.put(generation, id, info)
			}
			info.hasAnyGuideChannels = hasGuide
			if updatedMS.Valid && updatedMS.Int64 > info.src.UpdatedAt.UnixMilli() {
				info.src.UpdatedAt = time.UnixMilli(updatedMS.Int64).UTC()
			}
			info.failed = guideSourceFailed(info.src)
			info.auth.at = now
			out[id] = info
			s.cacheSourceEntry(id, authGen, info.auth)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (s *Service) loadGuideWindowChannelMeta(ctx context.Context, keys []guideKey) (map[guideKey]guideWindowChannelMeta, error) {
	out := make(map[guideKey]guideWindowChannelMeta, len(keys))
	form, err := s.guideForm(ctx)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(keys); start += guideBatch {
		end := min(start+guideBatch, len(keys))
		batch := keys[start:end]
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)*2)
		for i, k := range batch {
			values[i] = "(?,?)"
			args = append(args, k.source, k.guide)
		}
		rows, err := s.o.DB.QueryContext(ctx, `WITH ch(source_id, channel_id) AS (VALUES `+strings.Join(values, ",")+`)
SELECT ch.source_id, ch.channel_id,
	EXISTS(SELECT 1 FROM livetv_guide_channels g WHERE g.source_id=`+guideStorageFor("ch.source_id")+` AND g.guide_id=ch.channel_id),
	`+form.lastEnd("ch.source_id", "ch.channel_id")+`
FROM ch`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k guideKey
			var m guideWindowChannelMeta
			if err = rows.Scan(&k.source, &k.guide, &m.hasGuideChannel, &m.maxEnd); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = m
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// Pin the existing snapshots for this window while maintenance publishes
// replacements. A stale lineup must never authorize old programming.
func (s *Service) guideWindowVirtualEntries(cs []Channel, epoch int64) map[string]*virtualGuideSnapshot {
	out := make(map[string]*virtualGuideSnapshot, len(cs))
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	for _, c := range cs {
		if entry := s.virtualGuide.entries[c.ID]; entry != nil && entry.epoch == epoch && entry.revision == s.virtualGuide.revision {
			out[c.ID] = entry
		}
	}
	return out
}
