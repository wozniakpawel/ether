package stremio

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) meta(w http.ResponseWriter, r *http.Request) {
	credential := r.PathValue("credential")
	viewer, err := i.host.Identity.Resolve(r.Context(), credential)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	i.observeClient(r, credential, viewer)
	typ, raw := r.PathValue("type"), r.PathValue("id")
	if !strings.HasSuffix(raw, ".json") {
		http.NotFound(w, r)
		return
	}
	rawID := strings.TrimSuffix(raw, ".json")
	device := deviceFor(credential)
	ctx := r.Context()
	var key frontend.RatingKey
	var refs frontend.KindRefKeys
	if ref := frontend.ItemRef(rawID); ref.Valid() {
		refs, _ = i.host.KindStreams.(frontend.KindRefKeys)
		if refs == nil {
			http.NotFound(w, r)
			return
		}
		key, err = refs.KeyForRef(ctx, viewer, ref)
	} else {
		key, err = i.resolveCatalogID(r, viewer, device, typ, rawID, false)
		if err == nil {
			ctx = frontend.WithColdDetail(ctx, key)
		}
	}
	if err != nil {
		writeMetaLookupError(w, r, err)
		return
	}

	detail, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: key})
	if err != nil {
		writeMetaLookupError(w, r, err)
		return
	}

	meta := i.buildMeta(r, credential, viewer, device, typ, rawID, detail)
	if typ == "series" && key.IsLocalFileKey() {
		meta["videos"] = []map[string]any{{"id": rawID, "title": detail.Title.Title, "season": 1, "episode": 1}}
	} else if typ == "series" {
		videos, err := i.metaVideos(r.Context(), viewer, device, key, detail.Title, refs)
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		meta["videos"] = videos
	}
	writeJSON(w, map[string]any{"meta": meta})
}

func writeMetaLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrUnauthorized) || errors.Is(err, ids.ErrInvalid) {
		http.NotFound(w, r)
		return
	}
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
}

func (i *instance) buildMeta(r *http.Request, credential string, viewer *frontend.Viewer, device frontend.Device, typ, rawID string, detail frontend.ItemDetail) map[string]any {
	title := detail.Title
	meta := map[string]any{"id": rawID, "type": typ, "name": title.Title, "description": stremioDescription(r, i.host.Experience, viewer, title), "genres": title.Genres}
	if title.Year > 0 {
		meta["releaseInfo"] = strconv.Itoa(title.Year)
	}
	if poster := i.artwork(r, credential, viewer, device, []frontend.Title{title})[title.Key]; poster != "" {
		meta["poster"] = poster
	}
	if trailers, streams := stremioTrailers(detail.Extras); len(trailers) > 0 {
		meta["trailers"] = trailers
		meta["trailerStreams"] = streams
	}
	return meta
}

// pluginItemRefs resolves the plugin IDs needed by one page of titles.
func pluginItemRefs(ctx context.Context, viewer *frontend.Viewer, refs frontend.KindRefKeys, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.ItemRef, error) {
	if refs == nil || viewer == nil || len(keys) == 0 {
		return nil, nil
	}
	return refs.RefsForKeys(ctx, viewer, keys)
}

func (i *instance) metaVideos(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, key frontend.RatingKey, title frontend.Title, refs frontend.KindRefKeys) ([]map[string]any, error) {
	videos := make([]map[string]any, 0)
	for offset := 0; ; {
		page, err := i.host.Experience.Children(ctx, viewer, device, key, frontend.ItemQuery{Offset: offset, Limit: 500, Recursive: true})
		if err != nil {
			return nil, err
		}

		var childRefs map[frontend.RatingKey]frontend.ItemRef
		if refs != nil {
			keys := make([]frontend.RatingKey, 0, len(page.Items))
			for _, child := range page.Items {
				keys = append(keys, child.Key)
			}
			childRefs, err = pluginItemRefs(ctx, viewer, refs, keys)
			if err != nil {
				return nil, err
			}
		}
		for _, child := range page.Items {
			var id string
			if refs != nil {
				if title.MediaClass != "" && child.MediaClass != "" && child.MediaClass != title.MediaClass {
					continue
				}
				id = string(childRefs[child.Key])
			} else if child.Type == "episode" {
				// Keep the stream ID stable when displayed episode numbers change.
				id = catalogKeyPrefix + child.Key.String()
			}
			if id != "" {
				videos = append(videos, map[string]any{"id": id, "title": child.Title, "season": child.Season, "episode": child.Episode, "overview": child.Summary})
			}
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total {
			return videos, nil
		}
	}
}

// stremioDescription puts the match header at the start of the only prose
// field Stremio renders, and names provider ratings there. Stremio's
// imdbRating field would mislabel a non-IMDb score, so it stays unused.
func stremioDescription(r *http.Request, exp frontend.Experience, viewer *frontend.Viewer, title frontend.Title) string {
	description := title.Summary
	source, ok := exp.(frontend.DetailFactsSource)
	if !ok || r == nil || viewer == nil {
		return description
	}
	facts := source.DetailFacts(frontend.WithReaderLanguage(r.Context(), r.Header.Get("Accept-Language")), viewer, title)
	if facts.Header != "" {
		if strings.TrimSpace(description) == "" {
			description = facts.Header
		} else {
			description = facts.Header + "\n\n" + description
		}
	}
	if !facts.RatingsKnown || len(facts.Sources) == 0 {
		return description
	}
	parts := make([]string, 0, len(facts.Sources))
	for _, rating := range facts.Sources {
		if rating.Name != "" && rating.Display != "" {
			parts = append(parts, rating.Name+" "+rating.Display)
		}
	}
	if len(parts) == 0 {
		return description
	}
	line := strings.Join(parts, " · ")
	if strings.TrimSpace(description) == "" {
		return line
	}
	return description + "\n\n" + line
}

// stremioTrailers turns YouTube extras into Stremio's meta.trailers and
// meta.trailerStreams arrays. Non-YouTube extras have no ytId and are skipped.
func stremioTrailers(extras []frontend.Extra) ([]map[string]string, []map[string]string) {
	var trailers, streams []map[string]string
	for _, extra := range extras {
		if !strings.EqualFold(extra.Source, "youtube") || extra.SourceID == "" {
			continue
		}
		kind := "Clip"
		if strings.EqualFold(extra.Kind, "trailer") || strings.EqualFold(extra.Kind, "teaser") {
			kind = "Trailer"
		}
		name := extra.Title
		if name == "" {
			name = kind
		}
		trailers = append(trailers, map[string]string{"source": extra.SourceID, "type": kind})
		streams = append(streams, map[string]string{"title": name, "ytId": extra.SourceID})
	}
	return trailers, streams
}
