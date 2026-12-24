package mediabrowser

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// personalPart is the movies or the shows of a row that holds both, as a
// folder of its own.
type personalPart struct {
	Type   frontend.MediaType `json:"type"`
	Number int64              `json:"number"`
	WireID string             `json:"wireID"`
	Count  int                `json:"count"`
}

var personalPartTypes = [...]struct {
	typ          frontend.MediaType
	suffix, kind string
	name, label  string
}{
	{frontend.TypeMovie, "#films", "movies", "{name}: Movies", ": Movies"},
	{frontend.TypeShow, "#shows", "tvshows", "{name}: Shows", ": Shows"},
}

// personalMediaType is the folder type a title belongs in.
func personalMediaType(title frontend.Title) frontend.MediaType {
	switch title.Type {
	case frontend.TypeShow, frontend.TypeSeason, frontend.TypeEpisode:
		return frontend.TypeShow
	}
	return frontend.TypeMovie
}

func personalKindCounts(titles []frontend.Title) map[frontend.MediaType]int {
	counts := map[frontend.MediaType]int{}
	for _, title := range titles {
		counts[personalMediaType(title)]++
	}
	return counts
}

// splitPersonalRow gives a row that holds both movies and shows its parts when
// the owner placed it or it is the viewer's watchlist. Ether's own picks change
// with the viewer, so they stay whole.
func splitPersonalRow(viewerID int64, rowKey string, shelf *personalShelf, counts map[frontend.MediaType]int) {
	shelf.parts = nil
	if counts[frontend.TypeMovie] == 0 || counts[frontend.TypeShow] == 0 {
		return
	}
	present := shelf.row.Layout.Present
	if shelf.row.Purpose != frontend.RowWatchlist && (present.RowID == "" || present.Picked) {
		return
	}
	parts := make([]personalPart, 0, len(personalPartTypes))
	for _, part := range personalPartTypes {
		number := personalViewNumber(viewerID, rowKey+part.suffix)
		wire, err := ids.GUID(ids.View, number)
		if err != nil {
			return
		}
		parts = append(parts, personalPart{Type: part.typ, Number: number, WireID: wire, Count: counts[part.typ]})
	}
	shelf.parts = parts
}

// splitsMixedRows reports a client that shows one kind of title per folder.
// Infuse shows only the movies of a movies folder, and leaves a folder with
// no single type out of its list.
func (i *instance) splitsMixedRows(r *http.Request) bool {
	return i.protocol == "jellyfin" && isInfuseRequest(r)
}

// personalParts is a mixed row as its Movies and Shows folders.
func personalParts(r *http.Request, shelf personalShelf) []personalShelf {
	name := shelf.row.TitleMessage.Render(rowtext.Locale(device(r).Language), shelf.name)
	out := make([]personalShelf, 0, len(shelf.parts))
	for _, part := range shelf.parts {
		folder := shelf
		folder.parts, folder.only = nil, part.Type
		folder.number, folder.wireID, folder.count = part.Number, part.WireID, part.Count
		for _, typ := range personalPartTypes {
			if typ.typ == part.Type {
				folder.kind = typ.kind
				folder.row.TitleMessage = rowtext.Template(typ.name, "name", name)
				folder.name = name + typ.label
			}
		}
		folder.titles = nil
		for _, title := range shelf.titles {
			if personalMediaType(title) == part.Type {
				folder.titles = append(folder.titles, title)
			}
		}
		out = append(out, folder)
	}
	return out
}

// personalRowFolders names the folders a client can hold for a row.
func (i *instance) personalRowFolders(r *http.Request, viewerID int64, rowID string) []string {
	keys := []string{rowID}
	if i.splitsMixedRows(r) {
		for _, part := range personalPartTypes {
			keys = append(keys, rowID+part.suffix)
		}
	}
	folders := make([]string, 0, len(keys))
	for _, key := range keys {
		if folder, err := ids.GUID(ids.View, personalViewNumber(viewerID, key)); err == nil {
			folders = append(folders, folder)
		}
	}
	return folders
}
