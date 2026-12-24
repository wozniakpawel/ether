package mediabrowser

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	kitsort "github.com/braedonsaunders/ether/internal/frontend/kit/sort"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// showChildPageMax is the indexed window used when a show's season or
// episode list omits Limit. Jellyfin returns the whole list; this ceiling
// covers a long-running soap's seasons and one season's episodes without
// the silent page of 50 those routes used to apply.
const showChildPageMax = maxPageSize

// Bound response sizes and the offset window used by search and other
// endpoints that build a bounded result set.
const (
	maxPageSize   = 1000
	maxPageOffset = 10000
)

func queryNonnegativeInt(r *http.Request, name string, def int) int {
	v := route.Query(r.URL.Query(), name)
	if len(v) != 1 {
		return def
	}
	n, e := strconv.Atoi(v[0])
	if e != nil || n < 0 {
		return def
	}
	return n
}

func queryInt(r *http.Request, name string, def int) int {
	n := queryNonnegativeInt(r, name, def)
	switch name {
	case "StartIndex":
		return min(n, maxPageOffset)
	case "CategoryLimit":
		return min(n, recommendationCategoryMax)
	default:
		return min(n, maxPageSize)
	}
}
func (i *instance) userDataDTO(id string, st frontend.WatchStatus) map[string]any {
	data := map[string]any{"PlaybackPositionTicks": st.ViewOffset.Nanoseconds() / 100, "PlayCount": st.ViewCount, "Played": st.ViewCount > 0, "IsFavorite": st.IsFavorite, "PlayedPercentage": float64(0)}
	if st.Duration > 0 {
		data["PlayedPercentage"] = min(100, float64(st.ViewOffset)*100/float64(st.Duration))
	} else if st.Reading != nil && st.Reading.Fraction > 0 {
		data["PlayedPercentage"] = min(100, st.Reading.Fraction*100)
	}
	if !st.LastViewedAt.IsZero() {
		data["LastPlayedDate"] = wireTime(st.LastViewedAt)
	}
	if st.UserRating > 0 {
		data["Rating"] = st.UserRating
		if st.UserRating >= 7 {
			data["Likes"] = true
		} else if st.UserRating <= 3 {
			data["Likes"] = false
		}
	}
	if i.protocol == "jellyfin" {
		data["Key"] = dashedGUID(id)
		data["ItemId"] = id
	}
	return data
}

// mbItemType is the MediaBrowser item type for a title: the type the owning
// plugin kind's presentation declares for its level (MusicArtist, MusicAlbum,
// Audio, AudioBook, Book, PhotoAlbum, Photo) when it declares one, else the
// video projection movie/show/season/episode titles have always carried.
func mbItemType(t frontend.Title) string {
	if t.MBItemType != "" {
		return t.MBItemType
	}
	return map[frontend.MediaType]string{"movie": "Movie", "show": "Series", "season": "Season", "episode": "Episode", "boxset": "BoxSet"}[t.Type]
}

// mbIsBookItem reports whether title is a book/ebook item that must never be
// advertised with video/audio MediaSources or opened through A/V PlaybackInfo.
func mbIsBookItem(t frontend.Title) bool {
	return reading.IsBookTitle(t)
}

// mbDeclaredNonVideo reports whether the title's declared MediaBrowser type
// sits outside the video family, so video-shaped fields (SeriesId, SeasonId,
// a Video MediaType) must not be stamped on it.
func mbDeclaredNonVideo(t frontend.Title) bool {
	switch t.MBItemType {
	case "", "Movie", "Series", "Season", "Episode", "Video", "MusicVideo":
		return false
	}
	return true
}

// mbIsFolder follows the declared type's place in the MediaBrowser model:
// artists, albums and photo albums hold children; tracks, books and photos
// do not. Undeclared titles keep the projected show/season rule.
func mbIsFolder(t frontend.Title) bool {
	switch t.MBItemType {
	case "Series", "Season", "Folder", "MusicArtist", "MusicAlbum", "PhotoAlbum":
		return true
	case "Movie", "Episode", "Video", "MusicVideo", "Audio", "AudioBook", "Book", "Photo":
		return false
	}
	return t.Type == "show" || t.Type == "season" || t.Type == "boxset"
}

// mbMediaType is the MediaBrowser MediaType a leaf item carries: Audio for
// tracks and audiobooks, Book for books, Photo for photos, Video for the
// movie/episode/video leaves that carry video playback. Containers carry none.
func mbMediaType(t frontend.Title) (string, bool) {
	switch t.MBItemType {
	case "Video", "MusicVideo":
		return "Video", true
	case "Audio", "AudioBook":
		return "Audio", true
	case "Book":
		return "Book", true
	case "Photo":
		return "Photo", true
	case "Series", "Season", "Folder", "MusicArtist", "MusicAlbum", "PhotoAlbum":
		return "", false
	}
	if t.Type == "movie" || t.Type == "episode" {
		return "Video", true
	}
	return "", false
}

func (i *instance) itemDTO(r *http.Request, t frontend.Title, state frontend.WatchStatus) map[string]any {
	ctx := context.Background()
	var language string
	if r != nil {
		ctx, language = r.Context(), r.Header.Get("Accept-Language")
	}
	now := i.host.BrowseClock()
	summary, future := i.host.ReleaseSummary(ctx, t, now, language)
	if summary != t.Summary {
		boundary := future
		if boundary.IsZero() {
			boundary = now.Add(time.Minute)
			if t.HomeReleased.After(now) && t.HomeReleased.Before(boundary) {
				boundary = t.HomeReleased
			}
		}
		responseexpiry.Note(ctx, boundary)
	}
	if t.Key.IsEventKey() && i.protocol == "jellyfin" {
		// Jellyfin reads an overview as Markdown, which joins single lines.
		summary = strings.ReplaceAll(summary, "\n", "\n\n")
	}
	kind := mbItemType(t)
	if state.Duration > 0 && (kind == "Movie" || kind == "Episode") {
		t.Runtime = state.Duration
	}
	if state.Duration <= 0 && state.ViewOffset > 0 && t.Runtime > 0 {
		// A resume point saved without the media's duration (older watch
		// state, or a client that reported none) still has a percentage:
		// Jellyfin Web draws its progress bar from PlayedPercentage alone.
		state.Duration = t.Runtime
	}
	m := map[string]any{"Id": ids.RatingKeyGUID(t.Key), "Name": t.Title, "Type": kind, "LocationType": "FileSystem", "IsFolder": mbIsFolder(t), "Overview": summary, "ProductionYear": t.Year, "RunTimeTicks": t.Runtime.Nanoseconds() / 100, "UserData": i.userDataDTO(ids.RatingKeyGUID(t.Key), state)}
	if added := t.DateAdded(now); !added.IsZero() && !(t.CountsLate && t.AddedAt.IsZero()) {
		m["DateCreated"] = wireTime(added)
	}
	m["CanDelete"] = false
	m["CanDownload"] = false
	if reading.IsBookLeaf(t) && t.Key.IsPluginKey() {
		bookPath, container, _ := reading.VirtualPath(t)
		m["Path"] = bookPath
		if container != "" {
			m["Container"] = container
		}
		m["CanDownload"] = i.host.KindStreams != nil && i.downloadsAllowedByOperator()
	}
	if i.protocol == "emby" {
		delete(m, "LocationType")
	}
	if i.protocol == "jellyfin" && i.lyricsLikely(t) {
		m["HasLyrics"] = true
	}
	m["ProviderIds"] = nativeProviderIDs(t.IDs)
	m["ServerId"] = i.info.ID
	sortName := t.SortTitle
	if sortName == "" {
		sortName = t.Title
	}
	m["SortName"] = sortName
	if t.OriginalTitle != "" {
		m["OriginalTitle"] = t.OriginalTitle
	}
	// The pinned Emby 4.10 schema does not describe OriginalLanguage.
	if t.Language != "" && i.protocol != "emby" {
		m["OriginalLanguage"] = t.Language
	}
	if t.ContentRating != "" {
		// Jellyfin and Emby write other countries' ratings "DE-6".
		m["OfficialRating"] = contentrating.Prefixed(t.ContentRating)
	}
	if t.Rating > 0 {
		m["CommunityRating"] = t.Rating
	}
	// PremiereDate is metadata. Playback gating can use a different date
	// when release evidence changes when the episode can be played.
	if date := cmp.Or(t.EpisodeAirDate, t.Released); !date.IsZero() {
		m["PremiereDate"] = wireTime(date)
	}
	if len(t.Genres) > 0 {
		m["Genres"] = i.viewerGenres(r, t.Genres)
	}
	if len(t.Countries) > 0 {
		m["ProductionLocations"] = t.Countries
	}
	if t.Tagline != "" {
		m["Taglines"] = []string{t.Tagline}
	}
	if mediaType, ok := mbMediaType(t); ok {
		m["MediaType"] = mediaType
	}
	attachParentIdentity(m, t)
	if kind == "MusicAlbum" || kind == "Audio" || kind == "MusicVideo" {
		attachMusicArtistCredits(m, t)
	}
	if (t.Key.IsPluginKey() || t.Key.IsLocalPersonalKey()) && t.ParentKey == 0 && t.LibraryID > 0 {
		if id, err := ids.GUID(ids.View, int64(t.LibraryID)); err == nil {
			m["ParentId"] = id
		}
	}
	if i.protocol == "emby" {
		i.embyItemDTO(m, t, state)
		// Movies and shows belong to their configured library. Episodes and
		// seasons already name the season or series that contains them.
		if _, ok := m["ParentId"]; !ok {
			section := int64(0)
			if mbDeclaredNonVideo(t) && t.LibraryID != 0 {
				section = int64(t.LibraryID)
			} else {
				switch t.Type {
				case "movie":
					section = 1
				case "show":
					section = 2
				}
			}
			if section != 0 {
				if id, err := ids.GUID(ids.View, section); err == nil {
					m["ParentId"] = id
				}
			}
		}
	}
	if !future.IsZero() || t.AwaitingEpisodeRelease {
		m["IsPlaceHolder"] = true
		if i.protocol != "emby" {
			m["LocationType"] = "Virtual"
		}
		i.stripPlaceholderMedia(m, t)
	}
	return m
}

// Strip sources attached during detail or list enrichment for virtual items.
func (i *instance) stripPlaceholderMedia(item map[string]any, title frontend.Title) {
	if item["IsPlaceHolder"] != true {
		return
	}
	delete(item, "MediaSources")
	delete(item, "MediaStreams")
	if mbIsBookItem(title) {
		item["CanDownload"] = false
		delete(item, "Path")
		delete(item, "Container")
	}
}

// mediaBrowserCollectionType picks the Jellyfin/Emby CollectionType for a view.
// A plugin library carries its declared MediaBrowser collection type in
// View.Native (music, audiobooks, books, photos, homevideos, …); a built-in or
// host-synthesised view names the type in View.Type. The remaining values are
// the Jellyfin/Emby closed set.
func mediaBrowserCollectionType(view frontend.View) string {
	if view.Native != "" {
		return view.Native
	}
	switch view.Type {
	case "show", "tvshows":
		return "tvshows"
	case "music":
		return "music"
	case "livetv":
		return "livetv"
	case "homevideos":
		return "homevideos"
	case "books", "audiobooks", "photos", "musicvideos", "boxsets", "mixed":
		return string(view.Type)
	default:
		return "movies"
	}
}

// collectionTypeDTO maps internal library kinds to the protocol enum.
func (i *instance) collectionTypeDTO(kind string) string {
	if i.protocol != "jellyfin" {
		return kind
	}
	switch kind {
	case "audiobooks":
		return "books"
	case "movies", "tvshows", "music", "musicvideos", "trailers", "homevideos", "boxsets", "books", "photos", "livetv", "playlists", "folders":
		return kind
	default:
		return "unknown"
	}
}

// collectionFolder is one library view identified by a view GUID.
func (i *instance) collectionFolder(r *http.Request, v *frontend.Viewer, view frontend.View) (map[string]any, bool) {
	item, viewNum, viewID, ok := i.baseCollectionFolder(r, view)
	if ok {
		i.enrichCollectionFolder(r, v, view, viewNum, viewID, item)
	}
	return item, ok
}

func (i *instance) baseCollectionFolder(r *http.Request, view frontend.View) (map[string]any, int64, string, bool) {
	viewNum, e := ids.ParseDecimal(view.ID)
	if e != nil {
		return nil, 0, "", false
	}
	viewID, e := ids.GUID(ids.View, viewNum)
	if e != nil {
		return nil, 0, "", false
	}
	kind := mediaBrowserCollectionType(view)
	item := map[string]any{"Id": viewID, "Name": view.Name, "Type": "CollectionFolder", "CollectionType": i.collectionTypeDTO(kind), "IsFolder": true, "ServerId": i.info.ID, "SortName": view.Name, "DisplayPreferencesId": viewID, "CanDelete": false, "CanDownload": false, "ProviderIds": map[string]string{}}
	if i.protocol == "emby" {
		i.embyViewDTO(item)
	}
	if view.PluginID != "" || view.KindKey != "" {
		switch {
		case i.protocol == "emby" && kind == "books":
			// Emby enables its recursive Book list from the view's subviews.
			item["Subviews"] = []string{"books", "folders"}
		case i.protocol == "emby" && kind == "audiobooks":
			// Emby's audiobook route requests MusicAlbum. The generic mixed
			// list can browse the plugin's AudioBook leaves directly.
			item["CollectionType"] = "mixed"
		case i.protocol == "jellyfin" && (kind == "books" || kind == "audiobooks") && frontend.JellyfinAndroidTVClient(device(r).Client):
			// Android TV hides Books views. An untyped collection opens its
			// generic library browser without an item type filter.
			delete(item, "CollectionType")
		}
	}
	if i.protocol == "jellyfin" {
		i.jellyfinCollectionFolder(item, viewID)
		// Every library sits under the same user root. The id is stable so
		// ParentId does not change between responses.
		item["ParentId"] = jellyfinRootID()
	}
	return item, viewNum, viewID, true
}

func (i *instance) enrichCollectionFolder(r *http.Request, v *frontend.Viewer, view frontend.View, viewNum int64, viewID string, item map[string]any) {
	if i.protocol == "jellyfin" {
		i.fillJellyfinViewFacts(r, v, view.ID, item)
		i.attachLibraryCollage(r, v, viewNum, viewID, item)
	}
}

func (i *instance) writeCollectionFolder(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, viewNum int64) {
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if i.protocol == "jellyfin" && viewNum == 0 {
		i.writeUserRoot(w, r, v)
		return
	}
	if viewNum == catchUpViewNumber {
		if item, ok := i.catchUpView(r, v); ok {
			jsonReply(w, item)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if viewNum == collectionsViewNumber {
		if folder, ok := i.collectionsFolder(r, v); ok {
			i.replyItems(w, r, folder)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if ids.PersonalView(viewNum) {
		i.writePersonalFolder(w, r, v, viewNum)
		return
	}
	if viewNum == liveTVViewNumber && i.liveTVEnabled(r.Context(), v) {
		item, ok := i.collectionFolder(r, v, frontend.View{ID: ids.Decimal(liveTVViewNumber), Name: "Live TV", Type: "livetv"})
		if !ok {
			http.NotFound(w, r)
			return
		}
		i.replyItems(w, r, item)
		return
	}
	vs, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	want := ids.Decimal(viewNum)
	for _, view := range vs {
		if view.ID != want {
			continue
		}
		item, ok := i.collectionFolder(r, v, view)
		if !ok {
			break
		}
		i.replyItems(w, r, item)
		return
	}
	http.NotFound(w, r)
}

func (i *instance) queryResult(items []any, total, offset int) map[string]any {
	result := map[string]any{"Items": items, "TotalRecordCount": total}
	if i.protocol == "jellyfin" {
		result["StartIndex"] = offset
	}
	return result
}

// Even Recursive=false selects items. Only viewer identity and credentials leave the root bare.
func folderQuery(r *http.Request) bool {
	for k := range r.URL.Query() {
		if !slices.Contains([]string{"userid", "api_key", "apikey", "x-emby-token"}, strings.ToLower(k)) {
			return false
		}
	}
	return true
}

func (i *instance) browseRoutes() error {
	add := func(method, path string, h http.HandlerFunc) error { return i.router.Handle(method, path, h) }
	views := func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		r = withBrowseMemo(r)
		v, _, err := i.viewer(r)
		if err != nil || v == nil {
			http.Error(w, "Unauthorized", 401)
			return
		}
		if i.host.Experience == nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		vs, err := i.host.Experience.Views(r.Context(), v)
		if err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		progressive := frontend.FullHomeBuild(r.Context())
		var shelves []any
		whole := true
		listFirst := !progressive && !frontend.SmallHostHomeRead(r.Context())
		if listFirst {
			// The numbers of the libraries read a lot from a slow disk, and the list can go out
			// without them. They have the time that the rest of it leaves.
			shelves, whole = i.prependPersonalViews(r, v, nil)
			r = r.WithContext(withCountsSince(r.Context(), began))
		}
		folders := make([]map[string]any, len(vs))
		if frontend.SmallHostHomeRead(r.Context()) || progressive {
			// Publish navigation before artwork, counts and synthetic views.
			for index, view := range vs {
				folders[index], _, _, _ = i.baseCollectionFolder(r, view)
			}
		}
		items := make([]any, 0, len(vs)+1)
		publishFolders := func() {
			if !progressive && !frontend.SmallHostHomeRead(r.Context()) {
				return
			}
			partial := make([]any, 0, len(vs))
			for _, item := range folders {
				if item != nil {
					partial = append(partial, item)
				}
			}
			if body, err := json.Marshal(i.queryResult(partial, len(partial), 0)); err == nil {
				frontend.PublishHomePartial(r.Context(), body)
			}
		}
		publishFolders()
		for index, view := range vs {
			item, completed := readMediaHomeRow(r, view.Name, func(row *http.Request) map[string]any {
				item, _ := i.collectionFolder(row, v, view)
				return item
			})
			if completed {
				folders[index] = item
			}
			if folders[index] != nil {
				items = append(items, folders[index])
			}
			if progressive {
				publishFolders()
			}
		}
		frontend.SetHomeBuildStage(r.Context(), "Live TV")
		if i.liveTVEnabled(r.Context(), v) {
			if item, ok := i.collectionFolder(r, v, frontend.View{ID: ids.Decimal(liveTVViewNumber), Name: "Live TV", Type: "livetv"}); ok {
				items = append(items, item)
			}
		}
		publishMediaHomeRow(r, i.queryResult(items, len(items), 0))
		frontend.SetHomeBuildStage(r.Context(), "Catch Up")
		if item, ok := i.catchUpView(r, v); ok {
			items = append(items, item)
		}
		publishMediaHomeRow(r, i.queryResult(items, len(items), 0))
		frontend.SetHomeBuildStage(r.Context(), "Collections")
		if folder, ok := i.collectionsFolder(r, v); ok {
			items = append(items, folder)
		}
		publishMediaHomeRow(r, i.queryResult(items, len(items), 0))
		frontend.SetHomeBuildStage(r.Context(), "personal views")
		if listFirst {
			items = append(shelves, items...)
		} else {
			items, whole = i.prependPersonalViews(r, v, items)
		}
		if !whole {
			tellPartialHome(w)
		}
		i.replyItems(w, r, i.queryResult(items, len(items), 0))
	}
	rowHandler := func(purpose frontend.RowPurpose, asArray bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			perftrace.CataloguePhase(r.Context(), "page_facts")
			r = withJellyfinListFiles(withBrowseMemo(withListMediaEstimate(withSeriesStudioCache(r))))
			v, _, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			if i.host.Experience == nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			type rowSpan struct {
				start, end int
				handle     string
			}
			spans := []rowSpan{}
			titles := []frontend.Title{}
			rowCounts := map[int]frontend.RowPresentation{}
			var series frontend.RatingKey
			var scoped, ordered, activityScoped bool
			if purpose == frontend.RowNextUp {
				series, scoped = i.nextUpSeries(r, v)
				titles, ordered = i.watchOrderNextUp(r, v)
			}
			if ordered {
				scoped = true
			} else if series == 0 && scoped {
				// A missing or unsupported series has no episode row.
				titles = nil
			} else if series != 0 {
				titles, err = i.seriesNextUp(r, v, series)
				if err != nil {
					// Jellyfin never fails Next Up; some clients (Roku) exit on
					// an error here, so answer an empty row and log it (#421).
					i.logRowFailure(purpose, err)
					titles = nil
				}
			} else if activity, ok := i.host.Experience.(frontend.NextUpActivity); purpose == frontend.RowNextUp && ok {
				offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", 50)
				if offset > 500 || limit > 500 || offset > 500-limit {
					http.Error(w, "Unsupported page", http.StatusBadRequest)
					return
				}
				view, isView, viewErr := activityView(r)
				if limit != 0 && viewErr == nil && isView {
					ctx := i.host.Experience.NoProviderWait(r.Context())
					if queryBool(r, "EnableResumable", false) {
						ctx = frontend.WithNextUpResumable(ctx)
					}
					titles, err = activity.NextUp(ctx, v, device(r), view, 0)
					activityScoped = true
					if err != nil {
						i.logRowFailure(purpose, err)
						titles = nil
					}
				}
			} else {
				offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", 50)
				if offset > 500 || limit > 500 || offset > 500-limit {
					http.Error(w, "Unsupported page", http.StatusBadRequest)
					return
				}
				if limit == 0 {
					i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
					return
				}
				rows, err := i.host.Experience.Rows(r.Context(), frontend.RowRequest{Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Purpose: purpose, Limit: max(50, offset+limit)})
				if err != nil {
					i.logRowFailure(purpose, err)
					rows = nil
				}
				for _, row := range rows {
					if row.Purpose != purpose {
						continue
					}
					start := len(titles)
					if len(row.Entries) > 0 {
						for _, entry := range row.Entries {
							if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
								titles = append(titles, *entry.Title)
							}
						}
					} else {
						titles = append(titles, row.Items...)
					}
					if row.Layout.Present.HideEpisodeCount {
						for index := start; index < len(titles); index++ {
							rowCounts[index] = row.Layout.Present
						}
					}
					if row.Handle != "" && len(titles) > start {
						spans = append(spans, rowSpan{start, len(titles), row.Handle})
					}
				}
			}
			if viewID := facetView(r); purpose == frontend.RowNextUp && !activityScoped && viewID != "" && (viewID != "invalid" || !scoped) {
				titles = i.libraryTitleFilter(r, v, viewID, titles)
				spans = nil
				rowCounts = nil
			}
			offset := queryInt(r, "StartIndex", 0)
			limit := queryInt(r, "Limit", 50)
			page := paging.Slice(titles, offset, limit)
			keys := make([]frontend.RatingKey, 0, len(page))
			for _, title := range page {
				keys = append(keys, title.Key)
			}
			state, err := i.host.Experience.UserData(r.Context(), v, keys)
			if err != nil {
				i.logRowFailure(purpose, err)
				state = map[frontend.RatingKey]frontend.WatchStatus{}
			}
			items := make([]any, 0, len(page))
			r = i.withLibraryCardArtwork(r, v, "")
			images := i.gridListImages(r, page)
			ratingFacts := i.pageRatingFacts(r, v, page)
			paths := i.virtualPaths(r, v, keys)
			if fieldSet(r)["mediasources"] {
				r = i.withPageEditions(r, v, keys)
			}
			if purpose == frontend.RowNextUp && i.host.Experience != nil && !ordered {
				i.refreshNextUpEpisodes(r, v, page, series != 0)
			}
			i.fillSeriesTitles(r, v, page)
			if i.protocol == "jellyfin" {
				i.prefetchSeriesFacts(r, v, page)
				i.prefetchGenreItems(r, v, page)
			}
			r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), page, i.host.BrowseClock()))
			i.prefetchParentArtwork(r, page)
			r = i.primeTitleLibraries(r, v, page)
			r = i.withListedVersionPage(r, v, page)
			for index, title := range i.viewerTitles(r, v, page) {
				item := i.itemDTO(r, title, state[title.Key])
				if p := paths[title.Key]; p != "" {
					item["Path"] = p
				}
				if fieldSet(r)["mediasources"] && !mbIsBookItem(title) {
					editions := i.jellyfinEditions(r, v, title, paths[title.Key])
					if len(editions) == 1 {
						item["MediaSources"] = []any{editions[0].source}
						applyJellyfinEditionFacts(item, editions[0].media)
					}
				}
				for key, value := range images[title.Key] {
					item[key] = value
				}
				applyCardArtwork(r, item)
				i.shapeJellyfinItem(r, v, item, title)
				i.jellyfinSeasonListFields(r, item, title)
				i.stripPlaceholderMedia(item, title)
				i.applyListedRatings(item, ratingFacts, title.Key)
				projectRowCounts(rowCounts[offset+index], item, title)
				items = append(items, item)
			}
			if len(page) > 0 {
				start, end := paging.Bounds(len(titles), offset, limit)
				var handles []string
				for _, span := range spans {
					if span.start < end && span.end > start {
						handles = append(handles, span.handle)
					}
				}
				i.queuePersonalImpressions(r.Context(), v, device(r), handles)
			}
			if asArray {
				i.replyItems(w, r, items)
			} else {
				i.replyItems(w, r, i.queryResult(items, len(titles), offset))
			}
		}
	}
	detail := func(w http.ResponseWriter, r *http.Request) {
		r = withBrowseMemo(withSeriesStudioCache(r.WithContext(withListVersionScope(reqmemo.WithPageSnapshot(r.Context())))))
		v, token, err := i.viewer(r)
		if err != nil || v == nil {
			http.Error(w, "Unauthorized", 401)
			return
		}
		wireID := r.PathValue("id")
		if i.protocol == "emby" && isEmbyFacetRef(wireID) {
			i.writeFacetItem(w, r, v, wireID)
			return
		}
		if i.catchUpDetail(w, r, v, token, wireID) {
			return
		}
		if viewNum, e := ids.ParseGUID(ids.View, wireID); e == nil {
			i.writeCollectionFolder(w, r, v, viewNum)
			return
		}
		if i.writeLiveGuideItem(w, r, v, token, wireID) {
			return
		}
		target, currentVersion, err := i.resolveItem(r, v, wireID)
		if err != nil {
			if i.writePersonItem(w, r, v, wireID) {
				return
			}
			if i.writeFacetIDItem(w, r, v, wireID) {
				return
			}
			http.NotFound(w, r)
			return
		}
		key := target.Item
		versionID, releaseID := "", ""
		if currentVersion {
			versionID, releaseID = wireID, target.Release
		}
		if i.writeThemeDetail(w, r, v, wireID) {
			return
		}
		if i.writeExtraDetail(w, r, v, key) {
			return
		}
		if i.host.Experience == nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		r = r.WithContext(frontend.WithTitleTrackDetail(r.Context(), key))
		req := i.detailItemRequest(r, v, key)
		d, err := i.host.Experience.Item(frontend.WithColdDetail(i.identityContext(r), key), req)
		if err != nil {
			if key.Kind() == frontend.KindShow && (errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrDetailPending)) {
				writeShowLookupError(w, r, err)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		noteDetailPage(r, key)
		rokuChapters := i.protocol == "jellyfin" && isJellyfinRoku(device(r)) && fieldSet(r)["chapters"]
		if !rokuChapters && d.Collection == nil && d.Playlist == nil && !mbIsBookItem(d.Title) && (d.Title.Type == "movie" || d.Title.Type == "episode") {
			if versionID == "" {
				warm := detailWarm{item: key, played: i.protocol == "emby" && d.UserData.ViewCount > 0 && d.UserData.ViewOffset == 0}
				if warm.played {
					// Let Emby read the page before checking the last copy.
					defer i.startDetailWarm(r, v, warm)
				} else {
					i.warmDetail(r, v, warm)
				}
				noteWarm(r, warm)
			} else {
				// A picked version's item is read right before its Play:
				// check its source now, without holding this response.
				i.startDetailWarm(r, v, detailWarm{item: key, version: versionID, release: releaseID})
				noteVersionWarm(r, key, versionID, releaseID)
			}
		}
		if d.Collection != nil || d.Playlist != nil {
			dto, ok := i.containerDTO(d, key)
			if !ok {
				http.NotFound(w, r)
				return
			}
			d.Title.Key = key // Bind image capabilities to the authorized container.
			tags, backdrops, imageMetadata := i.imageTags(r, d, token)
			for name, value := range imageMetadata {
				dto[name] = value
			}
			if len(tags) > 0 {
				dto["ImageTags"] = tags
			}
			if len(backdrops) > 0 {
				dto["BackdropImageTags"] = backdrops
			}
			i.replyItems(w, r, dto)
			return
		}
		dto := i.itemDTO(r, i.viewerTitle(r, v, d.Title), d.UserData)
		i.attachTitleLibrary(r, v, dto, d.Title)
		if mbIsBookItem(d.Title) {
			if !i.bookReadable(d) {
				dto["CanDownload"] = false
				delete(dto, "Path")
				delete(dto, "Container")
			} else if rep, ok := i.bookFiles.current(bookFileKey{viewer: v.ID, title: d.Title.Key}, d.Title); ok {
				dto["Path"] = "/Books/" + rep.Filename
				dto["Container"] = rep.Format
			}
		}
		if versionID != "" {
			dto["Id"] = versionID
		}
		if versionID == "" && !mbIsBookItem(d.Title) {
			if p := i.virtualPaths(r, v, []frontend.RatingKey{d.Title.Key})[d.Title.Key]; p != "" {
				dto["Path"] = p
			}
		}
		if people := i.peopleDTO(r, v, token, d); len(people) > 0 {
			dto["People"] = people
		}
		if i.protocol == "jellyfin" {
			if urls := jellyfinExternalURLs(d.Title); len(urls) > 0 {
				dto["ExternalUrls"] = urls
			}
		}
		if len(d.Tracks) > 0 && !d.TracksEstimated {
			streams := i.mediaStreams(d.Tracks)
			dto["MediaStreams"] = streams
		}
		if i.protocol == "jellyfin" {
			dto["EnableMediaSourceDisplay"] = false
		}
		if !mbIsBookItem(d.Title) && (len(d.Versions) > 0 || d.Title.Type == "movie" || d.Title.Type == "episode") {
			r = r.WithContext(frontend.WithTitleTrackDetail(r.Context(), d.Title.Key))
			sources := i.detailSources(r, v, token, &d, key, versionID, releaseID)
			sourceDetail := d
			if versionID != "" && i.protocol == "jellyfin" {
				// The parent item's tracks can describe a different copy.
				sourceDetail.Tracks = nil
			}
			if sources != nil {
				i.completeDetailSources(r, dto, sourceDetail, sources)
				dto["MediaSources"] = sources
				if i.protocol == "jellyfin" && len(sources) > 0 {
					// Jellyfin sends true for every library file, and its web and
					// mobile apps hide the video, audio and subtitle lines without
					// it. One version whose tracks are still a guess shows none.
					first, _ := sources[0].(map[string]any)
					dto["EnableMediaSourceDisplay"] = len(sources) > 1 || first["SupportsProbing"] == true ||
						len(sourceDetail.Tracks) > 0 && !sourceDetail.TracksEstimated
				}
			}
		}
		shown := d.Versions
		if releaseID != "" {
			d.Chapters = nil
			shown = nil
			for _, version := range d.Versions {
				if version.ID == releaseID {
					shown = append(shown, version)
					if !version.Media.Estimated {
						d.Chapters = version.Media.Chapters
					}
				}
			}
		}
		d.Versions = shown
		// A single item page is still browsing. Compatibility comes from the
		// estimate plan above; DetailPlan runs only when playback starts.
		i.versionItemFacts(dto, shown)
		tags, backdrops, imageMetadata := i.imageTags(r, d, token)
		for key, value := range imageMetadata {
			dto[key] = value
		}
		if len(tags) > 0 {
			dto["ImageTags"] = tags
		}
		if len(backdrops) > 0 {
			dto["BackdropImageTags"] = backdrops
		}
		i.addNamedFacets(r, v, d, dto)
		if i.protocol == "jellyfin" {
			var markerWarmer frontend.RemoteMarkerWarmer
			var media frontend.MediaInfo
			var markerVersion string
			if rokuChapters && (d.Title.Type == "movie" || d.Title.Type == "episode") && !mbDeclaredNonVideo(d.Title) {
				if rokuSegmentDetail(r) && dto["IsPlaceHolder"] != true && (d.CanPlay == nil || *d.CanPlay) {
					if warmer, ok := i.host.SkipMarkers.(frontend.RemoteMarkerWarmer); ok && warmer.CanWarmMarkers(d.Title) {
						markerWarmer = warmer
					}
				}
				media, markerVersion = i.probeRokuChapters(r, v, d, key, versionID, dto)
			}
			i.jellyfinItemDetailDTO(d, dto)
			if markerWarmer != nil {
				i.stageRokuSegments(r, v, wireID, dto, media, markerVersion, d.Title, markerWarmer)
			}
			if sources, ok := dto["MediaSources"].([]any); ok {
				for _, raw := range sources {
					delete(raw.(map[string]any), "Chapters")
				}
			}
			i.shapeJellyfinItem(r, v, dto, d.Title)
			jellyfinStudioFacts(dto, d.Title)
			i.jellyfinDetailShell(dto)
			if trailers := jellyfinRemoteTrailers(d); len(trailers) > 0 {
				dto["RemoteTrailers"] = trailers
			} else if d.Title.RemoteTrailerURL != "" {
				name := d.Title.RemoteTrailerName
				if name == "" {
					name = "Trailer"
				}
				dto["RemoteTrailers"] = []any{map[string]string{"Name": name, "Url": d.Title.RemoteTrailerURL}}
			}
			if d.Title.Type == "show" {
				i.attachUnplayedCount(r, v, dto, d.Title)
				i.attachCumulativeRuntime(r, v, dto, d.Title)
			}
		}
		if !mbDeclaredNonVideo(d.Title) {
			i.attachTrickplay(r, v, key, dto)
		}
		if i.protocol == "emby" {
			i.setVideoCanDownload(v, dto, d.Title)
			i.embyItemDetailDTO(dto, d)
			i.attachUnplayedCount(r, v, dto, d.Title)
			i.embyLyricStream(dto, d.Title)
		}
		i.stripPlaceholderMedia(dto, d.Title)
		i.applyOpenedDetail(r, v, dto, d.Title)
		if d.Title.Type == "movie" || d.Title.Type == "episode" {
			i.subtitleLists.note(v, key, device(r).ID, dto["MediaSources"], d.TracksEstimated || len(d.Tracks) == 0, time.Now())
		}
		i.replyItems(w, r, dto)
	}
	items := func(w http.ResponseWriter, r *http.Request) {
		serve := i.items
		if folderQuery(r) {
			serve = views
		}
		serve(w, r)
	}
	endpoints := []struct {
		path    string
		handler http.HandlerFunc
	}{{"/UserViews", views}, {"/Users/{userId}/Views", views}, {"/Items/Latest", func(w http.ResponseWriter, r *http.Request) { i.libraryActivity(w, r, true) }}, {"/Users/{userId}/Items/Latest", func(w http.ResponseWriter, r *http.Request) { i.libraryActivity(w, r, true) }}, {"/Items/Resume", func(w http.ResponseWriter, r *http.Request) { i.libraryActivity(w, r, false) }}, {"/UserItems/Resume", func(w http.ResponseWriter, r *http.Request) { i.libraryActivity(w, r, false) }}, {"/Users/{userId}/Items/Resume", func(w http.ResponseWriter, r *http.Request) { i.libraryActivity(w, r, false) }}, {"/Shows/NextUp", rowHandler(frontend.RowNextUp, false)}, {"/Items", items}, {"/Users/{userId}/Items", items}, {"/Items/{id}/Similar", i.similar}, {"/Items/{id}/Collections", i.itemCollections}, {"/Items/{id}/Ancestors", i.ancestors}, {"/Items/{id}/LocalTrailers", i.localTrailers}, {"/Items/{id}/SpecialFeatures", i.specialFeatures}, {"/Users/{userId}/Items/{id}/LocalTrailers", i.localTrailers}, {"/Users/{userId}/Items/{id}/SpecialFeatures", i.specialFeatures}, {"/Items/{id}/Intros", i.intros}, {"/Users/{userId}/Items/{id}/Intros", i.intros}, {"/Search/Hints", i.search}, {"/Genres", i.facets("genre")}, {"/MusicGenres", i.facets("musicgenre")}, {"/Studios", i.facets("studio")}, {"/Tags", i.facets("tag")}, {"/Persons", i.facets("person")}, {"/Shows/{id}/Seasons", i.children}, {"/Shows/{id}/Episodes", i.episodes}, {"/Shows//Episodes", i.episodes}, {"/Items/{id}", detail}, {"/Users/{userId}/Items/{id}", detail}}
	for _, e := range endpoints {
		if err := add("GET", e.path, e.handler); err != nil {
			return err
		}
	}
	if err := add("GET", "/UserViews/GroupingOptions", i.groupingOptions); err != nil {
		return err
	}
	if i.protocol == "jellyfin" {
		root := func(w http.ResponseWriter, r *http.Request) {
			v, _, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			i.writeUserRoot(w, r, v)
		}
		if err := add("GET", "/Items/Root", root); err != nil {
			return err
		}
		if err := add("GET", "/Users/{userId}/Items/Root", root); err != nil {
			return err
		}
	}
	if err := add("GET", "/Movies/Recommendations", func(w http.ResponseWriter, r *http.Request) { i.recommendations(w, r, "movie") }); err != nil {
		return err
	}
	if err := add("GET", "/Shows/Recommendations", func(w http.ResponseWriter, r *http.Request) { i.recommendations(w, r, "show") }); err != nil {
		return err
	}
	if err := add("GET", "/Library/VirtualFolders", i.virtualFolders); err != nil {
		return err
	}
	if i.protocol == "jellyfin" {
		if err := add("GET", "/Library/PhysicalPaths", i.physicalLibraryPaths); err != nil {
			return err
		}
	}
	if err := i.clientCompatibilityRoutes(); err != nil {
		return err
	}
	if err := add("POST", "/Collections/{collectionId}/Items", i.addCollectionItems); err != nil {
		return err
	}
	return i.playlistRoutes()
}

// viewForRequestedTypes names the one library that presents the item types a
// parentless request asked for, when every requested type belongs to a single
// plugin collection type (music, audiobooks, books) and the viewer has exactly
// one such library.
func (i *instance) viewForRequestedTypes(r *http.Request, viewer *frontend.Viewer, q frontend.ItemQuery) (string, bool) {
	if len(q.Types) != 0 || len(q.UnservedTypes) == 0 || q.Filter.Query != "" {
		return "", false
	}
	want := ""
	for _, typ := range q.UnservedTypes {
		collection := ""
		switch typ {
		case "musicalbum", "musicartist", "audio":
			collection = "music"
		case "audiobook":
			collection = "audiobooks"
		case "book":
			collection = "books"
		default:
			return "", false
		}
		if want != "" && want != collection {
			return "", false
		}
		want = collection
	}
	views, err := i.host.Experience.Views(r.Context(), viewer)
	if err != nil {
		return "", false
	}
	match := ""
	for _, view := range views {
		if view.PluginID == "" && view.KindKey == "" {
			continue
		}
		if mediaBrowserCollectionType(view) != want {
			continue
		}
		if match != "" {
			return "", false
		}
		match = view.ID
	}
	return match, match != ""
}

// randomBrowseScope names one app's Random listing of a library, so its
// pages share a shuffle seed: the device, the library and every query
// parameter except paging.
func randomBrowseScope(r *http.Request, parent string) string {
	values := url.Values{}
	query := r.URL.Query()
	for _, k := range slices.Sorted(maps.Keys(query)) {
		switch strings.ToLower(k) {
		case "startindex", "limit", "api_key", "apikey", "x-emby-token", "enabletotalrecordcount":
			continue
		}
		key := strings.ToLower(k)
		values[key] = append(values[key], query[k]...)
	}
	return "mediabrowser-random:" + device(r).ID + ":" + parent + "?" + values.Encode()
}

// sortByRandom reports whether the app asked for Jellyfin's Random order as
// its first sort key.
func sortByRandom(r *http.Request) bool {
	return strings.EqualFold(firstListValue(route.Query(r.URL.Query(), "SortBy")), "Random")
}

func parseIncludedItemTypes(r *http.Request, q *frontend.ItemQuery) {
	for _, value := range route.Query(r.URL.Query(), "IncludeItemTypes") {
		for _, typ := range strings.Split(value, ",") {
			name := strings.ToLower(strings.TrimSpace(typ))
			switch name {
			case "":
			case "tag":
				// Jellyfin Web's tag page (list.js, type=tag) sends its page
				// type as IncludeItemTypes beside Tags. A tag is not a kind of
				// item: the Tags filter alone picks the titles.
			case "movie":
				q.Types = append(q.Types, "movie")
			case "series":
				q.Types = append(q.Types, "show")
			case "season":
				q.Types = append(q.Types, "season")
			case "episode":
				q.Types = append(q.Types, "episode")
			default:
				// A kind the catalogue does not hold. Remember it so the
				// listing can answer empty instead of dropping the filter and
				// returning every type (Moonfin's Favorites screen, #405).
				q.UnservedTypes = append(q.UnservedTypes, name)
			}
		}
	}

}

// mediaTypeItems lists the item types of each media type a Jellyfin server
// reports. Types without one (series, seasons, collections, people) never
// match a MediaTypes filter.
var mediaTypeItems = map[string][]string{
	"video": {"movie", "episode", "video", "musicvideo", "trailer", "livetvchannel", "tvchannel", "livetvprogram", "program"},
	"audio": {"audio", "audiobook"},
	"photo": {"photo"},
	"book":  {"book"},
}

// narrowToMediaTypes applies MediaTypes to a search. Included types it does
// not cover become excluded, so a request for only those answers empty.
func narrowToMediaTypes(r *http.Request, q *frontend.ItemQuery) {
	var allowed []string
	for _, value := range route.Query(r.URL.Query(), "MediaTypes") {
		for _, typ := range splitCSV(value) {
			allowed = append(allowed, mediaTypeItems[strings.ToLower(typ)]...)
		}
	}
	if len(allowed) == 0 {
		return
	}
	q.ExcludedTypes = append(q.ExcludedTypes, "boxset")
	if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
		for _, name := range allowed {
			switch name {
			case "movie", "episode":
				q.Types = append(q.Types, frontend.MediaType(name))
			default:
				q.UnservedTypes = append(q.UnservedTypes, name)
			}
		}
		return
	}
	for _, typ := range q.Types {
		if !slices.Contains(allowed, string(typ)) {
			q.ExcludedTypes = append(q.ExcludedTypes, typ)
		}
	}
	for _, name := range q.UnservedTypes {
		if !slices.Contains(allowed, name) {
			q.ExcludedTypes = append(q.ExcludedTypes, frontend.MediaType(name))
		}
	}
}

func itemSort(r *http.Request, q *frontend.ItemQuery, collection bool) {
	search := strings.TrimSpace(firstListValue(route.Query(r.URL.Query(), "SearchTerm"))) != ""
	q.Sort, q.Desc, q.SeriesTitleSort, q.EpisodeTitleTieBreak = "", false, false, false
	// SortBy and SortOrder are lists. Clients send them comma-joined
	// (SortBy=CommunityRating,SortName) or repeated
	// (sortBy=CommunityRating&sortBy=SortName, what Jellyfin Web sends). The
	// first key Ether can order by wins, in either spelling.
	for _, value := range route.Query(r.URL.Query(), "SortBy") {
		for _, part := range strings.Split(value, ",") {
			key := strings.TrimSpace(part)
			order, ok := kitsort.Order(key)
			switch {
			case (collection || search) && strings.EqualFold(key, "random"):
				order, ok = frontend.SortRandom, true
			case collection && strings.EqualFold(key, "playcount"):
				order, ok = frontend.SortPlayCount, true
			}
			if !ok {
				continue
			}
			if q.Sort == "" {
				q.Sort = order
				q.SeriesTitleSort = strings.EqualFold(key, "SeriesSortName")
			} else if q.SeriesTitleSort && order == frontend.SortTitle && !strings.EqualFold(key, "SeriesSortName") {
				q.EpisodeTitleTieBreak = true
			}
		}
	}
	if order := firstListValue(route.Query(r.URL.Query(), "SortOrder")); order != "" {
		q.Desc = strings.EqualFold(order, "Descending")
	} else if q.Sort == frontend.SortPlayed || q.Sort == frontend.SortPlayCount {
		// DatePlayed reads as most-recently-played first unless asked
		// otherwise: the play history a client's "Played" row wants.
		q.Desc = true
	}

}

func collectionChildSort(r *http.Request, key frontend.RatingKey, q *frontend.ItemQuery) *http.Request {
	if key.Kind() != frontend.KindCollection && key.Kind() != frontend.KindSmart {
		return r
	}
	itemSort(r, q, true)
	if q.Sort == frontend.SortRandom {
		return r.WithContext(frontend.WithBrowseScope(r.Context(), randomBrowseScope(r, ids.RatingKeyGUID(key))))
	}
	return r
}

func itemQuery(r *http.Request) frontend.ItemQuery {
	q := frontend.ItemQuery{MediaBrowserTypes: true, Offset: queryInt(r, "StartIndex", 0), Limit: queryInt(r, "Limit", 50)}
	itemSort(r, &q, false)

	q.Recursive = queryBool(r, "Recursive", false)
	parseIncludedItemTypes(r, &q)
	for _, value := range route.Query(r.URL.Query(), "ExcludeItemTypes") {
		for _, typ := range splitCSV(value) {
			name := strings.ToLower(typ)
			if name == "series" {
				name = "show"
			}
			q.ExcludedTypes = append(q.ExcludedTypes, frontend.MediaType(name))
		}
	}

	q.Filter.Genres = itemTextList(route.Query(r.URL.Query(), "Genres"))
	// A MediaBrowser tag is either a provider keyword (an item's Tags) or an
	// owner tag (the Filters menu's Tags); any of the listed names matches.
	q.Filter.TagNames = itemTextList(route.Query(r.URL.Query(), "Tags"))
	queryYears(&q, route.Query(r.URL.Query(), "Years"))
	for name, op := range map[string]string{"MinPremiereDate": ">=", "MaxPremiereDate": "<="} {
		if values := route.Query(r.URL.Query(), name); len(values) == 1 {
			if df, ok := premiereDateFilter(op, values[0]); ok {
				q.Filter.ReleasedFilters = append(q.Filter.ReleasedFilters, df)
			}
		}
	}
	if values := route.Query(r.URL.Query(), "MinCommunityRating"); len(values) == 1 {
		if n, e := strconv.ParseFloat(values[0], 64); e == nil && n > 0 {
			q.Filter.MinRating = n
		}
	}
	for _, rating := range itemTextList(route.Query(r.URL.Query(), "OfficialRatings")) {
		q.Filter.ContentRatings = append(q.Filter.ContentRatings, contentrating.FromPrefixed(rating))
	}
	addStudios(&q.Filter, itemTextList(route.Query(r.URL.Query(), "Studios")))
	// The alphabet jump: NameStartsWith=B for a letter, NameLessThan=A
	// for "#", NameStartsWithOrGreater=B to start the list there.
	for name, bound := range map[string]*string{"NameStartsWith": &q.Filter.NameStartsWith, "NameStartsWithOrGreater": &q.Filter.NameStartsWithOrGreater, "NameLessThan": &q.Filter.NameLessThan} {
		if values := route.Query(r.URL.Query(), name); len(values) == 1 {
			*bound = values[0]
		}
	}
	if values := route.Query(r.URL.Query(), "SearchTerm"); len(values) == 1 {
		q.Filter.Query = strings.TrimSpace(values[0])
		if q.Filter.Query != "" {
			narrowToMediaTypes(r, &q)
		}
	}
	if values := route.Query(r.URL.Query(), "MinRuntimeTicks"); len(values) == 1 {
		if n, e := strconv.ParseInt(values[0], 10, 64); e == nil && n > 0 {
			q.Filter.MinRuntime = time.Duration(n) * 100
		}
	}
	if values := route.Query(r.URL.Query(), "MaxRuntimeTicks"); len(values) == 1 {
		if n, e := strconv.ParseInt(values[0], 10, 64); e == nil && n > 0 {
			q.Filter.MaxRuntime = time.Duration(n) * 100
		}
	}
	for _, value := range route.Query(r.URL.Query(), "Filters") {
		for _, f := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(f)) {
			case "isresumable":
				q.Resumable = true
			case "isplayed":
				v := true
				q.Watched = &v
			case "isunplayed":
				v := false
				q.Watched = &v
			}
		}
	}
	for _, raw := range route.Query(r.URL.Query(), "IsUnplayed") {
		if unplayed, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
			played := !unplayed
			q.Watched = &played
		}
	}
	for _, raw := range route.Query(r.URL.Query(), "IsPlayed") {
		if played, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
			q.Watched = &played
		}
	}
	q.NoPlaceholders = !queryBool(r, "IsMissing", true) || !queryBool(r, "IsVirtualUnaired", true)
	q.Favorite = favoriteFilter(r)
	q.ProviderIDs, q.FilterByProviderIDs = parseAnyProviderIDEquals(route.Query(r.URL.Query(), "AnyProviderIdEquals"))
	return q
}

const maxProviderIDs = 200

func parseAnyProviderIDEquals(values []string) ([]frontend.ProviderID, bool) {
	var out []frontend.ProviderID
	var active bool
	seen := make(map[frontend.ProviderID]bool)
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		active = true
		for _, raw := range strings.Split(value, ",") {
			token := strings.TrimSpace(raw)
			if token == "" {
				continue
			}
			provider, id, ok := strings.Cut(token, ".")
			provider = strings.ToLower(strings.TrimSpace(provider))
			id = strings.TrimSpace(id)
			if !ok || provider == "" || id == "" {
				continue
			}
			if provider == "imdb" {
				id = strings.ToLower(id)
			}
			entry := frontend.ProviderID{Provider: provider, ID: id}
			if seen[entry] {
				continue
			}
			seen[entry] = true
			out = append(out, entry)
			if len(out) >= maxProviderIDs {
				return out, true
			}
		}
	}
	return out, active
}

func titleMatchesProviderIDs(t frontend.Title, ids []frontend.ProviderID) bool {
	for _, p := range ids {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(p.Provider)) {
		case "tmdb":
			if t.IDs.TMDB > 0 && strconv.FormatInt(t.IDs.TMDB, 10) == id {
				return true
			}
		case "imdb":
			if t.IDs.IMDB != "" && strings.EqualFold(t.IDs.IMDB, id) {
				return true
			}
		case "tvdb":
			if t.IDs.TVDB > 0 && strconv.FormatInt(t.IDs.TVDB, 10) == id {
				return true
			}
		}
	}
	return false
}
func (i *instance) page(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, page frontend.Page, offset int) {
	i.pageWithVersion(w, r, v, page, offset, 0, "")
}

func withBrowseMemo(r *http.Request) *http.Request {
	if r == nil {
		return r
	}
	return r.WithContext(frontend.WithRequestMemo(r.Context()))
}

func (i *instance) pageWithVersion(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, page frontend.Page, offset int, anchor frontend.RatingKey, version string) {
	i.pageWithCount(w, r, v, page, offset, anchor, version, nil)
}

func (i *instance) pageWithCount(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, page frontend.Page, offset int, anchor frontend.RatingKey, version string, count *bool) {
	if page.Expanding {
		w.Header().Set("Cache-Control", "no-store")
	}
	if !beginItemPage(w, r) {
		return
	}
	items := i.renderTitlePage(r, v, page.Items, anchor, version)
	total := max(page.Total+len(items)-len(page.Items), len(items))
	if count != nil && !*count || !queryBool(r, "EnableTotalRecordCount", true) {
		total = 0
	}
	result := i.queryResult(items, total, offset)
	if count != nil {
		result["StartIndex"] = offset
	}
	i.replyItems(w, r, result)
}

// titlePageInsert puts other items before title at of a page, or at its end.
type titlePageInsert struct {
	at    int
	items []any
}

func (i *instance) renderTitlePage(r *http.Request, v *frontend.Viewer, titles []frontend.Title, anchor frontend.RatingKey, version string, inserts ...titlePageInsert) []any {
	if len(titles) == 0 {
		items := []any{}
		for _, insert := range inserts {
			items = append(items, insert.items...)
		}
		return items
	}
	r = withJellyfinListFiles(withBrowseMemo(withListMediaEstimate(withSeriesStudioCache(r))))
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	state, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		// Watch state is decoration on a browse page. A transient store
		// failure (SQLite writer contention turned whole /Items pages
		// into 503s, #614) must not fail browsing: serve the page with
		// unwatched defaults and log it, as Next Up already does.
		if i.host.Log != nil {
			i.host.Log.Warn("jellyfin page user data unavailable", "err", err)
		}
		state = map[frontend.RatingKey]frontend.WatchStatus{}
	}
	items := make([]any, 0, len(titles))
	r = i.withLibraryCardArtwork(r, v, "")
	perftrace.CataloguePhase(r.Context(), "page_facts")
	ratingFacts := i.pageRatingFacts(r, v, titles)
	paths := i.virtualPaths(r, v, keys)
	r = i.pageEditions(r, v, keys)
	r = i.withListedVersionPage(r, v, titles)
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), titles, i.host.BrowseClock()))
	r = i.noteLocalUnplayedCounts(r, v, titles)
	i.fillSeriesTitles(r, v, titles)
	if i.protocol == "jellyfin" {
		i.prefetchSeriesFacts(r, v, titles)
	}
	r = i.primeTitleLibraries(r, v, titles)
	i.prefetchGenreItems(r, v, titles)
	r = r.WithContext(i.withEmbyFacetPage(r.Context(), titles))
	// The default batch signs the page and parents together. Keep parent
	// grants separate for filtered or ranked pages.
	if listImageKinds(r) != nil || len(rankedRowRanks(r)) > 0 {
		perftrace.CataloguePhase(r.Context(), "parent_artwork")
		i.prefetchParentArtwork(r, titles)
	}
	var rankedEditions map[frontend.RatingKey][]jellyfinEdition
	if len(rankedRowRanks(r)) > 0 {
		rankedEditions = make(map[frontend.RatingKey][]jellyfinEdition, len(titles))
		for _, title := range titles {
			if mbIsBookItem(title) {
				continue
			}
			editions := i.jellyfinEditions(r, v, title, paths[title.Key])
			rankedEditions[title.Key] = editions
			if len(editions) > 1 {
				// This list expands one title into several cards. Its title
				// positions can no longer label the rendered cards.
				r = r.WithContext(context.WithValue(r.Context(), rankedRowKey{}, map[frontend.RatingKey]int(nil)))
			}
		}
	}
	perftrace.CataloguePhase(r.Context(), "artwork")
	images := i.gridListImages(r, titles)
	titles = i.viewerTitles(r, v, titles)
	perftrace.CataloguePhase(r.Context(), "render")
	for idx, title := range titles {
		for _, insert := range inserts {
			if idx == insert.at {
				items = append(items, insert.items...)
			}
		}
		editions := rankedEditions[title.Key]
		if rankedEditions == nil && !mbIsBookItem(title) {
			editions = i.jellyfinEditions(r, v, title, paths[title.Key])
		}
		if len(editions) > 1 {
			for _, edition := range editions {
				item := i.itemDTO(r, title, state[title.Key])
				item["Id"] = edition.handle
				item["MediaSources"] = []any{edition.source}
				applyJellyfinEditionFacts(item, edition.media)
				if p, _ := edition.source["Path"].(string); p != "" {
					item["Path"] = p
				} else if p := paths[title.Key]; p != "" {
					item["Path"] = p
				}
				for key, value := range images[title.Key] {
					item[key] = value
				}
				applyCardArtwork(r, item)
				i.shapeJellyfinItem(r, v, item, title)
				i.jellyfinListFacts(r, item, title)
				i.jellyfinListFields(r, item, title)
				i.embyListFields(r, item)
				i.stripPlaceholderMedia(item, title)
				i.applyListedRatings(item, ratingFacts, title.Key)
				applyRowCounts(r, item, title)
				items = append(items, item)
			}
			continue
		}
		item := i.itemDTO(r, title, state[title.Key])
		if version != "" && title.Key == anchor {
			item["Id"] = version
		}
		if len(editions) == 1 {
			item["MediaSources"] = []any{editions[0].source}
			applyJellyfinEditionFacts(item, editions[0].media)
		}
		if p := paths[title.Key]; p != "" && (version == "" || title.Key != anchor) {
			item["Path"] = p
		}
		for key, value := range images[title.Key] {
			item[key] = value
		}
		applyCardArtwork(r, item)
		i.shapeJellyfinItem(r, v, item, title)
		i.jellyfinListFacts(r, item, title)
		i.jellyfinListFields(r, item, title)
		i.embyListFields(r, item)
		i.stripPlaceholderMedia(item, title)
		i.applyListedRatings(item, ratingFacts, title.Key)
		applyRowCounts(r, item, title)
		items = append(items, item)
	}
	for _, insert := range inserts {
		if insert.at == len(titles) {
			items = append(items, insert.items...)
		}
	}
	return items
}

func (i *instance) children(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.catchUpBrowse(w, r, v, token, r.PathValue("id"), false) {
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if i.protocol == "jellyfin" {
		// Keep provider and availability work off the season read and its
		// decoration. The experience still schedules cold detail refresh.
		r = r.WithContext(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
	}
	key, err := i.resolveItemKey(r, v, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	q := itemQuery(r)
	r = collectionChildSort(r, key, &q)
	if len(route.Query(r.URL.Query(), "Limit")) == 0 {
		q.Limit = showChildPageMax
	}
	if key.IsPluginKey() && q.Level == "" && q.Role == "" && len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
		if detail, derr := i.host.Experience.Item(frontend.WithNoContainerExpand(r.Context()), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key}); derr == nil && detail.Title.PrimaryChildLevel != "" {
			q.Level = detail.Title.PrimaryChildLevel
		}
	}
	perftrace.CataloguePhase(r.Context(), "season_children")
	page, err := i.listChildren(frontend.WithColdDetail(r.Context(), key), r, v, key, q)
	if err != nil {
		writeShowLookupError(w, r, err)
		return
	}
	i.nameChildSeries(r, v, key, &page)
	i.page(w, r, v, page, q.Offset)
}

func writeShowLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, frontend.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrDetailPending) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "2")
	}
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
}

func (i *instance) search(w http.ResponseWriter, r *http.Request) {
	// Search hints carry primary image grants, but no hash or dimensions.
	ctx := frontend.WithoutArtworkMetadata(frontend.WithoutSynchronousArtworkMetadata(r.Context()))
	r = r.WithContext(frontend.WithSearchMemo(frontend.WithSearchSummaryFacts(ctx)))
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	terms := route.Query(r.URL.Query(), "searchTerm")
	if len(terms) != 1 {
		http.Error(w, "Bad Request", 400)
		return
	}
	q := itemQuery(r)
	parent := libraryParents(r)
	if len(parent) == 1 && strings.EqualFold(parent[0], catchUpViewID()) {
		perftrace.CataloguePhase(r.Context(), "search_hints_catch_up")
		var hints []any
		total := 0
		if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok && strings.TrimSpace(terms[0]) != "" {
			page, err := lib.CatchUpItems(r.Context(), v, frontend.CatchUpQuery{Search: terms[0], Offset: q.Offset, Limit: max(q.Limit, 1)})
			if err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			total = page.Total
			for _, item := range paging.Slice(page.Items, 0, q.Limit) {
				dto := i.catchUpDTO(r, item, token)
				dto["ItemId"] = dto["Id"]
				hints = append(hints, dto)
			}
		}
		i.replyItems(w, r, map[string]any{"SearchHints": append([]any{}, hints...), "TotalRecordCount": total})
		return
	}
	perftrace.CataloguePhase(r.Context(), "search_hints_filters")
	if err := i.resolveFilters(r, v, &q); err != nil {
		i.replyItems(w, r, map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0})
		return
	}
	i.writeSearchSequence(w, r, v, token, terms[0], q, true, false)
}

func (i *instance) titleSearchHints(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) []any {
	hints := make([]any, 0, len(titles))
	// Hints carry the poster grant as PrimaryImageTag, as Jellyfin's do;
	// without it clients draw every result as a blank card.
	images := i.gridListImages(r, titles)
	for _, t := range i.viewerTitles(r, viewer, titles) {
		id := ids.RatingKeyGUID(t.Key)
		kind := mbItemType(t)
		hint := map[string]any{"Id": id, "ItemId": id, "Name": t.Title, "Type": kind, "ProductionYear": t.Year, "IsFolder": mbIsFolder(t)}
		if tags, ok := images[t.Key]["ImageTags"].(map[string]string); ok && tags["Primary"] != "" {
			hint["PrimaryImageTag"] = tags["Primary"]
		}
		if i.protocol == "jellyfin" {
			if mediaType, ok := mbMediaType(t); ok {
				hint["MediaType"] = mediaType
			}
			if t.Runtime > 0 {
				hint["RunTimeTicks"] = t.Runtime.Nanoseconds() / 100
			}
			if t.Type == "episode" && !mbDeclaredNonVideo(t) {
				hint["IndexNumber"] = t.Episode
				hint["ParentIndexNumber"] = t.Season
				if t.ShowTitle != "" {
					hint["Series"] = t.ShowTitle
				}
			}
		}
		hints = append(hints, hint)
	}
	return hints
}

func (i *instance) items(w http.ResponseWriter, r *http.Request) {
	r = withBrowseMemo(r)
	if terms := route.Query(r.URL.Query(), "searchTerm"); len(terms) == 1 && strings.TrimSpace(terms[0]) != "" {
		// Send available image metadata without waiting for background hashing.
		r = r.WithContext(frontend.WithoutSynchronousArtworkMetadata(r.Context()))
	}
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	var start int
	if values := route.Query(r.URL.Query(), "StartIndex"); len(values) == 1 {
		if n, err := strconv.Atoi(values[0]); err == nil {
			start = n
		} else if errors.Is(err, strconv.ErrRange) && n > 0 {
			i.replyItems(w, r, i.queryResult([]any{}, 0, n))
			return
		}
	}
	deep := start > maxPageOffset
	if deep {
		parent := firstLibraryParent(r)
		id, err := ids.ParseGUID(ids.View, parent)
		// These routes own their pagination and have no library seek.
		if start > math.MaxInt-maxPageSize-1 ||
			(parent != "" && !unscopedLibraryRequest(r) && (err != nil || ids.PersonalView(id) || id == collectionsViewNumber || id == liveTVViewNumber || id == catchUpViewNumber)) ||
			len(route.Query(r.URL.Query(), "Ids")) != 0 || len(parseMusicParents(r)) != 0 ||
			requestedSpecialItems(r) != specialNone || liveChannelTypesOnly(r) {
			i.replyItems(w, r, i.queryResult([]any{}, 0, start))
			return
		}
	}
	if i.catchUpBrowse(w, r, v, token, firstLibraryParent(r), isCatchUpRecursive(r)) {
		return
	}
	if itemIDs := route.Query(r.URL.Query(), "Ids"); len(itemIDs) == 1 && frontend.IsCatchUpGUID(itemIDs[0]) {
		lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary)
		items := []any{}
		if ok {
			item, err := lib.CatchUpItem(r.Context(), v, itemIDs[0])
			if watch, ok := i.catchUpWatchState(); ok && err == nil {
				item, err = frontend.CatchUpWithRollup(r.Context(), watch, v, item)
			}
			if err == nil {
				items = append(items, i.catchUpDTO(r, item, token))
			}
		}
		i.replyItems(w, r, i.queryResult(items, len(items), 0))
		return
	}
	q := itemQuery(r)
	q.NoTotal = !queryBool(r, "EnableTotalRecordCount", true)
	if deep {
		if q.Filter.Query != "" {
			i.replyItems(w, r, i.queryResult([]any{}, 0, start))
			return
		}
		q.Offset, q.SeekOnly = start, true
	}
	if i.writeMediaPathItems(w, r, v, q) {
		return
	}
	if i.host.Experience != nil && slices.Contains(q.Types, frontend.TypeEpisode) && q.Filter.Query == "" {
		// The listing and its parent/artwork decoration use stored metadata.
		// Provider refreshes can populate a subsequent poll independently.
		r = r.WithContext(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
		if i.protocol == "jellyfin" && unscopedLibraryRequest(r) {
			r = r.WithContext(frontend.WithStoredArtwork(r.Context()))
		}
	}
	if liveChannelTypesOnly(r) && (q.Filter.Query == "" || !unscopedLibraryRequest(r) || q.FilterByProviderIDs || !liveSearchTypesOnly(r)) {
		parent, _ := ids.ParseGUID(ids.View, firstLibraryParent(r))
		if q.FilterByProviderIDs || !unscopedLibraryRequest(r) && parent != liveTVViewNumber {
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		// Swiftfin › Media › Live TV › Channels asks /Items for LiveTvChannel.
		// The catalogue library is the wrong index and was counting every season.
		i.writeLiveChannelItems(w, r, v)
		return
	}
	if i.writeThemeItemsByID(w, r, v) {
		return
	}
	if unscopedLibraryRequest(r) && i.writeLiveItemsByID(w, r, v) {
		return
	}
	if parent := libraryParents(r); len(parent) == 1 && i.liveTVEnabled(r.Context(), v) {
		// Opening the Live TV folder (Jellyfin Web's Live TV library) browses
		// its channels; without this the folder 404'd while /LiveTv/Channels
		// worked. Answer the same channel list.
		if n, e := ids.ParseGUID(ids.View, parent[0]); e == nil && n == liveTVViewNumber {
			if q.FilterByProviderIDs {
				i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
				return
			}
			i.writeLiveChannelItems(w, r, v)
			return
		}
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	musicParents := parseMusicParents(r)
	if len(musicParents) == 0 && i.writeItemsByID(w, r, v, q) {
		return
	}
	parent := libraryParents(r)
	if len(parent) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	}
	if len(parent) == 1 {
		if n, e := ids.ParseGUID(ids.View, parent[0]); e == nil && n == collectionsViewNumber {
			if q.FilterByProviderIDs {
				i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
				return
			}
			i.writeBoxSets(w, r, v, q)
			return
		}
	}
	switch requestedSpecialItems(r) {
	case specialBoxSets:
		if q.FilterByProviderIDs || (len(parent) == 1 && i.pluginView(r, v, parent[0])) {
			// Catalogue collections belong to the built-in libraries; a
			// plugin library has none of them.
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		i.writeBoxSets(w, r, v, q)
		return
	case specialPlaylists:
		if q.FilterByProviderIDs || !unscopedLibraryRequest(r) {
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		i.writePlaylists(w, r, v, q)
		return
	}
	if _, err := i.navigationWithVersion(r, v, &q, false); err != nil {
		http.Error(w, "Invalid navigation anchor", http.StatusBadRequest)
		return
	}
	if len(parent) == 1 {
		if id, e := ids.ParseGUID(ids.View, parent[0]); e == nil && ids.PersonalView(id) {
			i.writePersonalItems(w, r, v, id, q)
			return
		}
	}
	if err := i.resolveBrowseFilters(r, v, &q, false); err != nil {
		i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
		return
	}
	ctx := frontend.WithBoundedItemTotals(r.Context())
	if v.IsOwner && isInfuseRequest(r) {
		ctx = frontend.WithFirstPageItemTotal(ctx)
	}
	r = r.WithContext(ctx)
	perftrace.CataloguePhase(r.Context(), "listing")
	var page frontend.Page
	if len(musicParents) > 0 {
		page, err := i.musicParentPage(r, v, q, musicParents, firstLibraryParent(r))
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		i.page(w, r, v, page, q.Offset)
		return
	}
	if search := q.Filter.Query; search != "" && !q.FilterByProviderIDs && !hasEmptyArtistFilter(r) {
		only, _ := personTypesOnly(q)
		view := facetView(r)
		if only || view != "invalid" {
			r = withBrowseMemo(r)
			r = r.WithContext(frontend.WithSearchMemo(i.host.Experience.NoProviderWait(r.Context())))
			if view != "" && q.Recursive && len(q.UnservedTypes) == 0 &&
				(slices.Contains(q.Types, frontend.TypeEpisode) || slices.Contains(q.Types, frontend.TypeSeason)) {
				// A recursive search explicitly asking for children lists the
				// stored episodes and seasons in this view. The indexed browse
				// applies view membership and availability before paging them.
				indexed := q
				indexed.IndexedOnly = true
				indexed.NoTotal = q.NoTotal
				if q.Limit == 0 {
					indexed.Offset, indexed.Limit = 0, 1
				}
				page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), view, indexed)
				switch {
				case err == nil:
					if q.Limit == 0 {
						page.Items = nil
					}
					i.page(w, r, v, page, q.Offset)
					return
				case errors.Is(err, frontend.ErrNotAvailable):
					// Unsupported indexed filters can still use ranked search.
				case errors.Is(err, frontend.ErrNotFound):
					i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
					return
				default:
					http.Error(w, "Unavailable", 503)
					return
				}
			}
			i.writeSearchSequence(w, r, v, token, search, q, false, false)
			return
		}
	}
	if hasEmptyArtistFilter(r) {
		i.page(w, r, v, frontend.Page{Items: []frontend.Title{}}, q.Offset)
		return
	}
	watchEpisodes := q.Recursive && q.Watched != nil && len(q.Types) == 1 && q.Types[0] == frontend.TypeEpisode
	viewParent := false
	if len(parent) == 1 {
		_, err := ids.ParseGUID(ids.View, parent[0])
		viewParent = err == nil
	}
	if q.Filter.Query == "" && (viewParent || watchEpisodes && unscopedLibraryRequest(r)) {
		// Keep the absolute offset so later pages don't repeat a clamped window.
		const maxInt = int(^uint(0) >> 1)
		q.Offset = min(queryNonnegativeInt(r, "StartIndex", 0), maxInt-maxPageSize)
	}
	if unscopedLibraryRequest(r) && q.Recursive && q.StartAt == 0 && q.AdjacentTo == 0 &&
		len(q.Types) > 0 && len(q.UnservedTypes) == 0 &&
		!slices.ContainsFunc(q.Types, func(typ frontend.MediaType) bool {
			return typ != frontend.TypeMovie && typ != frontend.TypeShow
		}) {
		// The root title union pages by the actual ordinal in SQL.
		// The cursor-walk clamp would repeat the same deep page.
		if values := route.Query(r.URL.Query(), "StartIndex"); len(values) == 1 {
			if start, parseErr := strconv.Atoi(values[0]); parseErr == nil && start >= 0 {
				const maxInt = int(^uint(0) >> 1)
				q.Offset = min(start, maxInt-maxPageSize)
			}
		}
	}
	countOnly := q.Limit == 0
	q.NoTotal = !queryBool(r, "EnableTotalRecordCount", true)
	if countOnly && q.NoTotal {
		count := false
		i.pageWithCount(w, r, v, frontend.Page{}, q.Offset, 0, "", &count)
		return
	}
	// The experience layer reserves zero for internal unbounded reads.
	// A count request needs only the total from a bounded first page.
	offset := q.Offset
	if countOnly {
		q.Limit = 1
		q.Offset = 0
		q.IndexedOnly, q.SeekOnly = true, false
	}
	if viewID, ok := i.viewForRequestedTypes(r, v, q); ok && (len(parent) == 0 || parent[0] == "") {
		// IncludeItemTypes names only kinds one plugin library presents
		// (MusicAlbum, AudioBook, Book…): list that library, not the server.
		page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), viewID, q)
	} else if unscopedLibraryRequest(r) {
		q.CountOnly = countOnly
		page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), "", q)
	} else if id, e := ids.ParseGUID(ids.View, parent[0]); e == nil {
		pq := q
		if q.Filter.Query != "" && !countOnly {
			pq.NoTotal = !queryBool(r, "EnableTotalRecordCount", true)
			r = withBrowseMemo(r.WithContext(i.host.Experience.NoProviderWait(r.Context())))
		}
		random := !countOnly && sortByRandom(r) && q.Limit > 0
		if random && !i.pluginView(r, v, parent[0]) {
			// Catalogue libraries shuffle the whole library in SQL. The
			// scope keeps one seed while the app pages through it; a new
			// first page draws a new one.
			pq.Sort = frontend.SortRandom
			r = r.WithContext(frontend.WithBrowseScope(r.Context(), randomBrowseScope(r, parent[0])))
			random = false
		}
		random = random && q.Offset == 0
		ctx := r.Context()
		if !countOnly {
			ctx = frontend.WithPluginLibraryOpen(ctx)
		}
		if random {
			// Plugin libraries use a bounded random window. The reply
			// still reports the offset the app requested.
			probe := q
			probe.Sort, probe.Desc, probe.Limit = "", false, 1
			if probe.NoTotal && watchEpisodes {
				probe.Limit = maxRandomBrowseWindow
			}
			if first, e := i.host.Experience.LibraryItems(ctx, v, device(r), ids.Decimal(id), probe); e == nil {
				pool := min(first.Total, maxRandomBrowseWindow)
				if probe.NoTotal && watchEpisodes {
					pool = len(first.Items)
				}
				if pool > q.Limit {
					pq.Sort, pq.Desc = "", false
					pq.Offset = rand.IntN(pool - q.Limit + 1)
				}
			}
		}
		page, err = i.host.Experience.LibraryItems(ctx, v, device(r), ids.Decimal(id), pq)
		if random && err == nil && len(page.Items) > 1 {
			shuffled := append([]frontend.Title(nil), page.Items...)
			rand.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
			page.Items = shuffled
		}
	} else if key, e := i.resolveItemKey(r, v, parent[0]); e == nil {
		r = collectionChildSort(r, key, &q)
		if key.Kind() == frontend.KindShow && q.Recursive && len(q.Types) == 1 && q.Types[0] == frontend.TypeEpisode {
			i.seriesPlayQuery(r, v, &q)
		}
		if countOnly {
			page, err = i.host.Experience.Children(r.Context(), v, device(r), key, q)
		} else {
			page, err = i.listChildren(r.Context(), r, v, key, q)
		}
		if key.Kind() == frontend.KindCollection && err == nil {
			detail, e := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key})
			if e == nil && detail.Collection != nil && detail.Collection.RankedTop10 {
				if q.Offset >= 10 {
					page.Items = nil
				} else {
					page.Items = page.Items[:min(len(page.Items), 10-q.Offset)]
				}
				page.Total = min(page.Total, 10)
				r = withRankedRow(r, true, page.Items, q.Offset)
			}
		}
	} else {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		if errors.Is(err, frontend.ErrLibraryPageUnavailable) {
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		if errors.Is(err, frontend.ErrNotFound) {
			if q.StartAt != 0 || q.AdjacentTo != 0 {
				http.NotFound(w, r)
				return
			}
			i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
			return
		}
		http.Error(w, "Unavailable", 503)
		return
	}
	if countOnly {
		if page.Expanding {
			w.Header().Set("Cache-Control", "no-store")
		}
		i.replyItems(w, r, i.queryResult([]any{}, page.Total, offset))
		return
	}
	if q.NoTotal {
		count := false
		i.pageWithCount(w, r, v, page, q.Offset, 0, "", &count)
		return
	}
	i.page(w, r, v, page, q.Offset)
}

// itemCollections exposes a film's native franchise BoxSet on its detail page.
func (i *instance) itemCollections(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	start := max(0, queryInt(r, "StartIndex", 0))
	items := []any{}
	total := 0
	key, err := i.resolveItemKey(r, v, r.PathValue("id"))
	if err == nil && key.Kind() == frontend.KindMovie && i.host.Experience != nil {
		ctx := i.host.Experience.NoProviderWait(r.Context())
		req := frontend.ItemRequest{Viewer: v, Device: device(r), Key: key, IntroOnly: true}
		if detail, err := i.host.Experience.Item(ctx, req); err == nil && detail.Title.CollectionID > 0 {
			req.Key, req.IntroOnly = frontend.CollectionKey(detail.Title.CollectionID), false // with the number of its films
			if detail, err := i.host.Experience.Item(ctx, req); err == nil && detail.Collection != nil && detail.Collection.ChildCount > 0 {
				total = 1
				if start == 0 && queryInt(r, "Limit", 50) != 0 {
					items = append(items, i.boxSetDTO(*detail.Collection))
				}
			}
		}
	}
	i.replyItems(w, r, i.queryResult(items, total, start))
}

// maxItemsByID bounds one /Items?Ids= lookup; apps send a screen's worth.
const maxItemsByID = 200

// writeItemsByID answers /Items?Ids=a,b,c with exactly those titles, in the
// order asked, each through the viewer's own item authorization. Apps fetch
// an item page, a queue or a SyncPlay playlist this way (Streamyfin, Findroid,
// Jellyfin Web); without it the filter was dropped and the whole library came
// back, so the app opened the first title of the library instead. Ids that
// are not titles, or that this viewer may not see, are left out.
func (i *instance) writeItemsByID(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, q frontend.ItemQuery) bool {
	values := route.Query(r.URL.Query(), "Ids")
	if len(values) == 0 {
		return false
	}
	var keys []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	r = r.WithContext(withListVersionScope(r.Context()))
	versionLookups := 0
	for _, value := range values {
		for _, id := range strings.Split(value, ",") {
			if len(keys) == maxItemsByID {
				break
			}
			id = strings.TrimSpace(id)
			key, err := ids.ParseRatingKeyGUID(id)
			if err != nil && id != "" && versionLookups < maxItemsByID {
				versionLookups++
				key, err = i.resolveItemKey(r, v, id)
			}
			if err != nil || seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	r = withBrowseMemo(r)
	page := frontend.Page{Items: make([]frontend.Title, 0, len(keys))}
	if batch, ok := i.host.Experience.(frontend.TitleBatchReader); ok {
		if titles, err := batch.BatchTitles(r.Context(), v, keys); err == nil {
			page.Items = titles
		}
	} else {
		for _, key := range keys {
			detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key})
			if err != nil {
				continue
			}
			page.Items = append(page.Items, detail.Title)
		}
	}
	page.Items = i.libraryTitleFilter(r, v, facetView(r), page.Items)
	page.Items = slices.DeleteFunc(page.Items, func(title frontend.Title) bool {
		return (title.Key.IsPluginKey() || title.Key.IsLocalPersonalKey()) && !q.MatchesItemTypes(title)
	})
	page.Total = len(page.Items)
	i.page(w, r, v, page, 0)
	return true
}

// maxRandomBrowseWindow bounds SortBy=Random offsets so library browse stays
// O(1) independent of total catalog size.
const maxRandomBrowseWindow = 500

// Only a root request may use the global search indexes.
func unscopedLibraryRequest(r *http.Request) bool {
	return facetView(r) == ""
}

func (i *instance) similar(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	q := itemQuery(r)
	if i.catchUpNoRelatedItems(w, r, r.PathValue("id"), i.queryResult([]any{}, 0, q.Offset)) {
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
	q.SearchView = facetView(r)
	jellyfinSeries := i.protocol == "jellyfin" && key.Kind() == frontend.KindShow
	p, err := i.host.Experience.Similar(r.Context(), v, device(r), key, q)
	if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) && (q.SearchView != "" || jellyfinSeries) {
		i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if jellyfinSeries {
		// Jellyfin's Similar endpoint reports the number of returned items.
		p.Page.Total = len(p.Page.Items)
	}
	i.page(w, r, v, p.Page, q.Offset)
}
func (i *instance) ancestors(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if _, err := ids.ParseGUID(ids.Channel, r.PathValue("id")); err == nil && i.liveTVEnabled(r.Context(), v) {
		if _, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, r.PathValue("id")); err != nil {
			http.NotFound(w, r)
			return
		}
		jsonReply(w, []any{})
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
	titles, err := i.host.Experience.Ancestors(r.Context(), v, device(r), key)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, t := range titles {
		keys = append(keys, t.Key)
	}
	state, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		if i.host.Log != nil {
			i.host.Log.Warn("jellyfin ancestors user data unavailable", "err", err)
		}
		state = map[frontend.RatingKey]frontend.WatchStatus{}
	}
	items := make([]any, 0, len(titles))
	paths := i.virtualPaths(r, v, keys)
	ratingFacts := i.pageRatingFacts(r, v, titles)
	r = i.primeTitleLibraries(r, v, titles)
	for _, t := range i.viewerTitles(r, v, titles) {
		item := i.itemDTO(r, t, state[t.Key])
		if p := paths[t.Key]; p != "" {
			item["Path"] = p
		}
		i.shapeJellyfinItem(r, v, item, t)
		i.jellyfinSeasonListFields(r, item, t)
		i.applyListedRatings(item, ratingFacts, t.Key)
		items = append(items, item)
	}
	if key.IsPluginKey() || key.IsLocalPersonalKey() {
		// Experience exposes the hierarchy root first. A root item has no
		// title ancestors, so read its own library ID without expanding it.
		var libraryID frontend.LibraryID
		if len(titles) > 0 {
			libraryID = titles[0].LibraryID
		} else if detail, err := i.host.Experience.Item(frontend.WithNoContainerExpand(r.Context()), frontend.ItemRequest{
			Viewer: v, Device: device(r), Key: key,
		}); err == nil {
			libraryID = detail.Title.LibraryID
		}
		if libraryID > 0 {
			views, err := i.host.Experience.Views(r.Context(), v)
			if err != nil {
				http.Error(w, "Unavailable", http.StatusServiceUnavailable)
				return
			}
			for _, view := range views {
				if view.ID == ids.Decimal(int64(libraryID)) {
					if folder, ok := i.collectionFolder(r, v, view); ok {
						items = append(items, folder)
					}
					break
				}
			}
		}
		// MediaBrowser lists parents from the immediate parent outward.
		slices.Reverse(items[:len(titles)])
	}
	i.replyItems(w, r, items)
}

func (i *instance) selectSeasonID(r *http.Request, viewer *frontend.Viewer, show frontend.RatingKey) (*frontend.Title, error) {
	values := route.Query(r.URL.Query(), "SeasonId")
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return nil, nil
	}
	if len(values) != 1 {
		return nil, errors.New("ambiguous season")
	}
	key, err := ids.ParseRatingKeyGUID(values[0])
	if err != nil || key.Kind() != frontend.KindSeason {
		return nil, frontend.ErrNotFound
	}
	title, ok := i.storedListTitle(r, viewer, key)
	if !ok && viewer != nil {
		// Of a season without a row only its episodes are stored. /Items opens it, too.
		detail, err := i.host.Experience.Item(frontend.WithNoContainerExpand(r.Context()), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key})
		title, ok = detail.Title, err == nil && detail.Title.Key == key
	}
	// Swiftfin sends the season id as the path id too
	// (/Shows/{seasonId}/Episodes?seasonId={seasonId}); Jellyfin answers from
	// SeasonId alone, so accept the season itself in place of its series.
	if !ok || title.Type != frontend.TypeSeason || (parentShowKey(title) != show && key != show) {
		return nil, frontend.ErrNotFound
	}
	return &title, nil
}

// pluginSeason resolves a season container for a plugin show or season path.
// asked is false when the request names no season. A zero key with asked true
// means the season could not be resolved for the path.
func (i *instance) pluginSeason(r *http.Request, v *frontend.Viewer, parent frontend.RatingKey, number *int) (season frontend.RatingKey, asked bool) {
	if values := route.Query(r.URL.Query(), "SeasonId"); len(values) > 0 && !(len(values) == 1 && values[0] == "") {
		if len(values) != 1 {
			return 0, true
		}
		key, err := ids.ParseRatingKeyGUID(values[0])
		if err != nil || !key.IsPluginKey() {
			return 0, true
		}
		title, ok := i.storedListTitle(r, v, key)
		if !ok || title.Type != frontend.TypeSeason {
			return 0, true
		}
		// Swiftfin can put the same season ID in both the path and query.
		if key != parent && title.ShowKey != parent && title.ParentKey != parent {
			return 0, true
		}
		return key, true
	}
	if number == nil {
		return 0, false
	}
	seasons, err := i.host.Experience.Children(r.Context(), v, device(r), parent, frontend.ItemQuery{Limit: showChildPageMax})
	if err != nil {
		return 0, true
	}
	for _, s := range seasons.Items {
		if s.Type == "season" && s.Season == *number {
			return s.Key, true
		}
	}
	return 0, true
}

func (i *instance) episodes(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.catchUpBrowse(w, r, v, token, r.PathValue("id"), true) {
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	// Roku's typed screen node can supply an empty showID. Use only its
	// explicit episode anchor, never a library search, to recover the parent.
	showID := r.PathValue("id")
	if showID == "" {
		anchors := route.Query(r.URL.Query(), "StartItemId")
		if len(anchors) == 1 {
			if anchor, e := i.resolveItemKey(r, v, anchors[0]); e == nil && anchor.Kind() == frontend.KindEpisode {
				if show := i.seriesForItem(r, v, anchor); show != 0 {
					showID = ids.RatingKeyGUID(show)
				}
			}
		}
		if showID == "" {
			i.page(w, r, v, frontend.Page{}, 0)
			return
		}
	}
	key, err := i.resolveItemKey(r, v, showID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	q := itemQuery(r)
	if len(route.Query(r.URL.Query(), "Limit")) == 0 {
		q.Limit = showChildPageMax
	}
	version, err := i.navigationWithVersion(r, v, &q, true)
	if err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Invalid navigation anchor", http.StatusBadRequest)
		return
	}
	q.Types = []frontend.MediaType{"episode"}
	q.Recursive = true
	if vals := route.Query(r.URL.Query(), "Season"); len(vals) == 1 {
		season, e := strconv.Atoi(vals[0])
		if e != nil || season < 0 {
			http.Error(w, "Bad Request", 400)
			return
		}
		q.Season = &season
	}
	// A plugin library published as TV shows keeps its own item tree: a season
	// is a container item, not a TMDB season number. Answer SeasonId (and
	// Season=<index>) with that container's children.
	if key.IsPluginKey() {
		if seasonKey, asked := i.pluginSeason(r, v, key, q.Season); asked {
			if seasonKey == 0 {
				i.page(w, r, v, frontend.Page{}, q.Offset)
				return
			}
			sq := q
			sq.Types, sq.Recursive, sq.Season = nil, false, nil
			page, cerr := i.listChildren(frontend.WithColdDetail(r.Context(), seasonKey), r, v, seasonKey, sq)
			if cerr != nil {
				if errors.Is(cerr, frontend.ErrNotFound) {
					i.page(w, r, v, frontend.Page{}, q.Offset)
					return
				}
				http.Error(w, "Unavailable", 503)
				return
			}
			i.pageWithVersion(w, r, v, page, q.Offset, q.StartAt, version)
			return
		}
	}
	// SeasonId is the season item Swiftfin asks for. It wins over Season so a
	// season folder cannot be filled with the rest of the series.
	season, err := i.selectSeasonID(r, v, key)
	if err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			i.page(w, r, v, frontend.Page{}, q.Offset)
			return
		}
		http.Error(w, "Bad Request", 400)
		return
	}
	requested := key
	if season != nil {
		requested = season.Key
		q.Season = &season.Season
		key = parentShowKey(*season)
	}
	if page, ok := i.watchOrderEpisodePage(r, v, key, q); ok {
		i.pageWithVersion(w, r, v, page, q.Offset, q.StartAt, version)
		return
	}
	i.seriesPlayQuery(r, v, &q)
	ctx := frontend.WithColdDetail(r.Context(), requested)
	pending := func() bool { return false }
	if requested == key && key.Kind() == frontend.KindShow && q.Season == nil && !q.FilterByProviderIDs {
		ctx, pending = frontend.WithPendingEpisodeList(ctx, key)
		ctx = frontend.WithCompleteEpisodeList(ctx, key)
	}
	page, err := i.listChildren(ctx, r, v, key, q)
	if errors.Is(err, frontend.ErrDetailPending) {
		w.Header().Set("Cache-Control", "no-store")
		i.pageWithVersion(w, r, v, frontend.Page{}, q.Offset, q.StartAt, version)
		return
	}
	if err != nil {
		writeShowLookupError(w, r, err)
		return
	}
	if pending() {
		w.Header().Set("Cache-Control", "no-store")
	}
	i.pageWithVersion(w, r, v, page, q.Offset, q.StartAt, version)
}

// seriesPlayQuery scopes show-level episode lists used to build playback
// queues. A named season or Specials episode still opens that season.
func (i *instance) seriesPlayQuery(r *http.Request, v *frontend.Viewer, q *frontend.ItemQuery) {
	if q.Season != nil || q.FilterByProviderIDs || q.Favorite != nil || (q.Watched != nil && *q.Watched) {
		return
	}
	q.RegularEpisodesOnly = true
	for _, anchor := range []frontend.RatingKey{q.StartAt, q.AdjacentTo} {
		if anchor == 0 {
			continue
		}
		title, ok := i.storedListTitle(r, v, anchor)
		if ok && title.Type == frontend.TypeEpisode && title.Season == 0 {
			q.RegularEpisodesOnly = false
		}
	}
}

// queryYears reads Years, which Jellyfin and Emby send as a comma list
// (a decade is Years=1990,1991,...,1999). A consecutive run is a year
// range; any other set of years is a list.
func queryYears(q *frontend.ItemQuery, values []string) {
	var years []int
	for _, value := range values {
		for _, part := range splitCSV(value) {
			if year, err := strconv.Atoi(part); err == nil && year > 0 {
				years = append(years, year)
			}
		}
	}
	if len(years) == 0 {
		return
	}
	slices.Sort(years)
	years = slices.Compact(years)
	if years[len(years)-1]-years[0] == len(years)-1 {
		q.Filter.YearFrom, q.Filter.YearTo = years[0], years[len(years)-1]
		return
	}
	q.Filter.Years = years
}

// premiereDateFilter is MinPremiereDate (op ">=") or MaxPremiereDate
// ("<="): an ISO 8601 instant, or a date, which MaxPremiereDate takes
// through the end of the day.
func premiereDateFilter(op, raw string) (frontend.DateFilter, bool) {
	raw = strings.TrimSpace(raw)
	if tm, err := time.Parse("2006-01-02", raw); err == nil {
		return frontend.DateFilter{Op: op, Unix: tm.Unix(), SpanDay: true}, true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.9999999", "2006-01-02T15:04:05"} {
		if tm, err := time.Parse(layout, raw); err == nil {
			return frontend.DateFilter{Op: op, Unix: tm.UTC().Unix()}, true
		}
	}
	return frontend.DateFilter{}, false
}

// logRowFailure records a home row that could not be built; the client is
// answered an empty row instead of an error (#421).
func (i *instance) logRowFailure(purpose frontend.RowPurpose, err error) {
	if i.host.Log != nil {
		i.host.Log.Warn("jellyfin row unavailable", "purpose", purpose, "err", err)
	}
}

// pluginView reports whether a ParentId names a plugin-provided library view.
func (i *instance) pluginView(r *http.Request, viewer *frontend.Viewer, parent string) bool {
	id, err := ids.ParseGUID(ids.View, parent)
	if err != nil || ids.PersonalView(id) {
		return false
	}
	views, err := i.host.Experience.Views(r.Context(), viewer)
	if err != nil {
		return false
	}
	want := ids.Decimal(id)
	for _, view := range views {
		if view.ID == want {
			return view.PluginID != "" || view.KindKey != ""
		}
	}
	return false
}
