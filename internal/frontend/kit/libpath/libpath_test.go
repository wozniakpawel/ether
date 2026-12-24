package libpath

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLibraryPathsAndSafeNames(t *testing.T) {
	if got := Movie(core.Title{Title: "The Film", Year: 2024}); got != "Movies/The Film (2024)/The Film (2024).mkv" {
		t.Fatal(got)
	}
	if got := Movie(core.Title{Title: "Film"}); got != "Movies/Film/Film.mkv" {
		t.Fatal(got)
	}
	if got := Episode(core.Title{ShowTitle: "Show", Season: 1, Episode: 2}); got != "TV/Show/Season 01/Show - S01E02.mkv" {
		t.Fatal(got)
	}
	if got := Show(core.Title{Title: "../A/B: C"}); got != "TV/A B C" {
		t.Fatal(got)
	}
	if got := Collection("..", "../trailer.mkv"); got != "Collections/Untitled/trailer.mkv" {
		t.Fatal(got)
	}
	if got := Safe("CON.mkv"); got != "_CON.mkv" {
		t.Fatalf("reserved device: %q", got)
	}
	for _, name := range []string{"", ".", "..", "/", "\x00"} {
		if got := Safe(name); got == "" || got == "." || got == ".." || strings.ContainsAny(got, "/\\") {
			t.Fatal(name, got)
		}
	}
}

func TestDisambiguateIsStableAndAvoidsReservedNames(t *testing.T) {
	items := []NamedKey{{Name: "Film", Key: 1}, {Name: "film", Key: 2}, {Name: "Film [1]", Key: 3}}
	a := Disambiguate(items)
	b := Disambiguate([]NamedKey{items[2], items[1], items[0]})
	if a[1] != b[1] || a[2] != b[2] || a[3] != b[3] || strings.EqualFold(a[1], a[2]) || strings.EqualFold(a[1], a[3]) {
		t.Fatalf("names: %+v %+v", a, b)
	}
}

func TestMediaFileNamesHomeVideosByTitle(t *testing.T) {
	video := core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, MBItemType: "Video", HomeVideo: true, ParentTitle: "Hidden folder", Title: "Warm: up?", Year: 2017}
	if got := MediaFile(&video, "", "", "mp4"); got != "/Videos/Warm up.mp4" {
		t.Fatal(got)
	}
	if got := MediaFile(&video, "Clips", "1080p", "mp4"); got != "/Clips/Warm up - 1080p.mp4" {
		t.Fatal(got)
	}
	// Films, identified videos and videos of any other library keep the film name.
	for _, film := range []core.Title{
		{Key: core.PluginKey(2), MBItemType: "Movie"},
		{Key: core.PluginKey(3), MBItemType: "Video"},
		{Key: core.PluginKey(6), MBItemType: "Video", HomeVideo: true, IDs: core.IDs{TMDB: 7}},
		{Key: core.LocalKey(4), KindLevel: "video", MBItemType: "Video", ParentTitle: "Folder"},
		{Key: core.MovieKey(7)},
	} {
		film.Type, film.Title, film.Year = core.TypeMovie, "Film", 2017
		if got := MediaFile(&film, "", "", "mkv"); got != "/Movies/Film (2017)/Film (2017).mkv" {
			t.Fatal(got)
		}
	}
	// So do a plugin's episodes.
	lesson := core.Title{Key: core.PluginKey(5), Type: core.TypeEpisode, MBItemType: "Episode", ShowTitle: "Course", Season: 2, Episode: 4, Title: "Lesson"}
	if got := MediaFile(&lesson, "", "", "mkv"); got != "/TV Shows/Course/Season 02/Course - S02E04 - Lesson.mkv" {
		t.Fatal(got)
	}
}
