package plex

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Plex metadata type numbers.
const (
	typeNumMovie   = 1
	typeNumShow    = 2
	typeNumSeason  = 3
	typeNumEpisode = 4
)

func typeNumber(t frontend.MediaType) int {
	switch t {
	case frontend.TypeMovie:
		return typeNumMovie
	case frontend.TypeShow:
		return typeNumShow
	case frontend.TypeSeason:
		return typeNumSeason
	case frontend.TypeEpisode:
		return typeNumEpisode
	case frontend.MediaType(plexBaseArtist):
		return typeNumArtist
	case frontend.MediaType(plexBaseAlbum):
		return typeNumAlbum
	case frontend.MediaType(plexBaseTrack):
		return typeNumTrack
	case plexTypeClip:
		return typeNumClip
	case frontend.MediaType(plexBasePhoto):
		return typeNumPhoto
	}
	return 0
}

func typeFromParam(s string) frontend.MediaType {
	switch strings.ToLower(s) {
	case "1", "movie", "movies":
		return frontend.TypeMovie
	case "2", "show", "shows", "tv":
		return frontend.TypeShow
	case "3", "season", "seasons":
		return frontend.TypeSeason
	case "4", "episode", "episodes":
		return frontend.TypeEpisode
	case "8", "artist", "artists":
		return frontend.MediaType(plexBaseArtist)
	case "9", "album", "albums":
		return frontend.MediaType(plexBaseAlbum)
	case "10", "track", "tracks":
		return frontend.MediaType(plexBaseTrack)
	case "13", "photo", "photos":
		return frontend.MediaType(plexBasePhoto)
	case "18", "collection":
		return "collection"
	}
	return ""
}

const viewModeList = 65592

// defaultUnpagedLimit bounds list responses for clients that don't page.
const defaultUnpagedLimit = 500

// plexOnDeckLimit bounds On Deck (Continue Watching) at PMS's OnDeckLimit
// default: "Maximum number of Continue Watching items which will appear."
// /:/prefs reports it.
const plexOnDeckLimit = 40

// Retain the PMS recency window for movies. Unfinished series are bounded
// by the deck size instead of their last viewing date.
const plexOnDeckWindow = 16 * 7 * 24 * time.Hour

// onDeckSince is the start of the On Deck window.
func (s *Server) onDeckSince() time.Time { return s.now().Add(-plexOnDeckWindow) }

// Series remain resumable regardless of when the last episode was watched.
// Keep the recency window for movies; the deck still bounds series by count.
func inOnDeckWindow(t *frontend.Title, st frontend.WatchStatus, since time.Time) bool {
	if t.Type == frontend.TypeEpisode || st.LastViewedAt.Unix() <= 0 || !st.LastViewedAt.Before(since) {
		return true // an undated view is not known to be old (the deck query's latest<=0)
	}
	return false
}

// onDeckWindowed keeps the rows inside the On Deck window, in order.
func (s *Server) onDeckWindowed(items []frontend.Title, state map[frontend.RatingKey]frontend.WatchStatus) []frontend.Title {
	since := s.onDeckSince()
	out := items[:0]
	for i := range items {
		if inOnDeckWindow(&items[i], state[items[i].Key], since) {
			out = append(out, items[i])
		}
	}
	return out
}

// sectionPrefs is /library/sections/{id}/prefs: the library settings the
// apps read (visibility, collection mode, episode sorting and ordering,
// season display), with the values Ether actually behaves by. PMS types
// default/value as strings in this endpoint's JSON, unlike /:/prefs.
// Prefs writes are not supported (Ether's libraries are generated). Library
// titles themselves are configured in Ether's admin UI, not via this endpoint.
func (s *Server) sectionPrefs(sec Section) []model.Setting {
	set := func(id, label, summary, typ, def, val, enum string) model.Setting {
		return model.Setting{ID: id, Label: label, Summary: summary, Type: typ, Default: def, Value: val, EnumValues: enum}
	}
	visibility := set("hidden", "Visibility", "Restrict where content from this library should appear.", "int", "0", "0",
		"0:Include in home screen and global search|1:Exclude from home screen|2:Exclude from home screen and global search")
	collections := set("collectionMode", "Collections", "How to display collections on the Library tab.", "int", "2", "2",
		"0:Hide collections but show their items|1:Hide items which are in collections|2:Show collections and their items")
	original := set("originalTitles", "Use original titles", "Use the original titles for all items regardless of the library language.", "bool", "false", "false", "")
	if sec.Type == frontend.TypeShow {
		return []model.Setting{
			visibility,
			set("episodeSort", "Episode sorting", "How to sort the episodes for shows.", "text", "-1", "-1", "0:Oldest first|1:Newest first"),
			set("showOrdering", "Episode ordering", "Determines the ordering of episodes.", "text", "tmdbAiring", "tmdbAiring", "tmdbAiring:The Movie Database"),
			set("useSeasonTitles", "Use season titles", "Use season titles when available.", "bool", "false", "false", ""),
			original,
			set("enableBIFGeneration", "Enable video preview thumbnails", "Generate video preview thumbnails for items in this library when enabled in server settings.", "bool", "true", "false", ""),
			collections,
			set("flattenSeasons", "Seasons", "Choose whether to show or hide seasons.", "int", "0", "0", "0:Show|2:Hide for single-season series|1:Hide"),
			set("enableIntroMarkerGeneration", "Enable intro detection", "Detect intros and allow intro skipping for items in this library when enabled in server settings.", "bool", "true", "false", ""),
			set("enableCreditsMarkerGeneration", "Enable credits detection", "Detect credits and allow credits skipping for items in this library when enabled in server settings.", "bool", "true", "false", ""),
		}
	}
	cinemaTrailers := "false"
	if s.extrasEnabled() {
		cinemaTrailers = "true"
	}
	settings := []model.Setting{
		visibility,
		set("enableCinemaTrailers", "Enable Cinema Trailers", "Allow Cinema Trailers to play before items in this library.", "bool", "true", cinemaTrailers, ""),
		original,
		set("enableBIFGeneration", "Enable video preview thumbnails", "Generate video preview thumbnails for items in this library when enabled in server settings.", "bool", "true", "false", ""),
		collections,
		set("enableCreditsMarkerGeneration", "Enable credits detection", "Detect credits and allow credits skipping for items in this library when enabled in server settings.", "bool", "true", "false", ""),
	}
	if sec.SpokenAudio {
		// Plex music clients inspect this server preference before resuming.
		progress := set("storeTrackOffset", "", "", "bool", "true", "true", "")
		progress.Hidden = true
		settings = append(settings, progress)
	}
	return settings
}

func sectionTypeTitle(sec Section) (typeTitle, all string) {
	switch string(sec.Type) {
	case plexBaseShow:
		return "TV Shows", "All Shows"
	case plexBaseArtist:
		return "Artists", "All Artists"
	case plexBasePhoto:
		return "Photos", "All Photos"
	default:
		return "Movies", "All Movies"
	}
}

func (s *Server) sectionContainer(sec Section) *model.MediaContainer {
	mc := libraryContainer()
	mc.LibrarySectionID = model.Ptr(sec.ID)
	mc.LibrarySectionTitle = sec.Title
	mc.LibrarySectionUUID = sec.UUID
	mc.Title1 = sec.Title
	mc.ViewMode = viewModeList
	return mc
}

// sectionParam resolves {section} and checks the user's access.
func (s *Server) sectionParam(w http.ResponseWriter, r *http.Request) (Section, bool) {
	ctx := r.Context()
	perftrace.CataloguePhase(ctx, "section")
	id, err := strconv.Atoi(chi.URLParam(r, "section"))
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return Section{}, false
	}
	if id == catchUpSectionID {
		if sec, ok := s.catchUpSection(r); ok {
			return sec, true
		}
		writeHTTPError(w, 404)
		return Section{}, false
	}
	pr := FromContext(ctx)
	sec, ok := s.sectionByIDCtx(ctx, id)
	if !ok || sec.hiddenFrom(pr) || !frontend.SectionAllowed(pr.User, id) {
		writeHTTPError(w, http.StatusNotFound)
		return Section{}, false
	}
	return sec, true
}

func (s *Server) handleLibraryRoot(w http.ResponseWriter, r *http.Request) {
	mc := &model.MediaContainer{AllowSync: model.Ptr(s.downloadsAllowed(FromContext(r.Context()).User)), Identifier: model.LibraryIdentifier, MediaTagPrefix: model.MediaTagPrefix, MediaTagVersion: model.MediaTagVersion, Title1: "Plex Library"}
	for _, d := range []struct{ key, title string }{{"sections", "Library Sections"}, {"recentlyAdded", "Recently Added Content"}, {"onDeck", "On Deck Content"}} {
		mc.Directory = append(mc.Directory, model.Directory{Key: d.key, Title: d.title})
	}
	mc.Size = len(mc.Directory)
	s.write(w, r, mc)
}

func (s *Server) handleSections(w http.ResponseWriter, r *http.Request) {
	u := FromContext(r.Context()).User
	mc := &model.MediaContainer{AllowSync: model.Ptr(s.downloadsAllowed(u)), Title1: "Plex Library"}
	now := s.now().Unix()
	cfg := s.cfg()
	allowSync := s.downloadsAllowedByOperator() && (*mc.AllowSync || u != nil && u.IsOwner && (cfg.Plex.Claimed || cfg.Plex.Token != ""))
	for _, sec := range s.viewerSections(r) {
		agent, scanner := agentFor(sec.Type)
		location := "/ether/" + strings.ToLower(strings.ReplaceAll(sec.Title, " ", "-"))
		if sec.ID == catchUpSectionID {
			location = "/ether/catch-up"
		}
		mc.Directory = append(mc.Directory, model.Directory{
			AllowSync:        model.Ptr(allowSync),
			Filters:          model.Ptr(sec.ID != catchUpSectionID),
			Refreshing:       model.Ptr(false),
			Key:              strconv.Itoa(sec.ID),
			Type:             string(sec.Type),
			Title:            sec.Title,
			Agent:            agent,
			Scanner:          scanner,
			Language:         sec.Language,
			UUID:             sec.UUID,
			UpdatedAt:        now,
			CreatedAt:        now,
			ScannedAt:        now,
			Content:          model.Ptr(true),
			IsDirectory:      model.Ptr(true),
			ContentChangedAt: now,
			Hidden:           model.Ptr(0),
			Location:         []model.Location{{ID: sec.ID, Path: location}},
		})
		if sec.SpokenAudio {
			mc.Directory[len(mc.Directory)-1].Extra = []model.Attr{model.A("storeTrackOffset", true)}
		}
	}
	mc.Size = len(mc.Directory)
	s.write(w, r, mc)
}

// handleSection is /library/sections/{id}: the section's listing directory
// (and its Meta when includeDetails/includeMeta is set).
func (s *Server) handleSection(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.sectionParam(w, r)
	if !ok {
		return
	}
	typeTitle, allTitle := sectionTypeTitle(sec)
	tn := strconv.Itoa(typeNumber(sec.Type))
	mc := libraryContainer()
	mc.LibrarySectionID = model.Ptr(sec.ID)
	mc.Title1 = sec.Title
	mc.ViewMode = viewModeList
	mc.Content = "secondary"
	mc.ViewGroup = "secondary"
	sub := []struct {
		key, title string
		secondary  bool
	}{
		{"all", allTitle, false},
		{"unwatched", "Unwatched", false},
		{"newest", "Recently Released", false},
		{"recentlyAdded", "Recently Added", false},
		{"recentlyViewed", "Recently Viewed", false},
		{"onDeck", "Continue Watching", false},
	}
	if slices.Contains(sec.ListLevels, "folder") {
		sub = append(sub, struct {
			key, title string
			secondary  bool
		}{"folder", "By Folder", false})
	}
	sub = append(sub, []struct {
		key, title string
		secondary  bool
	}{
		{"collection", "By Collection", true},
		{"genre", "By Genre", true},
		{"year", "By Year", true},
		{"decade", "By Decade", true},
		{"country", "By Country", true},
		{"contentRating", "By Content Rating", true},
		{"firstCharacter", "By First Letter", true},
	}...)
	if sec.TabKinds != nil {
		for _, pivot := range sectionPivots(sec) {
			switch pivot.ID {
			case "recommended":
				mc.Directory = append(mc.Directory, model.Directory{Key: pivot.Key, Title: pivot.Title})
			case "library":
				mc.Directory = append(mc.Directory, model.Directory{Key: "all", Title: allTitle})
			case "collections":
				mc.Directory = append(mc.Directory, model.Directory{Key: "collection", Title: pivot.Title, Secondary: model.Ptr(true)})
			}
		}
	}
	for _, d := range sub {
		if sec.TabKinds != nil && (d.key == "all" || d.key == "collection") {
			continue
		}
		dir := model.Directory{Key: d.key, Title: d.title}
		if d.secondary {
			dir.Secondary = model.Ptr(true)
		}
		mc.Directory = append(mc.Directory, dir)
	}
	mc.Directory = append(mc.Directory, model.Directory{Key: "search?type=" + tn, Prompt: "Search " + typeTitle, Search: model.Ptr(true), Title: "Search..."})
	mc.Size = len(mc.Directory)
	if sec.ID == catchUpSectionID {
		mc.Directory = []model.Directory{{Key: "all", Title: sec.Title}}
		mc.Size = len(mc.Directory)
	}
	q := r.URL.Query()
	switch {
	case q.Get("includeDetails") == "1":
		// Section details carry the filter schema at the root, as PMS does:
		// Plex Web's library details (Advanced Filters) read Type and
		// FieldType there and spin forever on a nested Meta (#273).
		meta := s.meta(sec, sec.Type, "")
		mc.Type, mc.FieldType = meta.Type, meta.FieldType
	case q.Get("includeMeta") == "1":
		mc.Meta = s.meta(sec, sec.Type, "")
	}
	s.write(w, r, mc)
}

// ---------------------------------------------------------------------------
// Meta: types, filters, sorts, fields

type sortDef struct {
	key, title, defDir string
}

var sortDefs = []sortDef{
	{"titleSort", "Title", "asc"},
	{"originallyAvailableAt", "Release Date", "desc"},
	{"rating", "Critic Rating", "desc"},
	{"audienceRating", "Audience Rating", "desc"},
	{"addedAt", "Date Added", "desc"},
	{"popularity", "Popularity", "desc"},
}

type filterDef struct {
	filter, filterType, title string
}

var filterDefs = []filterDef{
	{"genre", "string", "Genre"},
	{"year", "integer", "Year"},
	{"decade", "integer", "Decade"},
	{"contentRating", "string", "Content Rating"},
	{"collection", "string", "Collection"},
	{"country", "string", "Country"},
	{"studio", "string", "Studio"},
	{"unwatched", "boolean", "Unwatched"},
}

func metaTypeTitle(sec Section, t frontend.MediaType) string {
	if t == sec.Type {
		title, _ := sectionTypeTitle(sec)
		return title
	}
	switch string(t) {
	case plexBaseArtist:
		return "Artists"
	case plexBaseAlbum:
		return "Albums"
	case plexBaseTrack:
		return "Tracks"
	case plexBaseShow:
		return "TV Shows"
	case string(frontend.TypeSeason):
		return "Seasons"
	case string(frontend.TypeEpisode):
		return "Episodes"
	case plexBasePhoto:
		return "Photos"
	case string(frontend.TypeMovie):
		return "Movies"
	default:
		title, _ := sectionTypeTitle(sec)
		return title
	}
}

func metaTypesForSection(sec Section, active frontend.MediaType) []frontend.MediaType {
	if sec.Type == frontend.MediaType(plexBaseArtist) && !sec.SpokenAudio {
		return []frontend.MediaType{
			frontend.MediaType(plexBaseArtist),
			frontend.MediaType(plexBaseAlbum),
			frontend.MediaType(plexBaseTrack),
		}
	}
	return []frontend.MediaType{active}
}

func (s *Server) metaType(sec Section, t frontend.MediaType, activeSort string) model.MetaType {
	return s.metaTypeActive(sec, t, true, activeSort)
}

func (s *Server) metaTypeActive(sec Section, t frontend.MediaType, active bool, activeSort string) model.MetaType {
	id := strconv.Itoa(sec.ID)
	tn := strconv.Itoa(typeNumber(t))
	musicSection := sec.Type == frontend.MediaType(plexBaseArtist) && !sec.SpokenAudio
	mt := model.MetaType{Key: "/library/sections/" + id + "/all?type=" + tn, Type: string(t), Title: metaTypeTitle(sec, t), Active: active}
	sorts, filters := sortDefs, filterDefs
	var catchUpLabels frontend.CatchUpPresentation
	if sec.ID == catchUpSectionID {
		catchUpLabels = frontend.CatchUpPresentationFor(sec.Language)
		// The Catch-up section is built from the guide: it can be ordered by
		// title or by when a programme aired, and has no facets to filter on.
		sorts, filters = catchUpSortDefs, nil
	}
	for _, f := range filters {
		key := "/library/sections/" + id + "/" + f.filter
		if musicSection {
			key += "?type=" + tn
		}
		mt.Filter = append(mt.Filter, model.Filter{Filter: f.filter, FilterType: f.filterType, Key: key, Title: f.title, Type: "filter"})
	}
	activeKey, activeDir := parseSortParam(activeSort)
	for i, sd := range sorts {
		so := model.Sort{DefaultDirection: sd.defDir, DescKey: sd.key + ":desc", Key: sd.key, Title: sd.title}
		if sec.ID == catchUpSectionID {
			so.Title = catchUpLabels.DateAired
			if sd.key == "titleSort" {
				so.Title = catchUpLabels.Title
			}
		} else if sd.key == "titleSort" {
			so.FirstCharacterKey = "/library/sections/" + id + "/firstCharacter"
			if musicSection {
				so.FirstCharacterKey += "?type=" + tn
			}
		}
		if i == 0 {
			so.Default = sd.defDir
		}
		if active && ((activeKey == "" && i == 0) || activeKey == sd.key) {
			so.Active = model.Ptr(true)
			dir := activeDir
			if dir == "" {
				dir = sd.defDir
			}
			so.ActiveDirection = dir
		}
		mt.Sort = append(mt.Sort, so)
	}
	mt.Field = []model.Field{
		{Key: "title", Title: "Title", Type: "string"},
		{Key: "studio", Title: "Studio", Type: "string"},
		{Key: "contentRating", Title: "Content Rating", Type: "tag"},
		{Key: "year", Title: "Year", Type: "integer", SubType: "year"},
		{Key: "decade", Title: "Decade", Type: "integer", SubType: "decade"},
		{Key: "originallyAvailableAt", Title: "Release Date", Type: "date"},
		{Key: "duration", Title: "Duration", Type: "integer", SubType: "duration"},
		{Key: "genre", Title: "Genre", Type: "tag"},
		{Key: "collection", Title: "Collection", Type: "tag"},
		{Key: "director", Title: "Director", Type: "tag"},
		{Key: "writer", Title: "Writer", Type: "tag"},
		{Key: "actor", Title: "Actor", Type: "tag"},
		{Key: "country", Title: "Country", Type: "tag"},
		{Key: "audienceRating", Title: "Audience Rating", Type: "integer", SubType: "rating"},
		{Key: "unwatched", Title: "Unwatched", Type: "boolean"},
		{Key: "inProgress", Title: "In Progress", Type: "boolean"},
	}
	if sec.ID == catchUpSectionID {
		mt.Field = nil
	}
	return mt
}

func (s *Server) meta(sec Section, t frontend.MediaType, activeSort string) *model.Meta {
	if t == "" {
		t = sec.Type
	}
	if sec.ID == catchUpSectionID {
		return &model.Meta{Type: []model.MetaType{s.metaTypeActive(sec, t, true, activeSort)}}
	}
	list := metaTypesForSection(sec, t)
	types := make([]model.MetaType, 0, len(list))
	anyActive := false
	for _, mt := range list {
		isActive := mt == t
		if isActive {
			anyActive = true
		}
		types = append(types, s.metaTypeActive(sec, mt, isActive, activeSort))
	}
	if !anyActive && len(types) > 0 {
		types[0] = s.metaTypeActive(sec, list[0], true, activeSort)
	}
	return &model.Meta{
		Type: types,
		FieldType: []model.FieldType{
			{Type: "tag", Operator: []model.Operator{{Key: "=", Title: "is"}, {Key: "!=", Title: "is not"}}},
			{Type: "integer", Operator: []model.Operator{{Key: "=", Title: "is"}, {Key: "!=", Title: "is not"}, {Key: ">>=", Title: "is greater than"}, {Key: "<<=", Title: "is less than"}}},
			{Type: "string", Operator: []model.Operator{{Key: "=", Title: "contains"}, {Key: "!=", Title: "does not contain"}, {Key: "==", Title: "is"}, {Key: "!==", Title: "is not"}, {Key: "<=", Title: "begins with"}, {Key: ">=", Title: "ends with"}}},
			{Type: "boolean", Operator: []model.Operator{{Key: "=", Title: "is true"}, {Key: "!=", Title: "is false"}}},
			{Type: "date", Operator: []model.Operator{{Key: "<<=", Title: "is before"}, {Key: ">>=", Title: "is after"}}},
		},
	}
}

func parseSortTerm(term string) (key, dir string) {
	key, opts, _ := strings.Cut(strings.TrimSpace(term), ":")
	key = stripFieldTypePrefix(key)
	for _, o := range strings.Split(opts, ":") {
		if o == "desc" || o == "asc" {
			dir = o
		}
	}
	return key, dir
}

func parseSortParam(s string) (key, dir string) {
	first, _, _ := strings.Cut(s, ",")
	return parseSortTerm(first)
}

// ---------------------------------------------------------------------------
// Browse

type browseRequest struct {
	q                frontend.BrowseQuery
	unwatched        *bool // true = unwatched (ViewCount == 0), false = watched (ViewCount > 0)
	inProgress       *bool // true = in progress (ViewOffset > 0), false = not in progress (ViewOffset == 0)
	sortLastViewed   bool
	lastViewedDesc   bool
	invalidSort      bool
	invalidFilter    bool
	policyErr        error
	policyDeclared   bool
	lastViewedAfter  int64
	lastViewedBefore int64
	limit            int  // "limit" param; 0 = none
	windowOnly       bool // caller renders a shelf preview and ignores the total
	// none: the viewer's plex.tv share and the request's own filter admit
	// no rating in common, so the listing is empty.
	none bool
}

func stripFieldTypePrefix(key string) string {
	if key == "title.query" {
		return key
	}
	if prefix, rest, ok := strings.Cut(key, "."); ok && rest != "" && typeFromParam(prefix) != "" {
		return rest
	}
	return key
}

// parseFilterKeyOp extracts the field name, comparison operator ("=", "!=",
// "==", "!==", "<=", ">=", "<<", ">>", "<", ">"), and value from a URL query
// entry. Plex media queries encode the operator before the "=" key-value
// delimiter (e.g. "genre!=Drama" parses as key "genre!", value "Drama";
// "title==Foo" parses as key "title", value "=Foo"; "title!==Foo" parses as
// key "title!", value "=Foo").
func parseFilterKeyOp(rawKey, rawVal string) (key, op, val string) {
	key, op, val = decodeFilterKeyOp(rawKey, rawVal)
	return stripFieldTypePrefix(key), op, val
}

func decodeFilterKeyOp(rawKey, rawVal string) (key, op, val string) {
	if rawVal == "" {
		for _, sep := range []string{"!==", "==", ">>=", "<<=", ">=", "<=", "!=", ">>", "<<", ">", "<"} {
			if k, v, ok := strings.Cut(rawKey, sep); ok && k != "" && v != "" {
				switch sep {
				case ">>=":
					sep = ">>"
				case "<<=":
					sep = "<<"
				}
				return k, sep, v
			}
		}
	}
	key, op, val = rawKey, "=", rawVal
	switch {
	case strings.HasSuffix(rawKey, "!=="):
		key, op = strings.TrimSuffix(rawKey, "!=="), "!=="
	case strings.HasSuffix(rawKey, "=="):
		key, op = strings.TrimSuffix(rawKey, "=="), "=="
	case strings.HasSuffix(rawKey, ">>="):
		key, op = strings.TrimSuffix(rawKey, ">>="), ">>"
	case strings.HasSuffix(rawKey, "<<="):
		key, op = strings.TrimSuffix(rawKey, "<<="), "<<"
	case strings.HasSuffix(rawKey, ">="):
		key, op = strings.TrimSuffix(rawKey, ">="), ">="
	case strings.HasSuffix(rawKey, "<="):
		key, op = strings.TrimSuffix(rawKey, "<="), "<="
	case strings.HasSuffix(rawKey, "!="):
		key, op = strings.TrimSuffix(rawKey, "!="), "!=="
	case strings.HasSuffix(rawKey, ">>"):
		key, op = strings.TrimSuffix(rawKey, ">>"), ">>"
	case strings.HasSuffix(rawKey, "<<"):
		key, op = strings.TrimSuffix(rawKey, "<<"), "<<"
	case strings.HasSuffix(rawKey, ">"):
		key, op = strings.TrimSuffix(rawKey, ">"), ">="
	case strings.HasSuffix(rawKey, "<"):
		key, op = strings.TrimSuffix(rawKey, "<"), "<="
	case strings.HasSuffix(rawKey, "!"):
		key = strings.TrimSuffix(rawKey, "!")
		if strings.HasPrefix(rawVal, "=") {
			op, val = "!==", rawVal[1:]
		} else {
			op = "!="
		}
	case strings.HasSuffix(rawKey, "="):
		key, op = strings.TrimSuffix(rawKey, "="), "=="
	default:
		if strings.HasPrefix(rawVal, "=") {
			op, val = "==", rawVal[1:]
		} else {
			for _, pfx := range []string{">>=", "<<=", ">=", "<=", ">>", "<<", ">", "<"} {
				if strings.HasPrefix(rawVal, pfx) {
					op, val = pfx, strings.TrimPrefix(rawVal, pfx)
					switch op {
					case ">>=":
						op = ">>"
					case "<<=":
						op = "<<"
					}
					break
				}
			}
		}
	}
	return key, op, val
}

func parseBoolFilter(op, val string) (bool, bool) {
	return (op == "=" && val == "1") || (op == "!=" && val == "0"), true
}

func parseDateFilter(op, raw string, now time.Time) (frontend.DateFilter, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return frontend.DateFilter{}, false
	}
	if strings.HasPrefix(v, "-") {
		rel := v[1:]
		for _, unit := range []string{"mon", "s", "m", "h", "d", "w", "y"} {
			if strings.HasSuffix(rel, unit) {
				n, err := strconv.Atoi(strings.TrimSuffix(rel, unit))
				if err != nil || n < 0 {
					return frontend.DateFilter{}, false
				}
				var ts int64
				switch unit {
				case "s":
					ts = now.Add(-time.Duration(n) * time.Second).Unix()
				case "m":
					ts = now.Add(-time.Duration(n) * time.Minute).Unix()
				case "h":
					ts = now.Add(-time.Duration(n) * time.Hour).Unix()
				case "d":
					ts = now.AddDate(0, 0, -n).Unix()
				case "w":
					ts = now.AddDate(0, 0, -7*n).Unix()
				case "mon":
					ts = now.AddDate(0, -n, 0).Unix()
				case "y":
					ts = now.AddDate(-n, 0, 0).Unix()
				}
				return frontend.DateFilter{Op: op, Unix: ts}, true
			}
		}
	}
	if tm, err := time.Parse("2006-01-02", v); err == nil {
		return frontend.DateFilter{Op: op, Unix: tm.UTC().Unix(), SpanDay: true}, true
	}
	if tm, err := time.Parse(time.RFC3339, v); err == nil {
		return frontend.DateFilter{Op: op, Unix: tm.UTC().Unix()}, true
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return frontend.DateFilter{Op: op, Unix: n}, true
	}
	return frontend.DateFilter{}, false
}

func parseFilterTime(v string, now time.Time) (ts int64, dateOnly bool, ok bool) {
	df, ok := parseDateFilter("=", v, now)
	if !ok {
		return 0, false, false
	}
	return df.Unix, df.SpanDay, true
}

func applyTimeFilter(op string, ts int64, dateOnly bool, after, before *int64) {
	switch op {
	case ">=", ">>", ">>=":
		if ts > *after {
			*after = ts
		}
	case ">":
		if ts+1 > *after {
			*after = ts + 1
		}
	case "<=", "<<", "<<=":
		end := ts
		if dateOnly {
			end += 86399
		}
		if *before == 0 || end < *before {
			*before = end
		}
	case "<":
		if *before == 0 || ts-1 < *before {
			*before = ts - 1
		}
	case "=", "==":
		if ts > *after {
			*after = ts
		}
		end := ts
		if dateOnly {
			end += 86399
		}
		if *before == 0 || end < *before {
			*before = end
		}
	}
}

// parseBrowse converts Plex filter/sort params into a catalogue query.
func (s *Server) parseBrowse(ctx context.Context, sec Section, t frontend.MediaType, u *frontend.User, q url.Values, raw ...string) browseRequest {
	br := browseRequest{}
	defaultScope := typeFromParam(q.Get("sourceType"))
	var filters []browseFilter
	scoped := make(map[frontend.MediaType][]browseFilter)
	var scopeOrder []frontend.MediaType
	var group *frontend.FilterGroup
	if len(raw) > 0 && (q.Has("push") || q.Has("or") || q.Has("pop") || q.Has("and")) {
		tree := parseQueryTree(raw[0], typeNumber(t), nil)
		var convert func(*queryRule) *frontend.FilterGroup
		convert = func(rule *queryRule) *frontend.FilterGroup {
			if rule == nil {
				return nil
			}
			if rule.Type == "composite" {
				g := &frontend.FilterGroup{Operator: rule.Operator}
				children := rule.Rule
				if rule.Operator == "and" {
					children = mergeBrowseDecadeRules(children, defaultScope)
				}
				for i := range children {
					if child := convert(&children[i]); child != nil {
						g.Children = append(g.Children, *child)
					}
				}
				if len(g.Children) == 0 {
					return nil
				}
				return g
			}
			if rule.Value == nil {
				return nil
			}
			op := rule.Operator
			if op == ">>=" || op == "<<=" {
				op = strings.TrimSuffix(op, "=")
			}
			scope, field := browseFieldScope(rule.Field, defaultScope)
			return s.browseFilterLeaf(ctx, t, scope, u, []browseFilter{{field, op, *rule.Value}}, &br)
		}
		group = convert(tree.Rule)
	} else {
		rawKeys := make([]string, 0, len(q))
		for k := range q {
			rawKeys = append(rawKeys, k)
		}
		sort.Strings(rawKeys)
		for _, rawKey := range rawKeys {
			if rawKey == "type" || rawKey == "sort" || queryParamIgnored(rawKey) {
				continue
			}
			for _, rawVal := range q[rawKey] {
				key, op, value := decodeFilterKeyOp(rawKey, rawVal)
				scope, field := browseFieldScope(key, defaultScope)
				filter := browseFilter{field, op, value}
				if scope == "" {
					filters = append(filters, filter)
					continue
				}
				if _, ok := scoped[scope]; !ok {
					scopeOrder = append(scopeOrder, scope)
				}
				scoped[scope] = append(scoped[scope], filter)
			}
		}
		for _, scope := range scopeOrder {
			group = andBrowseGroup(group, s.browseFilterLeaf(ctx, t, scope, u, scoped[scope], &br))
		}
	}
	f := s.parseBrowseFilters(ctx, t, u, filters, &br)
	f.Group = andBrowseGroup(group, f.Group)
	_, local := localLibraryScope(ctx)
	// A mixed local library applies share restrictions per title type in
	// LibraryItems. A typed listing or facet has a single share predicate.
	mixedRoots := local && sec.Mixed && typeFromParam(q.Get("type")) == ""
	var empty bool
	f, empty, br.policyErr = s.plexListingFilter(ctx, u, f, t, !mixedRoots)
	br.policyDeclared = true
	br.none = br.none || empty
	br.q.Filter = f
	br.limit, _ = strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	br.applySortParam(q.Get("sort"), t, false)
	return br
}

type browseFilter struct {
	field, op, value string
}

func browseFieldScope(key string, fallback frontend.MediaType) (frontend.MediaType, string) {
	field := stripFieldTypePrefix(key)
	if key == "firstCharacter" {
		return "", field
	}
	if field != key {
		fallback = typeFromParam(strings.TrimSuffix(key, "."+field))
	}
	switch fallback {
	case frontend.TypeMovie, frontend.TypeShow, frontend.TypeSeason, frontend.TypeEpisode:
		return fallback, field
	default:
		return "", field
	}
}

func mergeBrowseDecadeRules(rules []queryRule, defaultScope frontend.MediaType) []queryRule {
	out := make([]queryRule, 0, len(rules))
	decades := make(map[frontend.MediaType]int)
	for _, rule := range rules {
		scope, field := browseFieldScope(rule.Field, defaultScope)
		if field == "decade" && rule.Value != nil && (rule.Operator == "=" || rule.Operator == "==") {
			if i, ok := decades[scope]; ok {
				value := *out[i].Value + "," + *rule.Value
				out[i].Value = &value
				continue
			}
			decades[scope] = len(out)
		}
		out = append(out, rule)
	}
	return out
}

func andBrowseGroup(a, b *frontend.FilterGroup) *frontend.FilterGroup {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &frontend.FilterGroup{Operator: "and", Children: []frontend.FilterGroup{*a, *b}}
}

func (s *Server) browseFilterLeaf(ctx context.Context, result, scope frontend.MediaType, u *frontend.User, filters []browseFilter, br *browseRequest) *frontend.FilterGroup {
	typ := result
	if scope != "" {
		typ = scope
	}
	var leaf browseRequest
	f := s.parseBrowseFilters(ctx, typ, u, filters, &leaf)
	br.invalidFilter = br.invalidFilter || leaf.invalidFilter
	if leaf.none {
		return &frontend.FilterGroup{MatchNone: true}
	}
	state := s.browseState(u, leaf)
	// Keep the entire predicate on one hierarchy row, including its state.
	if state != nil && len(filters) == 1 {
		state.Scope = scope
		return state
	}
	child := andBrowseGroup(&frontend.FilterGroup{Filter: &f}, state)
	child.Scope = scope
	return child
}

func (s *Server) parseBrowseFilters(ctx context.Context, t frontend.MediaType, u *frontend.User, filters []browseFilter, br *browseRequest) frontend.Filter {
	f := frontend.Filter{Type: t}
	var decadeYears []int
	splitVals := func(v string) []string {
		var out []string
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	atoi := func(v string) int { n, _ := strconv.Atoi(strings.TrimSpace(v)); return n }
	minPos := func(cur, n int) int {
		if cur == 0 || n < cur {
			return n
		}
		return cur
	}
	now := s.now()
	for _, filter := range filters {
		key, op, v := filter.field, filter.op, filter.value
		isNeg := op == "!=" || op == "!=="
		switch key {
		case "genre":
			for _, g := range splitVals(v) {
				name := s.facetTitle(ctx, t, "genre", g)
				if isNeg {
					f.ExcludeGenres = append(f.ExcludeGenres, name)
				} else {
					f.Genres = append(f.Genres, name)
				}
			}
		case "country":
			for _, c := range splitVals(v) {
				name := s.facetTitle(ctx, t, "country", c)
				if isNeg {
					f.ExcludeCountries = append(f.ExcludeCountries, name)
				} else {
					f.Countries = append(f.Countries, name)
				}
			}
		case "contentRating":
			for _, c := range splitVals(v) {
				name := s.facetTitle(ctx, t, "contentRating", c)
				if isNeg {
					f.ExcludeContentRatings = append(f.ExcludeContentRatings, name)
				} else {
					f.ContentRatings = append(f.ContentRatings, name)
				}
			}
		case "studio":
			name := s.facetTitle(ctx, t, "studio", v)
			if op == "=" && f.Studio == "" && len(f.StudioFilters) == 0 {
				f.Studio = name
			}
			f.StudioFilters = append(f.StudioFilters, frontend.StringFilter{Op: op, Value: name})
		case "firstCharacter":
			f.FirstCharacter = v
		case "language":
			f.Languages = append(f.Languages, splitVals(v)...)
		case "year":
			switch op {
			case ">>", ">":
				if n := atoi(v); n > 0 {
					f.YearFrom = max(f.YearFrom, n+1)
				}
			case ">=":
				if n := atoi(v); n > 0 {
					f.YearFrom = max(f.YearFrom, n)
				}
			case "<<", "<":
				if n := atoi(v); n > 1 {
					f.YearTo = minPos(f.YearTo, n-1)
				}
			case "<=":
				if n := atoi(v); n > 0 {
					f.YearTo = minPos(f.YearTo, n)
				}
			case "!=", "!==":
				for _, y := range splitVals(v) {
					if n := atoi(y); n > 0 {
						f.ExcludeYears = append(f.ExcludeYears, n)
					}
				}
			default:
				for _, y := range splitVals(v) {
					if n := atoi(y); n > 0 {
						f.Years = append(f.Years, n)
					}
				}
			}
		case "decade":
			terms := splitVals(v)
			if len(terms) == 0 {
				br.invalidFilter = true
			}
			for _, term := range terms {
				n, err := strconv.ParseInt(term, 10, 32)
				if err != nil {
					br.invalidFilter = true
					continue
				}
				d := int(n/10) * 10
				if d <= 0 {
					continue
				}
				switch op {
				case ">>", ">":
					f.YearFrom = max(f.YearFrom, d+10)
				case ">=":
					f.YearFrom = max(f.YearFrom, d)
				case "<<", "<":
					f.YearTo = minPos(f.YearTo, d-1)
				case "<=":
					f.YearTo = minPos(f.YearTo, d+9)
				default:
					for y := d; y <= d+9; y++ {
						if isNeg {
							f.ExcludeYears = append(f.ExcludeYears, y)
						} else {
							decadeYears = append(decadeYears, y)
						}
					}
				}
			}
		case "resolution", "videoResolution":
			for _, term := range splitVals(v) {
				tier, ok := browseResolution(term)
				if !ok {
					br.invalidFilter = true
					continue
				}
				if isNeg {
					f.ExcludePlayableResolutions = append(f.ExcludePlayableResolutions, tier)
				} else {
					f.PlayableResolutions = append(f.PlayableResolutions, tier)
				}
			}
		case "originallyAvailableAt":
			if df, ok := parseDateFilter(op, v, now); ok {
				f.ReleasedFilters = append(f.ReleasedFilters, df)
			}
		case "addedAt":
			if ts, dateOnly, ok := parseFilterTime(v, now); ok {
				applyTimeFilter(op, ts, dateOnly, &f.AddedAfter, &f.AddedBefore)
			}
		case "updatedAt":
			if ts, dateOnly, ok := parseFilterTime(v, now); ok {
				applyTimeFilter(op, ts, dateOnly, &f.UpdatedAfter, &f.UpdatedBefore)
			}
		case "lastViewedAt", "lastRatedAt", "lastSkippedAt":
			ts, _, ok := parseFilterTime(v, now)
			if op == "=" {
				n, err := strconv.ParseInt(v, 10, 32)
				ok = err == nil
				ts = n
			}
			if !ok {
				br.invalidFilter = true
				continue
			}
			var id int64
			if u != nil {
				id = u.ID
			}
			state := frontend.FilterGroup{UserID: id, StateField: key, StateOperator: op, StateValue: ts}
			if f.Group == nil {
				f.Group = &state
			} else {
				f.Group = &frontend.FilterGroup{Operator: "and", Children: []frontend.FilterGroup{*f.Group, state}}
			}
		case "collection":
			var ids []int64
			for _, p := range splitVals(v) {
				if id, err := strconv.ParseInt(p, 10, 64); err == nil && id > 0 {
					if rk := frontend.RatingKey(id); rk.Kind() == frontend.KindCollection {
						id = rk.TMDB()
					}
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				if isNeg {
					f.ExcludeCollections = append(f.ExcludeCollections, ids...)
				} else {
					if len(ids) == 1 && f.Collection == 0 && len(f.Collections) == 0 {
						f.Collection = ids[0]
					}
					f.Collections = append(f.Collections, ids...)
				}
			}
		case "actor", "director", "writer", "producer":
			kind := "cast"
			switch key {
			case "director":
				kind = "director"
			case "writer":
				kind = "writer"
			case "producer":
				kind = "crew"
			}
			var ids []int64
			var names []string
			for _, p := range splitVals(v) {
				if id, err := strconv.ParseInt(p, 10, 64); err == nil && id > 0 {
					ids = append(ids, id)
				} else {
					names = append(names, p)
				}
			}
			if len(ids) > 0 || len(names) > 0 {
				if isNeg {
					f.Credits = append(f.Credits, frontend.CreditFilter{People: ids, Names: names, Kind: kind, Exclude: true})
				} else {
					if len(ids) == 1 && len(names) == 0 && f.Person == 0 {
						f.Person = ids[0]
					}
					f.Credits = append(f.Credits, frontend.CreditFilter{People: ids, Names: names, Kind: kind})
				}
			}
		case "title":
			if op == "=" && f.Query == "" && len(f.TitleFilters) == 0 {
				f.Query = v
			} else {
				f.TitleFilters = append(f.TitleFilters, frontend.StringFilter{Op: op, Value: v})
			}
		case "audienceRating", "rating":
			switch op {
			case ">>", ">=", ">":
				if x, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && x > 0 {
					f.MinRating = max(f.MinRating, x)
				}
			case "<<", "<=", "<":
				if x, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && x > 0 {
					if f.MaxRating == 0 || x < f.MaxRating {
						f.MaxRating = x
					}
				}
			case "=", "==":
				if x, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && x > 0 {
					f.MinRating = max(f.MinRating, x)
					if f.MaxRating == 0 || x < f.MaxRating {
						f.MaxRating = x
					}
				}
			case "!=", "!==":
				for _, p := range splitVals(v) {
					if x, err := strconv.ParseFloat(p, 64); err == nil && x > 0 {
						f.ExcludeRatings = append(f.ExcludeRatings, x)
					}
				}
			}
		case "duration":
			switch op {
			case "<<", "<=", "<":
				if n := atoi(v); n > 0 {
					d := time.Duration(n) * time.Millisecond
					if f.MaxRuntime == 0 || d < f.MaxRuntime {
						f.MaxRuntime = d
					}
				}
			case ">>", ">=", ">":
				if n := atoi(v); n > 0 {
					d := time.Duration(n) * time.Millisecond
					if d > f.MinRuntime {
						f.MinRuntime = d
					}
				}
			case "=", "==":
				if n := atoi(v); n > 0 {
					d := time.Duration(n) * time.Millisecond
					f.MinRuntime, f.MaxRuntime = d, d
				}
			case "!=", "!==":
				for _, p := range splitVals(v) {
					if n := atoi(p); n > 0 {
						f.ExcludeRuntimes = append(f.ExcludeRuntimes, time.Duration(n)*time.Millisecond)
					}
				}
			}
		case "unwatched":
			if want, ok := parseBoolFilter(op, v); ok {
				br.unwatched = &want
			}
		case "inProgress":
			if want, ok := parseBoolFilter(op, v); ok {
				br.inProgress = &want
			}
		case "viewCount", "viewOffset", "skipCount", "viewedLeafCount", "viewedOrInProgressLeafCount", "unviewedLeafCount", "unwatchedLeaves":
			n, err := strconv.ParseInt(v, 10, 32)
			if key == "unwatchedLeaves" {
				n = 0
				if op == "=" && v == "1" || op == "!=" && v == "0" {
					n = 1
				}
				err = nil
			}
			if err != nil {
				br.invalidFilter = true
				continue
			}
			var id int64
			if u != nil {
				id = u.ID
			}
			state := frontend.FilterGroup{UserID: id, StateField: key, StateOperator: op, StateValue: n}
			if f.Group == nil {
				f.Group = &state
			} else {
				f.Group = &frontend.FilterGroup{Operator: "and", Children: []frontend.FilterGroup{*f.Group, state}}
			}
		case "label":
			if !isNeg && len(splitVals(v)) > 0 {
				br.none = true
			}
		}
	}
	if len(decadeYears) > 0 {
		if len(f.Years) == 0 {
			f.Years = decadeYears
		} else {
			allowed := make(map[int]bool, len(decadeYears))
			for _, year := range decadeYears {
				allowed[year] = true
			}
			years := f.Years[:0]
			for _, year := range f.Years {
				if allowed[year] {
					years = append(years, year)
				}
			}
			f.Years = years
			br.none = br.none || len(years) == 0
		}
	}
	if len(f.Years) == 1 && f.YearFrom == 0 && f.YearTo == 0 {
		f.YearFrom, f.YearTo = f.Years[0], f.Years[0]
		f.Years = nil
	}
	return f
}

func browseResolution(raw string) (int, bool) {
	switch strings.TrimSuffix(strings.ToLower(raw), "p") {
	case "sd":
		return 240, true
	case "2k":
		return 1440, true
	case "4k", "2160":
		return 2160, true
	case "8k", "4320":
		return 4320, true
	case "480", "576", "720", "1080", "1440":
		n, _ := strconv.Atoi(strings.TrimSuffix(strings.ToLower(raw), "p"))
		return n, true
	default:
		return 0, false
	}
}

func (s *Server) browseState(u *frontend.User, br browseRequest) *frontend.FilterGroup {
	if br.unwatched == nil && br.inProgress == nil && br.lastViewedAfter == 0 && br.lastViewedBefore == 0 {
		return nil
	}
	var id int64
	if u != nil && s.state() != nil {
		id = u.ID
	}
	return &frontend.FilterGroup{UserID: id, Unwatched: br.unwatched, InProgress: br.inProgress, LastViewedAfter: br.lastViewedAfter, LastViewedBefore: br.lastViewedBefore}
}

func (br *browseRequest) applySortParam(raw string, t frontend.MediaType, _ bool) {
	br.invalidSort = false
	br.q.SortTerms = nil
	br.q.SecondarySorts = nil
	br.sortLastViewed = false
	child := t == frontend.TypeEpisode || t == frontend.TypeSeason
	br.q.Sort, br.q.Desc = frontend.SortTitle, false
	if child {
		br.q.Sort = ""
	}
	hasTitle := false
	for _, rawTerm := range strings.Split(raw, ",") {
		term := strings.TrimSpace(rawTerm)
		if term == "" {
			continue
		}
		rawKey, modifiers, _ := strings.Cut(term, ":")
		key, dir := parseSortTerm(term)
		scope := frontend.MediaType("")
		if prefix, _, ok := strings.Cut(rawKey, "."); ok {
			scope = typeFromParam(prefix)
			if scope == t {
				scope = ""
			}
		}
		so, desc, lastViewed, valid := sortSpecFor(key, dir)
		if key == "index" && child {
			so, desc, valid = frontend.SortIndex, dir == "desc", true
		}
		if !valid {
			br.invalidSort = true
			return
		}
		spec := frontend.BrowseSortTerm{Sort: so, Scope: scope, Desc: desc}
		switch {
		case lastViewed:
			spec.Sort = frontend.SortLastViewed
		case key == "random":
			spec.Sort = frontend.SortRandom
			for _, option := range strings.Split(modifiers, ":") {
				if seed, err := strconv.ParseInt(option, 10, 64); err == nil {
					spec.Seed, spec.Seeded = seed, true
				}
			}
		}
		spec.MissingLast = lastViewed || so == frontend.SortReleased
		// Consumers of the legacy fields (including plugin listings) retain
		// their existing primary-sort contract. Catalogue SQL uses SortTerms.
		if len(br.q.SortTerms) == 0 {
			if lastViewed {
				br.sortLastViewed, br.lastViewedDesc = true, desc
			} else {
				br.q.Sort, br.q.Desc = so, desc
			}
		} else if !lastViewed {
			br.q.SecondarySorts = append(br.q.SecondarySorts, frontend.SortSpec{Sort: so, Desc: desc})
		}
		br.q.SortTerms = append(br.q.SortTerms, spec)
		hasTitle = hasTitle || spec.Sort == frontend.SortTitle && spec.Scope == ""
	}
	if len(br.q.SortTerms) > 1 && !child && !hasTitle {
		br.q.SortTerms = append(br.q.SortTerms, frontend.BrowseSortTerm{Sort: frontend.SortTitle})
		br.q.SecondarySorts = append(br.q.SecondarySorts, frontend.SortSpec{Sort: frontend.SortTitle})
	}
}

func sortSpecFor(key, dir string) (so frontend.SortOrder, desc, lastViewed, valid bool) {
	def := true // desc
	valid = true
	switch key {
	case "id", "ratingKey", "ratingkey":
		so, def = frontend.SortKey, false
	case "titleSort", "title", "":
		so, def = frontend.SortTitle, false
	case "originallyAvailableAt", "releaseDate":
		so = frontend.SortReleased
	case "year":
		so = frontend.SortYear
	case "rating", "audienceRating", "userRating":
		so = frontend.SortRating
	case "addedAt", "createdAt":
		so = frontend.SortAdded
	case "lastViewedAt", "viewCount":
		so, lastViewed = frontend.SortTitle, true
	case "updatedAt":
		so = frontend.SortUpdated
	case "duration":
		so = frontend.SortDuration
	case "popularity", "random":
		so = frontend.SortPopularity
	default:
		so = frontend.SortPopularity
		valid = false
	}
	switch dir {
	case "desc":
		return so, true, lastViewed, valid
	case "asc":
		return so, false, lastViewed, valid
	}
	return so, def, lastViewed, valid
}

// maxPageSize bounds an explicit X-Plex-Container-Size handed to backends:
// far above any real client page, far below where offset+size overflows.
const maxPageSize = 10_000

// pageOf returns the page window the client asked for.
func (pr *Request) pageOf(limit int) (offset, size int) {
	offset, size = 0, defaultUnpagedLimit
	if pr.HasPage {
		offset = pr.Start
		if pr.Size >= 0 {
			size = min(pr.Size, maxPageSize)
		}
	}
	if limit > 0 {
		if offset >= limit {
			return offset, 0
		}
		size = min(size, limit-offset)
	}
	return offset, size
}

func titleSortKey(t frontend.Title) string {
	return frontend.EffectiveSortTitle(t.Title, t.SortTitle)
}

// plexListingFilter adds the declared viewer policy to a listing predicate.
// Mixed library callers apply the share filters separately for each media type.
func (s *Server) plexListingFilter(ctx context.Context, user *frontend.User, filter frontend.Filter, typ frontend.MediaType, typedShare bool) (frontend.Filter, bool, error) {
	if user != nil {
		filter.MaxContentRating = user.MaxContentRating
	}
	filter.SaferPlexRating = s.plexMetaOn()
	host := s.getHost()
	policy, ok := host.ViewerPolicy.(frontend.ListingPolicy)
	if !ok {
		if host.ViewerPolicy != nil {
			return filter, false, fmt.Errorf("plex: viewer policy requires a listing declaration")
		}
		return filter, false, nil
	}
	genres, keywords := policy.BrowseBlocks(user)
	filter.ExcludeGenres = append(filter.ExcludeGenres, genres...)
	filter.ExcludeKeywords = append(filter.ExcludeKeywords, keywords...)
	viewerID := int64(0)
	if user != nil {
		viewerID = user.ID
	}
	keys, err := reqmemo.Do(ctx, fmt.Sprintf("plex:listing-exclusions:%p:%d", s, viewerID), func() ([]frontend.RatingKey, error) {
		return policy.BrowseExcludedKeys(ctx, user)
	})
	if err != nil {
		return filter, false, err
	}
	filter.ExcludeKeys = append(filter.ExcludeKeys, keys...)
	var none bool
	if typedShare && user != nil {
		filter, none = s.exp().MergeShareFilter(filter, policy.BrowseShareFilter(user, typ))
	}
	return filter, none, nil
}

// browseSelection completes the section predicate before any count or page.
func (s *Server) browseSelection(ctx context.Context, pr *Request, br browseRequest) (frontend.Filter, error) {
	if br.policyErr != nil {
		return frontend.Filter{}, br.policyErr
	}
	if pr.User != nil && s.playback() != nil {
		for _, session := range s.playback().Sessions() {
			if session != nil && session.UserID == pr.User.ID {
				br.q.Filter.AvailabilityKeepKeys = append(br.q.Filter.AvailabilityKeepKeys, session.Key)
			}
		}
	}
	if pr.User != nil && br.q.Filter.Type == frontend.TypeEpisode {
		policy, _, err := s.plexListingFilter(ctx, pr.User, frontend.Filter{}, frontend.TypeEpisode, true)
		if err != nil {
			return frontend.Filter{}, err
		}
		br.q.Filter.ChildVisibility = &policy
	}
	br.q.Filter.Group = andBrowseGroup(br.q.Filter.Group, s.browseState(pr.User, br))
	return br.q.Filter, nil
}

// browse runs a catalogue query honouring paging and watch-state filters.
func (s *Server) browse(ctx context.Context, pr *Request, br browseRequest) ([]frontend.Title, int, int, error) {
	offset, size := pr.pageOf(br.limit)
	if br.invalidSort || br.invalidFilter {
		return nil, 0, offset, fmt.Errorf("plex: unknown sort")
	}
	ctx = frontend.WithCatalogViewer(ctx, pr.User)
	if !br.policyDeclared && !br.none && br.policyErr == nil {
		br.q.Filter, br.none, br.policyErr = s.plexListingFilter(ctx, pr.User, br.q.Filter, br.q.Filter.Type, true)
	}
	if br.none && br.policyErr == nil {
		return nil, 0, offset, nil
	}
	filter, err := s.browseSelection(ctx, pr, br)
	if err != nil {
		return nil, 0, offset, err
	}
	br.q.Filter = filter
	if br.sortLastViewed {
		br.q.SortLastViewed = true
		br.q.Desc = br.lastViewedDesc
		if pr.User != nil && s.state() != nil {
			br.q.SortViewerID = pr.User.ID
		}
		br.sortLastViewed = false
	}
	q := br.q
	q.Offset, q.Limit = offset, size
	if br.windowOnly {
		q.NoTotal = true
	} else {
		ctx = frontend.WithExactListingTotal(ctx)
		q.Limit = max(size, 1)
	}
	page, err := s.catalog().Browse(ctx, q)
	if err != nil {
		return nil, 0, offset, err
	}
	total := page.Total
	if br.limit > 0 {
		total = min(total, br.limit)
	}
	return page.Items[:min(len(page.Items), size)], total, offset, nil
}

// handleSectionSub dispatches /library/sections/{id}/{sub}.
func (s *Server) handleSectionSub(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.sectionParam(w, r)
	if !ok {
		return
	}
	sub := chi.URLParam(r, "sub")
	if sec.ID == catchUpSectionID {
		switch sub {
		case "all", "allLeaves", "newest", "recentlyAdded":
			s.catchUpBrowse(w, r, frontend.CatchUpLibraryID, sub == "allLeaves" || sub == "recentlyAdded" || r.URL.Query().Get("type") == "4")
		case "sorts":
			mt := s.metaType(sec, sec.Type, r.URL.Query().Get("sort"))
			s.write(w, r, &model.MediaContainer{Size: len(mt.Sort), Sort: mt.Sort})
		default:
			s.write(w, r, s.sectionContainer(sec))
		}
		return
	}
	if (sub == "unwatched" || sub == "onDeck") && r.URL.Query().Has("type") {
		if _, err := strconv.ParseInt(r.URL.Query().Get("type"), 10, 64); err != nil {
			writeHTTPError(w, http.StatusInternalServerError)
			return
		}
	}
	switch sub {
	case "all", "allLeaves", "unwatched", "newest", "recentlyAdded", "recentlyViewedShows", "search", "autocomplete":
		s.sectionList(w, r, sec, sub)
	case "onDeck":
		s.sectionOnDeck(w, r, sec)
	case "recentlyViewed":
		s.sectionRecentlyViewed(w, r, sec)
	case "folder":
		if slices.Contains(sec.ListLevels, "folder") {
			s.sectionFolder(w, r, sec)
		} else {
			s.handleUnknown(w, r)
		}
	case "collections", "collection":
		s.sectionCollections(w, r, sec, sub)
	case "genre", "year", "decade", "contentRating", "country", "studio", "firstCharacter", "categories", "label":
		s.sectionFacet(w, r, sec, sub)
	case "sorts":
		mt := s.metaType(sec, sec.Type, r.URL.Query().Get("sort"))
		mc := &model.MediaContainer{Size: len(mt.Sort), Sort: mt.Sort}
		s.write(w, r, mc)
	case "filters":
		mt := s.metaType(sec, sec.Type, "")
		var dirs []model.Directory
		for _, f := range mt.Filter {
			dirs = append(dirs, model.Directory{Key: f.Key, Title: f.Title, Type: "filter", Extra: []model.Attr{model.A("filter", f.Filter), model.A("filterType", f.FilterType)}})
		}
		s.write(w, r, &model.MediaContainer{Size: len(dirs), Directory: dirs})
	case "prefs":
		settings := s.sectionPrefs(sec)
		s.write(w, r, &model.MediaContainer{Size: len(settings), Setting: settings})
	case "refresh", "analyze", "emptyTrash":
		s.ownerOnly(s.handleOK)(w, r)
	default:
		s.handleUnknown(w, r)
	}
}

func (s *Server) sectionFolder(w http.ResponseWriter, r *http.Request, sec Section) {
	ctx := frontend.WithExactListingTotal(r.Context())
	pr := FromContext(ctx)
	if s.exp() == nil {
		mc := s.sectionContainer(sec)
		mc.ViewGroup = "folder"
		mc.ViewMode = viewModeList
		mc.Title2 = "By Folder"
		mc.SetPage(0, 0)
		s.write(w, r, mc)
		return
	}
	offset, size := pr.pageOf(0)
	limit := max(size, 1)
	parent := strings.TrimSpace(r.URL.Query().Get("parent"))
	title2 := "By Folder"
	var (
		page frontend.Page
		err  error
	)
	if parent == "" {
		page, err = s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
			Level:  "folder",
			Offset: offset,
			Limit:  limit,
		})
	} else {
		parentKey, perr := frontend.ParseRatingKey(parent)
		if perr != nil || !parentKey.IsLocalFolderKey() {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		parentTitle, terr := s.kindItem(frontend.WithNoContainerExpand(ctx), pr, parentKey)
		if terr != nil || parentTitle == nil || (sec.LibraryID != 0 && parentTitle.LibraryID != sec.LibraryID) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if parentTitle.Title != "" {
			title2 = parentTitle.Title
		}
		page, err = s.exp().Children(ctx, pr.User, plexDevice(pr), parentKey, frontend.ItemQuery{
			Offset: offset,
			Limit:  limit,
		})
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	items := page.Items
	if size == 0 {
		items = nil
	}
	byKey := make(map[string]frontend.Title, len(items))
	for _, it := range items {
		byKey[it.Key.String()] = it
	}
	vis := s.sectionVisibility(ctx, sec)
	rendered := s.renderTitles(ctx, pr, items, renderOpts{
		media:          true,
		inSection:      true,
		storedOnly:     true,
		skipLeafCounts: true,
		vis:            &vis,
		section:        &sec,
	})
	for i := range rendered {
		it, ok := byKey[rendered[i].RatingKey]
		if !ok || !it.Key.IsLocalFolderKey() {
			continue
		}
		folderURL := fmt.Sprintf("/library/sections/%d/folder?parent=%s", sec.ID, it.Key.String())
		rendered[i].Key = folderURL
		rendered[i].Type = ""
		rendered[i].GUID = ""
		rendered[i].LeafCount = nil
		rendered[i].ViewedLeafCount = nil
		rendered[i].ChildCount = nil
		rendered[i].Extra = append(rendered[i].Extra, model.A("fastKey", folderURL))
	}
	mc := s.sectionContainer(sec)
	mc.ViewGroup = "folder"
	mc.ViewMode = viewModeList
	mc.Title2 = title2
	mc.Metadata = rendered
	mc.Size = len(rendered)
	mc.SetPage(offset, page.Total)
	s.write(w, r, mc)
}

// handleSectionSubKey dispatches /library/sections/{id}/{sub}/{key} when a
// client traverses a secondary facet directory by relative key.
func (s *Server) handleSectionSubKey(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.sectionParam(w, r)
	if !ok {
		return
	}
	sub := chi.URLParam(r, "sub")
	val, err := url.PathUnescape(chi.URLParam(r, "key"))
	if err != nil {
		val = chi.URLParam(r, "key")
	}
	switch sub {
	case "genre", "year", "decade", "contentRating", "country", "studio", "firstCharacter", "label":
		r2 := r.Clone(r.Context())
		q := r2.URL.Query()
		q.Set(sub, val)
		r2.URL.RawQuery = q.Encode()
		s.sectionList(w, r2, sec, "all")
	case "query":
		if val != "parse" {
			s.handleUnknown(w, r)
			return
		}
		s.handleSectionQueryParse(w, r, sec)
	default:
		s.handleUnknown(w, r)
	}
}

func (s *Server) sectionList(w http.ResponseWriter, r *http.Request, sec Section, sub string) {
	perftrace.CataloguePhase(r.Context(), "listing")
	if sub == "all" && r.URL.Query().Has("guid") {
		s.libraryByGUID(w, r, &sec)
		return
	}
	r = r.WithContext(frontend.WithPublishedAvailability(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	// Plugin and filter libraries are served from the Experience's plugin
	// store, not the TMDB catalogue (spec §6.4).
	if isKindSection(sec) {
		s.sectionKindList(w, r, sec, sub)
		return
	}
	q := r.URL.Query()
	if sub == "unwatched" && q.Has("type") {
		if _, err := strconv.ParseInt(q.Get("type"), 10, 32); err != nil {
			writeHTTPError(w, 500)
			return
		}
	}
	t := typeFromParam(q.Get("type"))
	if t == "" {
		if sub == "allLeaves" && sec.Type == frontend.TypeShow {
			t = frontend.TypeEpisode
		} else {
			t = sec.Type
		}
	}
	if sub == "unwatched" && q.Has("type") && typeFromParam(q.Get("type")) != sec.Type {
		mc := s.sectionContainer(sec)
		mc.Title2 = "Unplayed"
		mc.ViewGroup = string(frontend.TypeMovie)
		if sec.Type == frontend.TypeShow {
			mc.ViewGroup = string(frontend.TypeEpisode)
		}
		mc.SetPage(0, 0)
		s.write(w, r, mc)
		return
	}
	_, allTitle := sectionTypeTitle(sec)
	mc := s.sectionContainer(sec)
	mc.Title2 = allTitle
	mc.ViewGroup = string(t)
	if t == "collection" {
		s.sectionCollections(w, r, sec, "collections")
		return
	}
	switch {
	case t == sec.Type:
	case sec.Type == frontend.TypeShow && t == frontend.TypeSeason:
		mc.Title2 = "All Seasons"
	case sec.Type == frontend.TypeShow && t == frontend.TypeEpisode:
		mc.Title2 = "All Episodes"
	default:
		mc.SetPage(0, 0)
		s.write(w, r, mc)
		return
	}
	br, title := s.sectionBrowseRequest(ctx, sec, t, pr.User, q, r.URL.RawQuery, sub)
	if title != "" {
		mc.Title2 = title
	}
	switch sub {
	case "search", "autocomplete":
		query := q.Get("query")
		if query == "" {
			query = q.Get("title")
		}
		if query == "" {
			query = q.Get("title.query")
		}
		s.sectionSearch(w, r, sec, t, query, mc)
		return
	}
	var scoped bool
	br.q.Filter, scoped = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
	if scoped {
		ctx = frontend.WithLibraryVisibilityScope(ctx, br.q.Filter)
	}
	if pr.HasPage && pr.ClientID != "" && (sub == "all" || sub == "allLeaves") {
		// Use the previous page's stored boundary for sequential container
		// starts. The catalogue also keys it by viewer and browse predicates.
		ctx = frontend.WithBrowseScope(ctx, "plex:"+sec.IDString()+":"+sub+":"+pr.ClientID)
	}
	items, total, offset, err := s.browse(ctx, pr, br)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	perftrace.CataloguePhase(ctx, "render")
	sqlAvailability, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
	mc.Metadata = s.renderTitles(ctx, pr, items, renderOpts{
		media:             true,
		inSection:         true,
		guids:             q.Get("includeGuids") == "1",
		storedOnly:        true,
		availabilityInSQL: sqlAvailability != nil && sqlAvailability.BrowseAvailabilityInSQL(),
		section:           &sec,
	})
	if sub == "unwatched" {
		for i := range mc.Metadata {
			if mc.Metadata[i].Type == "show" || mc.Metadata[i].Type == "season" {
				mc.Metadata[i].Key += "?unwatched=1"
			}
		}
	}
	if len(mc.Metadata) < len(items) && offset+len(items) >= total {
		total = max(offset+len(mc.Metadata), 0)
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, total)
	if q.Get("includeMeta") == "1" {
		mc.Meta = s.meta(sec, t, q.Get("sort"))
	}
	s.write(w, r, mc)
}

// sectionBrowseRequest parses the query and applies the defaults of the
// section endpoint that supplied it. The caller chooses the paging window.
func (s *Server) sectionBrowseRequest(ctx context.Context, sec Section, t frontend.MediaType, u *frontend.User, q url.Values, raw, sub string) (browseRequest, string) {
	br := s.parseBrowse(ctx, sec, t, u, q, raw)
	if br.invalidSort {
		s.log.DebugContext(ctx, "unsupported Plex section sort, using default", "section", sec.ID)
		br.applySortParam("", t, false)
	}
	var title string
	switch sub {
	case "unwatched":
		br.q = frontend.BrowseQuery{Filter: br.q.Filter, Sort: frontend.SortTitle, Desc: false}
		br.sortLastViewed = false
		want := true
		br.unwatched = &want
		title = "Unplayed"
	case "newest":
		br.q = frontend.BrowseQuery{Filter: br.q.Filter, Sort: frontend.SortReleased, Desc: true}
		br.sortLastViewed = false
		title = "Recently Released"
	case "recentlyViewedShows":
		br.q = frontend.BrowseQuery{Filter: br.q.Filter}
		br.sortLastViewed = true
		br.lastViewedDesc = true
		br.lastViewedAfter = 1
	case "recentlyAdded":
		br.q = frontend.BrowseQuery{Filter: br.q.Filter, Sort: frontend.SortAdded, Desc: true}
		br.sortLastViewed = false
		// Local membership admits titles even without a catalogue release date.
		_, local := localLibraryScope(ctx)
		br.q.Filter.KnownAddedDate = !local
		title = "Recently Added"
	}
	return br, title
}

func sectionLibraryID(sec Section) frontend.LibraryID {
	if sec.LibraryID != 0 {
		return sec.LibraryID
	}
	return frontend.LibraryID(sec.ID)
}

func (s *Server) sectionBrowseScope(ctx context.Context, sec Section, u *frontend.User, f frontend.Filter) (frontend.Filter, bool) {
	if sec.PluginID != "" || s.exp() == nil {
		return f, false
	}
	sr, ok := s.exp().(frontend.LibraryScopeReader)
	if !ok {
		return f, false
	}
	out, scoped, err := sr.LibraryBrowseFilter(ctx, u, sec.IDString(), f)
	if err != nil {
		return f, false
	}
	if len(out.CatalogueSources) == 1 && frontend.IsLocalCatalogueSource(out.CatalogueSources[0]) {
		out.Group = scopeResolutionGroup(out.Group, out.CatalogueSources)
	}
	return out, scoped
}

// Group leaves carry the local source so the version predicate is evaluated
// inside the same library even when it addresses another hierarchy level.
func scopeResolutionGroup(group *frontend.FilterGroup, sources []string) *frontend.FilterGroup {
	if group == nil {
		return nil
	}
	g := *group
	if g.Filter != nil {
		f := *g.Filter
		if len(f.PlayableResolutions) > 0 || len(f.ExcludePlayableResolutions) > 0 {
			f.CatalogueSources = sources
		}
		f.Group = scopeResolutionGroup(f.Group, sources)
		g.Filter = &f
	}
	if len(g.Children) > 0 {
		g.Children = append([]frontend.FilterGroup(nil), g.Children...)
		for i := range g.Children {
			g.Children[i] = *scopeResolutionGroup(&g.Children[i], sources)
		}
	}
	return &g
}

func (s *Server) sectionHasLibraryScope(ctx context.Context, sec Section, u *frontend.User) bool {
	_, scoped := s.sectionBrowseScope(ctx, sec, u, frontend.Filter{})
	return scoped
}

func (s *Server) sectionVisibilityFilter(ctx context.Context, sec Section, u *frontend.User) (frontend.Filter, bool) {
	scope, scoped := s.sectionBrowseScope(ctx, sec, u, frontend.Filter{Type: sec.Type})
	return scope, scoped && len(scope.CatalogueSources) == 1 && (frontend.IsArrCatalogueSource(scope.CatalogueSources[0]) || frontend.IsLocalCatalogueSource(scope.CatalogueSources[0]))
}

func (s *Server) withSectionVisibilityScope(ctx context.Context, sec Section, u *frontend.User) context.Context {
	if scope, scoped := s.sectionVisibilityFilter(ctx, sec, u); scoped {
		return frontend.WithLibraryVisibilityScope(ctx, scope)
	}
	return ctx
}

func localLibraryScope(ctx context.Context) (frontend.Filter, bool) {
	scope, ok := frontend.LibraryVisibilityScope(ctx)
	return scope, ok && len(scope.CatalogueSources) == 1 && frontend.IsLocalCatalogueSource(scope.CatalogueSources[0])
}

func ownedLibrarySource(ctx context.Context) (string, bool) {
	scope, ok := frontend.LibraryVisibilityScope(ctx)
	if !ok || len(scope.CatalogueSources) != 1 {
		return "", false
	}
	src := scope.CatalogueSources[0]
	if frontend.IsLocalCatalogueSource(src) || frontend.IsArrCatalogueSource(src) {
		return src, true
	}
	return "", false
}

func (s *Server) filterSectionMembers(ctx context.Context, sec Section, items []frontend.Title) []frontend.Title {
	if scoped, ok := s.scopedSectionMembers(ctx, sec, items); ok {
		return scoped
	}
	return items
}

// scopedSectionMembers reports whether its result must replace the input.
// A failed lookup returns an empty result to suppress unverified candidates.
func (s *Server) scopedSectionMembers(ctx context.Context, sec Section, items []frontend.Title) ([]frontend.Title, bool) {
	keep := s.sectionMemberFilter(ctx, sec, items)
	if keep == nil {
		return nil, false
	}
	return slices.DeleteFunc(slices.Clone(items), func(title frontend.Title) bool {
		return !keep(title)
	}), true
}

func (s *Server) sectionMemberFilter(ctx context.Context, sec Section, items []frontend.Title) func(frontend.Title) bool {
	if len(items) == 0 || sec.PluginID != "" {
		return nil
	}
	sr, ok := s.exp().(frontend.LibraryScopeReader)
	libID := sectionLibraryID(sec)
	if !ok || libID == 0 {
		return nil
	}
	target := func(title frontend.Title) frontend.RatingKey {
		if (title.Type == frontend.TypeSeason || title.Type == frontend.TypeEpisode) && title.ShowKey != 0 {
			return title.ShowKey
		}
		return title.Key
	}
	keys := make([]frontend.RatingKey, 0, len(items))
	seen := make(map[frontend.RatingKey]bool, len(items))
	for _, item := range items {
		key := target(item)
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	members, scoped, err := sr.LibraryMembers(ctx, libID, keys)
	if err != nil {
		return func(frontend.Title) bool { return false }
	}
	if !scoped {
		return nil
	}
	return func(title frontend.Title) bool {
		return members[target(title)] || title.Key.IsLocalPersonalKey() && title.LibraryID == libID
	}
}

func (s *Server) sectionSearch(w http.ResponseWriter, r *http.Request, sec Section, t frontend.MediaType, query string, mc *model.MediaContainer) {
	r, leave := s.enterSearch(r, query)
	defer leave()
	pr := FromContext(r.Context())
	ctx := frontend.WithSearchClient(r.Context(), s.searchClientID(pr))
	var items []frontend.Title
	if strings.TrimSpace(query) != "" {
		limit := 50
		if n, _ := strconv.Atoi(r.URL.Query().Get("limit")); n > 0 {
			limit = min(n, 200)
		}
		fetch := limit
		scope, scoped := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: t})
		if scoped {
			scope.SaferPlexRating = s.plexMetaOn()
			if pr.User != nil {
				scope.MaxContentRating = pr.User.MaxContentRating
			}
			ctx = frontend.WithLibraryVisibilityScope(ctx, scope)
			fetch = min(max(limit*4, 50), 200)
		}
		if !isKindSection(sec) {
			ctx = frontend.WithSearchView(ctx, strconv.FormatInt(int64(sectionLibraryID(sec)), 10))
		}
		search := s.searchExperience(ctx)
		res, err := search.Keyword(ctx, pr.User, query, []frontend.MediaType{t}, fetch)
		if err != nil {
			mc.Title2 = "Search for '" + query + "'"
			s.writeSearchErr(w, r, err, mc)
			return
		}
		if scoped {
			res = s.filterSectionMembers(ctx, sec, res)
			if len(res) > limit {
				res = res[:limit]
			}
		}
		items = res
	}
	mc.Title2 = "Search for '" + query + "'"
	mc.Metadata = s.renderTitles(ctx, pr, items, renderOpts{media: true, inSection: true, section: &sec})
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

// filterAllowed drops titles in sections the user cannot see.
func (s *Server) filterAllowed(ctx context.Context, u *frontend.User, ts []frontend.Title) []frontend.Title {
	return s.visibleTitles(ctx, u, ts)
}

func (s *Server) sectionFacet(w http.ResponseWriter, r *http.Request, sec Section, sub string) {
	ctx := frontend.WithPublishedAvailability(r.Context())
	perftrace.CataloguePhase(ctx, "facets")
	t := typeFromParam(r.URL.Query().Get("type"))
	if t == "" || t == "collection" {
		t = sec.Type
	}
	facet := sub
	if sub == "categories" {
		facet = "genre"
	}
	mc := libraryContainer()
	mc.Title1 = sec.Title
	mc.ViewMode = viewModeList
	mc.Content = "secondary"
	mc.ViewGroup = "secondary"
	titles := map[string]string{"genre": "By Genre", "year": "By Year", "decade": "By Decade", "contentRating": "By Content Rating", "country": "By Country", "studio": "By Studio", "firstCharacter": "By First Letter", "categories": "", "label": "By Label"}
	mc.Title2 = titles[sub]
	var (
		vals []frontend.FacetValue
		err  error
	)
	if sub == "label" {
		vals = nil
	} else if sec.PluginID != "" && s.exp() != nil {
		pr := FromContext(ctx)
		if sub != "firstCharacter" {
			levelHint := ""
			if tp := typeFromParam(r.URL.Query().Get("type")); tp != "" && tp != "collection" {
				levelHint = string(tp)
			}
			if lr, ok := s.exp().(frontend.LevelFacetReader); ok && levelHint != "" {
				vals, err = lr.FacetsAtLevel(ctx, pr.User, plexDevice(pr), sec.IDString(), levelHint, facet)
			} else {
				vals, err = s.exp().Facets(ctx, pr.User, plexDevice(pr), sec.IDString(), facet)
			}
		}
	} else if sub == "firstCharacter" {
		pr := FromContext(ctx)
		vals, err = s.sectionFirstCharacters(ctx, pr, sec, t, r.URL.Query(), r.URL.RawQuery)
		if errors.Is(err, errSectionFacetSort) {
			s.writeErr(w, r, err)
			return
		}
	} else {
		pr := FromContext(ctx)
		sf, scoped := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: t})
		if years, ok := s.catalog().(frontend.YearFacetCatalog); ok && (facet == "year" || facet == "decade") && (t == frontend.TypeMovie || t == frontend.TypeShow) {
			if !scoped {
				sf = frontend.Filter{Type: t}
			}
			vals, err = years.YearFacets(ctx, sf, facet)
		} else if fc, ok := s.catalog().(frontend.FacetFilterCatalog); scoped && ok {
			vals, err = fc.FacetFilter(ctx, sf, facet)
		} else {
			vals, err = s.facet(ctx, t, facet)
		}
		if policy, ok := s.getHost().ViewerPolicy.(frontend.BrowseBlocksPolicy); ok && facet == "genre" {
			// A title is left out by its genre, and the genre's name goes with it.
			blocked, _ := policy.BrowseBlocks(pr.User)
			vals = slices.DeleteFunc(slices.Clone(vals), func(v frontend.FacetValue) bool {
				return slices.ContainsFunc(blocked, func(genre string) bool {
					return strings.EqualFold(strings.TrimSpace(genre), strings.TrimSpace(v.Title))
				})
			})
		}
	}
	if err != nil {
		// Catalogues may not support every facet (e.g. firstCharacter);
		// an empty list is what PMS returns for an empty library.
		s.log.Debug("facet unavailable", "facet", facet, "err", err)
		vals = nil
	}
	id := strconv.Itoa(sec.ID)
	_, dir := parseSortParam(r.URL.Query().Get("sort"))
	desc := dir == "desc"
	for _, v := range vals {
		// The post-Z bucket contributes to offsets only when it comes first.
		if sub == "firstCharacter" && v.Key == "~" {
			if !desc {
				continue
			}
			v.Title = v.Key
		}
		var d model.Directory
		switch sub {
		case "firstCharacter":
			d = model.Directory{FastKey: jumpFastKey(id, v.Key, r.URL.RawQuery), Size: model.Ptr(v.Count), Key: url.PathEscape(v.Key), Title: v.Title}
		case "categories":
			d = model.Directory{Type: "directory", Key: "/library/sections/" + id + "/all?genre=" + url.QueryEscape(v.Key), Title: v.Title}
		default:
			d = model.Directory{FastKey: "/library/sections/" + id + "/all?" + facet + "=" + url.QueryEscape(v.Key), Key: v.Key, Title: v.Title, Type: facet}
		}
		mc.Directory = append(mc.Directory, d)
	}
	if sub == "firstCharacter" && desc {
		for i, j := 0, len(mc.Directory)-1; i < j; i, j = i+1, j-1 {
			mc.Directory[i], mc.Directory[j] = mc.Directory[j], mc.Directory[i]
		}
	}
	if sub == "categories" {
		mc.Meta = &model.Meta{Type: []model.MetaType{{Key: "/library/sections/" + id + "/categories", Type: "directory", Title: "Categories", Active: true}}}
	}
	if sub == "year" || sub == "decade" {
		sort.SliceStable(mc.Directory, func(i, j int) bool { return mc.Directory[i].Title > mc.Directory[j].Title })
	}
	mc.Size = len(mc.Directory)
	s.write(w, r, mc)
}

var errSectionFacetSort = errors.New("plex: unknown sort")

func (s *Server) sectionFirstCharacters(ctx context.Context, pr *Request, sec Section, typ frontend.MediaType, q url.Values, raw string) ([]frontend.FacetValue, error) {
	ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	_, local := localLibraryScope(ctx)
	types := []frontend.MediaType{typ}
	if local && sec.Mixed && typeFromParam(q.Get("type")) == "" {
		types = []frontend.MediaType{frontend.TypeMovie, frontend.TypeShow}
		// The mixed listing applies each type's share rule to its own titles.
		// Count the same two predicates and add the buckets together.
		sec.Mixed = false
	}
	var vals []frontend.FacetValue
	for _, typ := range types {
		br, _ := s.sectionBrowseRequest(ctx, sec, typ, pr.User, q, raw, "all")
		if br.invalidSort || br.invalidFilter {
			return nil, errSectionFacetSort
		}
		if br.none {
			continue
		}
		if local && strings.TrimSpace(q.Get("query")) != "" {
			br.q.Filter.Query = strings.TrimSpace(q.Get("query"))
		}
		var scoped bool
		br.q.Filter, scoped = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
		facetCtx := ctx
		if scoped {
			facetCtx = frontend.WithLibraryVisibilityScope(ctx, br.q.Filter)
		}
		filter, err := s.browseSelection(facetCtx, pr, br)
		if err != nil {
			return nil, err
		}
		buckets, err := s.firstCharacter(facetCtx, filter)
		if err != nil {
			return nil, err
		}
		vals = append(vals, buckets...)
	}
	if len(types) == 1 {
		return vals, nil
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i].Key < vals[j].Key })
	merged := vals[:0]
	for _, val := range vals {
		if n := len(merged); n > 0 && merged[n-1].Key == val.Key {
			merged[n-1].Count += val.Count
		} else {
			merged = append(merged, val)
		}
	}
	return merged, nil
}

// Retain raw parameter order because group operators apply to adjacent rules.
func jumpFastKey(sectionID, bucket, raw string) string {
	var params []string
	grouped := false
	for _, pair := range strings.Split(raw, "&") {
		key, _, _ := strings.Cut(pair, "=")
		key, _ = url.QueryUnescape(key)
		switch strings.ToLower(key) {
		case "", "firstcharacter", "x-plex-container-start", "x-plex-container-size", "x-plex-token":
			continue
		case "push", "pop", "or", "and":
			grouped = true
		}
		params = append(params, pair)
	}
	if grouped {
		params = append([]string{"push=1"}, params...)
		params = append(params, "pop=1")
	}
	params = append(params, "firstCharacter="+url.QueryEscape(bucket))
	return "/library/sections/" + sectionID + "/all?" + strings.Join(params, "&")
}

// ---------------------------------------------------------------------------
// On deck, recently added, recently viewed

// inProgressTitles loads the user's in-progress items and next episodes.
func (s *Server) inProgressTitles(ctx context.Context, pr *Request, t frontend.MediaType, limit int) ([]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
	return s.continueExperience(pr).InProgress(ctx, pr.User, t, limit)
}

// kindItemsBatch resolves plugin rating keys in one batched Experience read
// when TitleBatchReader is available, avoiding per-item plugin queries on
// play-queue, playlist, hub, and history list paths. Falls back to per-item
// kindItem only for minimal test doubles that do not implement BatchTitles.
func (s *Server) kindItemsBatch(ctx context.Context, pr *Request, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.Title {
	if len(keys) == 0 || s.exp() == nil {
		return nil
	}
	markHomePluginRead(ctx)
	var viewer *frontend.Viewer
	if pr != nil {
		viewer = pr.User
	}
	if batch, ok := s.exp().(frontend.TitleBatchReader); ok {
		titles, err := batch.BatchTitles(ctx, viewer, keys)
		if err != nil || len(titles) == 0 {
			return nil
		}
		out := make(map[frontend.RatingKey]frontend.Title, len(titles))
		for _, t := range titles {
			if t.LibraryID != 0 {
				sec, ok := s.sectionForLibraryCtx(ctx, t.LibraryID)
				if !ok || !s.canSeeSectionCtx(ctx, viewer, sec.ID) {
					continue
				}
			}
			out[t.Key] = t
		}
		return out
	}
	noExpandCtx := frontend.WithNoContainerExpand(ctx)
	out := make(map[frontend.RatingKey]frontend.Title, len(keys))
	for _, k := range keys {
		if _, seen := out[k]; seen {
			continue
		}
		if t, err := s.kindItem(noExpandCtx, pr, k); err == nil && t != nil {
			out[k] = *t
		}
	}
	return out
}

// getTitles fetches titles concurrently, preserving order and skipping
// failures.
func (s *Server) getTitles(ctx context.Context, keys []frontend.RatingKey) []frontend.Title {
	if len(keys) == 0 {
		return nil
	}
	var pr *Request
	if ctx != nil {
		pr = FromContext(ctx)
	}
	var catalogKeys, pluginKeys []frontend.RatingKey
	for _, k := range keys {
		if s.isExpKindKey(k) {
			pluginKeys = append(pluginKeys, k)
		} else {
			catalogKeys = append(catalogKeys, k)
		}
	}
	var pluginGot map[frontend.RatingKey]frontend.Title
	if len(pluginKeys) > 0 {
		pluginGot = s.kindItemsBatch(ctx, pr, pluginKeys)
	}
	if ctx != nil && ctx.Value(storedPolicyKey{}) != nil {
		if cached, ok := s.catalog().(frontend.CachedTitleBatchReader); ok {
			got := s.cachedListingTitles(ctx, cached, catalogKeys)
			if len(got) == 0 && len(pluginGot) == 0 {
				return nil
			}
			out := make([]frontend.Title, 0, len(got)+len(pluginGot))
			seen := map[frontend.RatingKey]bool{}
			for _, k := range keys {
				if seen[k] {
					continue
				}
				seen[k] = true
				if s.isExpKindKey(k) {
					if t, ok := pluginGot[k]; ok {
						out = append(out, t)
					}
					continue
				}
				if t, ok := got[k]; ok {
					out = append(out, t)
				}
			}
			return out
		}
	}
	if len(catalogKeys) == 0 {
		if len(pluginGot) == 0 {
			return nil
		}
		out := make([]frontend.Title, 0, len(keys))
		for _, k := range keys {
			if t, ok := pluginGot[k]; ok {
				out = append(out, t)
			}
		}
		return out
	}
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok && len(catalogKeys) > 4 {
		// Read the stored titles in batches first, cached exactly as Get
		// reads them (detail time included): each Get below then finds its
		// title in the catalogue's title cache instead of reading it and its
		// facts alone (a 3000-item playlist read 2,810 titles one by one).
		pre.PreloadStored(ctx, catalogKeys)
	}
	res := make([]*frontend.Title, len(keys))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, k := range keys {
		if s.isExpKindKey(k) {
			if t, ok := pluginGot[k]; ok {
				cp := t
				res[i] = &cp
			}
			continue
		}
		if s.catalog() == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if t, err := s.catalog().Get(ctx, k); err == nil && t != nil {
				res[i] = t
			}
		}()
	}
	wg.Wait()
	out := make([]frontend.Title, 0, len(keys))
	for _, t := range res {
		if t != nil {
			out = append(out, *t)
		}
	}
	return out
}

type localLibraryTitleReader interface {
	LocalLibraryTitles(context.Context, frontend.Filter, []frontend.RatingKey) (map[frontend.RatingKey]frontend.Title, error)
}

func (s *Server) cachedListingTitles(ctx context.Context, cached frontend.CachedTitleBatchReader, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.Title {
	scope, local := localLibraryScope(ctx)
	reader, ok := s.catalog().(localLibraryTitleReader)
	if local && ok {
		var roots, children []frontend.RatingKey
		for _, key := range keys {
			switch key.Kind() {
			case frontend.KindMovie, frontend.KindShow:
				roots = append(roots, key)
			default:
				children = append(children, key)
			}
		}
		out := make(map[frontend.RatingKey]frontend.Title, len(keys))
		if len(roots) > 0 {
			rows, err := reader.LocalLibraryTitles(ctx, frontend.Filter{CatalogueSources: scope.CatalogueSources}, roots)
			if err != nil {
				return nil
			}
			maps.Copy(out, rows)
		}
		if len(children) > 0 {
			rows, err := cached.CachedGetMany(ctx, children)
			if err != nil {
				return nil
			}
			maps.Copy(out, rows)
		}
		return out
	}
	if len(keys) == 0 {
		return nil
	}
	rows, err := cached.CachedGetMany(ctx, keys)
	if err != nil {
		return nil
	}
	return rows
}

func (s *Server) sectionOnDeck(w http.ResponseWriter, r *http.Request, sec Section) {
	ctx := r.Context()
	pr := FromContext(ctx)
	_, size := pr.pageOf(0)
	items, state := s.inProgressTitles(ctx, pr, sec.Type, s.saferFetchCount(pr.User, min(size, 50)))
	items = s.filterSectionMembers(ctx, sec, items)
	sort.SliceStable(items, func(i, j int) bool {
		a, b := state[items[i].Key].UpdatedAt, state[items[j].Key].UpdatedAt
		if a.Equal(b) {
			return items[i].Key < items[j].Key
		}
		return a.After(b)
	})
	mc := s.sectionContainer(sec)
	mc.Title2 = "On Deck"
	mc.Mixed = model.Ptr(true)
	mc.Metadata = s.onDeckItems(ctx, pr, items, state, false, false)
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func (s *Server) handleOnDeck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	if r.URL.Path == "/hubs/home/onDeck" && !s.homeContinueEnabled(ctx, pr) {
		mc := libraryContainer()
		mc.Mixed = model.Ptr(true)
		mc.SetPage(pr.Start, 0)
		s.write(w, r, mc)
		return
	}
	pendingVisible := false
	if pr.Start == 0 && pr.User != nil {
		if pending, ok := s.state().(frontend.PendingWatchState); ok {
			pendingVisible = pending.HasPendingWatch(pr.User.ID)
		}
	}
	customOrder := false
	if s.episodeOrder() != nil {
		custom, err := s.episodeOrder().Customized(ctx, pr.User)
		customOrder = custom || err != nil
	}
	vis := frontend.Visibility{Policy: s.policy()}
	hideSpecials, seasonExceptions := vis.IndexedSeasonPolicy(ctx)
	if paged, ok := s.catalog().(frontend.OnDeckPageCatalog); ok && pr.User != nil && !pendingVisible && !customOrder && !seasonExceptions {
		_, size := pr.pageOf(0)
		filter, _, err := s.plexListingFilter(ctx, pr.User, frontend.Filter{}, "", false)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		movieFilter, movieNone, err := s.plexListingFilter(ctx, pr.User, frontend.Filter{}, frontend.TypeMovie, true)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		epFilter, epNone, err := s.plexListingFilter(ctx, pr.User, frontend.Filter{HideSpecialsInIndex: hideSpecials}, frontend.TypeEpisode, true)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		movieAllowed, episodeAllowed := false, false
		for _, section := range s.userSections(pr.User) {
			movieAllowed = movieAllowed || !movieNone && section.Type == frontend.TypeMovie
			episodeAllowed = episodeAllowed || !epNone && section.Type == frontend.TypeShow
		}
		if !movieAllowed && !episodeAllowed {
			mc := libraryContainer()
			mc.SetPage(pr.Start, 0)
			s.write(w, r, mc)
			return
		}
		if !movieAllowed {
			filter.Type = frontend.TypeEpisode
		}
		if !episodeAllowed {
			filter.Type = frontend.TypeMovie
		}
		epChild := epFilter
		epFilter.ChildVisibility = &epChild
		filter.ChildVisibility = &epChild
		filter.MovieFilter = &movieFilter
		filter.EpisodeFilter = &epFilter
		// The deck is bounded by PMS's OnDeckLimit; a page past it is
		// empty and still carries the bounded total.
		start := max(pr.Start, 0)
		size = max(min(size, plexOnDeckLimit-start), 0)
		page, err := paged.OnDeckPageSince(ctx, pr.User.ID, start, size, filter, r.URL.Path == "/hubs/home/onDeck", s.onDeckSince())
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		page.Total = min(page.Total, plexOnDeckLimit)
		state := s.stateFor(ctx, pr, page.Items)
		for key, anchor := range page.Anchors {
			status := state[key]
			if status.LastViewedAt.Before(anchor.LastViewedAt) {
				status.LastViewedAt = anchor.LastViewedAt
			}
			if status.UpdatedAt.Before(anchor.UpdatedAt) {
				status.UpdatedAt = anchor.UpdatedAt
			}
			state[key] = status
		}
		mc := libraryContainer()
		mc.Mixed = model.Ptr(true)
		mc.Metadata = s.onDeckItems(ctx, pr, page.Items, state, r.URL.Path == "/hubs/home/onDeck", true)
		if r.URL.Query().Get("includeMeta") == "1" {
			mc.Meta = &model.Meta{}
			for _, section := range s.userSections(pr.User) {
				mc.Meta.Type = append(mc.Meta.Type, s.metaType(section, section.Type, ""))
			}
		}
		mc.Size = len(mc.Metadata)
		mc.SetPage(pr.Start, page.Total)
		s.write(w, r, mc)
		return
	}
	items, state := s.continueExperience(pr).Row(ctx, pr.User, "", 200)
	if r.URL.Path == "/hubs/home/onDeck" {
		episodes := items[:0]
		for _, item := range items {
			if item.Type == frontend.TypeEpisode {
				episodes = append(episodes, item)
			}
		}
		items = episodes
	}
	// Page before rendering: the row holds up to 200 titles and a full
	// On Deck render costs statements per title. The filter is the one the
	// render applies, so the total and the page are what rendering the
	// whole row and slicing it produced.
	items = s.onDeckWindowed(items, state)
	items = s.takeVisible(ctx, pr.User, items, len(items))
	admitCtx := s.withSeriesRows(withStoredPolicy(ctx), pr.User, items)
	admitCtx = prepareProgressVisibility(admitCtx, frontend.Visibility{Policy: s.policy()}, pr.User, items)
	items = s.openableTitles(admitCtx, pr.User, items, shelfContainsAll(ctx, items))
	items = items[:min(len(items), plexOnDeckLimit)]
	total := len(items)
	start := min(max(pr.Start, 0), total)
	_, size := pr.pageOf(0)
	end := start + min(max(size, 0), total-start)
	items = items[start:end]
	mc := libraryContainer()
	mc.Mixed = model.Ptr(true)
	mc.Metadata = s.onDeckItems(ctx, pr, items, state, r.URL.Path == "/hubs/home/onDeck", true)
	if r.URL.Query().Get("includeMeta") == "1" {
		mc.Meta = &model.Meta{}
		for _, section := range s.userSections(pr.User) {
			mc.Meta.Type = append(mc.Meta.Type, s.metaType(section, section.Type, ""))
		}
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(start, total)
	s.write(w, r, mc)
}

// onDeckItems renders On Deck the way PMS does: movies as list items,
// episodes in full (tag ids, Guid, Rating, streams), with the section key on
// the home route and the section UUID on the other routes.
func (s *Server) onDeckItems(ctx context.Context, pr *Request, items []frontend.Title, state map[frontend.RatingKey]frontend.WatchStatus, home, batchVersions bool) []model.Metadata {
	ctx = reqmemo.WithPageSnapshot(ctx)
	items = s.takeVisible(ctx, pr.User, items, len(items))
	md := s.renderTitles(ctx, pr, items, renderOpts{detail: true, media: true, detailEpisodes: true, state: state, progress: true, batchOnDeckVersions: batchVersions, onDeck: true})
	for i := range md {
		md[i].Guid = nil
		md[i].GuidLead = nil
		md[i].Producer = nil
		md[i].SetOnDeckOrder()
		md[i].AllowSync = model.Ptr(s.downloadsAllowed(pr.User) && isPlayable(frontend.MediaType(md[i].Type)))
		if !home {
			md[i].LibrarySectionKey = ""
			if sec, ok := s.sectionByIDCtx(ctx, md[i].LibrarySectionID); ok {
				md[i].LibrarySectionUUID = sec.UUID
			}
		}
	}
	return md
}

type onDeckVersionCandidatePreloader interface {
	WithOnDeckVersionCandidates(context.Context, []frontend.Title) context.Context
}

func (s *Server) withOnDeckVersionCandidates(ctx context.Context, pr *Request, items []frontend.Title) context.Context {
	pre, ok := s.svc().variants.(onDeckVersionCandidatePreloader)
	if !ok || pr.User == nil || len(items) < 2 {
		return ctx
	}
	now := s.now()
	var playable []frontend.Title
	for _, title := range items {
		if !isPlayable(title.Type) || s.isExpKindKey(title.Key) ||
			!s.host.FutureRelease(ctx, title, now).IsZero() {
			continue
		}
		caps := s.clientCapsForKey(pr, title.Key)
		if caps.Protocol == "plex" && !caps.Download {
			playable = append(playable, title)
		}
	}
	return pre.WithOnDeckVersionCandidates(ctx, playable)
}

func (s *Server) sectionRecentlyViewed(w http.ResponseWriter, r *http.Request, sec Section) {
	ctx := r.Context()
	pr := FromContext(ctx)
	ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	_, local := localLibraryScope(ctx)
	if local {
		ctx = withStoredPolicy(ctx)
	}
	mc := s.sectionContainer(sec)
	mc.Title2 = "Recently Viewed"
	if s.state() != nil && pr.User != nil {
		recent := s.exp().NewRecent(frontend.RecentOptions{Visibility: s.sectionVisibility(ctx, sec), Unrestricted: func(u *frontend.User) bool { return !s.viewerRestricted(u) }})
		history := s.state().History
		if settings, ok := s.state().(frontend.RecentlyViewedSettingsState); ok {
			history = settings.RecentlyViewedSettings
		}
		items, err := recent.Viewed(ctx, pr.User, sec.ID, history, s.getTitles, func(t frontend.MediaType) (int, bool) {
			if titleInSectionType(t, sec.Type) {
				return sec.ID, true
			}
			return 0, false
		})
		if err == nil {
			items = s.filterSectionMembers(ctx, sec, items)
			opts := renderOpts{media: true}
			if local {
				vis := s.sectionVisibility(ctx, sec)
				opts.vis, opts.section = &vis, &sec
			}
			mc.Metadata = s.renderTitles(ctx, pr, items, opts)
		}
	}
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func (s *Server) handleRecentlyAdded(w http.ResponseWriter, r *http.Request) {
	ctx := frontend.WithExactListingTotal(r.Context())
	pr := FromContext(ctx)
	_, size := pr.pageOf(0)
	size = min(size, 200)
	var items []frontend.Title
	rq := r.URL.Query()
	unwatched := false
	if rq.Has("unwatched") {
		raw := strings.TrimPrefix(rq.Get("unwatched"), "+")
		if raw == "" {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		for _, ch := range raw {
			if ch != '0' && ch != '1' {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
		if strings.TrimLeft(raw, "0") != "" && strings.TrimLeft(raw, "0") != "1" {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		unwatched = strings.TrimLeft(raw, "0") == "1"
	}
	// Plex leaves an unknown or combined type unfiltered, and it does not
	// apply contentDirectoryID or pinnedContentDirectoryID on this route.
	// sectionID still selects one library. KnownAddedDate drops titles whose
	// release or air date is missing or still in the future.
	// personal=1 requests "Other Videos" (personal media libraries), which
	// Ether does not host; returning empty avoids duplicating movies in tools
	// such as Tautulli that query movie and other_video separately.
	if rq.Get("personal") == "1" {
		mc := libraryContainer()
		mc.Title1 = "Recently Added"
		mc.Mixed = model.Ptr(true)
		mc.SetPage(max(pr.Start, 0), 0)
		s.write(w, r, mc)
		return
	}
	wantType := typeFromParam(rq.Get("type"))
	wantSection, _ := strconv.Atoi(rq.Get("sectionID"))
	var selected []Section
	hasKind := false
	for _, sec := range s.browsableSections(r.Context(), pr) {
		mixedType := wantSection == sec.ID && sec.Mixed && (wantType == frontend.TypeMovie || wantType == frontend.TypeShow)
		if wantSection > 0 && sec.ID != wantSection || wantType != "" && wantType != sec.Type && !mixedType {
			continue
		}
		selected = append(selected, sec)
		if isKindSection(sec) {
			hasKind = true
		}
	}
	if len(selected) == 0 && monitoringOnlyClient(pr) {
		mc := libraryContainer()
		mc.Title1 = "Recently Added"
		mc.Mixed = model.Ptr(true)
		mc.SetPage(max(pr.Start, 0), 0)
		s.write(w, r, mc)
		return
	}
	if len(selected) == 1 && (hasKind || s.sectionHasLibraryScope(ctx, selected[0], pr.User)) && s.exp() != nil {
		sec := selected[0]
		ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
		_, local := localLibraryScope(ctx)
		_, pageSize := pr.pageOf(0)
		if r.URL.Path != "/library/recentlyAdded" {
			pageSize = size
		}
		req := frontend.ItemQuery{
			Filter: frontend.Filter{KnownAddedDate: true, SaferPlexRating: s.plexMetaOn()},
			Sort:   frontend.SortAdded,
			Desc:   true,
			Offset: max(pr.Start, 0),
			Limit:  pageSize,
		}
		if pageSize == 0 {
			req.Limit = 1
		}
		kind := sec.Type
		if sec.Mixed && wantType != "" {
			kind = wantType
			req.Types = []frontend.MediaType{kind}
		}
		if unwatched {
			w := false
			req.Watched = &w
		}
		if r.URL.Path == "/library/recentlyAdded" && sec.PluginID == "" && kind == frontend.TypeShow {
			req.Recursive = true
			req.Types = []frontend.MediaType{frontend.TypeEpisode}
		}
		if local && !req.Recursive {
			req.Filter.KnownAddedDate = false
			req.Filter.LocalFileAdded = true
		}
		page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), req)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		mc := libraryContainer()
		mc.Title1 = "Recently Added"
		mc.Mixed = model.Ptr(true)
		opts := renderOpts{media: true, availabilityInSQL: true}
		if local {
			vis := s.sectionVisibility(ctx, sec)
			opts.vis, opts.section = &vis, &sec
			opts.membershipChecked = !req.Recursive
		}
		if pageSize == 0 {
			page.Items = nil
		}
		mc.Metadata = s.renderTitles(ctx, pr, page.Items, opts)
		mc.Size = len(mc.Metadata)
		mc.SetPage(max(pr.Start, 0), page.Total)
		s.write(w, r, mc)
		return
	}
	if !hasKind {
		if paged, ok := s.catalog().(frontend.RecentPageCatalog); ok && r.URL.Path == "/library/recentlyAdded" {
			_, pageSize := pr.pageOf(0)
			q := frontend.BrowseQuery{Filter: frontend.Filter{KnownAddedDate: true, SaferPlexRating: s.plexMetaOn()}, Sort: frontend.SortAdded, Desc: true, Offset: max(pr.Start, 0), Limit: pageSize}
			if pr.User != nil && unwatched {
				q.Filter.Group = &frontend.FilterGroup{Unwatched: &unwatched, UserID: pr.User.ID}
			}
			movieFilter, movieNone, err := s.plexListingFilter(ctx, pr.User, q.Filter, frontend.TypeMovie, true)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			epFilter, epNone, err := s.plexListingFilter(ctx, pr.User, q.Filter, frontend.TypeEpisode, true)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			var kinds []frontend.MediaType
			for _, sec := range selected {
				kind := sec.Type
				if kind == frontend.TypeShow {
					kind = frontend.TypeEpisode
				}
				if kind == frontend.TypeMovie && movieNone || kind == frontend.TypeEpisode && epNone {
					continue
				}
				kinds = append(kinds, kind)
			}
			epChild := epFilter
			epFilter.ChildVisibility = &epChild
			q.Filter.ChildVisibility = &epChild
			q.Filter.MovieFilter = &movieFilter
			q.Filter.EpisodeFilter = &epFilter
			page, err := paged.RecentPage(ctx, q, kinds)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			mc := libraryContainer()
			mc.Title1 = "Recently Added"
			mc.Mixed = model.Ptr(true)
			mc.Metadata = s.renderTitles(ctx, pr, page.Items, renderOpts{media: true})
			mc.Size = len(mc.Metadata)
			mc.SetPage(pr.Start, page.Total)
			s.write(w, r, mc)
			return
		}
	}
	seenKeys := map[frontend.RatingKey]bool{}
	browseCtx := ctx
	if r.URL.Path == "/hubs/home/recentlyAdded" {
		browseCtx = frontend.WithPlexHomeRecentlyAdded(ctx)
	}
	appendUnique := func(batch []frontend.Title) {
		for _, item := range batch {
			if seenKeys[item.Key] {
				continue
			}
			seenKeys[item.Key] = true
			items = append(items, item)
		}
	}
	for _, sec := range selected {
		if isKindSection(sec) && s.exp() != nil {
			req := frontend.ItemQuery{
				Filter:  frontend.Filter{KnownAddedDate: true, SaferPlexRating: s.plexMetaOn()},
				Sort:    frontend.SortAdded,
				Desc:    true,
				Limit:   200,
				NoTotal: true,
			}
			if unwatched {
				w := false
				req.Watched = &w
			}
			if r.URL.Path == "/library/recentlyAdded" && sec.Type == frontend.TypeShow && sec.PluginID == "" {
				req.Recursive = true
				req.Types = []frontend.MediaType{frontend.TypeEpisode}
			}
			page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), req)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			appendUnique(page.Items)
			continue
		}
		q := frontend.BrowseQuery{Filter: frontend.Filter{Type: sec.Type, KnownAddedDate: true, SaferPlexRating: s.plexMetaOn()}, Sort: frontend.SortAdded, Desc: true, Limit: 200}
		if r.URL.Path == "/library/recentlyAdded" && sec.Type == frontend.TypeShow {
			q.Filter.Type = frontend.TypeEpisode
		}
		if unwatched && pr.User != nil {
			q.Filter.Group = &frontend.FilterGroup{Unwatched: &unwatched, UserID: pr.User.ID}
		}
		filter, none, err := s.plexListingFilter(ctx, pr.User, q.Filter, q.Filter.Type, true)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if none {
			continue
		}
		q.Filter = filter
		if q.Filter.Type == frontend.TypeEpisode {
			child := q.Filter
			q.Filter.ChildVisibility = &child
		}
		page, err := s.catalogBrowse(browseCtx, q)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		appendUnique(s.openableTitles(withStoredPolicy(ctx), pr.User, page.Items, shelfContainsAll(ctx, page.Items)))
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].DateAdded(s.now()).After(items[j].DateAdded(s.now()))
	})
	total := min(len(items), 200)
	start := min(max(pr.Start, 0), total)
	end := start + min(size, total-start)
	items = items[start:end]
	mc := libraryContainer()
	mc.Title1 = "Recently Added"
	mc.Mixed = model.Ptr(true)
	mc.Metadata = s.renderTitles(ctx, pr, items, renderOpts{media: true, availabilityInSQL: true})
	mc.Size = len(mc.Metadata)
	mc.SetPage(start, total)
	s.write(w, r, mc)
}

// handleLibraryAll is /library/all?type=N across sections.
func (s *Server) handleLibraryAll(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("guid") {
		s.libraryByGUID(w, r, nil)
		return
	}
	t := typeFromParam(q.Get("type"))
	sec, ok := s.sectionFor(t)
	pr := FromContext(r.Context())
	if !ok || t == "" || sec.hiddenFrom(pr) || !s.canSeeSection(pr.User, sec.ID) {
		s.write(w, r, libraryContainer())
		return
	}
	s.sectionList(w, r, sec, "all")
}
