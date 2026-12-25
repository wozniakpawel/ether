package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

// liveHomeRows are the Live now rows of Home. Those that cannot be read now are
// left out, and the screen is built again soon. Any other error stops the page.
func (s *Server) liveHomeRows(r *http.Request, limit int) ([]model.Hub, error) {
	var out []model.Hub
	pr := FromContext(r.Context())
	if !s.liveTVEnabled() {
		return nil, nil
	}
	if source, ok := s.svc().liveTV.(frontend.LiveHomeShelves); ok {
		var kinds []string
		for _, kind := range rowtext.LiveHomeSources {
			if s.liveHomeRowEnabled(r, kind.Kind) {
				kinds = append(kinds, kind.Kind)
			}
		}
		var rows map[string]frontend.LiveHomeShelf
		var err error
		if len(kinds) > 0 {
			rows, err = source.LiveHomeShelves(r.Context(), pr.User, s.now(), min(max(limit, 1), 24), kinds...)
		}
		if err != nil && !homeRowUnread(err) {
			return nil, err
		}
		if err != nil {
			s.log.Warn("Live TV Home rows", "err", err)
			homeRowLeftOut(r.Context(), homeFailedRowRetry)
		}
		for _, kind := range kinds {
			row := rows[kind]
			if len(row.Channels) == 0 {
				continue
			}
			if shelf := s.liveHomeShelf(r, kind, row); shelf.Size > 0 {
				out = append(out, shelf)
			}
		}
	}
	// The original source can still be placed in a saved Home design.
	if legacy, _ := s.liveTVHubProjection(r); legacy != nil {
		out = append(out, *legacy)
	}
	return out, nil
}

func (s *Server) liveHomeRowEnabled(r *http.Request, id string) bool {
	pr := FromContext(r.Context())
	if gate, ok := s.recommender().(frontend.HomeRowLayoutGate); ok {
		return gate.HomeRowEnabled(withStoredPolicy(r.Context()), pr.User, s.hubContext(pr, 0), id)
	}
	return id == frontend.LiveHomeFavourites || id == frontend.LiveHomeForYou
}

func (s *Server) liveHomeShelf(r *http.Request, id string, row frontend.LiveHomeShelf) model.Hub {
	channels := make(map[string]frontend.LiveTVChannel, len(row.Channels))
	for _, c := range row.Channels {
		channels[c.ID] = c
	}
	now := s.now()
	items := make([]frontend.LiveTVProgramme, 0, len(row.Channels))
	for _, p := range row.Programmes {
		if !p.Start.After(now) && p.End.After(now) {
			items = append(items, p)
		}
	}
	titleKind := id
	if row.TrendingFallback {
		titleKind = frontend.LiveHomeTrending
	}
	title := rowtext.LiveHomeTitle(titleKind)
	metadata := s.liveDiscoveryToMetadata(r, items, channels)
	return model.Hub{HubIdentifier: id, Key: liveProviderPath + "/home/" + id,
		Title: rowtext.Label(title).Render(FromContext(r.Context()).RowLocale, title), Type: "mixed",
		Context: "hub.livetv." + id, Size: len(metadata), Style: "shelf", Promoted: model.Ptr(true), Metadata: metadata}
}

func (s *Server) handleLiveHomeRow(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "row")
	source, ok := s.svc().liveTV.(frontend.LiveHomeShelves)
	if !ok || !frontend.IsLiveHomeSource(id) || !s.liveHomeRowEnabled(r, id) {
		http.NotFound(w, r)
		return
	}
	rows, err := source.LiveHomeShelves(r.Context(), FromContext(r.Context()).User, s.now(), 50, id)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	row := s.liveHomeShelf(r, id, rows[id])
	w.Header().Set("Cache-Control", "private, no-cache")
	s.write(w, r, &model.MediaContainer{Size: row.Size, Identifier: frontend.LiveTVProvider, Metadata: row.Metadata})
}
