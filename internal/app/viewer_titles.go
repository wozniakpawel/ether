package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// viewerTitles puts titles into the language the viewer chose. A viewer who
// follows the server gets the same slice back without a query.
func (a *App) viewerTitles(ctx context.Context, viewer *core.Viewer, titles []core.Title) []core.Title {
	if viewer == nil {
		return titles
	}
	return a.catalog.LocalizeTitles(ctx, a.viewerLanguages.Language(ctx, viewer.ID), titles)
}

// viewerLanguage is the language the viewer chose, or "".
func (a *App) viewerLanguage(ctx context.Context, viewer *core.Viewer) string {
	if viewer == nil {
		return ""
	}
	return a.viewerLanguages.Language(ctx, viewer.ID)
}

// viewerGenres maps stored genre names to the names the viewer reads. It is
// nil for a viewer who follows the server.
func (a *App) viewerGenres(ctx context.Context, viewer *core.Viewer) map[string]string {
	return a.catalog.GenreNames(a.viewerLanguage(ctx, viewer))
}
