package plex

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/programmekind"
	"github.com/go-chi/chi/v5"
)

const (
	dvrMovie       = 1
	dvrSeries      = 2
	dvrOnce        = 4
	dvrKeepWatched = "1001" // Outside the signed count range.
	dvrKeepSpace   = "1002"
	dvrIDBase      = 1 << 51 // Distinct from rolling tune IDs and exact in JavaScript.
)

const (
	dvrGrabberIdentifier = "tv.plex.grabbers.ether"
	dvrGrabberProtocol   = "livetv"
	maxLiveGUIDHints     = 4096
	maxHintsPerGUID      = 4
)

// liveGUIDHintCache maps recently served plex:// programme and show GUIDs to
// local programme IDs so /media/subscriptions/template avoids scanning six days
// of guide data. Every cached hint is still re-validated through GuideForChannels
// with the caller's viewer policy.
type liveGUIDHintCache struct {
	mu      sync.Mutex
	entries map[string][]string
}

func (c *liveGUIDHintCache) note(p frontend.LiveTVProgramme) {
	if p.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= maxLiveGUIDHints {
		c.entries = make(map[string][]string, 128)
	}
	add := func(guid string) {
		if !strings.HasPrefix(guid, "plex://") {
			return
		}
		ids := c.entries[guid]
		for _, existing := range ids {
			if existing == p.ID {
				return
			}
		}
		if len(ids) >= maxHintsPerGUID {
			ids = append(ids[1:], p.ID)
		} else {
			ids = append(ids, p.ID)
		}
		c.entries[guid] = ids
	}
	add(p.Item.GUID)
	add(p.Item.ShowGUID)
}

func (c *liveGUIDHintCache) get(guid string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := c.entries[guid]
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, len(ids))
	copy(out, ids)
	return out
}

type dvrSubscriptionFields struct {
	Parameters   string          `plex:"parameters,omitempty"`
	SectionID    int             `plex:"targetLibrarySectionID,omitempty"`
	LocationID   int             `plex:"targetSectionLocationID,omitempty"`
	SectionTitle string          `plex:"librarySectionTitle,omitempty"`
	Selected     *bool           `plex:"selected,omitempty"`
	AiringsType  string          `plex:"airingsType,omitempty"`
	Directory    *model.Metadata `plex:"Directory,object"`
	Video        *model.Metadata `plex:"Video,object"`
	Setting      []model.Setting `plex:"Setting,omitempty"`
	Grabs        []dvrGrab       `plex:"MediaGrabOperation,omitempty"`
}

type dvrSubscription struct {
	Key   string `plex:"key,omitempty"`
	Type  int    `plex:"type"`
	Title string `plex:"title"`
	dvrSubscriptionFields
}

type dvrTemplate struct {
	Subscriptions []dvrSubscription `plex:"MediaSubscription"`
}

type dvrGrab struct {
	Key               string         `plex:"key"`
	ID                string         `plex:"id"`
	SubscriptionID    int64          `plex:"mediaSubscriptionID"`
	MediaIndex        int            `plex:"mediaIndex"`
	Status            string         `plex:"status"`
	Rolling           bool           `plex:"rolling"`
	Provider          string         `plex:"provider"`
	GrabberIdentifier string         `plex:"grabberIdentifier"`
	GrabberProtocol   string         `plex:"grabberProtocol"`
	Metadata          model.Metadata `plex:"Metadata,object"`
}

type dvrResponse struct {
	Size          int               `plex:"size"`
	Templates     []dvrTemplate     `plex:"SubscriptionTemplate,omitempty"`
	Subscriptions []dvrSubscription `plex:"MediaSubscription,omitempty"`
	Grabs         []dvrGrab         `plex:"MediaGrabOperation,omitempty"`
	Setting       []model.Setting   `plex:"Setting,omitempty"`
}

func (s *Server) requireDVR(w http.ResponseWriter, r *http.Request) (frontend.LiveDVR, *frontend.Viewer, bool) {
	rec, enabled := s.svc().liveTV.(frontend.LiveDVR)
	u := FromContext(r.Context()).User
	w.Header().Set("Cache-Control", "private, no-store")
	if !enabled {
		writeHTTPError(w, http.StatusForbidden)
		return nil, nil, false
	}
	if err := rec.LiveRecordAccess(r.Context(), u); err != nil {
		s.writeDVRError(w, r, err)
		return nil, nil, false
	}
	return rec, u, true
}

func (s *Server) writeDVRError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, frontend.ErrLiveRecordingOff), errors.Is(err, frontend.ErrLiveRecordingNotAllowed), errors.Is(err, frontend.ErrForbidden):
		writeHTTPError(w, http.StatusForbidden)
	case errors.Is(err, frontend.ErrLiveRecordingElsewhere), errors.Is(err, frontend.ErrLiveRecordingBusy):
		writeHTTPError(w, http.StatusConflict)
	case errors.Is(err, errLiveBadRequest), errors.Is(err, frontend.ErrLiveRecordingInvalid):
		writeHTTPError(w, http.StatusBadRequest)
	default:
		s.writeErr(w, r, err)
	}
}

func dvrSubscriptionKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return strconv.FormatInt(dvrIDBase|int64(binary.BigEndian.Uint64(sum[:8])&(dvrIDBase-1)), 10)
}

func isDVRSubscriptionKey(key string) bool {
	n, err := strconv.ParseInt(key, 10, 64)
	return err == nil && n >= dvrIDBase && n < dvrIDBase*2
}

func isLiveMovie(item frontend.LiveTVItem) bool {
	return programmekind.Classify(item.MediaType, item.Episode, item.Genres) == programmekind.Movie
}

func firstCSV(v string) string {
	v, _, _ = strings.Cut(v, ",")
	return strings.TrimSpace(v)
}

// Resolve the exact local airing when the client submits template hints.
// For direct Plex GUID lookups, check cached programme hints and exact airing
// times before falling back to progressive guide windows. All guide reads
// retain the signed-in viewer's policy.
func (s *Server) dvrAiring(r *http.Request, q url.Values) (frontend.LiveTVProgramme, error) {
	live := s.svc().liveTV
	ctx, u := r.Context(), FromContext(r.Context()).User
	guid := cmp.Or(q.Get("guid"), q.Get("hints[guid]"), q.Get("hints[grandparentGuid]"))
	rawKey := q.Get("key")
	if strings.HasPrefix(rawKey, liveProviderPath+"/metadata/") {
		rawKey = strings.TrimPrefix(rawKey, liveProviderPath+"/metadata/")
	} else {
		rawKey = ""
	}
	id := strings.TrimPrefix(cmp.Or(q.Get("hints[ratingKey]"), q.Get("ratingKey"), rawKey), "ether://livetv/")
	if unescaped, err := url.PathUnescape(id); err == nil {
		id = unescaped
	}
	if id == "" && strings.HasPrefix(guid, "ether://livetv/") {
		id = strings.TrimPrefix(guid, "ether://livetv/")
	}
	id = s.movedProgrammeID(id)
	now := s.now()
	horizon := now.Add(6 * 24 * time.Hour)
	match := func(p frontend.LiveTVProgramme) bool {
		return p.End.After(now) && p.Start.Before(horizon)
	}
	lookupByID := func(candidate string) (frontend.LiveTVProgramme, bool, error) {
		cut := strings.LastIndexByte(candidate, '-')
		if cut <= 0 {
			return frontend.LiveTVProgramme{}, false, nil
		}
		ms, err := strconv.ParseInt(candidate[cut+1:], 10, 64)
		if err != nil {
			return frontend.LiveTVProgramme{}, false, nil
		}
		start := time.UnixMilli(ms)
		if start.Before(now.Add(-12*time.Hour)) || !start.Before(horizon) {
			return frontend.LiveTVProgramme{}, false, nil
		}
		rows, err := live.GuideForChannels(ctx, u, start, start.Add(time.Second), []string{candidate[:cut]})
		if err != nil {
			return frontend.LiveTVProgramme{}, false, err
		}
		for _, p := range rows {
			if p.ID == candidate && match(p) {
				return p, true, nil
			}
		}
		return frontend.LiveTVProgramme{}, false, nil
	}
	if id != "" {
		p, ok, err := lookupByID(id)
		if err != nil {
			return frontend.LiveTVProgramme{}, err
		}
		if ok {
			return p, nil
		}
		return frontend.LiveTVProgramme{}, frontend.ErrNotFound
	}
	if !strings.HasPrefix(guid, "plex://") {
		return frontend.LiveTVProgramme{}, frontend.ErrNotFound
	}
	channel := firstCSV(cmp.Or(q.Get("channelIdentifier"), q.Get("prefs[lineupChannel]"), q.Get("params[airingChannels]")))
	if channel == "-1" {
		channel = ""
	}
	airingTime, _ := strconv.ParseInt(firstCSV(cmp.Or(q.Get("beginsAt"), q.Get("params[airingTimes]"))), 10, 64)
	matchesQuery := func(p frontend.LiveTVProgramme) bool {
		return match(p) && (p.Item.GUID == guid || p.Item.ShowGUID == guid) &&
			(channel == "" || p.ChannelID == channel) &&
			(airingTime == 0 || p.Start.Unix() == airingTime)
	}
	var found frontend.LiveTVProgramme
	for _, hintID := range s.liveGUIDHints.get(guid) {
		if ctx.Err() != nil {
			return frontend.LiveTVProgramme{}, ctx.Err()
		}
		if channel != "" && !strings.HasPrefix(hintID, channel+"-") {
			continue
		}
		p, ok, err := lookupByID(hintID)
		if err != nil {
			return frontend.LiveTVProgramme{}, err
		}
		if ok && matchesQuery(p) && (found.ID == "" || p.Start.Before(found.Start)) {
			found = p
		}
	}
	if found.ID != "" {
		return found, nil
	}
	var channels []string
	if channel != "" {
		channels = []string{channel}
	}
	scan := func(from, until time.Time) (frontend.LiveTVProgramme, error) {
		rows, err := live.GuideForChannels(ctx, u, from, until, channels)
		if err != nil {
			return frontend.LiveTVProgramme{}, err
		}
		var best frontend.LiveTVProgramme
		for _, p := range rows {
			if matchesQuery(p) && (best.ID == "" || p.Start.Before(best.Start)) {
				best = p
			}
		}
		return best, nil
	}
	if airingTime > 0 {
		at := time.Unix(airingTime, 0)
		if !at.Before(now.Add(-12*time.Hour)) && at.Before(horizon) {
			best, err := scan(at, at.Add(time.Second))
			if err != nil {
				return frontend.LiveTVProgramme{}, err
			}
			if best.ID != "" {
				return best, nil
			}
		}
		return frontend.LiveTVProgramme{}, frontend.ErrNotFound
	}
	windows := []time.Duration{6 * time.Hour, 24 * time.Hour}
	from := now
	for _, step := range windows {
		if ctx.Err() != nil {
			return frontend.LiveTVProgramme{}, ctx.Err()
		}
		until := minTime(now.Add(step), horizon)
		if !until.After(from) {
			continue
		}
		best, err := scan(from, until)
		if err != nil {
			return frontend.LiveTVProgramme{}, err
		}
		if best.ID != "" {
			return best, nil
		}
		from = until
	}
	for ; from.Before(horizon); from = from.Add(24 * time.Hour) {
		if ctx.Err() != nil {
			return frontend.LiveTVProgramme{}, ctx.Err()
		}
		until := minTime(from.Add(24*time.Hour), horizon)
		best, err := scan(from, until)
		if err != nil {
			return frontend.LiveTVProgramme{}, err
		}
		if best.ID != "" {
			return best, nil
		}
	}
	return frontend.LiveTVProgramme{}, frontend.ErrNotFound
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func dvrSetting(id, label, kind, value, def, values string, advanced, hidden bool) model.Setting {
	return model.Setting{ID: id, Label: label, Type: kind, Value: value, Default: def, EnumValues: values, Advanced: advanced, Hidden: hidden}
}

func dvrMinutes(d *time.Duration) string {
	if d == nil {
		return "0"
	}
	return strconv.Itoa(int(d.Minutes()))
}

func dvrPaddingSettings(labels dvrLabels, opts frontend.LiveRecordingOptions) []model.Setting {
	return []model.Setting{
		dvrSetting("startOffsetMinutes", labels.before, "int", dvrMinutes(opts.PrePad), "0", "", true, false),
		dvrSetting("endOffsetMinutes", labels.after, "int", dvrMinutes(opts.PostPad), "0", "", true, false),
	}
}

func dvrEnumLabel(s string) string {
	return strings.NewReplacer("|", " ", ":", "%3A").Replace(strings.TrimSpace(s))
}

func dvrFormatTimeLabel(t time.Time) string {
	return strings.ReplaceAll(t.Format("3:04 PM"), ":", "%3A")
}

func dvrChannelLabel(id string, channels map[string]frontend.LiveTVChannel) string {
	if c, ok := channels[id]; ok {
		label := strings.TrimSpace(c.Number + " " + c.Name)
		if label != "" {
			return dvrEnumLabel(label)
		}
	}
	return dvrEnumLabel(id)
}

func dvrSettings(labels dvrLabels, opts frontend.LiveRecordingOptions, kind int, md *model.Metadata, channelsMap map[string]frontend.LiveTVChannel) []model.Setting {
	rows := dvrPaddingSettings(labels, opts)
	oneShot := kind == dvrOnce || kind == dvrMovie
	rows = append(rows, dvrSetting("oneShot", "", "bool", strconv.FormatBool(oneShot), "false", "", false, true),
		dvrSetting("recordPartials", "", "bool", "true", "true", "", false, true),
		dvrSetting("minVideoQuality", "", "int", "0", "0", "", false, true),
		dvrSetting("replaceLowerQuality", "", "bool", "false", "false", "", false, true),
		dvrSetting("comskipEnabled", "", "int", "-1", "-1", "", false, true),
		dvrSetting("comskipMethod", "", "int", "0", "0", "", false, true),
		dvrSetting("autoDeletionItemPolicyWatchedLibrary", "", "int", "0", "0", "", false, true))
	if oneShot {
		return rows
	}
	newOnly, keep, channel, slot := "0", "0", "-1", "-1"
	channels, times := "-1:"+labels.any, "-1:"+labels.any
	if opts.NewOnly != nil && *opts.NewOnly {
		newOnly = "1"
	}
	switch {
	case opts.KeepMode == frontend.LiveRecordingUntilWatched:
		keep = dvrKeepWatched
	case opts.KeepMode == frontend.LiveRecordingUntilSpace:
		keep = dvrKeepSpace
	case opts.KeepLatest != nil:
		keep = strconv.Itoa(*opts.KeepLatest)
	}
	if opts.ChannelID != nil && *opts.ChannelID != "" {
		channel = *opts.ChannelID
		channels += "|" + channel + ":" + dvrChannelLabel(channel, channelsMap)
	}
	slotMinute := -1
	if opts.SlotMinute != nil && *opts.SlotMinute >= 0 {
		slotMinute = *opts.SlotMinute
		slot = strconv.Itoa(slotMinute)
		times += "|" + slot + ":" + dvrFormatTimeLabel(time.Date(2000, 1, 1, slotMinute/60, slotMinute%60, 0, 0, time.Local))
	}
	if md != nil && len(md.Media) > 0 {
		for _, attr := range md.Media[0].Extra {
			switch attr.Name {
			case "channelIdentifier":
				if id, ok := attr.Value.(string); ok && id != "" && id != channel {
					channels += "|" + id + ":" + dvrChannelLabel(id, channelsMap)
				}
			case "beginsAt":
				if at, ok := attr.Value.(int64); ok {
					local := time.Unix(at, 0).In(time.Local)
					if local.Hour()*60+local.Minute() != slotMinute {
						times += "|" + strconv.FormatInt(at, 10) + ":" + dvrFormatTimeLabel(local)
					}
				}
			}
		}
	}
	keepChoices := fmt.Sprintf("0:%s|5:%s|3:%s|1:%s|-3:%s|-7:%s|-30:%s", labels.allEpisodes,
		fmt.Sprintf(labels.latest, 5), fmt.Sprintf(labels.latest, 3), labels.latestOne,
		fmt.Sprintf(labels.pastDays, 3), fmt.Sprintf(labels.pastDays, 7), fmt.Sprintf(labels.pastDays, 30))
	keepChoices += "|" + dvrKeepWatched + ":" + labels.untilWatched + "|" + dvrKeepSpace + ":" + labels.untilSpace
	newOnlyChoices := "0:" + labels.allAirings + "|1:" + labels.newOnly
	return append(rows,
		dvrSetting("onlyNewAirings", labels.newOnly, "int", newOnly, "0", newOnlyChoices, false, false),
		dvrSetting("lineupChannel", labels.channel, "text", channel, "-1", channels, true, false),
		dvrSetting("startTimeslot", labels.airingTime, "int", slot, "-1", times, true, false),
		dvrSetting("autoDeletionItemPolicyUnwatchedLibrary", labels.keep, "int", keep, "0", keepChoices, true, false),
	)
}

func parseDVRSettings(q url.Values) (frontend.LiveRecordingOptions, error) {
	var opts frontend.LiveRecordingOptions
	pref := func(id string) string { return cmp.Or(q.Get("prefs["+id+"]"), q.Get(id)) }
	hasPref := func(id string) bool { return q.Has("prefs["+id+"]") || q.Has(id) }
	for _, p := range []struct {
		id    string
		field **time.Duration
	}{{"startOffsetMinutes", &opts.PrePad}, {"endOffsetMinutes", &opts.PostPad}} {
		if raw := pref(p.id); raw != "" {
			minutes, err := strconv.Atoi(raw)
			if err != nil || minutes < 0 || minutes > 180 {
				return opts, errLiveBadRequest
			}
			d := time.Duration(minutes) * time.Minute
			*p.field = &d
		}
	}
	if raw := cmp.Or(pref("onlyNewAirings"), pref("newnessPolicy")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return opts, errLiveBadRequest
		}
		opts.NewOnly = &b
	}
	switch raw := pref("autoDeletionItemPolicyUnwatchedLibrary"); raw {
	case dvrKeepWatched:
		opts.KeepMode = frontend.LiveRecordingUntilWatched
	case dvrKeepSpace:
		opts.KeepMode = frontend.LiveRecordingUntilSpace
	case "":
	default:
		n, err := strconv.Atoi(raw)
		if err != nil || n < -1000 || n > 1000 {
			return opts, errLiveBadRequest
		}
		opts.KeepLatest = &n
	}
	if hasPref("lineupChannel") {
		raw := strings.TrimSpace(pref("lineupChannel"))
		if raw == "-1" {
			raw = ""
		}
		opts.ChannelID = &raw
	}
	if raw := pref("startTimeslot"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < -1 {
			return opts, errLiveBadRequest
		}
		if n >= 24*60 {
			if n < 1_000_000_000 {
				return opts, errLiveBadRequest
			}
			t := time.Unix(n, 0).In(time.Local)
			n = int64(t.Hour()*60 + t.Minute())
		}
		minute := int(n)
		opts.SlotMinute = &minute
	}
	return opts, nil
}

func (s *Server) dvrChannelMap(ctx context.Context, u *frontend.Viewer) map[string]frontend.LiveTVChannel {
	cs, err := s.svc().liveTV.AllowedChannels(ctx, u)
	if err != nil {
		return nil
	}
	out := make(map[string]frontend.LiveTVChannel, len(cs))
	for _, c := range cs {
		out[c.ID] = c
	}
	return out
}

func dvrSectionTitle(section int, movie bool) string {
	if section <= 0 {
		return ""
	}
	if movie {
		return "Recorded Movies"
	}
	return "Recorded TV"
}

func dvrAiringsType(labels dvrLabels, opts frontend.LiveRecordingOptions) string {
	if opts.NewOnly != nil && *opts.NewOnly {
		return labels.newOnly
	}
	return labels.allAirings
}

func (s *Server) handleDVRTemplate(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	p, err := s.dvrAiring(r, r.URL.Query())
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	opts, err := rec.LiveDVRDefaults(r.Context(), u, nil)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	movie := isLiveMovie(p.Item)
	section, err := rec.LiveDVRLibrary(r.Context(), u, movie, true)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	c, err := s.svc().liveTV.ChannelForViewer(r.Context(), u, p.ChannelID)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	channels := map[string]frontend.LiveTVChannel{c.ID: c}
	md := s.liveProgrammeMetadata(c, p, !p.Start.After(s.now()), s.liveGuideLogo(r, c))
	if movie {
		md.Type = "movie"
	}
	labels := recordingLabels(r)
	secID := int(section)
	secTitle := dvrSectionTitle(secID, movie)
	makeTemplate := func(kind int, title string, selected bool) dvrSubscription {
		params := url.Values{
			"hints[guid]": {md.GUID}, "hints[ratingKey]": {p.ID}, "hints[title]": {md.Title},
			"hints[type]": {"4"}, "params[mediaProviderID]": {"1"},
			"params[airingTimes]": {strconv.FormatInt(p.Start.Unix(), 10)}, "params[airingChannels]": {p.ChannelID},
		}
		libraryType := "2"
		if movie {
			libraryType, params["hints[type]"] = "1", []string{"1"}
		} else if kind == dvrSeries {
			if md.GrandparentGUID != "" {
				params.Set("hints[guid]", md.GrandparentGUID)
			}
			params.Set("hints[type]", "2")
		}
		params.Set("params[libraryType]", libraryType)
		fields := dvrSubscriptionFields{
			SectionID: secID, LocationID: secID, SectionTitle: secTitle, Parameters: params.Encode(), Selected: &selected,
			AiringsType: dvrAiringsType(labels, opts), Setting: dvrSettings(labels, opts, kind, &md, channels),
		}
		if kind == dvrSeries {
			show := model.Metadata{
				RatingKey:     p.ID,
				Key:           md.Key,
				GUID:          cmp.Or(md.GrandparentGUID, md.GUID),
				Type:          "show",
				Title:         cmp.Or(p.Item.ShowTitle, p.Item.Title),
				Thumb:         cmp.Or(md.GrandparentThumb, md.Thumb),
				Art:           cmp.Or(md.GrandparentArt, md.Art),
				ContentRating: md.ContentRating,
			}
			fields.Directory = &show
		} else {
			item := md
			fields.Video = &item
		}
		return dvrSubscription{Type: kind, Title: title, dvrSubscriptionFields: fields}
	}
	if movie {
		rows := []dvrSubscription{makeTemplate(dvrMovie, labels.movie, true)}
		s.write(w, r, &dvrResponse{Size: 1, Templates: []dvrTemplate{{Subscriptions: rows}}})
		return
	}
	rows := []dvrSubscription{
		makeTemplate(dvrOnce, labels.episode, true),
		makeTemplate(dvrSeries, labels.allEpisodes, false),
	}
	s.write(w, r, &dvrResponse{Size: 1, Templates: []dvrTemplate{{Subscriptions: rows}}})
}

func (s *Server) requestDVRSettings(w http.ResponseWriter, r *http.Request) (frontend.LiveRecordingOptions, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writeHTTPError(w, http.StatusBadRequest)
		return frontend.LiveRecordingOptions{}, false
	}
	opts, err := parseDVRSettings(r.Form)
	if err != nil {
		s.writeDVRError(w, r, err)
		return opts, false
	}
	return opts, true
}

func (s *Server) handleDVRCreate(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	opts, ok := s.requestDVRSettings(w, r)
	if !ok {
		return
	}
	kind, _ := strconv.Atoi(r.Form.Get("type"))
	if kind != dvrMovie && kind != dvrSeries && kind != dvrOnce {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	p, err := s.dvrAiring(r, r.Form)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	movie := isLiveMovie(p.Item)
	if (movie && kind == dvrSeries) || (!movie && kind == dvrMovie) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	section, err := rec.LiveDVRLibrary(r.Context(), u, movie, true)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	if id := r.Form.Get("targetLibrarySectionID"); id != "" && id != strconv.FormatInt(int64(section), 10) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	job, rule, created, err := rec.CreateLiveSubscription(r.Context(), u, p.ID, kind == dvrSeries, opts)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	if !created {
		writeHTTPError(w, http.StatusConflict)
		return
	}
	channels := s.dvrChannelMap(r.Context(), u)
	sub := s.dvrSubscriptionFor(r, recordingLabels(r), job, rule, int(section), channels, nil)
	s.write(w, r, &dvrResponse{Size: 1, Subscriptions: []dvrSubscription{sub}})
}

func (s *Server) dvrSubscriptionFor(r *http.Request, labels dvrLabels, job frontend.LiveRecording, rule frontend.LiveRecordingRule, section int, channels map[string]frontend.LiveTVChannel, grabs []dvrGrab) dvrSubscription {
	if rule.ID != "" {
		ratingKey := cmp.Or(rule.ProgrammeID, "rule-"+rule.ID)
		guid := cmp.Or(rule.ShowGUID, "ether://livetv/"+ratingKey)
		title := cmp.Or(rule.Title, "Series")
		md := &model.Metadata{
			RatingKey: ratingKey,
			Key:       liveProviderPath + "/metadata/" + url.PathEscape(ratingKey),
			Title:     title,
			GUID:      guid,
			Type:      "show",
		}
		fields := dvrSubscriptionFields{
			SectionID: section, LocationID: section, SectionTitle: dvrSectionTitle(section, rule.Kind == frontend.LiveRecordingMovie),
			AiringsType: dvrAiringsType(labels, rule.Options), Directory: md,
			Setting: dvrSettings(labels, rule.Options, dvrSeries, md, channels), Grabs: grabs,
		}
		kind := dvrSeries
		switch rule.Kind {
		case frontend.LiveRecordingMovie:
			kind, md.Type = dvrMovie, "movie"
			fields.Directory, fields.Video = nil, md
		case frontend.LiveRecordingKeyword:
			// A keyword can record into both libraries.
			md.Type = "collection"
			fields.SectionID, fields.LocationID, fields.SectionTitle = 0, 0, ""
		}
		return dvrSubscription{Key: dvrSubscriptionKey(rule.ID), Type: kind, Title: title, dvrSubscriptionFields: fields}
	}
	movie := isLiveMovie(job.Programme.Item)
	kind := dvrOnce
	if movie {
		kind = dvrMovie
	}
	md := s.dvrJobMetadata(r, job, channels)
	if movie {
		md.Type = "movie"
	}
	return dvrSubscription{Key: dvrSubscriptionKey(job.ID), Type: kind, Title: job.Title, dvrSubscriptionFields: dvrSubscriptionFields{
		SectionID: section, LocationID: section, SectionTitle: dvrSectionTitle(section, movie),
		AiringsType: labels.allAirings, Video: &md,
		Setting: dvrSettings(labels, job.Options, kind, &md, channels), Grabs: grabs,
	}}
}

func (s *Server) dvrJobMetadata(r *http.Request, job frontend.LiveRecording, channels map[string]frontend.LiveTVChannel) model.Metadata {
	p := job.Programme
	p.ID, p.ChannelID, p.Start, p.End = job.ProgrammeID, job.ChannelID, job.Start, job.End
	p.Item.Title = cmp.Or(p.Item.Title, job.Title)
	c := channels[p.ChannelID]
	if c.ID == "" {
		c = frontend.LiveTVChannel{ID: p.ChannelID}
	}
	logo := ""
	if c.Name != "" {
		logo = s.liveGuideLogo(r, c)
	}
	md := s.liveProgrammeMetadata(c, p, job.Status == "recording", logo)
	if isLiveMovie(p.Item) {
		md.Type = "movie"
	}
	return md
}

func (s *Server) dvrEntries(r *http.Request, rec frontend.LiveDVR, u *frontend.Viewer) ([]frontend.LiveRecording, []frontend.LiveRecordingRule, error) {
	now := s.now()
	return rec.LiveRecordings(r.Context(), u, now.Add(-24*time.Hour), now.Add(6*24*time.Hour))
}

func (s *Server) dvrLibraryID(r *http.Request, rec frontend.LiveDVR, u *frontend.Viewer, movie bool) int {
	// Vela and console rules can exist before the first recorded file. The
	// Record dialog and creation path obtain an actual section before use.
	id, _ := rec.LiveDVRLibrary(r.Context(), u, movie, false)
	return int(id)
}

func (s *Server) dvrList(w http.ResponseWriter, r *http.Request) []dvrSubscription {
	rec, ok := s.svc().liveTV.(frontend.LiveDVR)
	if !ok {
		return nil
	}
	u := FromContext(r.Context()).User
	if err := rec.LiveRecordAccess(r.Context(), u); err != nil {
		return nil
	}
	jobs, rules, err := s.dvrEntries(r, rec, u)
	if err != nil {
		return nil
	}
	w.Header().Set("Cache-Control", "private, no-store")
	channels := s.dvrChannelMap(r.Context(), u)
	tv := s.dvrLibraryID(r, rec, u, false)
	movie := s.dvrLibraryID(r, rec, u, true)
	labels := recordingLabels(r)
	includeGrabs := r.URL.Query().Get("includeGrabs") == "1"
	var grabsByOwner map[string][]dvrGrab
	if includeGrabs {
		grabsByOwner = make(map[string][]dvrGrab, len(jobs))
		for _, job := range jobs {
			if job.Status == "scheduled" || job.Status == "conflict" || job.Status == "recording" {
				ownerID := cmp.Or(job.RuleID, job.ID)
				grabsByOwner[ownerID] = append(grabsByOwner[ownerID], s.dvrGrabFor(r, job, channels))
			}
		}
	}
	rows := make([]dvrSubscription, 0, len(rules)+len(jobs))
	for _, rule := range rules {
		section := tv
		if rule.Kind == frontend.LiveRecordingMovie {
			section = movie
		}
		rows = append(rows, s.dvrSubscriptionFor(r, labels, frontend.LiveRecording{}, rule, section, channels, grabsByOwner[rule.ID]))
	}
	for _, job := range jobs {
		if job.RuleID == "" {
			section := tv
			if isLiveMovie(job.Programme.Item) {
				section = movie
			}
			rows = append(rows, s.dvrSubscriptionFor(r, labels, job, frontend.LiveRecordingRule{}, section, channels, grabsByOwner[job.ID]))
		}
	}
	return rows
}

func (s *Server) handleDVRSubscription(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	key := chi.URLParam(r, "subscription")
	jobs, rules, err := s.dvrEntries(r, rec, u)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	var job frontend.LiveRecording
	var rule frontend.LiveRecordingRule
	for _, candidate := range rules {
		if dvrSubscriptionKey(candidate.ID) == key {
			rule = candidate
			break
		}
	}
	if rule.ID == "" {
		for _, candidate := range jobs {
			if candidate.RuleID == "" && dvrSubscriptionKey(candidate.ID) == key {
				job = candidate
				break
			}
		}
	}
	if job.ID == "" && rule.ID == "" {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if rule.ID != "" {
			err = rec.DeleteLiveRecordingRule(r.Context(), u, rule.ID)
		} else {
			err = rec.CancelLiveRecording(r.Context(), u, job.ID)
		}
	case http.MethodPut:
		opts, ok := s.requestDVRSettings(w, r)
		if !ok {
			return
		}
		err = rec.UpdateLiveSubscription(r.Context(), u, cmp.Or(rule.ID, job.ID), rule.ID != "", opts)
		if err == nil {
			// Read the persisted settings for the response.
			get := r.Clone(r.Context())
			get.Method = http.MethodGet
			s.handleDVRSubscription(w, get)
			return
		}
	default:
		channels := s.dvrChannelMap(r.Context(), u)
		var grabs []dvrGrab
		if r.URL.Query().Get("includeGrabs") == "1" {
			target := cmp.Or(rule.ID, job.ID)
			for _, candidate := range jobs {
				if cmp.Or(candidate.RuleID, candidate.ID) == target &&
					(candidate.Status == "scheduled" || candidate.Status == "conflict" || candidate.Status == "recording") {
					grabs = append(grabs, s.dvrGrabFor(r, candidate, channels))
				}
			}
		}
		section := s.dvrLibraryID(r, rec, u, rule.Kind == frontend.LiveRecordingMovie || rule.ID == "" && isLiveMovie(job.Programme.Item))
		sub := s.dvrSubscriptionFor(r, recordingLabels(r), job, rule, section, channels, grabs)
		s.write(w, r, &dvrResponse{Size: 1, Subscriptions: []dvrSubscription{sub}})
		return
	}
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	s.writeEmpty(w, r)
}

func dvrGrabStatus(status string) string {
	switch status {
	case "recording":
		return "inprogress"
	case "completed", "partial":
		return "complete"
	case "failed":
		return "error"
	default:
		return status
	}
}

func (s *Server) dvrGrabFor(r *http.Request, job frontend.LiveRecording, channels map[string]frontend.LiveTVChannel) dvrGrab {
	sub, _ := strconv.ParseInt(dvrSubscriptionKey(cmp.Or(job.RuleID, job.ID)), 10, 64)
	id := "dvr-" + job.ID
	return dvrGrab{
		Key:               "/media/grabbers/operations/" + id,
		ID:                id,
		SubscriptionID:    sub,
		MediaIndex:        0,
		Status:            dvrGrabStatus(job.Status),
		Rolling:           false,
		Provider:          frontend.LiveTVProvider,
		GrabberIdentifier: dvrGrabberIdentifier,
		GrabberProtocol:   dvrGrabberProtocol,
		Metadata:          s.dvrJobMetadata(r, job, channels),
	}
}

func (s *Server) handleDVRScheduled(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	jobs, _, err := s.dvrEntries(r, rec, u)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	channels := s.dvrChannelMap(r.Context(), u)
	grabs := make([]dvrGrab, 0, len(jobs))
	for _, job := range jobs {
		if job.Status == "scheduled" || job.Status == "conflict" || job.Status == "recording" {
			grabs = append(grabs, s.dvrGrabFor(r, job, channels))
		}
	}
	s.write(w, r, &dvrResponse{Size: len(grabs), Grabs: grabs})
}

func (s *Server) handleDVROperation(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	id := strings.TrimPrefix(chi.URLParam(r, "operation"), "dvr-")
	if r.Method == http.MethodDelete {
		if err := rec.CancelLiveRecording(r.Context(), u, id); err != nil {
			s.writeDVRError(w, r, err)
			return
		}
		s.writeEmpty(w, r)
		return
	}
	jobs, _, err := s.dvrEntries(r, rec, u)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	channels := s.dvrChannelMap(r.Context(), u)
	for _, job := range jobs {
		if job.ID == id {
			s.write(w, r, &dvrResponse{Size: 1, Grabs: []dvrGrab{s.dvrGrabFor(r, job, channels)}})
			return
		}
	}
	writeHTTPError(w, http.StatusNotFound)
}

func (s *Server) handleDVRProcess(w http.ResponseWriter, r *http.Request) {
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	if err := rec.ReplanLiveSubscriptions(r.Context(), u); err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	s.writeEmpty(w, r)
}

func (s *Server) handleDVRPrefs(w http.ResponseWriter, r *http.Request) {
	if chi.URLParam(r, "dvr") != "1" {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	rec, u, ok := s.requireDVR(w, r)
	if !ok {
		return
	}
	var change *frontend.LiveRecordingOptions
	if r.Method == http.MethodPut {
		opts, ok := s.requestDVRSettings(w, r)
		if !ok {
			return
		}
		change = &opts
	}
	opts, err := rec.LiveDVRDefaults(r.Context(), u, change)
	if err != nil {
		s.writeDVRError(w, r, err)
		return
	}
	if change != nil {
		// PMS returns the updated DVR resource after a preference write.
		s.handleLiveDVRs(w, r)
		return
	}
	settings := dvrPaddingSettings(recordingLabels(r), opts)
	s.write(w, r, &dvrResponse{Size: len(settings), Setting: settings})
}
