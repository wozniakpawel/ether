package livetv

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	guidexml "github.com/braedonsaunders/ether/internal/frontend/kit/xmltv"
	"github.com/braedonsaunders/ether/internal/logotile"
	"github.com/go-chi/chi/v5"
)

// Handler is the owner management API. Mount behind the application's owner
// authentication and CSRF middleware; it deliberately cannot authenticate Plex
// tokens on its own. Streaming uses the separately authenticated Plex adapter.
func (s *Service) Handler() http.Handler {
	return s.HandlerWithMiddleware(nil)
}

// HandlerWithMiddleware applies dispatch middleware after the owner route
// has been identified and authorized.
func (s *Service) HandlerWithMiddleware(middleware func(http.Handler) http.Handler) http.Handler {
	return s.ownerHandler(artwork.NewImages(artwork.ImagesOptions{}), middleware)
}

type channelLogoFetcher interface {
	GetUntrustedURL(context.Context, string) ([]byte, string, error)
}

func (s *Service) presentOwnerChannels(ctx context.Context, cs []Channel) {
	for i := range cs {
		presentLegacyFilterSelectors(&cs[i])
		cs[i].redactArchiveSource()
		if cs[i].Kind == "iptv" && cs[i].SourceID != "" {
			// A save compares the name with this one, to tell a new name
			// from one the source changed since the page was opened.
			cs[i].ProviderName = cs[i].sourceName()
		}
	}
	idx, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil || idx == nil {
		return
	}
	for i := range cs {
		cs[i].HiddenApps = idx.effectiveHiddenApps(cs[i])
	}
}

func (s *Service) withRefreshedOwnerGroupIndex(ctx context.Context) context.Context {
	if _, idx := s.getOwnerGroupCacheState(); idx != nil {
		return contextWithOwnerGroupIndex(ctx, idx)
	}
	return ctx
}

// reconcileOwnerChannelApps translates an owner HTTP channel save whose body
// carries effective HiddenApps (and no explicit ShownApps) into per-channel
// HiddenApps/ShownApps overrides relative to the channel's group rules.
func (s *Service) reconcileOwnerChannelApps(ctx context.Context, c *Channel) {
	if c.ShownApps != nil {
		return
	}
	idx, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil || idx == nil || len(idx.groups) == 0 {
		return
	}
	var old Channel
	if c.ID != "" {
		old, _ = s.Channel(ctx, c.ID)
	}
	var hidden, shown []string
	for _, app := range Apps {
		wantHidden := slices.Contains(c.HiddenApps, app)
		groupShow, hasRule := idx.groupAppRuleForChannel(*c, app)
		groupHides := hasRule && !groupShow
		switch {
		case wantHidden && groupHides:
			if slices.Contains(old.HiddenApps, app) {
				hidden = append(hidden, app)
			}
		case wantHidden && !groupHides:
			hidden = append(hidden, app)
		case !wantHidden && groupHides:
			shown = append(shown, app)
		}
	}
	for _, app := range c.HiddenApps {
		if !slices.Contains(Apps, app) {
			hidden = append(hidden, app)
		}
	}
	c.HiddenApps = hidden
	c.ShownApps = shown
}

func (s *Service) ownerHandler(logos channelLogoFetcher, middleware ...func(http.Handler) http.Handler) http.Handler {
	r := chi.NewRouter()
	r.Get("/search", s.ownerSearchRoute)
	r.Get("/groups", s.ownerGroupsRoute)
	r.Put("/groups", s.ownerGroupsRoute)
	r.Post("/groups", s.ownerGroupsRoute)
	r.Post("/groups/preview", s.ownerGroupPreviewRoute)
	r.Post("/groups/guide-tabs", s.addGuideTabsRoute)
	r.Post("/groups/bulk", s.ownerGroupBatchRoute)
	r.Put("/groups/order", s.ownerGroupsOrderRoute)
	r.Put("/groups/{id}", s.ownerGroupItemRoute)
	r.Patch("/groups/{id}", s.ownerGroupItemRoute)
	r.Delete("/groups/{id}", s.ownerGroupItemRoute)
	r.Put("/groups/{id}/apps", s.ownerGroupAppsRoute)
	r.Patch("/groups/{id}/apps", s.ownerGroupAppsRoute)
	r.Post("/channels/decades", func(w http.ResponseWriter, r *http.Request) {
		err := s.AddShowcaseDefaults(r.Context())
		ownerResult(w, map[string]bool{"ok": err == nil}, err)
	})
	raster := artwork.NewSVGRasterizer()
	r.Get("/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		ownerResult(w, map[string]any{"maintenance": s.MaintenanceDiagnostics()}, nil)
	})
	r.Post("/channels/{id}/timeline", s.timelineRoute)
	r.Get("/channels/{id}/logo", func(w http.ResponseWriter, r *http.Request) {
		c, err := s.Channel(r.Context(), chi.URLParam(r, "id"))
		if err != nil || (c.Logo == "" && c.GuideID == "") {
			http.NotFound(w, r)
			return
		}
		src := c.Logo
		var (
			data []byte
			ct   string
		)
		if src != "" {
			fetchCtx := s.ChannelLogoContext(r.Context(), c, src, false)
			data, ct, err = logos.GetUntrustedURL(fetchCtx, src)
		}
		if (src == "" || err != nil || len(data) == 0) && c.GuideID != "" {
			if guideLogo := s.GuideChannelLogo(r.Context(), c); guideLogo != "" && guideLogo != c.Logo {
				src = guideLogo
				fetchCtx := s.ChannelLogoContext(r.Context(), c, src, true)
				data, ct, err = logos.GetUntrustedURL(fetchCtx, src)
			}
		}
		if err != nil || len(data) == 0 {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(ct, "image/svg+xml") {
			data, ct, err = raster.Rasterize(r.Context(), src, data, artwork.RasterOptions{Format: "png"})
			if err != nil {
				http.NotFound(w, r)
				return
			}
		}
		// The console draws the logo on a tile; tell it which tile keeps the
		// ink legible. Decode failures keep dark.
		background := logotile.Dark
		if ev, decodeErr := logotile.DecideBytes(data); decodeErr == nil {
			background = ev.Background
		}
		w.Header().Set(logotile.Header, string(background))
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox")
		w.Header().Set("Cache-Control", "private, max-age=300")
		_, _ = w.Write(data)
	})
	r.Get("/channels/{id}/programme-art/{programme}", func(w http.ResponseWriter, r *http.Request) {
		channel := chi.URLParam(r, "id")
		id := chi.URLParam(r, "programme")
		stamp, found := strings.CutPrefix(id, channel+"-")
		ms, err := strconv.ParseInt(stamp, 10, 64)
		if !found || err != nil || ms <= 0 {
			http.NotFound(w, r)
			return
		}
		ctx := r.Context()
		at := time.UnixMilli(ms)
		viewer := &core.User{IsOwner: true}
		if raw := r.URL.Query().Get("viewer"); raw != "" {
			id, parseErr := strconv.ParseInt(raw, 10, 64)
			users, ok := s.o.Users.(interface {
				PolicyUser(context.Context, int64) (*core.User, error)
			})
			if parseErr != nil || id <= 0 || !ok {
				http.NotFound(w, r)
				return
			}
			viewer, err = users.PolicyUser(ctx, id)
			if err != nil || viewer == nil {
				http.NotFound(w, r)
				return
			}
			ctx = core.WithLiveApp(ctx, "vela")
		}
		items, err := s.GuideForChannels(ctx, viewer, at, at.Add(time.Millisecond), []string{channel})
		if err != nil {
			http.NotFound(w, r)
			return
		}
		for _, p := range items {
			if p.ID != id {
				continue
			}
			var data []byte
			var ct string
			for _, original := range []string{p.Item.Art, p.Item.Thumb} {
				path := original
				if key, element, ok := ParseArtworkRef(path); ok && s.o.Catalog != nil {
					path = ""
					if title, readErr := s.o.Catalog.Get(core.WithCatalogViewer(ctx, viewer), key); readErr == nil && title != nil {
						path = title.PosterPath
						if element == "art" {
							path = title.BackdropPath
						}
					}
				}
				if core.ValidArtworkPath(path) && s.o.ImageURL != nil {
					path = s.o.ImageURL(path, "w780")
				}
				if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
					fetchCtx := ctx
					if path == original {
						fetchCtx = s.ProgrammeArtworkContext(ctx, p, path)
					}
					data, ct, _ = logos.GetUntrustedURL(fetchCtx, path)
				}
				if len(data) != 0 {
					break
				}
			}
			if len(data) == 0 {
				if c, err := s.Channel(ctx, channel); err == nil {
					for _, logo := range []struct {
						path  string
						guide bool
					}{{c.Logo, false}, {s.GuideChannelLogo(ctx, c), true}} {
						if logo.path != "" {
							data, ct, _ = logos.GetUntrustedURL(s.ChannelLogoContext(ctx, c, logo.path, logo.guide), logo.path)
						}
						if len(data) != 0 {
							break
						}
					}
				}
			}
			if len(data) == 0 {
				data, ct, err = raster.ChannelLogo(ctx, id+"|"+p.Item.Title, "", p.Item.Title, artwork.RasterOptions{Format: "png", Width: 480})
			} else if strings.HasPrefix(ct, "image/svg+xml") {
				data, ct, err = raster.Rasterize(ctx, id, data, artwork.RasterOptions{Format: "png", Width: 480})
			}
			if err != nil || len(data) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
			w.Header().Set("Cache-Control", "private, max-age=300")
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	})
	r.Post("/channels/{id}/rundown", func(w http.ResponseWriter, r *http.Request) {
		viewer, err := strconv.ParseInt(r.URL.Query().Get("viewer"), 10, 64)
		if err != nil {
			ownerResult(w, nil, fmt.Errorf("viewer must be positive"))
			return
		}
		v, e := s.Rundown(r.Context(), chi.URLParam(r, "id"), viewer)
		ownerResult(w, v, e)
	})
	owner := &core.User{IsOwner: true}
	r.Patch("/channels/bulk", func(w http.ResponseWriter, r *http.Request) {
		var change ChannelBatch
		if !ownerBody(w, r, &change) {
			return
		}
		n, err := s.UpdateChannels(r.Context(), change)
		ownerResult(w, map[string]int{"updated": n}, err)
	})
	r.Post("/channels/apps", func(w http.ResponseWriter, r *http.Request) {
		var change ChannelAppChange
		if !ownerBody(w, r, &change) {
			return
		}
		n, err := s.SetChannelsApp(r.Context(), change)
		ownerResult(w, map[string]int{"updated": n}, err)
	})
	r.Get("/channels", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Channels(r.Context())
		if e == nil {
			s.redactAddonChannels(r.Context(), v)
			s.presentOwnerChannels(s.withRefreshedOwnerGroupIndex(r.Context()), v)
		}
		ownerResult(w, v, e)
	})
	r.Get("/channels/summary", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.ChannelSummaries(r.Context())
		ownerResult(w, v, e)
	})
	r.Get("/channels/page", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		v, e := s.ChannelPage(r.Context(), ChannelPageQuery{
			Limit: limit, Offset: offset, Q: q.Get("q"), Filter: q.Get("filter"), Source: q.Get("source"),
			Group: q.Get("group"), OwnerGroup: q.Get("ownerGroup"), App: q.Get("app"), Sort: q.Get("sort"),
		})
		if e == nil {
			s.redactAddonChannels(r.Context(), v.Channels)
			s.presentOwnerChannels(s.withRefreshedOwnerGroupIndex(r.Context()), v.Channels)
		}
		ownerResult(w, v, e)
	})
	r.Get("/channels/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Channel(r.Context(), chi.URLParam(r, "id"))
		if e == nil {
			one := []Channel{v}
			s.redactAddonChannels(r.Context(), one)
			s.presentOwnerChannels(s.withRefreshedOwnerGroupIndex(r.Context()), one)
			v = one[0]
		}
		ownerResult(w, v, e)
	})
	r.Get("/channels/{id}/sources/status", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.StreamSourceStatuses(r.Context(), chi.URLParam(r, "id"))
		ownerResult(w, v, e)
	})
	r.Post("/channels/merge-preview", func(w http.ResponseWriter, r *http.Request) {
		var req ChannelMergePreviewRequest
		if !ownerBody(w, r, &req) {
			return
		}
		v, e := s.PreviewChannelMerge(r.Context(), req)
		ownerResult(w, v, e)
	})
	save := func(w http.ResponseWriter, r *http.Request) {
		var c Channel
		if !ownerBody(w, r, &c) {
			return
		}
		if id := chi.URLParam(r, "id"); id != "" {
			c.ID = id
		}
		if e := s.restoreAddonChannel(r.Context(), &c); e != nil {
			ownerResult(w, nil, e)
			return
		}
		s.reconcileOwnerChannelApps(r.Context(), &c)
		v, e := s.SaveChannel(r.Context(), c)
		if e == nil {
			one := []Channel{v}
			s.redactAddonChannels(r.Context(), one)
			s.presentOwnerChannels(r.Context(), one)
			v = one[0]
		}
		ownerResult(w, v, e, r.Header.Get("Accept-Language"))
	}
	r.Post("/channels", save)
	r.Put("/channels/{id}", save)
	r.Put("/channels/{id}/viewers", func(w http.ResponseWriter, r *http.Request) {
		var change ChannelViewers
		if !ownerBody(w, r, &change) {
			return
		}
		ownerResult(w, map[string]bool{"ok": true}, s.SetChannelViewers(r.Context(), chi.URLParam(r, "id"), change))
	})
	r.Delete("/channels/{id}", func(w http.ResponseWriter, r *http.Request) {
		ownerResult(w, map[string]bool{"ok": true}, s.DeleteChannel(r.Context(), chi.URLParam(r, "id")))
	})
	r.Get("/sources", func(w http.ResponseWriter, r *http.Request) { v, e := s.Sources(r.Context()); ownerResult(w, v, e) })
	r.Put("/sources/order", func(w http.ResponseWriter, r *http.Request) {
		var req SourceOrderRequest
		if !ownerBody(w, r, &req) {
			return
		}
		v, e := s.SetSourceOrder(r.Context(), req.IDs)
		ownerResult(w, v, e)
	})
	r.Get("/usage", func(w http.ResponseWriter, r *http.Request) { v, e := s.LiveUsage(r.Context()); ownerResult(w, v, e) })
	r.Get("/sources/progress/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.ImportProgress(chi.URLParam(r, "id"))
		if !ok {
			ownerResult(w, nil, core.ErrNotFound)
			return
		}
		ownerResult(w, v, nil)
	})
	importSource := func(w http.ResponseWriter, r *http.Request) {
		var src Source
		if !ownerBody(w, r, &src) {
			return
		}
		if id := chi.URLParam(r, "id"); id != "" {
			src.ID = id
		}
		pending := !s.sourceGuideFeatures(src).Remote && r.URL.Query().Get("pending") == "1" && src.Playlist == "" && src.PlaylistURL == "" && src.Guide == "" && src.GuideURL == ""
		ctx := r.Context()
		if id := r.URL.Query().Get("progress"); id != "" {
			ctx = withImportProgress(ctx, s.beginImportProgress(id))
			defer s.endImportProgress(id)
		}
		var v Source
		var e error
		if pending {
			v, e = s.SavePendingSource(ctx, src)
		} else {
			v, e = s.ImportSource(ctx, src)
		}
		ownerResult(w, v, e)
	}
	r.Post("/sources", importSource)
	r.Put("/sources/{id}", importSource)
	r.Get("/sources/{id}/playback-cdn-domains", func(w http.ResponseWriter, r *http.Request) {
		src, err := s.storedSourceByID(r.Context(), chi.URLParam(r, "id"))
		ownerResult(w, append([]string{}, src.PlaybackCDNDomains...), err)
	})
	r.Put("/sources/{id}/playback-cdn-domains", func(w http.ResponseWriter, r *http.Request) {
		var domains []string
		if !ownerBody(w, r, &domains) {
			return
		}
		v, err := s.setPlaybackDomains(r.Context(), chi.URLParam(r, "id"), domains)
		ownerResult(w, v, err)
	})
	upload := func(part string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			max := int64(maxPlaylistBytes)
			if part == "guide" {
				max = maxGuideBytes
			}
			r.Body = http.MaxBytesReader(w, r.Body, max)
			v, err := s.ImportUpload(r.Context(), chi.URLParam(r, "id"), part, r.Body)
			if err != nil {
				var maxed *http.MaxBytesError
				if errors.As(err, &maxed) {
					kind := "playlist"
					if part == "guide" {
						kind = "guide"
					}
					err = limitf(kind, max, false)
				}
			}
			ownerResult(w, v, err)
		}
	}
	r.Post("/sources/{id}/playlist", upload("playlist"))
	r.Post("/sources/{id}/guide", upload("guide"))
	r.Post("/sources/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.RefreshSource(r.Context(), chi.URLParam(r, "id"))
		ownerResult(w, v, e)
	})
	r.Delete("/sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		ownerResult(w, map[string]bool{"ok": true}, s.DeleteSource(r.Context(), chi.URLParam(r, "id")))
	})
	r.Post("/guide", func(w http.ResponseWriter, r *http.Request) {
		from, until, e := s.guideWindow(r)
		if e != nil {
			ownerResult(w, nil, e)
			return
		}
		ids := guideChannelIDs(r)
		if len(ids) > 4096 {
			ownerResult(w, nil, fmt.Errorf("too many guide channels"))
			return
		}
		v, e := s.GuideForChannels(r.Context(), owner, from, until, ids)
		ownerResult(w, v, e)
	})
	r.Get("/plex-guide/lineups", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.GuideLineups(r.Context(), r.URL.Query().Get("country"), r.URL.Query().Get("postalCode"))
		ownerResult(w, v, e)
	})
	s.guideRoutes(r)
	s.previewRoutes(r, owner)
	s.dvrRoutes(r)
	r.Post("/guide.xml", func(w http.ResponseWriter, r *http.Request) { s.ServeXMLTV(w, r, owner) })
	r.Get("/policies", func(w http.ResponseWriter, r *http.Request) { v, e := s.Policies(r.Context()); ownerResult(w, v, e) })
	r.Get("/policies/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, e := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if e != nil || id <= 0 {
			ownerResult(w, nil, fmt.Errorf("invalid viewer id"))
			return
		}
		v, e := s.Policy(r.Context(), id)
		ownerResult(w, v, e)
	})
	r.Put("/policies/{id}", func(w http.ResponseWriter, r *http.Request) {
		var p Policy
		if !ownerBody(w, r, &p) {
			return
		}
		id, e := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if e != nil {
			ownerResult(w, nil, fmt.Errorf("invalid viewer id"))
			return
		}
		p.UserID = id
		p.normalize()
		ownerResult(w, p, s.SavePolicy(r.Context(), p))
	})
	r.Post("/preview", func(w http.ResponseWriter, r *http.Request) {
		var c Channel
		if !ownerBody(w, r, &c) {
			return
		}
		// An unsaved slot needs the same temporary identity on each retry
		// so requested history preparation can resume.
		assignSlotIDs(&c, func(slot, attempt int) string {
			return fmt.Sprintf("preview-slot-%d-%d", slot, attempt)
		})
		if e := s.expand(r.Context(), &c); e != nil {
			ownerResult(w, nil, e, r.Header.Get("Accept-Language"))
			return
		}
		if e := validateChannel(&c); e != nil {
			ownerResult(w, nil, e, r.Header.Get("Accept-Language"))
			return
		}
		from, until := s.o.Now(), s.o.Now().Add(6*time.Hour)
		if raw := r.URL.Query().Get("from"); raw != "" {
			parsed, e := time.Parse(time.RFC3339, raw)
			if e != nil {
				ownerResult(w, nil, fmt.Errorf("from must be RFC3339"))
				return
			}
			from = parsed
		}
		if raw := r.URL.Query().Get("until"); raw != "" {
			parsed, e := time.Parse(time.RFC3339, raw)
			if e != nil {
				ownerResult(w, nil, fmt.Errorf("until must be RFC3339"))
				return
			}
			until = parsed
		}
		if until.Sub(from) > 8*24*time.Hour {
			until = from.Add(8 * 24 * time.Hour)
		}
		if c.Kind == "iptv" {
			// An unsaved mapping may preview a Plex channel before it is imported.
			ps, e := s.previewProgrammes(r.Context(), c, from, until)
			ownerResult(w, ps, e)
			return
		}
		ps, err := s.scheduleWithStrips(r.Context(), s.graphicsChannel(c), from, until)
		ownerResult(w, ps, err)
	})
	h := route.Wrap(r, gzipResponses)
	for _, wrap := range middleware {
		if wrap != nil {
			h = route.Wrap(h, wrap)
		}
	}
	return route.OpaqueChiWith(r, h)
}

// guideChannelIDs reads the optional channels filter. The whole lineup stays
// the default so existing callers keep their response.
func guideChannelIDs(r *http.Request) []string {
	raw := r.URL.Query()["channels"]
	if len(raw) == 0 {
		return nil
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, value := range raw {
		for _, id := range strings.Split(value, ",") {
			id = strings.TrimSpace(id)
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// gzipResponses compresses the JSON owner API. The lineup and coverage
// payloads are tens of megabytes before compression; browsers negotiate this
// on their own and clients that do not ask for gzip see the old bytes.
func gzipResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Del("Content-Length")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, zw: gz}, r)
	})
}

type gzipResponseWriter struct {
	http.ResponseWriter
	zw          *gzip.Writer
	wroteHeader bool
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.zw.Write(p)
}

func (w *gzipResponseWriter) Flush() {
	w.zw.Flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func ownerBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 80<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		ownerResult(w, nil, fmt.Errorf("invalid request body: %w", err))
		return false
	}
	return true
}
func ownerResult(w http.ResponseWriter, v any, err error, languages ...string) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		status := 400
		if errors.Is(err, core.ErrNotFound) {
			status = 404
		}
		if errors.Is(err, core.ErrNotAvailable) {
			status = http.StatusServiceUnavailable
			if !errors.Is(err, errStreamDestination) {
				w.Header().Set("Retry-After", "1")
			}
		}
		errBody := map[string]any{"code": "livetv", "message": err.Error()}
		if code := core.LivePINCode(err); code != "" {
			status, errBody["code"] = http.StatusForbidden, code
		}
		var limited *frontend.IdentityRateLimitError
		if errors.As(err, &limited) {
			status, errBody["code"] = http.StatusTooManyRequests, "profile_pin_rate_limit"
		}
		if errors.Is(err, errStreamDestination) {
			detail := frontend.DiagnoseLiveTV("tune", err, languages...)
			errBody["code"], errBody["message"] = detail.Code, detail.Message
			if detail.PlaybackCDN {
				errBody["message"] = frontend.LiveTVPlaybackCDNDeniedMessage(detail.BlockedHost, languages...)
			}
		}
		var message string
		switch {
		case errors.Is(err, errDuplicateSlot):
			message = errDuplicateSlot.Error()
		case errors.Is(err, errChannelOffAir):
			message = errChannelOffAir.Error()
		}
		if message != "" {
			errBody["message"] = rowtext.Template(message).Render(rowtext.Locale(languages...), message)
		}
		var verr *ownerValidationError
		if errors.As(err, &verr) && len(verr.fields) > 0 {
			errBody["fields"] = verr.fields
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": errBody})
		return
	}
	json.NewEncoder(w).Encode(v)
}
func (s *Service) guideWindow(r *http.Request) (time.Time, time.Time, error) {
	from := s.o.Now()
	until := from.Add(24 * time.Hour)
	var err error
	if raw := r.URL.Query().Get("from"); raw != "" {
		from, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return from, until, fmt.Errorf("from must be RFC3339")
		}
	}
	if raw := r.URL.Query().Get("until"); raw != "" {
		until, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return from, until, fmt.Errorf("until must be RFC3339")
		}
	} else {
		until = from.Add(24 * time.Hour)
	}
	return from, until, nil
}
func (s *Service) ServeXMLTV(w http.ResponseWriter, r *http.Request, u *core.User) {
	from, until, err := s.guideWindow(r)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	ps, err := s.Guide(r.Context(), u, from, until)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	cs, err := s.AllowedChannels(r.Context(), u)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	if r.Method == "HEAD" {
		return
	}
	fmt.Fprint(w, xml.Header)
	enc := xml.NewEncoder(w)
	root := xml.StartElement{Name: xml.Name{Local: "tv"}, Attr: []xml.Attr{{Name: xml.Name{Local: "generator-info-name"}, Value: "Ether"}}}
	enc.EncodeToken(root)
	for _, c := range cs {
		v := xmlChannel{ID: c.ID, Name: []xmlText{{Value: c.Name}}}
		v.Icon.Src = c.Logo
		enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: "channel"}})
	}
	for _, p := range ps {
		v := xmlProgramme{Channel: p.ChannelID, Start: formatXMLTVTime(p.Start), Stop: formatXMLTVTime(p.End), Title: []xmlText{{Value: p.Item.Title}}, Desc: []xmlText{{Value: p.Item.Summary}}}
		v.Icon.Src = p.Item.Thumb
		if p.Item.Key != 0 && s.o.ImageURL != nil && core.ValidArtworkPath(v.Icon.Src) {
			v.Icon.Src = s.o.ImageURL(v.Icon.Src, "w780")
		}
		if p.Item.EpisodeTitle != "" {
			v.SubTitle = []xmlText{{Value: p.Item.EpisodeTitle}}
		}
		for _, g := range p.Item.Genres {
			v.Category = append(v.Category, xmlText{Value: g})
		}
		v.Date = formatXMLTVDate(p.Item)
		if number := guidexml.EpisodeNumber(p.Item.Season, p.Item.Episode); number != "" {
			v.EpisodeNum = append(v.EpisodeNum, xmlEpisodeNum{System: "xmltv_ns", Value: number})
		}
		if scheme, _, ok := strings.Cut(p.Item.GUID, "://"); ok && scheme != "" {
			v.EpisodeNum = append(v.EpisodeNum, xmlEpisodeNum{System: scheme, Value: p.Item.GUID})
		}
		if p.Item.Premiere {
			v.New = &struct{}{}
		} else if p.GuideRepeat {
			v.PreviouslyShown = &xmlPreviouslyShown{}
		}
		if p.Item.Rating != "" {
			v.Rating = append(v.Rating, struct {
				Value string `xml:"value"`
			}{p.Item.Rating})
		}
		enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: "programme"}})
	}
	enc.EncodeToken(root.End())
	enc.Flush()
}
