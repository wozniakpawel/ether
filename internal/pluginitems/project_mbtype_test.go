package pluginitems

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// TestProjectCarriesDeclaredMBItemType proves Project stamps the MediaBrowser
// type the presentation declares for each level onto the projected title,
// and leaves unmapped levels empty so other protocols keep the video
// projection.
func TestProjectCarriesDeclaredMBItemType(t *testing.T) {
	var present core.Presentations
	if err := json.Unmarshal([]byte(`{"mediaBrowser":{"collectionType":"music","itemTypes":{"artist":"MusicArtist","album":"MusicAlbum","track":"Audio"}}}`), &present); err != nil {
		t.Fatal(err)
	}
	decl := plugins.MediaKindMeta{
		Key:   "recording",
		Label: "Recordings",
		Levels: []plugins.KindLevel{
			{Key: "artist", Label: "Artist", Container: true},
			{Key: "album", Label: "Album", Container: true},
			{Key: "track", Label: "Track", Playable: true},
			{Key: "note", Label: "Note"},
		},
	}
	want := map[string]string{"artist": "MusicArtist", "album": "MusicAlbum", "track": "Audio", "note": ""}
	for level, mb := range want {
		got := Project(core.KindItem{Level: level, Title: level}, decl, present)
		if got.MBItemType != mb {
			t.Fatalf("level %s: MBItemType = %q, want %q", level, got.MBItemType, mb)
		}
	}
	if got := Project(core.KindItem{Level: "track"}, decl, core.Presentations{}); got.MBItemType != "" {
		t.Fatalf("no presentation: MBItemType = %q, want empty", got.MBItemType)
	}
	// The core projection other protocols read is unchanged by the stamp:
	// levels still map root/middle/leaf to show/season/episode.
	if got := Project(core.KindItem{Level: "artist"}, decl, present); got.Type != core.TypeShow {
		t.Fatalf("artist core type = %q, want show projection", got.Type)
	}
	if got := Project(core.KindItem{Level: "note"}, decl, present); got.Type != core.TypeEpisode {
		t.Fatalf("leaf core type = %q, want episode projection", got.Type)
	}
}

// TestProjectHomeVideoFolders proves a kind presented as home videos projects
// a folder that holds children and plain videos that carry no series, season
// or episode number.
func TestProjectHomeVideoFolders(t *testing.T) {
	var present core.Presentations
	if err := json.Unmarshal([]byte(`{"mediaBrowser":{"collectionType":"homevideos","itemTypes":{"playlist":"Folder","video":"Video"}}}`), &present); err != nil {
		t.Fatal(err)
	}
	decl := plugins.MediaKindMeta{
		Key: "clips", Label: "Clips", Media: "video",
		Levels: []plugins.KindLevel{
			{Key: "playlist", Label: "Playlist", Role: "collection"},
			{Key: "video", Label: "Video", Role: "item", Playable: true},
		},
	}
	folder := Project(core.KindItem{Level: "playlist", Title: "Workout", Index: 2}, decl, present)
	if folder.MBItemType != "Folder" || folder.Type != core.TypeShow {
		t.Fatalf("folder: MBItemType = %q, Type = %q", folder.MBItemType, folder.Type)
	}
	video := Project(core.KindItem{Level: "video", Title: "Warm up", Index: 3, ParentID: "p", Playable: true}, decl, present)
	if video.MBItemType != "Video" || video.Type != core.TypeMovie {
		t.Fatalf("video: MBItemType = %q, Type = %q", video.MBItemType, video.Type)
	}
	if !video.HomeVideo || folder.HomeVideo {
		t.Fatalf("home video: video %v, folder %v", video.HomeVideo, folder.HomeVideo)
	}
	if video.Season != 0 || video.Episode != 0 || video.ItemIndex != 3 {
		t.Fatalf("video numbers: season %d episode %d index %d", video.Season, video.Episode, video.ItemIndex)
	}
	// A Video item of any other library is not a home video, and neither is
	// another item type in a home-videos library.
	for _, mb := range []core.MediaBrowserPresentation{
		{CollectionType: "movies", ItemTypes: map[string]string{"video": "Video"}},
		{ItemTypes: map[string]string{"video": "Video"}},
		{CollectionType: "homevideos", ItemTypes: map[string]string{"video": "Movie"}},
	} {
		if got := Project(core.KindItem{Level: "video", Playable: true}, decl, core.Presentations{MediaBrowser: &mb}); got.HomeVideo {
			t.Errorf("%+v made a home video", mb)
		}
	}
	if got := Project(core.KindItem{Level: "video", Playable: true}, decl, core.Presentations{}); got.HomeVideo {
		t.Error("a library without a Jellyfin presentation made a home video")
	}
}
