package mediabrowser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	kitsort "github.com/braedonsaunders/ether/internal/frontend/kit/sort"
)

const maxClientLogUploads = 4

func (i *instance) clientCompatibilityRoutes() error {
	for _, entry := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/Items/Suggestions", i.suggestions},
		{"/Users/{userId}/Items/Suggestions", i.suggestions},
		{"/Items/Filters", i.queryFilters}, {"/Items/Filters2", i.queryFilters},
		{"/Shows/Upcoming", i.upcomingEpisodes},
		{"/Videos/{id}/AdditionalParts", i.additionalParts},
		{"/Items/{id}/theme.m4a", i.themeStream},
		{"/Items/{id}/ThemeMedia", i.themeMedia}, {"/Items/{id}/ThemeSongs", i.themeMedia}, {"/Items/{id}/ThemeVideos", i.themeMedia},
		{"/Users/{userId}/Items/{id}/ThemeMedia", i.themeMedia}, {"/Users/{userId}/Items/{id}/ThemeSongs", i.themeMedia}, {"/Users/{userId}/Items/{id}/ThemeVideos", i.themeMedia},
		{"/Items/{id}/PlaybackInfo", i.playbackInfo},
		{"/Localization/Options", i.emptyOptionalArray},
		{"/Localization/Cultures", i.cultures},
		{"/System/WakeOnLanInfo", i.emptyOptionalArray},
		{"/System/Configuration/Encoding", i.encodingOptions},
		{"/Users/{userId}/HomeSections", i.homeSections},
		{"/Artists", i.artists(false)}, {"/Artists/AlbumArtists", i.artists(true)},
		{"/Artists/{name}", i.artistByName},
		{"/Items/{id}/InstantMix", i.emptyItemCompanions},
		{"/LiveTv/Timers", i.emptyOptionalItems}, {"/LiveTv/SeriesTimers", i.emptyOptionalItems},
		{"/LiveTv/Recordings/Folders", i.emptyOptionalItems},
		{"/Years", i.years},
		{"/Years/{year}", i.year},
		{"/UserItems/{id}/UserData", i.userItemData},
		{"/Users/{userId}/Items/{id}/UserData", i.userItemData},
	} {
		if err := i.router.Handle("GET", entry.path, entry.handler); err != nil {
			return err
		}
	}
	if i.protocol == "jellyfin" {
		if err := i.router.Handle("POST", "/ClientLog/Document", http.HandlerFunc(i.clientLogDocument)); err != nil {
			return err
		}
		if err := i.router.Handle("GET", "/Ether/WebExtras", http.HandlerFunc(i.webExtras)); err != nil {
			return err
		}
	}
	if err := i.router.Handle("DELETE", "/Videos/ActiveEncodings", http.HandlerFunc(i.stopEncoding)); err != nil {
		return err
	}
	if i.protocol != "emby" {
		return nil
	}
	for _, entry := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/Items/Prefixes", i.itemPrefixes},
		{"/Genres/{name}", i.facetByName("genre")},
		{"/MusicGenres/{name}", i.facetByName("musicgenre")},
		{"/Studios/{name}", i.facetByName("studio")},
	} {
		if err := i.router.Handle(http.MethodGet, entry.path, entry.handler); err != nil {
			return err
		}
	}
	return i.router.Handle(http.MethodPost, "/Videos/ActiveEncodings/Delete", http.HandlerFunc(i.stopEncoding))
}

// encodingOptions exposes the media browsers' encoding configuration with
// software defaults. Ether manages its encoders through its own settings.
func (i *instance) encodingOptions(w http.ResponseWriter, r *http.Request) {
	if v, _, err := i.viewer(r); err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	jsonReply(w, map[string]any{
		"EncodingThreadCount":                -1,
		"EnableFallbackFont":                 false,
		"EnableAudioVbr":                     false,
		"DownMixAudioBoost":                  2,
		"DownMixStereoAlgorithm":             "None",
		"MaxMuxingQueueSize":                 2048,
		"EnableThrottling":                   false,
		"ThrottleDelaySeconds":               180,
		"EnableSegmentDeletion":              false,
		"SegmentKeepSeconds":                 720,
		"HardwareAccelerationType":           "none",
		"EnableTonemapping":                  false,
		"EnableVppTonemapping":               false,
		"EnableVideoToolboxTonemapping":      false,
		"TonemappingAlgorithm":               "bt2390",
		"TonemappingMode":                    "auto",
		"TonemappingRange":                   "auto",
		"TonemappingDesat":                   0,
		"TonemappingPeak":                    100,
		"TonemappingParam":                   0,
		"VppTonemappingBrightness":           16,
		"VppTonemappingContrast":             1,
		"H264Crf":                            23,
		"H265Crf":                            28,
		"DeinterlaceDoubleRate":              false,
		"DeinterlaceMethod":                  "yadif",
		"EnableDecodingColorDepth10Hevc":     true,
		"EnableDecodingColorDepth10Vp9":      true,
		"EnableDecodingColorDepth10HevcRext": false,
		"EnableDecodingColorDepth12HevcRext": false,
		"EnableEnhancedNvdecDecoder":         true,
		"PreferSystemNativeHwDecoder":        true,
		"EnableIntelLowPowerH264HwEncoder":   false,
		"EnableIntelLowPowerHevcHwEncoder":   false,
		"EnableHardwareEncoding":             false,
		"AllowHevcEncoding":                  false,
		"AllowAv1Encoding":                   false,
		"EnableSubtitleExtraction":           true,
		"HardwareDecodingCodecs":             []string{},
		"AllowOnDemandMetadataBasedKeyframeExtractionForExtensions": []string{"mkv"},
	})
}

// clientLogDocument accepts a client log upload the way Jellyfin 10.10
// does: authenticated, at most 1,000,000 bytes, answered with the stored
// file name. The host keeps the most recent uploads; one it cannot keep is
// still accepted, so a full disk never makes a client retry.
func (i *instance) clientLogDocument(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	const maxClientLogDocument = 1_000_000
	if r.ContentLength > maxClientLogDocument {
		http.Error(w, "Payload must be less than 1,000,000 bytes", http.StatusRequestEntityTooLarge)
		return
	}
	// Only a few uploads are held in memory at once; the rest are drained.
	keep := i.clientLogUploads.Add(1) <= maxClientLogUploads && i.host.KeepClientLog != nil
	defer i.clientLogUploads.Add(-1)
	var body bytes.Buffer
	var dst io.Writer = &body
	if !keep {
		dst = io.Discard
	}
	if _, err := io.Copy(dst, http.MaxBytesReader(w, r.Body, maxClientLogDocument)); err != nil {
		http.Error(w, "Payload must be less than 1,000,000 bytes", http.StatusRequestEntityTooLarge)
		return
	}
	dev := device(r)
	client := dev.Client
	if client == "" {
		client = "unknown-client"
	}
	name := "clientlog-" + clientLogNamePart(client) + "-" + time.Now().UTC().Format("20060102150405") + ".log"
	if keep {
		stored, err := i.host.KeepClientLog(r.Context(), frontend.ClientLog{
			Name: name, Client: client, Version: dev.Version, Viewer: v.Username, Body: body.Bytes(),
		})
		if err == nil {
			name = stored
		}
	}
	jsonReply(w, map[string]any{"FileName": name})
}

func clientLogNamePart(client string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(client) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0:
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	if s := strings.Trim(b.String(), "-"); s != "" {
		return s
	}
	return "client"
}

func (i *instance) queryFilters(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	shelf, personal := i.personalFacetShelf(r, v)
	// Every facet is read in full on the request's own context: a filter
	// list is never cut short by a timer. A facet the view does not offer
	// (not found, not available) is an empty list; any other failure fails
	// the reply instead of answering a list with categories missing.
	ctx := r.Context()
	read := func(kind string) ([]frontend.FacetValue, error) {
		var values []frontend.FacetValue
		var err error
		if personal {
			values, err = i.personalFacetValues(ctx, v, shelf, kind)
		} else if reader, ok := i.host.Experience.(frontend.FilterFacetReader); ok {
			values, err = reader.FilterFacets(ctx, v, device(r), facetView(r), kind)
		} else {
			values, err = i.host.Experience.Facets(ctx, v, device(r), facetView(r), kind)
		}
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) {
			return nil, nil
		}
		return values, err
	}
	// The five facets are independent reads; run them together.
	kinds := [...]string{"genre", "studio", "tag", "contentRating", "year"}
	var values [len(kinds)][]frontend.FacetValue
	var errs [len(kinds)]error
	var reads sync.WaitGroup
	for idx, kind := range kinds {
		reads.Go(func() {
			values[idx], errs[idx] = read(kind)
		})
	}
	reads.Wait()
	for idx, err := range errs {
		if err != nil {
			i.logFacetFailure(kinds[idx], err)
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	genres, studios := values[0], values[1]
	genreNames, studioNames, tags, ratings := []string{}, []string{}, []string{}, []string{}
	genreItems, studioItems := []any{}, []any{}
	for _, value := range genres {
		name := i.viewerGenre(r, value.Title)
		genreNames = append(genreNames, name)
		genreItems = append(genreItems, map[string]any{"Name": name, "Id": value.ID})
	}
	for _, value := range studios {
		studioNames = append(studioNames, value.Title)
		studioItems = append(studioItems, map[string]any{"Name": value.Title, "Id": value.ID})
	}
	for _, value := range values[2] {
		tags = append(tags, value.Title)
	}
	for _, value := range values[3] {
		ratings = append(ratings, contentrating.Prefixed(value.Title))
	}
	years := []int{}
	for _, value := range values[4] {
		if n, err := strconv.Atoi(value.Title); err == nil {
			years = append(years, n)
		}
	}
	result := map[string]any{"Genres": genreNames, "Studios": studioNames, "Tags": tags, "OfficialRatings": ratings, "Years": years}
	if strings.HasSuffix(strings.ToLower(r.URL.Path), "/items/filters2") {
		result["Genres"], result["Studios"] = genreItems, studioItems
		result["AudioLanguages"], result["SubtitleLanguages"] = []any{}, []any{}
	}
	jsonReply(w, result)
}

func (i *instance) upcomingEpisodes(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	q := itemQuery(r)
	q.Types = []frontend.MediaType{"episode"}
	q.Recursive = true
	q.SuppressExpand = true
	q.PluginScanLimit = 500
	q.ChildScanLimit = 500
	r = r.WithContext(frontend.WithLocalResponse(r.Context()))
	q.Sort, _ = kitsort.Order("PremiereDate")
	q.Desc = false
	now := i.host.BrowseClock().UTC().Truncate(24 * time.Hour)
	q.Filter.ReleasedFilters = []frontend.DateFilter{{Op: ">=", Unix: now.AddDate(0, 0, -1).Unix()}}
	if len(route.Query(r.URL.Query(), "Limit")) == 0 || q.Limit <= 0 {
		q.Limit = upcomingEpisodesMax
	} else if q.Limit > upcomingEpisodesMax {
		q.Limit = upcomingEpisodesMax
	}
	var page frontend.Page
	if parent := libraryParents(r); len(parent) > 0 {
		if len(parent) != 1 || parent[0] == "" {
			http.Error(w, "Bad Request", 400)
			return
		}
		if i.catchUpNoRelatedItems(w, r, parent[0], i.queryResult([]any{}, 0, q.Offset)) {
			return
		}
		// Jellyfin clients (Android TV's series page) scope Upcoming to the
		// series item id. A view id scopes it to that library instead.
		if key, e := ids.ParseRatingKeyGUID(parent[0]); e == nil {
			page, err = i.host.Experience.Children(r.Context(), v, device(r), key, q)
			if err == nil {
				i.nameChildSeries(r, v, key, &page)
			}
		} else if n, e := ids.ParseGUID(ids.View, parent[0]); e == nil {
			page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), ids.Decimal(n), q)
		} else {
			http.NotFound(w, r)
			return
		}
	} else {
		page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), "", q)
	}
	if err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		http.Error(w, "Unavailable", 503)
		return
	}
	if i.protocol == "jellyfin" {
		// Jellyfin counts the returned Upcoming page, after applying its limit.
		page.Total = len(page.Items)
	}
	i.page(w, r, v, page, q.Offset)
}

// upcomingEpisodesMax bounds one /Shows/Upcoming page. The premiere-date
// filter and sort run on the catalogue's release index, so the bound is a
// page size, not a scan limit.
const upcomingEpisodesMax = 100

func (i *instance) additionalParts(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.authorizedItemRequest(w, r, true); !ok {
		return
	}
	// Ether sources are complete editions, with no stacked additional files.
	jsonReply(w, i.queryResult([]any{}, 0, 0))
}

func (i *instance) themeStream(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	d, viewer, ok := i.authorizedTheme(w, r)
	if !ok {
		return
	}
	if i.host.Themes == nil {
		http.NotFound(w, r)
		return
	}
	owner := d.Title
	if owner.Key.Kind() == frontend.KindSeason || owner.Key.Kind() == frontend.KindEpisode {
		if show, ok := i.themeOwnerTitle(r, viewer, owner); ok {
			owner = show
		}
	}
	i.host.Themes.ServeTheme(w, r, owner)
}

// themeStreamPath names the static stream with the cached container's
// extension (mp3 from Plex's theme service, m4a from the fallback).
func themeStreamPath(r *http.Request, themeID, container string) string {
	prefix := ""
	if r != nil {
		prefix, _ = r.Context().Value(prefixKey{}).(string)
	}
	return prefix + "/Audio/" + themeID + "/stream." + container
}

func (i *instance) themeSourceDTO(r *http.Request, themeID, name, container string) map[string]any {
	relPath := "/Audio/" + themeID + "/stream." + container
	path := themeStreamPath(r, themeID, container)
	codec := "aac"
	if container == "mp3" {
		codec = "mp3"
	}
	media := frontend.MediaInfo{
		Container: container,
		Estimated: true,
		Streams: []frontend.StreamInfo{
			{Index: 0, Type: "audio", Codec: codec, Channels: 2, Default: true},
		},
	}
	source := i.mediaSourceDTO(themeID, media)
	source["Path"] = path
	source["Protocol"] = "File"
	source["SupportsDirectPlay"] = true
	source["SupportsDirectStream"] = true
	source["SupportsTranscoding"] = false
	source["IsRemote"] = false
	if i.protocol == "emby" {
		source["DirectStreamUrl"] = relPath
		i.embyMediaSourceDTO(source, themeID, media)
		delete(source, "ETag")
	} else if i.protocol == "jellyfin" {
		jellyfinMediaSourceShape(source, name)
	}
	i.mediaSourceDialect(source)
	return source
}

func (i *instance) themeSongDTO(r *http.Request, owner frontend.Title, themeID, container string) map[string]any {
	source := i.themeSourceDTO(r, themeID, owner.Title, container)
	item := map[string]any{
		"Id":                themeID,
		"ServerId":          i.info.ID,
		"ParentId":          ids.RatingKeyGUID(owner.Key),
		"Name":              owner.Title,
		"Type":              "Audio",
		"MediaType":         "Audio",
		"Container":         container,
		"IsFolder":          false,
		"Path":              source["Path"],
		"UserData":          i.userDataDTO(themeID, frontend.WatchStatus{}),
		"ImageTags":         map[string]string{},
		"BackdropImageTags": []string{},
		"MediaSources":      []any{source},
		"MediaStreams":      source["MediaStreams"],
	}
	if i.protocol == "emby" {
		item["Etag"] = embyETag(themeID)
	} else {
		item["LocationType"] = "FileSystem"
		item["Etag"] = itemEtag(themeID)
	}
	return item
}

func (i *instance) themeMedia(w http.ResponseWriter, r *http.Request) {
	d, viewer, ok := i.authorizedThemeTarget(w, r)
	if !ok {
		return
	}
	inherit := queryBool(r, "InheritFromParent", false)
	owner := d.Title
	canSchedule := false
	switch d.Title.Key.Kind() {
	case frontend.KindShow:
		canSchedule = true
	case frontend.KindSeason, frontend.KindEpisode:
		if inherit {
			if show, ok := i.themeOwnerTitle(r, viewer, d.Title); ok {
				owner = show
				canSchedule = true
			}
		}
	}
	ownerID := ids.RatingKeyGUID(owner.Key)
	empty := i.queryResult([]any{}, 0, 0)
	empty["OwnerId"] = ownerID
	songs := empty
	container := ""
	if canSchedule && !strings.HasSuffix(strings.ToLower(r.URL.Path), "/themevideos") && i.host.Themes != nil {
		container = i.host.Themes.Theme(owner, true)
	}
	if container != "" {
		themeID := themeWireID(owner.Key)
		songs = i.queryResult([]any{i.themeSongDTO(r, owner, themeID, container)}, 1, 0)
		songs["OwnerId"] = ownerID
	}
	if strings.HasSuffix(strings.ToLower(r.URL.Path), "/thememedia") {
		jsonReply(w, map[string]any{"ThemeSongsResult": songs, "ThemeVideosResult": empty, "SoundtrackSongsResult": empty})
		return
	}
	jsonReply(w, songs)
}

// Stop only the authenticated device's broker session; a client-supplied
// deviceId must never select another viewer's encoder.
func (i *instance) stopEncoding(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	dev := device(r)
	devices := route.Query(r.URL.Query(), "deviceId")
	sessions := route.Query(r.URL.Query(), "playSessionId")
	if len(devices) != 1 || devices[0] == "" || len(sessions) != 1 || sessions[0] == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	// Jellyfin answers 204 whatever deviceId names: it only kills matching
	// jobs. Jellyfin for Android's native player sends an id that differs
	// from its WebView's header, and its SDK crashes the app on a 403. The
	// stop below stays scoped to the caller's own viewer and device.
	if dev.ID == "" {
		http.Error(w, "Forbidden", 403)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	err = frontend.StopAfterRequest(r.Context(), func(ctx context.Context) error {
		return i.host.Sessions.Stop(ctx, frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, sessions[0])
	})
	if err != nil && !errors.Is(err, frontend.ErrNotFound) {
		http.Error(w, "Unavailable", 503)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// No music libraries or DVR scheduler are advertised by this surface. These
// optional collection reads still have the standard empty query-result shape.
func (i *instance) emptyOptionalItems(w http.ResponseWriter, r *http.Request) {
	if v, _, err := i.viewer(r); err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	jsonReply(w, i.queryResult([]any{}, 0, queryInt(r, "StartIndex", 0)))
}
func (i *instance) emptyItemCompanions(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.authorizedItem(w, r); !ok {
		return
	}
	jsonReply(w, i.queryResult([]any{}, 0, 0))
}

// homeSections is the Emby home layout the native apps request at startup
// (GET /Users/{userId}/HomeSections, Emby Server 4.10+). A saved Designer
// page supplies the ordered shelves. Otherwise use the standard Emby layout.
// Known section types carry no DisplayText; the apps label them with their
// own localized strings. The viewer scope comes from i.viewer, which also
// rejects a {userId} that is not the caller.
func (i *instance) homeSections(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	items := []any{}
	add := func(sectionType, collectionID string) {
		section := map[string]any{"Id": homeSectionID(sectionType, collectionID), "SectionType": sectionType}
		if collectionID != "" {
			section["CollectionId"] = collectionID
		}
		items = append(items, section)
	}
	if i.hasDesignerHome() {
		shelves, whole := i.layoutPersonalShelves(r.Context(), v, device(r))
		if !whole {
			tellPartialHome(w)
		}
		for _, shelf := range shelves {
			switch shelf.row.Purpose {
			case frontend.RowContinue:
				add("Resume", "")
			case frontend.RowNextUp:
				add("NextUp", "")
			default:
				add("LatestMedia", shelf.wireID)
			}
		}
		add("SmallLibraryTiles", "")
		jsonReply(w, i.queryResult(items, len(items), 0))
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var latestExcludedGUIDs map[string]bool
	var redundant map[string]bool
	if stored, ok := i.storedUserConfig(r, v); ok {
		if raw, exists := stored["LatestItemsExcludes"]; exists {
			if list, ok := raw.([]any); ok {
				latestExcludedGUIDs = make(map[string]bool, len(list))
				for _, item := range list {
					if s, ok := item.(string); ok && s != "" {
						latestExcludedGUIDs[strings.ToLower(strings.ReplaceAll(s, "-", ""))] = true
					}
				}
			}
		} else {
			hidePlayed := true
			if hp, ok := stored["HidePlayedInLatest"].(bool); ok {
				hidePlayed = hp
			}
			redundant = i.redundantSubsetViews(r, v, views, hidePlayed)
		}
	} else {
		redundant = i.redundantSubsetViews(r, v, views, true)
	}
	add("SmallLibraryTiles", "")
	add("Resume", "")
	add("NextUp", "")
	for _, view := range views {
		if view.Type == "livetv" || view.Type == "boxsets" {
			continue
		}
		n, err := ids.ParseDecimal(view.ID)
		if err != nil || ids.PersonalView(n) {
			continue
		}
		if view.Type != "movie" && view.Type != "show" && view.KindKey == "" {
			continue
		}
		if redundant[view.ID] {
			continue
		}
		id, err := ids.GUID(ids.View, n)
		if err != nil {
			continue
		}
		if latestExcludedGUIDs[strings.ToLower(strings.ReplaceAll(id, "-", ""))] {
			continue
		}
		add("LatestMedia", id)
	}
	jsonReply(w, i.queryResult(items, len(items), 0))
}

// homeSectionID is a stable GUID-shaped id for one standard section. It is
// not an item id; nothing in Ether resolves it.
func homeSectionID(sectionType, collectionID string) string {
	sum := sha256.Sum256([]byte("ether.homesection." + sectionType + "." + collectionID))
	return hex.EncodeToString(sum[:16])
}

func (i *instance) emptyOptionalArray(w http.ResponseWriter, r *http.Request) {
	if v, _, err := i.viewer(r); err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	jsonReply(w, []any{})
}

// years lists the production years a filter can offer, from the same year
// facet /Items/Filters reads. Jellyfin Web and Swiftfin ask GET /Years to build
// their year filter; it must exist, not only the embedded Filters list.
func (i *instance) years(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", 50)
	if limit <= 0 {
		limit = 50
	}
	facets, err := i.host.Experience.Facets(r.Context(), v, device(r), facetView(r), "year")
	if err != nil {
		i.logFacetFailure("year", err)
		jsonReply(w, i.queryResult([]any{}, 0, offset))
		return
	}
	items := make([]any, 0, len(facets))
	for _, facet := range facets {
		n, e := strconv.Atoi(facet.Title)
		if e != nil {
			continue
		}
		id, e := ids.GUID(ids.View, int64(n))
		if e != nil {
			continue
		}
		items = append(items, map[string]any{"Name": facet.Title, "Id": id, "Type": "Year", "ServerId": i.info.ID, "ProductionYear": n})
	}
	jsonReply(w, i.queryResult(paging.Slice(items, offset, limit), len(items), offset))
}

// year answers GET /Years/{year} with the year item a client opened. Its items
// are reachable through /Items?Years=, which clients use for the listing.
func (i *instance) year(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	raw := r.PathValue("year")
	n, err := strconv.Atoi(raw)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	id, err := ids.GUID(ids.View, int64(n))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	jsonReply(w, map[string]any{"Name": raw, "Id": id, "Type": "Year", "ServerId": i.info.ID, "ProductionYear": n, "IsFolder": true})
}

// userItemData answers GET /UserItems/{id}/UserData, which Jellyfin Web reads
// for an item's played, favorite and resume state outside a full detail load.
func (i *instance) userItemData(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if parentID := themeParentID(r.PathValue("id")); parentID != "" {
		_, canonicalID, _, ok := i.lookupCachedTheme(r, v, parentID)
		if !ok {
			http.NotFound(w, r)
			return
		}
		jsonReply(w, i.userDataDTO(canonicalID, frontend.WatchStatus{}))
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := i.resolveItemKey(r, v, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := i.host.Experience.Item(i.identityContext(r), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key}); err != nil {
		http.NotFound(w, r)
		return
	}
	idsWire := ids.RatingKeyGUID(key)
	state, err := i.host.Experience.UserData(i.identityContext(r), v, []frontend.RatingKey{key})
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	jsonReply(w, i.userDataDTO(idsWire, state[key]))
}

func (i *instance) themePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	owner, canonicalID, container, ok := i.lookupCachedTheme(r, viewer, themeParentID(r.PathValue("id")))
	if !ok {
		http.NotFound(w, r)
		return
	}
	jsonReply(w, map[string]any{"MediaSources": []any{i.themeSourceDTO(r, canonicalID, owner.Title, container)}, "PlaySessionId": ""})
}

// writeThemeDetail answers GET /Items/{id} and GET /Users/{userId}/Items/{id}
// for a synthesized theme song GUID. Jellyfin Web fetches each playback item
// before opening its audio stream; without a detail response, playbackManager
// aborts with NO_MEDIA_ERROR ("Unable to find a valid media source to play.").
func (i *instance) writeThemeDetail(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, wireID string) bool {
	parentID := themeParentID(wireID)
	if parentID == "" {
		return false
	}
	owner, canonicalID, container, ok := i.lookupCachedTheme(r, viewer, parentID)
	if !ok {
		http.NotFound(w, r)
		return true
	}
	jsonReply(w, i.themeSongDTO(r, owner, canonicalID, container))
	return true
}

func (i *instance) writeThemeItemsByID(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer) bool {
	values := route.Query(r.URL.Query(), "Ids")
	if len(values) == 0 {
		return false
	}
	var parentIDs []string
	for _, value := range values {
		for _, id := range strings.Split(value, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			parentID := themeParentID(id)
			if parentID == "" {
				return false
			}
			parentIDs = append(parentIDs, parentID)
		}
	}
	if len(parentIDs) == 0 {
		return false
	}
	items := make([]any, 0, len(parentIDs))
	for _, parentID := range parentIDs {
		if owner, canonicalID, container, ok := i.lookupCachedTheme(r, viewer, parentID); ok {
			items = append(items, i.themeSongDTO(r, owner, canonicalID, container))
		}
	}
	offset := queryInt(r, "StartIndex", 0)
	limit := queryInt(r, "Limit", 50)
	i.replyItems(w, r, i.queryResult(paging.Slice(items, offset, limit), len(items), offset))
	return true
}

// Negative item GUIDs reserve a stateless audio identity separate from the
// positive catalogue key, while remaining UUID-shaped for native clients.
func themeWireID(key frontend.RatingKey) string { return ids.RatingKeyGUID(-key) }
func themeParentID(id string) string {
	key, err := ids.ParseRatingKeyGUID(id)
	if err != nil || key >= 0 {
		return ""
	}
	parent := -key
	switch parent.Kind() {
	case frontend.KindShow, frontend.KindSeason, frontend.KindEpisode:
		return ids.RatingKeyGUID(parent)
	}
	return ""
}

func themeShowKey(t frontend.Title) frontend.RatingKey {
	if t.Key.Kind() == frontend.KindShow {
		return t.Key
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if t.Key.Kind() == frontend.KindSeason && t.ParentKey.Kind() == frontend.KindShow {
		return t.ParentKey
	}
	if (t.Key.Kind() == frontend.KindSeason || t.Key.Kind() == frontend.KindEpisode) && !t.Key.Allocated() {
		if tmdb := t.Key.TMDB(); tmdb > 0 {
			return frontend.ShowKey(tmdb)
		}
	}
	return 0
}

func (i *instance) themeOwnerTitle(r *http.Request, viewer *frontend.Viewer, t frontend.Title) (frontend.Title, bool) {
	if t.Key.Kind() == frontend.KindShow {
		return t, true
	}
	showKey := themeShowKey(t)
	if showKey == 0 || i.host.ThemeTitle == nil {
		return frontend.Title{}, false
	}
	show, err := i.host.ThemeTitle(i.identityContext(r), viewer, showKey)
	if err != nil || show == nil {
		return frontend.Title{}, false
	}
	return *show, true
}

func (i *instance) lookupCachedTheme(r *http.Request, viewer *frontend.Viewer, parentID string) (frontend.Title, string, string, bool) {
	if parentID == "" || i.host.ThemeTitle == nil || i.host.Themes == nil {
		return frontend.Title{}, "", "", false
	}
	parentKey, err := ids.ParseRatingKeyGUID(parentID)
	if err != nil {
		return frontend.Title{}, "", "", false
	}
	title, err := i.host.ThemeTitle(i.identityContext(r), viewer, parentKey)
	if err != nil || title == nil {
		return frontend.Title{}, "", "", false
	}
	owner := *title
	if owner.Key.Kind() == frontend.KindSeason || owner.Key.Kind() == frontend.KindEpisode {
		if show, ok := i.themeOwnerTitle(r, viewer, owner); ok {
			owner = show
		}
	}
	container := i.host.Themes.Theme(owner, false)
	if container == "" {
		return frontend.Title{}, "", "", false
	}
	return owner, themeWireID(parentKey), container, true
}

func (i *instance) resolveThemeKey(r *http.Request, viewer *frontend.Viewer, rawID string) (frontend.RatingKey, bool) {
	key, err := i.resolveItemKey(r, viewer, rawID)
	return key, err == nil && key > 0
}

func (i *instance) authorizedTheme(w http.ResponseWriter, r *http.Request) (frontend.ItemDetail, *frontend.Viewer, bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return frontend.ItemDetail{}, nil, false
	}
	key, ok := i.resolveThemeKey(r, viewer, r.PathValue("id"))
	if !ok || i.host.ThemeTitle == nil {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, nil, false
	}
	title, err := i.host.ThemeTitle(i.identityContext(r), viewer, key)
	if err != nil || title == nil {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, nil, false
	}
	return frontend.ItemDetail{Title: *title}, viewer, true
}

func (i *instance) authorizedThemeTarget(w http.ResponseWriter, r *http.Request) (frontend.ItemDetail, *frontend.Viewer, bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return frontend.ItemDetail{}, nil, false
	}
	key, ok := i.resolveThemeKey(r, viewer, r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, nil, false
	}
	switch key.Kind() {
	case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindEpisode:
		if i.host.ThemeTitle == nil {
			http.NotFound(w, r)
			return frontend.ItemDetail{}, nil, false
		}
		title, err := i.host.ThemeTitle(i.identityContext(r), viewer, key)
		if err != nil || title == nil {
			http.NotFound(w, r)
			return frontend.ItemDetail{}, nil, false
		}
		return frontend.ItemDetail{Title: *title}, viewer, true
	default:
		if i.host.Experience == nil {
			http.NotFound(w, r)
			return frontend.ItemDetail{}, nil, false
		}
		d, err := i.host.Experience.Item(i.identityContext(r), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key})
		if err != nil {
			http.NotFound(w, r)
			return frontend.ItemDetail{}, nil, false
		}
		d.Title.Key = key
		return d, viewer, true
	}
}

// itemPrefixes answers GET /Items/Prefixes, the A-Z jump bar Emby Web draws
// beside a library list. Ether offers the full alphabet; picking a letter
// filters by NameStartsWith like any list.
func (i *instance) itemPrefixes(w http.ResponseWriter, r *http.Request) {
	if v, _, err := i.viewer(r); err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	out := make([]map[string]string, 0, 27)
	out = append(out, map[string]string{"Name": "#"})
	for c := 'A'; c <= 'Z'; c++ {
		out = append(out, map[string]string{"Name": string(c)})
	}
	jsonReply(w, out)
}
