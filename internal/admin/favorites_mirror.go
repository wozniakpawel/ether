package admin

import (
	"context"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

// FavoritesMirror is viewer presentation state, not the favorites themselves.
type FavoritesMirror interface {
	MirrorEnabled(context.Context, *core.User) (bool, error)
	SetMirror(context.Context, *core.User, bool) error
}

// HeartWatchlist is the viewer's "My heart is my watchlist" choice for
// Jellyfin and Emby clients; it never changes favourites or the watchlist.
type HeartWatchlist interface {
	HeartIsWatchlist(context.Context, *core.User) (bool, error)
	SetHeartIsWatchlist(context.Context, *core.User, bool) error
}

func (h *Handler) favoritesMirror(w http.ResponseWriter, r *http.Request, viewer *core.Viewer) {
	if h.deps.FavoritesMirror == nil {
		writeError(w, 503, "unavailable", "favourites unavailable")
		return
	}
	viewerSwitch(w, r, viewer, h.deps.FavoritesMirror.MirrorEnabled, h.deps.FavoritesMirror.SetMirror)
}

func (h *Handler) heartWatchlist(w http.ResponseWriter, r *http.Request, viewer *core.Viewer) {
	if h.deps.HeartWatchlist == nil {
		writeError(w, 503, "unavailable", "favourites unavailable")
		return
	}
	viewerSwitch(w, r, viewer, h.deps.HeartWatchlist.HeartIsWatchlist, h.deps.HeartWatchlist.SetHeartIsWatchlist)
}

// viewerSwitch reads (GET) or sets (POST {"enabled":bool}) one per-viewer
// on/off choice.
func viewerSwitch(w http.ResponseWriter, r *http.Request, viewer *core.Viewer, get func(context.Context, *core.User) (bool, error), set func(context.Context, *core.User, bool) error) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		enabled, err := get(r.Context(), viewer)
		if err != nil {
			writeError(w, 404, "not_found", "viewer unavailable")
			return
		}
		writeJSON(w, 200, map[string]bool{"enabled": enabled})
		return
	}
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if decodeJSON(r, &body) != nil || body.Enabled == nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	if err := set(r.Context(), viewer, *body.Enabled); err != nil {
		writeError(w, 400, "unavailable", "could not update favourites")
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": *body.Enabled})
}
func (h *Handler) portalFavoritesMirror(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	h.favoritesMirror(w, r, viewer)
}
func (h *Handler) portalHeartWatchlist(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	h.heartWatchlist(w, r, viewer)
}
func (h *Handler) ownerHeartWatchlist(w http.ResponseWriter, r *http.Request) {
	if viewer, ok := h.ownerTargetViewer(w, r); ok {
		h.heartWatchlist(w, r, viewer)
	}
}
func (h *Handler) ownerFavoritesMirror(w http.ResponseWriter, r *http.Request) {
	if viewer, ok := h.ownerTargetViewer(w, r); ok {
		h.favoritesMirror(w, r, viewer)
	}
}

// ownerTargetViewer is the active viewer named by {id} on an owner route.
func (h *Handler) ownerTargetViewer(w http.ResponseWriter, r *http.Request) (*core.Viewer, bool) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || h.deps.ActiveViewer == nil {
		writeError(w, 403, "forbidden", "owner required")
		return nil, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "invalid", "invalid viewer")
		return nil, false
	}
	viewer, err := h.deps.ActiveViewer(r.Context(), id)
	if err != nil || viewer == nil {
		writeError(w, 404, "not_found", "viewer unavailable")
		return nil, false
	}
	return viewer, true
}
