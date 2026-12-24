package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Jellyfin for Android TV remembers a subtitle pick by its Language text. The
// file's own tracks say "eng", so a stored English file must not say "en".
func TestSubtitleFilesUseTheLanguageCodesOfEmbeddedTracks(t *testing.T) {
	subtitle := func(index int, language, title string, external bool) frontend.StreamInfo {
		return frontend.StreamInfo{Index: index, Type: "subtitle", Codec: "subrip", Language: language, Title: title, External: external}
	}
	media := frontend.MediaInfo{Container: "mkv", Streams: []frontend.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Index: 1, Type: "audio", Codec: "aac", Language: "eng", Channels: 2},
		subtitle(2, "eng", "", false),
		subtitle(3, "ger", "", false),
		subtitle(4, "en", "", true),
		subtitle(5, "pl", "", true),
		subtitle(6, "de", "", true),
		subtitle(7, "pt-BR", "", true),
		subtitle(8, "", "Polish", false),
		subtitle(9, "", "", true),
	}}
	want := []string{"eng", "ger", "eng", "pol", "deu", "pt-BR", "pol", ""}
	key := frontend.MovieKey(81)
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		inst, err := mount(t.Context(), frontend.Host{
			Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 41}, nil }},
			Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Codes"}, Versions: []frontend.Version{{ID: "release", ReleaseID: "release", Media: media}}}, nil
			}},
			Capabilities: frontendtest.Capabilities{},
			Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
				return frontend.PlayPlan{ID: "plan", ETag: "revision", Media: media, DirectPlay: true}, nil
			}},
		}, "test", protocol)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		item := "/Items/" + ids.RatingKeyGUID(key)
		for _, request := range []struct{ method, path, body string }{
			{http.MethodGet, item, ""},
			{http.MethodPost, item + "/PlaybackInfo", `{"IsPlayback":false}`},
		} {
			r := httptest.NewRequest(request.method, request.path, strings.NewReader(request.body))
			r.Header.Set("Authorization", `MediaBrowser Client="Test", DeviceId="device", Token="grant"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			var doc struct {
				MediaSources []struct {
					MediaStreams []struct{ Type, Language, DisplayTitle string }
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || w.Code != http.StatusOK || len(doc.MediaSources) == 0 {
				t.Fatalf("%s %s = %d %s", protocol, request.path, w.Code, w.Body)
			}
			var got []string
			for _, stream := range doc.MediaSources[0].MediaStreams {
				if stream.Type == "Subtitle" {
					got = append(got, stream.Language)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s %s: languages %q, want %q", protocol, request.path, got, want)
			}
			if title := doc.MediaSources[0].MediaStreams[5].DisplayTitle; title != "Polish - SUBRIP - External" {
				t.Errorf("%s %s: title %q", protocol, request.path, title)
			}
		}
	}
}
