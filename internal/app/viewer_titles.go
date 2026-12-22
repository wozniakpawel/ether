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
