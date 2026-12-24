package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// The stored title of a plugin's video always names its folder, also for a
// viewer whose rules hide that folder. The answer must not pass the name on.
func TestPluginVideoPathLeavesOutItsFolder(t *testing.T) {
	folderKey, videoKey := core.PluginKey(10), core.PluginKey(11)
	folder := frontend.Title{Key: folderKey, Type: frontend.TypeShow, KindLevel: "playlist", MBItemType: "Folder", Title: "Secret folder"}
	video := frontend.Title{Key: videoKey, Type: frontend.TypeMovie, KindLevel: "video", MBItemType: "Video", HomeVideo: true, Title: "Warm: up?", Year: 2017,
		ParentKey: folderKey, ParentTitle: folder.Title}
	// Viewer 1 may see both, viewer 2 only the video, viewer 3 neither.
	allowed := map[int64]map[frontend.RatingKey]frontend.Title{1: {folderKey: folder, videoKey: video}, 2: {videoKey: video}, 3: {}}
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
		title, ok := allowed[r.Viewer.ID][r.Key]
		if !ok {
			return frontend.ItemDetail{}, core.ErrNotFound
		}
		return frontend.ItemDetail{Title: title}, nil
	}}
	for name, wire := range map[string]frontend.Frontend{"jellyfin": Jellyfin{MachineID: "video-path"}, "emby": Emby{MachineID: "video-path"}} {
		for viewer := int64(1); viewer <= 3; viewer++ {
			inst, err := wire.Mount(t.Context(), frontend.Host{Experience: exp, Themes: &themeCache{},
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
					return &frontend.Viewer{ID: viewer}, nil
				}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(context.Background()) })
			get := func(key frontend.RatingKey) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, "/Items/"+ids.RatingKeyGUID(key)+"?Fields=Path,MediaSources", nil)
				r.Header.Set("X-Emby-Token", "grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			if got, want := get(folderKey).Code == http.StatusOK, viewer == 1; got != want {
				t.Errorf("%s viewer %d: folder shown = %v, want %v", name, viewer, got, want)
			}
			w := get(videoKey)
			if viewer == 3 {
				if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Warm") {
					t.Errorf("%s: a denied video answered %d %s", name, w.Code, w.Body)
				}
				continue
			}
			var item struct {
				ID           string `json:"Id"`
				Path         string
				MediaSources []struct{ Path string }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &item); w.Code != http.StatusOK || err != nil {
				t.Fatalf("%s viewer %d: %d %v", name, viewer, w.Code, err)
			}
			if item.ID != ids.RatingKeyGUID(videoKey) {
				t.Errorf("%s viewer %d: id = %q", name, viewer, item.ID)
			}
			if len(item.MediaSources) == 0 || !strings.HasPrefix(item.MediaSources[0].Path, "/Videos/Warm up.") {
				t.Errorf("%s viewer %d: sources = %+v", name, viewer, item.MediaSources)
			}
			if strings.Contains(w.Body.String(), folder.Title) {
				t.Errorf("%s viewer %d: the answer names the folder: %s", name, viewer, w.Body)
			}
		}
	}
}
