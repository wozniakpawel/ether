package mediabrowser

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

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

// genreNames maps stored genre names to the ones the request's viewer reads.
func (i *instance) genreNames(r *http.Request) map[string]string {
	if i.host.ViewerGenres == nil || r == nil {
		return nil
	}
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		return nil
	}
	return i.host.ViewerGenres(r.Context(), viewer)
}

// viewerGenre is how the viewer reads one stored genre name. Ids are made from
// the stored name, so translate only the text that is shown.
func (i *instance) viewerGenre(r *http.Request, stored string) string {
	return cmp.Or(i.genreNames(r)[stored], stored)
}

// viewerFacet is viewerGenre for a genre and the unchanged title for any other
// kind of facet.
func (i *instance) viewerFacet(r *http.Request, kind, title string) string {
	if kind != "genre" && kind != "musicgenre" {
		return title
	}
	return i.viewerGenre(r, title)
}

// viewerGenres translates one title's genres. The input is not modified.
func (i *instance) viewerGenres(r *http.Request, stored []string) []string {
	names := i.genreNames(r)
	if len(names) == 0 {
		return stored
	}
	out := make([]string, 0, len(stored))
	for _, name := range stored {
		if name = cmp.Or(names[name], name); !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// storedGenres turns genre names an app sends back, as it was shown them, into
// the stored names a filter compares. One shown name can stand for two genres.
func (i *instance) storedGenres(r *http.Request, shown []string) []string {
	names := i.genreNames(r)
	if len(names) == 0 || len(shown) == 0 {
		return shown
	}
	var out []string
	for _, name := range shown {
		var stored []string
		for from, to := range names {
			if from == name || strings.EqualFold(to, name) {
				stored = append(stored, from)
			}
		}
		if len(stored) == 0 {
			stored = []string{name}
		}
		slices.Sort(stored)
		for _, name := range stored {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}
