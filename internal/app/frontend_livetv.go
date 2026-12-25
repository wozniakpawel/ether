package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/livetv"
)

const maxLiveProgrammes = 10000

var errLiveQuery = frontend.ErrLiveGuideQuery

type surfaceLiveTV struct {
	app              *App
	surface          string // the app this lineup is for; the owner's per-app visibility applies
	channelArtwork   func(*core.Viewer, livetv.Channel) frontend.Image
	programmeArtwork func(*core.Viewer, livetv.Programme) []frontend.Image
	artwork          frontend.Artwork
	guideArtwork     frontend.ItemArtworkPage
}

func (s surfaceLiveTV) withApp(ctx context.Context) context.Context {
	if s.surface == "" {
		return ctx
	}
	return core.WithLiveApp(ctx, s.surface)
}

func (s surfaceLiveTV) appsOffered() bool {
	return s.app != nil && s.app.livetv != nil && s.app.cfg.Read().LiveTV.AppsOffered()
}

func (s surfaceLiveTV) Enabled() bool {
	return s.appsOffered() && s.app.livetv.Enabled()
}

func (s surfaceLiveTV) LiveGuideWindowAvailable() bool {
	return s.appsOffered()
}

func (s surfaceLiveTV) host() frontend.LiveTV {
	if !s.appsOffered() {
		return nil
	}
	return s.app.livetv.Frontend()
}

func (s surfaceLiveTV) viewer(ctx context.Context, v *core.Viewer) (*core.User, error) {
	if !s.appsOffered() {
		return nil, core.ErrNotAvailable
	}
	if v == nil || v.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	viewer, err := s.app.users.ActiveUser(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return s.app.safety.UserPolicy(viewer), nil
}

func (s surfaceLiveTV) liveChannel(ctx context.Context, viewer *core.Viewer, c livetv.Channel) (frontend.LiveChannel, error) {
	if c.PINLocked {
		return frontend.LiveChannel{PINRequired: true, ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind}, nil
	}
	groups, err := s.app.livetv.ChannelGroups(ctx, c.SourceID, c.Group, c.ID)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	result := frontend.LiveChannel{ArchiveDays: c.ArchiveDays(), ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind, Rating: c.Rating, Favorite: c.Favorite, Group: c.Group, Groups: groups}
	if s.channelArtwork != nil {
		if image := s.channelArtwork(viewer, c); image.Path != "" {
			result.Images = []frontend.Image{image}
		}
	}
	return result, nil
}

func (s surfaceLiveTV) Channels(ctx context.Context, v *core.Viewer) ([]frontend.LiveChannel, error) {
	if !s.appsOffered() {
		return nil, nil
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return nil, err
	}
	return s.channels(ctx, viewer, nil)
}

func (s surfaceLiveTV) ReadChannelSelection(ctx context.Context, v *core.Viewer, ids []string) ([]frontend.LiveChannel, error) {
	if !s.appsOffered() {
		return nil, nil
	}
	if v == nil || v.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	viewer, err := s.app.users.PolicyUser(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return s.channels(ctx, s.app.safety.UserPolicy(viewer), ids)
}

func (s surfaceLiveTV) ChannelSelectionRevision(ctx context.Context) (frontend.LiveChannelRevision, error) {
	var rev frontend.LiveChannelRevision
	err := s.app.db.QueryRowContext(ctx, `SELECT v.generation, c.generation
		FROM viewer_policy_generation v CROSS JOIN livetv_channel_epoch c WHERE v.id=1 AND c.id=1`).Scan(&rev.Policy, &rev.Lineup)
	rev.Hidden = !s.appsOffered()
	return rev, err
}

func (s surfaceLiveTV) channels(ctx context.Context, viewer *core.Viewer, ids []string) ([]frontend.LiveChannel, error) {
	ctx = s.withApp(ctx)
	if s.app.livetv == nil {
		return nil, core.ErrNotAvailable
	}
	ctx = s.app.livetv.WithOwnerGroupIndex(ctx)
	var channels []livetv.Channel
	var err error
	if s.surface == "vela" {
		channels, err = s.app.livetv.VelaChannels(ctx, viewer, ids)
	} else if ids == nil {
		channels, err = s.app.livetv.AllowedChannels(ctx, viewer)
	} else {
		channels, err = s.app.livetv.AllowedChannelsForIDs(ctx, viewer, ids)
	}
	if err == nil {
		s.NoteClientActivity()
	}
	if err != nil {
		return nil, err
	}
	var favorites map[string]bool
	switch s.surface {
	case "jellyfin", "emby", "vela":
		favorites, err = s.app.livetv.ChannelFavorites(ctx, viewer)
		if err != nil {
			return nil, err
		}
	}
	var lastPlayed map[string]time.Time
	if s.surface == "jellyfin" || s.surface == "emby" {
		lastPlayed = s.app.livetv.ChannelLastPlayed(viewer)
	}
	out := make([]frontend.LiveChannel, 0, len(channels))
	for _, c := range channels {
		row, err := s.liveChannel(ctx, viewer, c)
		if err != nil {
			return nil, err
		}
		if favorites != nil && !row.PINRequired {
			row.Favorite = favorites[row.ID]
		}
		row.LastPlayed = lastPlayed[row.ID]
		out = append(out, row)
	}
	if ids == nil && (s.surface == "m3u" || s.surface == "xtream") {
		if err := s.app.livetv.OrderIPTVChannels(ctx, out, channels); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s surfaceLiveTV) Groups(ctx context.Context, u *frontend.User) ([]frontend.LiveGroup, error) {
	h, ok := s.host().(frontend.LiveTVGroups)
	if !ok {
		return []frontend.LiveGroup{}, nil
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, err
	}
	return h.Groups(ctx, viewer)
}

func (s surfaceLiveTV) GuideTabLimits(ctx context.Context, u *frontend.User) (string, bool, error) {
	h, ok := s.host().(frontend.LiveGuideTabs)
	if !ok {
		return "", false, core.ErrNotAvailable
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return "", false, err
	}
	return h.GuideTabLimits(ctx, viewer)
}

func (s surfaceLiveTV) GroupsAmong(ctx context.Context, u *frontend.User, ids []string) ([]frontend.LiveGroup, error) {
	h, ok := s.host().(frontend.LiveGuideTabs)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, err
	}
	return h.GroupsAmong(ctx, viewer, ids)
}

func (s surfaceLiveTV) GroupChannels(ctx context.Context, u *frontend.User, id string) ([]frontend.LiveTVChannel, error) {
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, err
	}
	if h, ok := s.host().(frontend.LiveTVGroups); ok {
		return h.GroupChannels(ctx, viewer, id)
	}
	return nil, core.ErrNotFound
}

func (s surfaceLiveTV) SearchLiveTV(ctx context.Context, v *core.Viewer, query string, limit int) (frontend.LiveSearchResults, error) {
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, v)
	if err != nil && !errors.Is(err, core.ErrNotAvailable) {
		return frontend.LiveSearchResults{}, err
	}
	if err == nil {
		if h, ok := s.host().(frontend.LiveTVSearch); ok {
			return h.SearchLiveTV(ctx, viewer, query, limit)
		}
	}
	return frontend.LiveSearchResults{Channels: []frontend.LiveTVChannel{}, Programmes: []frontend.LiveTVProgramme{}}, nil
}

func (s surfaceLiveTV) Guide(ctx context.Context, v *core.Viewer, q frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error) {
	page, err := s.guidePage(ctx, v, frontend.LiveGuidePageQuery{LiveGuideQuery: q}, false)
	return page.Items, err
}

func (s surfaceLiveTV) GuidePage(ctx context.Context, v *core.Viewer, pageQuery frontend.LiveGuidePageQuery) (frontend.LiveGuidePage, error) {
	return s.guidePage(ctx, v, pageQuery, true)
}

func (s surfaceLiveTV) guidePage(ctx context.Context, v *core.Viewer, pageQuery frontend.LiveGuidePageQuery, paged bool) (frontend.LiveGuidePage, error) {
	q := pageQuery.LiveGuideQuery
	ctx = s.withApp(ctx)
	if !q.Until.After(q.From) || q.Until.Sub(q.From) > frontend.MaxLiveGuideSpan || q.Limit < 0 || q.Limit > maxLiveProgrammes || pageQuery.Offset < 0 || (q.PerChannelLimit && (paged || len(q.Channels) == 0 || len(q.Channels) > frontend.MaxLiveGuideExportChannels || q.Limit == 0)) {
		return frontend.LiveGuidePage{}, errLiveQuery
	}
	if len(q.Channels) > 1 {
		seen := make(map[string]bool, len(q.Channels))
		q.Channels = slices.DeleteFunc(slices.Clone(q.Channels), func(id string) bool {
			duplicate := seen[id]
			seen[id] = true
			return duplicate
		})
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveGuidePage{}, err
	}
	if s.app.livetv == nil {
		return frontend.LiveGuidePage{}, core.ErrNotAvailable
	}
	s.NoteClientActivity()
	finishEPG := frontend.MeasureSearch(ctx, "epg")
	const seekPrefix = "provider:"
	seekSnapshot := strings.HasPrefix(pageQuery.Snapshot, seekPrefix)
	seek := paged && pageQuery.Seek && !pageQuery.CountOnly && len(q.Channels) > 0 && (pageQuery.Snapshot == "" || seekSnapshot)
	var guideRevision string
	if seek {
		guideRevision, err = s.app.livetv.GuideRevision(ctx, viewer)
		if err != nil {
			finishEPG()
			return frontend.LiveGuidePage{}, err
		}
	}
	var permitted []livetv.Channel
	if paged {
		if len(q.Channels) == 0 {
			q.Channels = nil
		}
		permitted, err = s.app.livetv.AllowedGuideChannels(ctx, viewer, q.Channels)
	} else if len(q.Channels) > 0 {
		permitted, err = s.app.livetv.AllowedChannelsForIDs(ctx, viewer, q.Channels)
	} else {
		permitted, err = s.app.livetv.AllowedChannels(ctx, viewer)
	}
	if err != nil {
		finishEPG()
		return frontend.LiveGuidePage{}, err
	}
	allowed := make(map[string]livetv.Channel, len(permitted))
	for _, c := range permitted {
		allowed[c.ID] = c
	}
	limit := q.Limit
	if limit == 0 {
		limit = maxLiveProgrammes
	}
	if !paged {
		var programmes []livetv.Programme
		if len(q.Channels) > 0 {
			programmes, err = s.app.livetv.GuideForChannels(ctx, viewer, q.From, q.Until, q.Channels)
		} else {
			programmes, err = s.app.livetv.Guide(ctx, viewer, q.From, q.Until)
		}
		finishEPG()
		if err != nil {
			return frontend.LiveGuidePage{}, err
		}
		items := make([]frontend.LiveProgramme, 0, min(len(programmes), limit))
		imageCache := make(map[core.RatingKey][]frontend.Image)
		channelCounts := make(map[string]int)
		for _, p := range programmes {
			c, ok := allowed[p.ChannelID]
			if !ok || (q.PerChannelLimit && channelCounts[p.ChannelID] >= limit) {
				continue
			}
			items = append(items, s.liveProgramme(ctx, viewer, q.Device, p, c.ArchiveDays(), imageCache, q.SkipImages, nil))
			if q.PerChannelLimit {
				channelCounts[p.ChannelID]++
			} else if len(items) == limit {
				break
			}
		}
		return frontend.LiveGuidePage{Items: items}, nil
	}
	defer finishEPG()

	// A provider-only window has a durable guide revision, so a cursor can
	// resume at its last time and channel without hashing every programme
	// in the requested window. Virtual schedules keep their content snapshot.
	channelOrder := make(map[string]int, len(permitted))
	for i, channel := range permitted {
		channelOrder[channel.ID] = i
		seek = seek && channel.Kind != "virtual"
	}
	if seekSnapshot && !seek {
		return frontend.LiveGuidePage{}, frontend.ErrLiveGuideStale
	}
	var seekToken string
	minStart := pageQuery.Filter.MinStart
	if seek {
		stamp := sha256.New()
		ordered := make([]string, len(permitted))
		for i, channel := range permitted {
			ordered[i] = channel.ID
		}
		if err := json.NewEncoder(stamp).Encode([]any{guideRevision, q.From.UTC(), q.Until.UTC(), ordered}); err != nil {
			return frontend.LiveGuidePage{}, err
		}
		seekToken = seekPrefix + hex.EncodeToString(stamp.Sum(nil))
		if seekSnapshot {
			if _, present := channelOrder[pageQuery.AfterChannel]; !present || pageQuery.AfterStart.IsZero() || pageQuery.Snapshot != seekToken {
				return frontend.LiveGuidePage{}, frontend.ErrLiveGuideStale
			}
			if pageQuery.AfterStart.After(minStart) {
				minStart = pageQuery.AfterStart
			}
		}
	}

	fingerprint := sha256.New()
	encoder := json.NewEncoder(fingerprint)
	filter := pageQuery.Filter
	stopAtLimit := pageQuery.StopAtLimit && !pageQuery.CountOnly && pageQuery.Snapshot == ""
	countLimit := pageQuery.CountLimit
	if pageQuery.Snapshot != "" {
		countLimit = 0
	}
	standalone := stopAtLimit || countLimit > 0
	if !standalone && !seek {
		if err := encoder.Encode([]any{q.From.UTC(), q.Until.UTC(), q.Channels, filter}); err != nil {
			return frontend.LiveGuidePage{}, err
		}
	}
	pageFull := errors.New("live guide page is full")
	type guideSelection struct {
		programme livetv.Programme
		facts     frontend.LiveProgramme
	}
	var selected []guideSelection
	total := 0
	genreFilters := filter.HasGenreFilters()
	const filterBatch = 256
	var candidates []livetv.Programme
	match := func(p livetv.Programme, title core.Title) error {
		if seekSnapshot && (p.Start.Before(pageQuery.AfterStart) ||
			p.Start.Equal(pageQuery.AfterStart) && channelOrder[p.ChannelID] <= channelOrder[pageQuery.AfterChannel]) {
			return nil
		}
		c := allowed[p.ChannelID]
		item := rawLiveProgramme(p, c.ArchiveDays())
		enrichLiveProgramme(&item, title)
		if !filter.MatchesGenres(item.Genres) || !filter.MatchesCategories(item) {
			return nil
		}
		if !standalone && !seek {
			if err := fingerprintLiveProgramme(encoder, item, p); err != nil {
				return err
			}
		}
		index := total
		total++
		if seek {
			if len(selected) == limit {
				return pageFull
			}
			selected = append(selected, guideSelection{p, item})
			return nil
		}
		if !pageQuery.CountOnly && index >= pageQuery.Offset && len(selected) < limit {
			selected = append(selected, guideSelection{p, item})
			if stopAtLimit && len(selected) == limit {
				return pageFull
			}
		}
		if countLimit > 0 && total >= countLimit {
			return pageFull
		}
		return nil
	}
	flush := func() error {
		var keys []core.RatingKey
		for _, p := range candidates {
			if p.Item.Key != 0 {
				keys = append(keys, p.Item.Key)
			}
		}
		var titles map[core.RatingKey]core.Title
		if len(keys) > 0 {
			var err error
			titles, err = s.app.catalog.CachedGetMany(ctx, keys)
			if err != nil {
				return err
			}
		}
		for _, p := range candidates {
			if err := match(p, titles[p.Item.Key]); err != nil {
				return err
			}
		}
		candidates = candidates[:0]
		return nil
	}
	partialVirtual := s.surface == "jellyfin" || s.surface == "emby"
	err = s.app.livetv.ScanGuide(ctx, viewer, permitted, q.From, q.Until, minStart, partialVirtual, func(p livetv.Programme) error {
		if !filter.MatchesDates(p.Start, p.End) {
			return nil
		}
		if !genreFilters || s.app.catalog == nil {
			return match(p, core.Title{})
		}
		candidates = append(candidates, p)
		if len(candidates) == filterBatch {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil && err != pageFull {
		return frontend.LiveGuidePage{}, err
	}
	var snapshot string
	if seek {
		current, err := s.app.livetv.GuideRevision(ctx, viewer)
		if err != nil {
			return frontend.LiveGuidePage{}, err
		}
		if guideRevision != current {
			return frontend.LiveGuidePage{}, frontend.ErrLiveGuideStale
		}
		snapshot = seekToken
	} else if !standalone {
		snapshot = hex.EncodeToString(fingerprint.Sum(nil))
	}
	if pageQuery.Snapshot != "" && pageQuery.Snapshot != snapshot {
		return frontend.LiveGuidePage{}, frontend.ErrLiveGuideStale
	}
	out := make([]frontend.LiveProgramme, 0, len(selected))
	names := make(map[string]frontend.LiveChannel)
	imageCache := make(map[core.RatingKey][]frontend.Image)
	keys := make([]core.RatingKey, 0, len(selected))
	seen := make(map[core.RatingKey]bool, len(selected))
	for _, row := range selected {
		key := row.programme.Item.Key
		if key != 0 && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	var titles map[core.RatingKey]core.Title
	if s.app.catalog != nil && len(keys) > 0 && (!genreFilters || s.guideArtwork != nil && !q.SkipImages) {
		titles, _ = s.app.catalog.CachedGetMany(ctx, keys)
	}
	var imageKeys []core.RatingKey
	clear(seen)
	for _, row := range selected {
		p := row.programme
		c := allowed[p.ChannelID]
		facts := row.facts
		if !genreFilters {
			enrichLiveProgramme(&facts, titles[p.Item.Key])
		}
		var item frontend.LiveProgramme
		if q.SkipImages || s.guideArtwork == nil {
			item = s.liveProgramme(ctx, viewer, q.Device, p, c.ArchiveDays(), imageCache, q.SkipImages, &facts)
		} else {
			item = facts
			if s.programmeArtwork != nil {
				item.Images = s.programmeArtwork(viewer, p)
			}
			if item.Item != 0 && len(item.Images) == 0 && !seen[item.Item] {
				seen[item.Item] = true
				imageKeys = append(imageKeys, item.Item)
			}
		}
		out = append(out, item)
		names[c.ID] = frontend.LiveChannel{ID: c.ID, Name: c.Name, Number: c.Number, Favorite: c.Favorite}
	}
	if len(imageKeys) > 0 {
		artCtx := frontend.WithArtworkRows(ctx)
		memo := frontend.ArtworkRowsFrom(artCtx)
		for _, key := range imageKeys {
			if title, ok := titles[key]; ok {
				memo.Put(title)
			}
		}
		images, _ := s.guideArtwork.ItemArtworkPage(artCtx, viewer, q.Device, imageKeys)
		for i := range out {
			if len(out[i].Images) == 0 {
				out[i].Images = images[out[i].Item]
			}
		}
	}

	if seek {
		return frontend.LiveGuidePage{Items: out, Snapshot: snapshot, Total: pageQuery.Offset + total, More: len(out) < total, Channels: names}, nil
	}
	if standalone {
		return frontend.LiveGuidePage{Items: out, Channels: names, Total: total}, nil
	}
	return frontend.LiveGuidePage{Items: out, Snapshot: snapshot, Total: total, More: !pageQuery.CountOnly && len(out) < total-pageQuery.Offset, Channels: names}, nil
}

func rawLiveProgramme(p livetv.Programme, archiveDays int) frontend.LiveProgramme {
	return frontend.LiveProgramme{ArchiveDays: archiveDays, ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End, Item: p.Item.Key, MediaType: p.Item.MediaType, Title: p.Item.Title, Summary: p.Item.Summary, Rating: p.Item.Rating, ShowTitle: p.Item.ShowTitle, EpisodeTitle: p.Item.EpisodeTitle, Season: p.Item.Season, Episode: p.Item.Episode, Live: p.Item.Live, Premiere: p.Item.Premiere, Genres: p.Item.Genres}
}

func fingerprintLiveProgramme(encoder *json.Encoder, item frontend.LiveProgramme, p livetv.Programme) error {
	item.Start, item.End = item.Start.UTC(), item.End.UTC()
	item.Images = nil
	return encoder.Encode([]any{item, p.Item.Thumb, p.Item.Art})
}

func enrichLiveProgramme(item *frontend.LiveProgramme, title core.Title) {
	if item.MediaType == "" {
		switch title.Type {
		case core.TypeMovie:
			item.MediaType = "movie"
		case core.TypeEpisode:
			item.MediaType = "episode"
		}
	}
	if item.ShowTitle == "" {
		item.ShowTitle = title.ShowTitle
	}
	if item.EpisodeTitle == "" && title.Type == core.TypeEpisode {
		item.EpisodeTitle = title.Title
	}
	if item.Season == 0 {
		item.Season = title.Season
	}
	if item.Episode == 0 {
		item.Episode = title.Episode
	}
	if len(item.Genres) == 0 {
		item.Genres = title.Genres
	}
}

func (s surfaceLiveTV) liveProgramme(ctx context.Context, viewer *core.Viewer, device frontend.Device, p livetv.Programme, archiveDays int, imageCache map[core.RatingKey][]frontend.Image, skipImages bool, facts *frontend.LiveProgramme) frontend.LiveProgramme {
	imagesEnabled := !skipImages
	item := rawLiveProgramme(p, archiveDays)
	if facts != nil {
		item = *facts
	}
	if imagesEnabled && s.programmeArtwork != nil {
		item.Images = s.programmeArtwork(viewer, p)
	}
	if p.Item.Key != 0 && s.app.catalog != nil {
		if facts == nil {
			if title, e := s.app.catalog.Get(ctx, p.Item.Key); e == nil {
				enrichLiveProgramme(&item, *title)
			}
		}
		if imagesEnabled && s.artwork != nil && len(item.Images) == 0 {
			images, found := imageCache[p.Item.Key]
			if !found {
				var complete bool
				images, complete, _ = s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: p.Item.Key})
				if !complete {
					images = nil
				}
				imageCache[p.Item.Key] = images
			}
			item.Images = images
		}
	}
	return item
}

func (s surfaceLiveTV) GuideWindowBatch(ctx context.Context, v *core.Viewer, q frontend.LiveGuideWindowQuery) (frontend.LiveGuideWindow, error) {
	ctx = s.withApp(ctx)
	maxWindow := time.Duration(frontend.MaxLiveGuideWindowMinutes) * time.Minute
	if !q.Until.After(q.From) || q.Until.Sub(q.From) > maxWindow || len(q.Channels) == 0 || len(q.Channels) > frontend.MaxLiveGuideWindowChannels {
		return frontend.LiveGuideWindow{}, errLiveQuery
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveGuideWindow{}, err
	}
	if s.app == nil || s.app.livetv == nil {
		return frontend.LiveGuideWindow{}, core.ErrNotAvailable
	}
	s.NoteClientActivity()
	finishEPG := frontend.MeasureSearch(ctx, "epg")
	window, err := s.app.livetv.GuideWindowForChannels(ctx, viewer, q.From, q.Until, q.Channels)
	finishEPG()
	if err != nil {
		return frontend.LiveGuideWindow{}, err
	}

	var cachedTitles map[core.RatingKey]core.Title
	if s.app.catalog != nil {
		seenKeys := make(map[core.RatingKey]bool)
		var keys []core.RatingKey
		for _, ch := range window.Channels {
			for _, p := range ch.Programmes {
				if p.Item.Key != 0 && !seenKeys[p.Item.Key] {
					seenKeys[p.Item.Key] = true
					keys = append(keys, p.Item.Key)
				}
			}
		}
		if len(keys) > 0 {
			cachedTitles = make(map[core.RatingKey]core.Title, len(keys))
			for start := 0; start < len(keys); start += 400 {
				batch := keys[start:min(start+400, len(keys))]
				found, e := s.app.catalog.CachedGetMany(ctx, batch)
				if e != nil {
					return frontend.LiveGuideWindow{}, e
				}
				for k, t := range found {
					cachedTitles[k] = t
				}
			}
		}
	}

	fingerprint := sha256.New()
	encoder := json.NewEncoder(fingerprint)
	if err := encoder.Encode([]any{q.From.UTC(), q.Until.UTC()}); err != nil {
		return frontend.LiveGuideWindow{}, err
	}

	imageCache := make(map[core.RatingKey][]frontend.Image)
	var imageKeys []core.RatingKey
	rows := make([]frontend.LiveGuideWindowChannel, len(window.Channels))
	for i, ch := range window.Channels {
		if err := encoder.Encode([]any{ch.ChannelID, ch.State}); err != nil {
			return frontend.LiveGuideWindow{}, err
		}
		items := make([]frontend.LiveProgramme, len(ch.Programmes))
		for j, p := range ch.Programmes {
			item := rawLiveProgramme(p, ch.ArchiveDays)
			if s.programmeArtwork != nil {
				item.Images = s.programmeArtwork(viewer, p)
			}
			if p.Item.Key != 0 && s.app.catalog != nil {
				title, hasTitle := cachedTitles[p.Item.Key]
				if hasTitle {
					enrichLiveProgramme(&item, title)
				}
				if s.guideArtwork != nil && len(item.Images) == 0 {
					if _, seen := imageCache[item.Item]; !seen {
						imageCache[item.Item] = nil
						imageKeys = append(imageKeys, item.Item)
					}
				} else if s.artwork != nil && len(item.Images) == 0 {
					images, found := imageCache[p.Item.Key]
					if !found {
						artCtx := ctx
						if hasTitle {
							artCtx = frontend.WithArtworkTitle(ctx, &title)
						}
						var complete bool
						images, complete, _ = s.artwork.List(artCtx, frontend.ArtworkRequest{Viewer: viewer, Device: q.Device, Item: p.Item.Key})
						if !complete {
							images = nil
						}
						imageCache[p.Item.Key] = images
					}
					item.Images = images
				}
			}
			if err := fingerprintLiveProgramme(encoder, item, p); err != nil {
				return frontend.LiveGuideWindow{}, err
			}
			items[j] = item
		}
		rows[i] = frontend.LiveGuideWindowChannel{ArchiveDays: ch.ArchiveDays,
			ChannelID:  ch.ChannelID,
			State:      ch.State,
			Programmes: items,
		}
	}

	if len(imageKeys) > 0 {
		artCtx := frontend.WithArtworkRows(ctx)
		memo := frontend.ArtworkRowsFrom(artCtx)
		for _, key := range imageKeys {
			if title, ok := cachedTitles[key]; ok {
				memo.Put(title)
			}
		}
		// Artwork is optional. An unavailable artwork page must not delay or
		// fail the guide, and does not trigger individual title lookups.
		finishArtwork := frontend.MeasureSearch(ctx, "artwork")
		images, _ := s.guideArtwork.ItemArtworkPage(artCtx, viewer, q.Device, imageKeys)
		finishArtwork()
		for _, ch := range rows {
			for j := range ch.Programmes {
				item := &ch.Programmes[j]
				if len(item.Images) == 0 {
					item.Images = images[item.Item]
				}
			}
		}
	}
	return frontend.LiveGuideWindow{
		From:       window.From,
		Until:      window.Until,
		Revision:   hex.EncodeToString(fingerprint.Sum(nil)),
		ValidUntil: window.ValidUntil,
		Channels:   rows,
	}, nil
}

func normalizeLiveGUID(raw string, kind ids.Kind) (string, error) {
	n, err := ids.ParseGUID(kind, raw)
	if err != nil {
		return "", core.ErrNotFound
	}
	return ids.GUID(kind, n)
}

func (s surfaceLiveTV) ResolveGuideChannelGUIDs(ctx context.Context, v *core.Viewer, guids []string) ([]string, error) {
	ctx = s.withApp(ctx)
	if _, err := s.viewer(ctx, v); err != nil {
		return nil, err
	}
	if s.app.livetv == nil {
		return nil, core.ErrNotAvailable
	}
	var normalizedGUIDs []string
	seen := make(map[string]bool, len(guids))
	for _, guid := range guids {
		normalized, err := normalizeLiveGUID(guid, ids.Channel)
		if err != nil || seen[normalized] {
			continue
		}
		seen[normalized] = true
		normalizedGUIDs = append(normalizedGUIDs, normalized)
	}
	return s.app.livetv.GuideChannelIDsByGUID(ctx, normalizedGUIDs)
}

func (s surfaceLiveTV) ResolveChannelGUID(ctx context.Context, v *core.Viewer, guid string) (frontend.LiveChannel, error) {
	ctx = s.withApp(ctx)
	normalized, err := normalizeLiveGUID(guid, ids.Channel)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	if s.app.livetv == nil {
		return frontend.LiveChannel{}, core.ErrNotAvailable
	}
	ctx = s.app.livetv.WithOwnerGroupIndex(ctx)
	matched, err := s.app.livetv.ChannelsByGUID(ctx, normalized)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	if len(matched) > 1 {
		return frontend.LiveChannel{}, core.ErrUnauthorized
	}
	var cached func(context.Context, core.RatingKey) (*core.Title, error)
	if s.app.catalog != nil {
		cached = s.app.catalog.CachedGet
	}
	var found *frontend.LiveChannel
	for _, c := range matched {
		if err := s.app.livetv.AllowedChannelCached(ctx, viewer, c.ID, cached); err != nil {
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
				continue
			}
			return frontend.LiveChannel{}, err
		}
		if found != nil {
			return frontend.LiveChannel{}, core.ErrUnauthorized
		}
		row, err := s.liveChannel(ctx, viewer, c)
		if err != nil {
			return frontend.LiveChannel{}, err
		}
		favorites, err := s.app.livetv.ChannelFavorites(ctx, viewer)
		if err != nil {
			return frontend.LiveChannel{}, err
		}
		if !row.PINRequired {
			row.Favorite = favorites[c.ID]
		}
		found = &row
	}
	if found == nil {
		return frontend.LiveChannel{}, core.ErrNotFound
	}
	return *found, nil
}

func (s surfaceLiveTV) ResolveProgrammeGUID(ctx context.Context, v *core.Viewer, guid string, q frontend.LiveGuideQuery) (frontend.LiveProgramme, error) {
	normalized, err := normalizeLiveGUID(guid, ids.Programme)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	if !q.Until.After(q.From) {
		return frontend.LiveProgramme{}, errLiveQuery
	}
	s.NoteClientActivity()
	p, err := s.app.livetv.ProgrammeByGUID(ctx, viewer, normalized, q.From, q.Until, q.Channels)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	channel, err := s.app.livetv.Channel(ctx, p.ChannelID)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	return s.liveProgramme(ctx, viewer, q.Device, p, channel.ArchiveDays(), make(map[core.RatingKey][]frontend.Image), q.SkipImages, nil), nil
}

func (s surfaceLiveTV) VisibleTo(ctx context.Context, u *frontend.User) bool {
	if !s.appsOffered() {
		return false
	}
	visible, _ := s.app.livetv.AppAvailability(s.withApp(ctx), u)
	return visible
}

func (s surfaceLiveTV) VisibleToMany(ctx context.Context, viewers []*frontend.Viewer) map[int64]bool {
	if !s.appsOffered() {
		return nil
	}
	return s.app.livetv.AppAvailabilityMany(s.withApp(ctx), viewers)
}

func (s surfaceLiveTV) ServeXMLTV(w http.ResponseWriter, r *http.Request, u *frontend.User) {
	if h := s.host(); h != nil {
		if s.surface != "" {
			r = r.WithContext(s.withApp(r.Context()))
		}
		h.ServeXMLTV(w, r, u)
	}
}
func (s surfaceLiveTV) Stop(ctx context.Context, id string, u *frontend.User) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), u)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, s.app, "stop", in)
		return err
	}
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.Stop(ctx, id, u)
}
func (s surfaceLiveTV) ServeDASHPart(w http.ResponseWriter, r *http.Request, id string, u *frontend.User, rep, n int, init bool) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "dash-part", u, liveTVMediaRequest{ID: id, Surface: s.surface, Rep: rep, Number: n, Init: init}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if h := s.host(); h != nil {
		h.ServeDASHPart(w, r, id, u, rep, n, init)
	}
}
func (s surfaceLiveTV) ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "playlist", u, liveTVMediaRequest{ID: id, Surface: s.surface}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if h := s.host(); h != nil {
		h.ServePlaylist(w, r.WithContext(s.withApp(r.Context())), id, u)
	}
}
func (s surfaceLiveTV) ServeRelaySegment(w http.ResponseWriter, r *http.Request, id string, n int, u *frontend.User) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "segment", u, liveTVMediaRequest{ID: id, Surface: s.surface, Number: n}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if h := s.host(); h != nil {
		h.ServeRelaySegment(w, r.WithContext(s.withApp(r.Context())), id, n, u)
	}
}
func (s surfaceLiveTV) ServeResource(w http.ResponseWriter, r *http.Request, id, resource string, u *frontend.User) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "resource", u, liveTVMediaRequest{ID: id, Surface: s.surface, Tail: resource}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if h := s.host(); h != nil {
		h.ServeResource(w, r, id, resource, u)
	}
}
func (s surfaceLiveTV) SetChannelFavorite(ctx context.Context, v *core.Viewer, id string, favorite bool) error {
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	if s.app.favorites == nil {
		return core.ErrNotAvailable
	}
	ctx = s.withApp(ctx)
	allowed, err := s.app.livetv.ChannelPermitted(ctx, viewer, id)
	if err != nil {
		return err
	}
	if !allowed {
		return core.ErrNotFound
	}
	_, err = s.app.favorites.Set(ctx, viewer, favorites.Subject{Kind: favorites.KindChannel, ID: id}, favorite)
	if errors.Is(err, favorites.ErrForbidden) {
		return core.ErrNotFound
	}
	return err
}

func (s surfaceLiveTV) AllowedChannels(ctx context.Context, u *frontend.User) ([]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.AllowedChannels(s.withApp(ctx), u)
}
func (s surfaceLiveTV) AllowedChannel(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.AllowedChannel(s.withApp(ctx), u, id)
}
func (s surfaceLiveTV) Channel(ctx context.Context, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.Channel(ctx, id)
}
func (s surfaceLiveTV) ChannelForViewer(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.ChannelForViewer(ctx, u, id)
}
func (s surfaceLiveTV) AllChannels(ctx context.Context) ([]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.AllChannels(ctx)
}
func (s surfaceLiveTV) PermittedChannels(ctx context.Context, u *frontend.User, ids []string) (map[string]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.PermittedChannels(s.withApp(ctx), u, ids)
}

func (s surfaceLiveTV) ChannelPermitted(ctx context.Context, u *frontend.User, id string) (bool, error) {
	h := s.host()
	if h == nil {
		return false, core.ErrNotAvailable
	}
	return h.ChannelPermitted(s.withApp(ctx), u, id)
}
func (s surfaceLiveTV) LineupChangedFor(u *frontend.User) time.Time {
	if h := s.host(); h != nil {
		return h.LineupChangedFor(u)
	}
	return time.Time{}
}
func (s surfaceLiveTV) GuideForChannels(ctx context.Context, u *frontend.User, from, until time.Time, channelIDs []string) ([]frontend.LiveTVProgramme, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.GuideForChannels(s.withApp(ctx), u, from, until, channelIDs)
}
func (s surfaceLiveTV) MovedProgrammeID(id string) string {
	if h, ok := s.host().(frontend.LiveTVProgrammeMover); ok {
		return h.MovedProgrammeID(id)
	}
	return id
}
func (s surfaceLiveTV) GuideForChannelBatches(ctx context.Context, u *frontend.User, from, until time.Time, batches [][]string) ([][]frontend.LiveTVProgramme, error) {
	h, ok := s.host().(frontend.LiveTVGuideBatchReader)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return h.GuideForChannelBatches(s.withApp(ctx), u, from, until, batches)
}
func (s surfaceLiveTV) GuideWindow(ctx context.Context, u *frontend.User, from, until time.Time) ([]frontend.LiveTVProgramme, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.GuideWindow(s.withApp(ctx), u, from, until)
}
func (s surfaceLiveTV) GuideChannelLogos(ctx context.Context, channels []frontend.LiveTVChannel) map[string]string {
	if h := s.host(); h != nil {
		return h.GuideChannelLogos(ctx, channels)
	}
	return nil
}

func (s surfaceLiveTV) GuideChannelLogo(ctx context.Context, c frontend.LiveTVChannel) string {
	if h := s.host(); h != nil {
		return h.GuideChannelLogo(ctx, c)
	}
	return ""
}

func (s surfaceLiveTV) ChannelLogoContext(ctx context.Context, c frontend.LiveTVChannel, rawURL string, guide bool) context.Context {
	if h, ok := s.host().(frontend.LiveTVLogoContext); ok {
		return h.ChannelLogoContext(ctx, c, rawURL, guide)
	}
	return ctx
}
func (s surfaceLiveTV) TuneWithSession(ctx context.Context, u *frontend.User, id string, caps frontend.ClientCaps, sessionID string) (frontend.LiveTVSessionInfo, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), u)
		in.ID, in.Caps, in.Session = id, liveTVClientCaps(caps), sessionID
		in.DeferPlaylist = caps.DeferLivePlaylist
		return callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, s.app, "tune", in)
	}
	h := s.host()
	if h == nil {
		return frontend.LiveTVSessionInfo{}, core.ErrNotAvailable
	}
	return h.TuneWithSession(s.withApp(ctx), u, id, liveTVClientCaps(caps), sessionID)
}
func (s surfaceLiveTV) Sessions(ctx context.Context, u *frontend.User) []frontend.LiveTVSessionInfo {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), u)
		out, _ := callLiveTVWorker[[]frontend.LiveTVSessionInfo](ctx, s.app, "sessions", in)
		return out
	}
	if h := s.host(); h != nil {
		return h.Sessions(ctx, u)
	}
	return nil
}
func (s surfaceLiveTV) Session(ctx context.Context, id string, u *frontend.User) (frontend.LiveTVSessionInfo, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), u)
		in.ID = id
		return callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, s.app, "session", in)
	}
	h := s.host()
	if h == nil {
		return frontend.LiveTVSessionInfo{}, core.ErrNotAvailable
	}
	return h.Session(ctx, id, u)
}

// SessionWithQuality implements frontend.LiveTVQualityNegotiator.
func (s surfaceLiveTV) SessionWithQuality(ctx context.Context, id string, u *frontend.User, quality frontend.LiveTVPlaybackQuality) (frontend.LiveTVSessionInfo, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), u)
		in.ID, in.Quality = id, quality
		return callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, s.app, "session", in)
	}
	h := s.host()
	if h == nil {
		return frontend.LiveTVSessionInfo{}, core.ErrNotAvailable
	}
	if negotiate, ok := h.(frontend.LiveTVQualityNegotiator); ok {
		return negotiate.SessionWithQuality(ctx, id, u, quality)
	}
	return h.Session(ctx, id, u)
}
func (s surfaceLiveTV) ServeDASH(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		return s.app.relayLiveTVMedia(w, r, "dash", u, liveTVMediaRequest{ID: id, Surface: s.surface})
	}
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.ServeDASH(w, r, id, u)
}
func (s surfaceLiveTV) ServeHTTP(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		return s.app.relayLiveTVMedia(w, r, "http", u, liveTVMediaRequest{ID: id, Surface: s.surface})
	}
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.ServeHTTP(w, r, id, u)
}
func (s surfaceLiveTV) ViewingSessions() []*frontend.PlaySession {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(context.Background()), nil)
		out, _ := callLiveTVWorker[[]*frontend.PlaySession](context.Background(), s.app, "viewing", in)
		return out
	}
	if h := s.host(); h != nil {
		return h.ViewingSessions()
	}
	return nil
}

// LiveViewers lists every node's Live TV viewers once, from the same
// cluster session list as the owner's Now Playing (#1740).
func (s surfaceLiveTV) LiveViewers(ctx context.Context) []*frontend.PlaySession {
	if !s.appsOffered() {
		return nil
	}
	var out []*frontend.PlaySession
	for _, ps := range s.app.frontendActivitySessions(ctx) {
		if ps != nil && ps.LiveChannel != nil && ps.Archive == nil && !liveProgrammeSource(ps) {
			out = append(out, ps)
		}
	}
	return out
}

// EndLiveViewer is the owner's stop for one Live TV viewer, shared with the
// console and Flows.
func (s surfaceLiveTV) EndLiveViewer(ctx context.Context, id, reason string) error {
	if !s.appsOffered() {
		return core.ErrNotAvailable
	}
	return s.app.stopOwnerSessionWithReason(ctx, id, reason)
}

func (s surfaceLiveTV) NoteClientActivity() {
	if !s.appsOffered() {
		return
	}
	if !s.app.liveTVRemote() {
		s.app.livetv.NoteClientActivity()
		return
	}
	s.app.notePlacedLiveTVActivity()
}
func (s surfaceLiveTV) AuthenticateMediaGrant(r *http.Request, active func(context.Context, int64) *frontend.User) (*frontend.User, bool) {
	if s.appsOffered() && s.app.liveTVRemote() {
		return s.app.authenticateLiveTVWorkerGrant(r, active)
	}
	if h := s.host(); h != nil {
		return h.AuthenticateMediaGrant(r, active)
	}
	return nil, false
}
func (s surfaceLiveTV) LogoKey() []byte {
	if s.app != nil && s.app.cfg != nil {
		return s.app.cfg.DerivedKey("ether-live-logo-v1")
	}
	return nil
}

var (
	_ frontend.LiveTV                   = surfaceLiveTV{}
	_ frontend.LiveTVGroups             = surfaceLiveTV{}
	_ frontend.LiveGuideTabs            = surfaceLiveTV{}
	_ frontend.LiveTVQualityNegotiator  = surfaceLiveTV{}
	_ frontend.LiveTVActivity           = surfaceLiveTV{}
	_ frontend.LiveTVSearch             = surfaceLiveTV{}
	_ frontend.LiveGuidePager           = surfaceLiveTV{}
	_ frontend.LiveGuideChannelResolver = surfaceLiveTV{}
	_ frontend.LiveGuideWindowReader    = surfaceLiveTV{}
)

func (s surfaceLiveTV) SampleOnNow(ctx context.Context, u *frontend.User, now time.Time, limit int) ([]frontend.LiveTVChannel, []frontend.LiveTVProgramme, error) {
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	if h, ok := s.host().(frontend.LiveTVOnNowSampler); ok {
		return h.SampleOnNow(s.withApp(ctx), viewer, now, limit)
	}
	return nil, nil, frontend.ErrNotAvailable
}

func (s surfaceLiveTV) GuideShelf(ctx context.Context, u *frontend.User, from, until time.Time, category string, limit int) ([]frontend.LiveTVProgramme, []frontend.LiveTVChannel, error) {
	if !s.appsOffered() {
		return nil, nil, core.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	ctx = s.withApp(ctx)
	_, programmes, err := s.app.livetv.GuideShelf(ctx, viewer, from, until, category, limit)
	if err != nil {
		return nil, nil, err
	}
	items, channels, err := s.FilterDiscovery(ctx, viewer, livetv.ToFrontendProgrammes(programmes))
	return items[:min(len(items), limit)], channels, err
}

func (s surfaceLiveTV) FilterDiscovery(ctx context.Context, u *frontend.User, ps []frontend.LiveTVProgramme) ([]frontend.LiveTVProgramme, []frontend.LiveTVChannel, error) {
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	if h, ok := s.host().(frontend.LiveTVDiscoveryPolicy); ok {
		return h.FilterDiscovery(s.withApp(ctx), viewer, ps)
	}
	return nil, nil, frontend.ErrNotAvailable
}

func (s surfaceLiveTV) RecordCatchUpPlaybackFailure(ctx context.Context, viewer *frontend.Viewer, caps frontend.ClientCaps, title string, err error) {
	if s.app != nil && s.app.livetv != nil {
		s.app.livetv.RecordCatchUpPlaybackFailure(ctx, viewer, caps, title, err)
	}
}

func (s surfaceLiveTV) StartCatchUp(ctx context.Context, v *frontend.User, req frontend.CatchUpRequest, caps frontend.ClientCaps, sessionID string) (frontend.CatchUpInfo, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		if sessionID == "" {
			sessionID = caps.ClientID
		}
		in.CatchUp, in.Caps, in.Session = req, liveTVClientCaps(caps), sessionID
		return callLiveTVWorker[frontend.CatchUpInfo](ctx, s.app, "catch-up", in)
	}
	if !s.Enabled() {
		s.RecordCatchUpPlaybackFailure(ctx, v, caps, "", core.ErrNotAvailable)
		return frontend.CatchUpInfo{}, core.ErrNotAvailable
	}
	if sessionID == "" {
		sessionID = caps.ClientID
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		s.RecordCatchUpPlaybackFailure(ctx, v, caps, "", err)
		return frontend.CatchUpInfo{}, err
	}
	return s.app.livetv.StartCatchUp(s.withApp(ctx), viewer, req, liveTVClientCaps(caps), sessionID)
}

func (s surfaceLiveTV) SeekCatchUp(ctx context.Context, v *frontend.User, id string, at time.Duration) (frontend.CatchUpInfo, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID, in.Offset = id, at
		return callLiveTVWorker[frontend.CatchUpInfo](ctx, s.app, "seek", in)
	}
	if !s.Enabled() {
		return frontend.CatchUpInfo{}, core.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.CatchUpInfo{}, err
	}
	return s.app.livetv.SeekCatchUp(s.withApp(ctx), viewer, id, at)
}

func (s surfaceLiveTV) TouchLiveSession(ctx context.Context, v *frontend.User, id string) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, s.app, "touch", in)
		return err
	}
	if !s.Enabled() {
		return core.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	return s.app.livetv.TouchLiveSession(s.withApp(ctx), viewer, id)
}

func (s surfaceLiveTV) CatchUpLiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), nil)
		in.ID = id
		return callLiveTVWorker[frontend.LiveWindow](ctx, s.app, "window", in)
	}
	if !s.Enabled() {
		return frontend.LiveWindow{}, core.ErrNotAvailable
	}
	return (sessionLive{service: s.app.livetv}).LiveWindow(ctx, id)
}

func (s surfaceLiveTV) ServeCatchUpTS(w http.ResponseWriter, r *http.Request, id string, v *frontend.User) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "catch-up", v, liveTVMediaRequest{ID: id, Surface: s.surface}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if !s.Enabled() {
		http.NotFound(w, r)
		return
	}
	viewer, err := s.viewer(r.Context(), v)
	if err != nil {
		http.Error(w, "Playback unavailable", http.StatusForbidden)
		return
	}
	s.app.livetv.ServeCatchUpTS(w, r.WithContext(s.withApp(r.Context())), id, viewer)
}

var _ frontend.LiveCatchUp = surfaceLiveTV{}

func (s surfaceLiveTV) LiveCatchUpMaxDays(ctx context.Context, v *frontend.Viewer) (int, error) {
	if !s.appsOffered() {
		return 0, nil
	}
	_, days := s.app.livetv.AppAvailability(s.withApp(ctx), v)
	return days, nil
}

func (s surfaceLiveTV) LiveTimeshiftMinutes(ctx context.Context, id string) int {
	if s.appsOffered() && s.app.liveTVRemote() {
		window, err := s.CatchUpLiveWindow(ctx, id)
		if err == nil {
			return window.TimeshiftMinutes
		}
		return 0
	}
	if !s.Enabled() {
		return 0
	}
	return s.app.livetv.LiveTimeshiftMinutes(ctx, id)
}

// ServeLiveSessionMedia keeps a start-over handoff on the scoped Vela media route.
func (s surfaceLiveTV) ServeLiveSessionMedia(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, id, tail string) {
	if s.appsOffered() && s.app.liveTVRemote() {
		if err := s.app.relayLiveTVMedia(w, r, "broker", v, liveTVMediaRequest{ID: id, Surface: s.surface, Tail: tail}); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if !s.Enabled() {
		http.NotFound(w, r)
		return
	}
	viewer, err := s.viewer(r.Context(), v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	(sessionLive{service: s.app.livetv}).Serve(w, r.WithContext(s.withApp(r.Context())), viewer, id, tail, "")
}

func (s surfaceLiveTV) catchUpLibrary(ctx context.Context, v *frontend.Viewer) (frontend.CatchUpLibrary, *core.User, error) {
	h, ok := s.host().(frontend.CatchUpLibrary)
	if !ok {
		return nil, nil, nil
	}
	viewer, err := s.viewer(ctx, v)
	return h, viewer, err
}

func (s surfaceLiveTV) CatchUpLibraryVisible(ctx context.Context, v *frontend.Viewer) (bool, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil || h == nil {
		return false, err
	}
	return h.CatchUpLibraryVisible(s.withApp(ctx), viewer)
}

func (s surfaceLiveTV) CatchUpItems(ctx context.Context, v *frontend.Viewer, q frontend.CatchUpQuery) (frontend.CatchUpPage, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil || h == nil {
		return frontend.CatchUpPage{}, err
	}
	page, err := h.CatchUpItems(s.withApp(ctx), viewer, q)
	for j := range page.Items {
		s.catchUpArtwork(viewer, &page.Items[j])
	}
	return page, err
}

func (s surfaceLiveTV) CatchUpItem(ctx context.Context, v *frontend.Viewer, id string) (frontend.CatchUpItem, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil {
		return frontend.CatchUpItem{}, err
	}
	if h == nil {
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	item, err := h.CatchUpItem(s.withApp(ctx), viewer, id)
	if err == nil {
		s.catchUpArtwork(viewer, &item)
	}
	return item, err
}

// catchUpWatchHost is the Live TV host's catch-up watch state. Progress takes
// the server's resume threshold so catch-up follows the same rule as titles.
type catchUpWatchHost interface {
	CatchUpProgress(ctx context.Context, viewer *frontend.Viewer, id string, offset, duration time.Duration, state string, resumeAfter time.Duration) error
	CatchUpSetWatched(ctx context.Context, viewer *frontend.Viewer, id string, watched bool) error
	CatchUpGroupWatch(ctx context.Context, viewer *frontend.Viewer, id string) (frontend.CatchUpWatch, error)
}

func (s surfaceLiveTV) catchUpWatch(ctx context.Context, v *frontend.Viewer) (catchUpWatchHost, *core.User, error) {
	h, ok := s.host().(catchUpWatchHost)
	if !ok {
		return nil, nil, core.ErrNotFound
	}
	viewer, err := s.viewer(ctx, v)
	return h, viewer, err
}

func (s surfaceLiveTV) CatchUpProgress(ctx context.Context, v *frontend.Viewer, id string, offset, duration time.Duration, state string) error {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return err
	}
	var resumeAfter time.Duration
	if s.app.state != nil {
		resumeAfter = s.app.state.ResumeAfter()
	}
	return h.CatchUpProgress(s.withApp(ctx), viewer, id, offset, duration, state, resumeAfter)
}

func (s surfaceLiveTV) CatchUpGroupWatch(ctx context.Context, v *frontend.Viewer, id string) (frontend.CatchUpWatch, error) {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return frontend.CatchUpWatch{}, err
	}
	return h.CatchUpGroupWatch(s.withApp(ctx), viewer, id)
}

func (s surfaceLiveTV) CatchUpSetWatched(ctx context.Context, v *frontend.Viewer, id string, watched bool) error {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return err
	}
	return h.CatchUpSetWatched(s.withApp(ctx), viewer, id, watched)
}

func (s surfaceLiveTV) CatchUpPatchUserData(ctx context.Context, v *frontend.Viewer, id string, patch frontend.CatchUpUserDataPatch) error {
	h, ok := s.host().(frontend.CatchUpUserDataWriter)
	if !ok {
		return core.ErrNotFound
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	return h.CatchUpPatchUserData(s.withApp(ctx), viewer, id, patch)
}

func (s surfaceLiveTV) catchUpArtwork(viewer *core.Viewer, item *frontend.CatchUpItem) {
	p := &item.Programme
	if s.programmeArtwork != nil {
		item.Artwork = s.programmeArtwork(viewer, livetv.Programme{
			ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End,
			Item: livetv.Item{Thumb: p.Item.Thumb, Art: p.Item.Art},
		})
	}
	if poster, ok := s.CatchUpPoster(viewer, p.ChannelID, p.ID); ok {
		item.Artwork = append(item.Artwork, poster)
	}
	p.Item.Thumb, p.Item.Art = "", ""
}

// CatchUpPoster describes the same on-demand portrait for an authorized guide
// airing as for the Catch-up library. Image delivery rechecks archive access.
func (s surfaceLiveTV) CatchUpPoster(viewer *frontend.Viewer, channel, programme string) (frontend.Image, bool) {
	if s.artwork == nil || viewer == nil || channel == "" || programme == "" {
		return frontend.Image{}, false
	}
	return artworkservice.CatchUpPosterImage(viewer, channel, programme), true
}

func (s surfaceLiveTV) CatchUpArtwork(ctx context.Context, v *frontend.Viewer, id, kind string) ([]byte, string, error) {
	if s.artwork == nil {
		return nil, "", core.ErrNotFound
	}
	item, err := s.CatchUpItem(ctx, v, id)
	if err != nil {
		return nil, "", err
	}
	for _, image := range item.Artwork {
		if image.Kind == kind {
			return s.artwork.Read(s.withApp(ctx), frontend.ArtworkRequest{
				Viewer: v, Channel: item.Programme.ChannelID, Programme: item.Programme.ID, CatchUp: kind == frontend.ImagePoster,
			}, image, frontend.ArtworkTransform{})
		}
	}
	return nil, "", core.ErrNotFound
}

func (s surfaceLiveTV) FindCatchUp(ctx context.Context, v *frontend.Viewer, req frontend.CatchUpRequest, caps frontend.ClientCaps, clientSession string) (frontend.CatchUpInfo, bool) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.CatchUp, in.Caps, in.Session = req, liveTVClientCaps(caps), clientSession
		info, err := callLiveTVWorker[frontend.CatchUpInfo](ctx, s.app, "find-catch-up", in)
		return info, err == nil
	}
	h, ok := s.host().(frontend.CatchUpSessionFinder)
	if !ok {
		return frontend.CatchUpInfo{}, false
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.CatchUpInfo{}, false
	}
	return h.FindCatchUp(s.withApp(ctx), viewer, req, liveTVClientCaps(caps), clientSession)
}

func (s surfaceLiveTV) LibraryCatchUpSession(access frontend.SessionAccess, id string) (frontend.CatchUpInfo, bool) {
	if s.appsOffered() && s.app.liveTVRemote() {
		ctx := s.withApp(context.Background())
		in := liveTVWorkFor(ctx, access.Viewer)
		in.ID, in.Access = id, access
		in.Access.Viewer = nil
		info, err := callLiveTVWorker[frontend.CatchUpInfo](ctx, s.app, "read-catch-up", in)
		return info, err == nil
	}
	h, ok := s.host().(frontend.CatchUpSessionReader)
	if !ok {
		return frontend.CatchUpInfo{}, false
	}
	return h.LibraryCatchUpSession(access, id)
}

func (s surfaceLiveTV) ChannelFavorites(ctx context.Context, v *frontend.Viewer) (map[string]bool, error) {
	if !s.appsOffered() {
		return nil, core.ErrNotAvailable
	}
	return s.app.livetv.ChannelFavorites(ctx, v)
}

func (s surfaceLiveTV) SyncChannelFavorites(ctx context.Context, v *frontend.Viewer, channels []string) error {
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	if s.app.favorites == nil {
		return core.ErrNotAvailable
	}
	return s.app.favorites.SyncPlexChannels(s.withApp(ctx), viewer, channels)
}

func (s surfaceLiveTV) LiveHomeShelves(ctx context.Context, v *frontend.Viewer, now time.Time, limit int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	if !s.appsOffered() {
		return nil, core.ErrNotAvailable
	}
	s.NoteClientActivity()
	rows, err := s.app.livetv.HomeLiveRows(s.withApp(core.WithCatalogViewer(ctx, v)), v, now, now.Add(time.Second), limit, kinds...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]frontend.LiveHomeShelf, len(rows))
	for kind, row := range rows {
		shelf := frontend.LiveHomeShelf{Programmes: livetv.ToFrontendProgrammes(row.Programmes), TrendingFallback: row.TrendingFallback}
		for _, c := range row.Channels {
			shelf.Channels = append(shelf.Channels, livetv.ToFrontendChannel(c))
		}
		out[kind] = shelf
	}
	return out, nil
}

func (s surfaceLiveTV) LiveOnNow(ctx context.Context, v *frontend.Viewer, now time.Time, ids []string) ([]frontend.LiveTVChannel, []frontend.LiveTVProgramme, error) {
	if !s.appsOffered() {
		return nil, nil, core.ErrNotAvailable
	}
	cs, ps, err := s.app.livetv.OnNowForIDs(s.withApp(core.WithCatalogViewer(ctx, v)), v, now, now.Add(time.Second), ids)
	if err != nil {
		return nil, nil, err
	}
	channels := make([]frontend.LiveTVChannel, 0, len(cs))
	for _, c := range cs {
		channels = append(channels, livetv.ToFrontendChannel(c))
	}
	return channels, livetv.ToFrontendProgrammes(ps), nil
}

func (s surfaceLiveTV) LiveHomeRevision(ctx context.Context, v *frontend.Viewer) string {
	if !s.appsOffered() {
		return ""
	}
	return s.app.livetv.LiveHomeRevision(s.withApp(ctx), v)
}
