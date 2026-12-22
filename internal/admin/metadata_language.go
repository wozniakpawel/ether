package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/viewerlang"
)

// MetadataLanguages stores the language each viewer reads titles and
// descriptions in.
type MetadataLanguages interface {
	Choice(ctx context.Context, viewer int64) (string, error)
	Set(ctx context.Context, viewer int64, language string) (string, error)
}

// metadataLanguageDTO carries the viewer's choice, "" while they follow the
// server, and the server's own language, so the control can name the default.
type metadataLanguageDTO struct {
	Language       string `json:"language"`
	ServerLanguage string `json:"serverLanguage"`
}

func (h *Handler) metadataLanguage(w http.ResponseWriter, r *http.Request, viewer *core.Viewer) {
	if h.deps.MetadataLanguage == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "metadata languages unavailable")
		return
	}
	out := metadataLanguageDTO{ServerLanguage: h.deps.Config.Read().Catalog.Language}
	var err error
	if r.Method == http.MethodPut {
		if !csrfOK(r) {
			writeError(w, http.StatusForbidden, "csrf", "request rejected")
			return
		}
		var body struct {
			Language *string `json:"language"`
		}
		if decodeJSON(r, &body) != nil || body.Language == nil {
			writeError(w, http.StatusBadRequest, "invalid", "invalid request")
			return
		}
		out.Language, err = h.deps.MetadataLanguage.Set(r.Context(), viewer.ID, *body.Language)
	} else {
		out.Language, err = h.deps.MetadataLanguage.Choice(r.Context(), viewer.ID)
	}
	switch {
	case errors.Is(err, viewerlang.ErrLanguage):
		writeError(w, http.StatusBadRequest, "invalid", "unknown language")
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", "metadata language unavailable")
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func (h *Handler) portalMetadataLanguage(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	h.metadataLanguage(w, r, viewer)
}

func (h *Handler) ownerMetadataLanguage(w http.ResponseWriter, r *http.Request) {
	record, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	h.metadataLanguage(w, r, &record.User)
}
