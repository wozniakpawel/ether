package mediabrowser

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// viewerTitles returns a page of titles as the viewer reads them: names and
// descriptions in the language they chose, the server's text where there is
// no translation. Call it once per page, after everything that looks titles
// up or compares them, and only for what is written to the response: release
// searches and file paths keep the stored names.
func (i *instance) viewerTitles(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) []frontend.Title {
	if i.host.ViewerTitles == nil || viewer == nil || len(titles) == 0 {
		return titles
	}
	return i.host.ViewerTitles(r.Context(), viewer, titles)
}

func (i *instance) viewerTitle(r *http.Request, viewer *frontend.Viewer, title frontend.Title) frontend.Title {
	return i.viewerTitles(r, viewer, []frontend.Title{title})[0]
}
