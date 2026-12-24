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

// viewerGenres maps stored genre names to the names the viewer reads. It is
// nil for a viewer who follows the server.
func (a *App) viewerGenres(ctx context.Context, viewer *core.Viewer) map[string]string {
	if viewer == nil {
		return nil
	}
	return a.catalog.GenreNames(a.viewerLanguages.Language(ctx, viewer.ID))
}
