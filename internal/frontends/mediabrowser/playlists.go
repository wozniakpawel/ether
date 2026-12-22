package mediabrowser

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (i *instance) playlistRoutes() error {
	routes := []struct {
		method, path string
		h            http.HandlerFunc
	}{
		{"GET", "/Playlists/{playlistId}", i.playlist},
		{"GET", "/Playlists/{playlistId}/Items", i.playlistItems},
		{"POST", "/Playlists", i.createPlaylist},
		{"POST", "/Playlists/{playlistId}/Items", i.addPlaylistItems},
		{"DELETE", "/Playlists/{playlistId}/Items", i.removePlaylistItems},
		{"POST", "/Playlists/{playlistId}/Items/{itemId}/Move/{newIndex}", i.movePlaylistItem},
		{"DELETE", "/Playlists/{playlistId}", i.deletePlaylist},
	}
	for _, entry := range routes {
		if err := i.router.Handle(entry.method, entry.path, entry.h); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) playlistLibrary(r *http.Request) (*frontend.Viewer, frontend.PlaylistLibrary, bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		return nil, nil, false
	}
	if i.host.Experience == nil {
		return viewer, nil, true
	}
	library, _ := i.host.Experience.(frontend.PlaylistLibrary)
	return viewer, library, true
}

func (i *instance) writePlaylists(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, q frontend.ItemQuery) {
	if viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	library, ok := i.host.Experience.(frontend.PlaylistLibrary)
	if !ok {
		jsonReply(w, i.queryResult([]any{}, 0, q.Offset))
		return
	}
	page, err := library.Playlists(r.Context(), viewer, frontend.PageQuery{Offset: q.Offset, Limit: q.Limit, Query: q.Filter.Query, Sort: frontend.SortSpec{Sort: q.Sort, Desc: q.Desc}})
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !beginItemPage(w, r) {
		return
	}
	items := make([]any, 0, len(page.Items))
	for _, playlist := range page.Items {
		items = append(items, i.playlistDTO(playlist))
	}
	jsonReply(w, i.queryResult(items, page.Total, q.Offset))
}

func (i *instance) playlistDTO(playlist frontend.Playlist) map[string]any {
	id := ids.RatingKeyGUID(playlist.Key)
	mediaType := "Video"
	if playlist.Audio {
		mediaType = "Audio"
	}
	sortName := playlist.TitleSort
	if sortName == "" {
		sortName = playlist.Title
	}
	item := map[string]any{
		"Id": id, "Name": playlist.Title, "Type": "Playlist", "IsFolder": true,
		"ChildCount": len(playlist.Items), "MediaType": mediaType, "Overview": playlist.Summary,
		"ServerId": i.info.ID, "SortName": sortName, "CanDelete": !playlist.Smart,
		"CanDownload": false, "ProviderIds": map[string]string{},
	}
	if i.protocol == "jellyfin" {
		i.jellyfinCollectionFolder(item, id)
		item["Type"] = "Playlist"
		item["ChildCount"] = len(playlist.Items)
		item["MediaType"] = mediaType
		item["CanDelete"] = !playlist.Smart
		delete(item, "CollectionType")
	}
	if i.protocol == "emby" {
		i.embyItemDTO(item, frontend.Title{Key: playlist.Key, Title: playlist.Title, SortTitle: playlist.TitleSort}, frontend.WatchStatus{})
		item["Type"] = "Playlist"
		item["IsFolder"] = true
		item["ChildCount"] = len(playlist.Items)
		item["MediaType"] = mediaType
	}
	return item
}

func (i *instance) playlist(w http.ResponseWriter, r *http.Request) {
	viewer, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if library == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("playlistId"))
	if err != nil || key.Kind() != frontend.KindPlaylist {
		http.NotFound(w, r)
		return
	}
	detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key})
	if err != nil {
		writePlaylistError(w, err)
		return
	}
	if detail.Playlist == nil {
		http.NotFound(w, r)
		return
	}
	jsonReply(w, i.playlistDTO(*detail.Playlist))
}

func (i *instance) playlistItems(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(frontend.WithoutSynchronousArtworkMetadata(r.Context()))
	viewer, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if library == nil || i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("playlistId"))
	if err != nil || key.Kind() != frontend.KindPlaylist {
		http.NotFound(w, r)
		return
	}
	q := itemQuery(r)
	page, err := i.host.Experience.Children(r.Context(), viewer, device(r), key, q)
	if err != nil {
		writePlaylistError(w, err)
		return
	}
	states := map[frontend.RatingKey]frontend.WatchStatus{}
	if len(page.Items) > 0 {
		keys := make([]frontend.RatingKey, len(page.Items))
		for n, title := range page.Items {
			keys[n] = title.Key
		}
		states, err = i.host.Experience.UserData(r.Context(), viewer, keys)
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	items := make([]any, 0, len(page.Items))
	r = i.primeTitleLibraries(r, viewer, page.Items)
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), page.Items, i.host.BrowseClock()))
	for idx, title := range i.viewerTitles(r, viewer, page.Items) {
		item := i.itemDTO(r, title, states[title.Key])
		i.setVideoCanDownload(viewer, item, title)
		i.attachTitleLibrary(r, viewer, item, title)
		if idx < len(page.PlaylistItemIDs) && page.PlaylistItemIDs[idx] > 0 {
			item["PlaylistItemId"] = playlistItemID(page.PlaylistItemIDs[idx])
		}
		i.stripPlaceholderMedia(item, title)
		items = append(items, item)
	}
	jsonReply(w, i.queryResult(items, page.Total, q.Offset))
}

func (i *instance) createPlaylist(w http.ResponseWriter, r *http.Request) {
	viewer, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if library == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	name, rawIDs, userID, err := playlistCreateFields(r)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if !sameViewer(viewer, userID) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	keys, err := parseTitleIDs(rawIDs)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	playlist, err := library.CreatePlaylist(r.Context(), viewer, name, keys)
	if err != nil {
		writePlaylistError(w, err)
		return
	}
	jsonReply(w, i.playlistDTO(*playlist))
}

func (i *instance) addPlaylistItems(w http.ResponseWriter, r *http.Request) {
	viewer, library, key, ok := i.playlistKey(w, r)
	if !ok {
		return
	}
	if !sameViewer(viewer, firstQuery(r, "UserId")) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	raw, err := playlistQueryIDs(r, "Ids")
	if err != nil {
		writePlaylistError(w, err)
		return
	}
	if len(raw) == 0 {
		var body struct {
			Ids idList `json:"Ids"`
		}
		if r.Body != nil && decode(r, &body) != nil {
			writePlaylistError(w, frontend.ErrBadPlaylist)
			return
		}
		raw = body.Ids
	}
	keys, err := parseTitleIDs(raw)
	if err != nil || len(keys) == 0 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if err = library.AddPlaylistItems(r.Context(), viewer, key, keys); err != nil {
		writePlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) removePlaylistItems(w http.ResponseWriter, r *http.Request) {
	viewer, _, key, ok := i.playlistKey(w, r)
	if !ok {
		return
	}
	wireIDs, err := playlistQueryIDs(r, "EntryIds")
	if err != nil || len(wireIDs) == 0 {
		writePlaylistError(w, frontend.ErrBadPlaylist)
		return
	}
	i.editPlaylistEntries(w, r, viewer, key, func(entries []frontend.PlaylistEntry) (frontend.PlaylistMutation, error) {
		present := make(map[int64]bool, len(entries))
		for _, entry := range entries {
			present[entry.StorageID] = true
		}
		edit := frontend.PlaylistMutation{Operation: "remove"}
		for _, wireID := range wireIDs {
			id, err := parsePlaylistItemID(wireID)
			if err != nil || !present[id] {
				return frontend.PlaylistMutation{}, frontend.ErrNotFound
			}
			edit.ItemIDs = append(edit.ItemIDs, id)
		}
		return edit, nil
	})
}

func (i *instance) movePlaylistItem(w http.ResponseWriter, r *http.Request) {
	viewer, _, key, ok := i.playlistKey(w, r)
	if !ok {
		return
	}
	to, err := strconv.Atoi(r.PathValue("newIndex"))
	if err != nil || to < 0 {
		writePlaylistError(w, frontend.ErrBadPlaylist)
		return
	}
	id, err := parsePlaylistItemID(r.PathValue("itemId"))
	if err != nil {
		writePlaylistError(w, frontend.ErrNotFound)
		return
	}
	i.editPlaylistEntries(w, r, viewer, key, func(entries []frontend.PlaylistEntry) (frontend.PlaylistMutation, error) {
		for from, entry := range entries {
			if entry.StorageID != id {
				continue
			}
			if to >= len(entries) {
				return frontend.PlaylistMutation{}, frontend.ErrBadPlaylist
			}
			anchor := entries[to].StorageID
			if anchor == 0 {
				return frontend.PlaylistMutation{}, frontend.ErrNotFound
			}
			edit := frontend.PlaylistMutation{Operation: "move", ItemID: entry.StorageID}
			if from > to {
				edit.BeforeID = anchor
			} else {
				edit.AfterID = anchor
			}
			return edit, nil
		}
		return frontend.PlaylistMutation{}, frontend.ErrNotFound
	})
}

func (i *instance) editPlaylistEntries(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey, resolve func([]frontend.PlaylistEntry) (frontend.PlaylistMutation, error)) {
	editor, ok := i.host.Experience.(frontend.PlaylistEntryEditor)
	if !ok {
		writePlaylistError(w, frontend.ErrNotAvailable)
		return
	}
	if err := editor.EditPlaylistEntries(r.Context(), viewer, key, resolve); err != nil {
		writePlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) deletePlaylist(w http.ResponseWriter, r *http.Request) {
	viewer, library, key, ok := i.playlistKey(w, r)
	if !ok {
		return
	}
	if err := library.DeletePlaylist(r.Context(), viewer, key); err != nil {
		writePlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) playlistKey(w http.ResponseWriter, r *http.Request) (*frontend.Viewer, frontend.PlaylistLibrary, frontend.RatingKey, bool) {
	viewer, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return nil, nil, 0, false
	}
	if library == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return nil, nil, 0, false
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("playlistId"))
	if err != nil || key.Kind() != frontend.KindPlaylist {
		http.NotFound(w, r)
		return nil, nil, 0, false
	}
	return viewer, library, key, true
}

func writePlaylistError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, frontend.ErrNotFound):
		http.Error(w, "Not Found", http.StatusNotFound)
	case errors.Is(err, frontend.ErrUnauthorized):
		http.Error(w, "Forbidden", http.StatusForbidden)
	case errors.Is(err, frontend.ErrBadPlaylist), errors.Is(err, frontend.ErrPlaylistTooLarge):
		http.Error(w, "Bad Request", http.StatusBadRequest)
	case errors.Is(err, frontend.ErrDetailPending):
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	default:
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	}
}

type idList []string

func (l *idList) UnmarshalJSON(body []byte) error {
	if len(body) == 0 || string(body) == "null" {
		return nil
	}
	if body[0] == '"' {
		var text string
		if err := json.Unmarshal(body, &text); err != nil {
			return err
		}
		*l = []string{text}
		return nil
	}
	var values []string
	if err := json.Unmarshal(body, &values); err != nil {
		return err
	}
	*l = values
	return nil
}

func playlistCreateFields(r *http.Request) (string, []string, string, error) {
	name := firstQuery(r, "Name")
	ids, err := playlistQueryIDs(r, "Ids")
	if err != nil {
		return "", nil, "", err
	}
	if _, err := parseTitleIDs(ids); err != nil {
		return "", nil, "", err
	}
	userID := firstQuery(r, "UserId")
	if r.Body != nil && r.ContentLength != 0 {
		var body struct {
			Name   string `json:"Name"`
			Ids    idList `json:"Ids"`
			UserId string `json:"UserId"`
		}
		if err := decode(r, &body); err != nil {
			return "", nil, "", err
		}
		if body.Name != "" {
			name = body.Name
		}
		if len(body.Ids) > 0 {
			ids = body.Ids
		}
		if body.UserId != "" {
			userID = body.UserId
		}
	}
	return name, ids, userID, nil
}

func parseTitleIDs(values []string) ([]frontend.RatingKey, error) {
	out := make([]frontend.RatingKey, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			key, err := ids.ParseRatingKeyGUID(strings.TrimSpace(part))
			if err != nil || !key.Valid() {
				return nil, frontend.ErrBadPlaylist
			}
			out = append(out, key)
		}
	}
	return out, nil
}

func playlistQueryIDs(r *http.Request, name string) ([]string, error) {
	// Walk the raw query to preserve the order of case-insensitive list keys.
	var values []string
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		key, value, _ := strings.Cut(pair, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil || !strings.EqualFold(decodedKey, name) {
			continue
		}
		decodedValue, err := url.QueryUnescape(value)
		if err != nil {
			return nil, frontend.ErrBadPlaylist
		}
		values = append(values, strings.Split(decodedValue, ",")...)
	}
	return values, nil
}

func playlistItemID(storageID int64) string {
	id, _ := ids.GUID(ids.PlaylistEntry, storageID)
	return id
}

func parsePlaylistItemID(value string) (int64, error) {
	// Old title/occurrence IDs can refer to another entry after an edit.
	// Clients must reload the playlist to get IDs safe for mutation.
	id, err := ids.ParseGUID(ids.PlaylistEntry, strings.TrimSpace(value))
	if err != nil || id <= 0 {
		return 0, frontend.ErrNotFound
	}
	return id, nil
}

func firstQuery(r *http.Request, name string) string {
	values := route.Query(r.URL.Query(), name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func sameViewer(viewer *frontend.Viewer, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || viewer == nil {
		return id == ""
	}
	if id == strconv.FormatInt(viewer.ID, 10) {
		return true
	}
	guid, err := ids.GUID(ids.User, viewer.ID)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.ReplaceAll(id, "-", ""), guid)
}
