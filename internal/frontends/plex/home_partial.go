package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func publishHomePartial(r *http.Request, body []byte) {
	// Middleware negotiates the fallback representation using the original
	// request. The completed partial uses the Plex request's resolved format.
	pr := FromContext(r.Context())
	if (pr.Format == model.JSON) == wantsJSON(r) {
		frontend.PublishHomePartial(r.Context(), body)
	}
}
