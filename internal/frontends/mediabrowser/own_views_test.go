package mediabrowser

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Apps ask every folder that the server lists for its newest and its resumable
// items. Collections, Live TV and Catch-up are no libraries: they have none, which
// is an empty list and not a missing folder.
func TestFoldersThatAreNoLibrariesHaveNothingNew(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	user, _ := ids.GUID(ids.User, viewer.ID)
	host := frontend.Host{
		Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: frontendtest.Experience{},
	}
	for name, mount := range map[string]func(context.Context, frontend.Host) (frontend.Instance, error){
		"jellyfin": (Jellyfin{MachineID: "test"}).Mount, "emby": (Emby{MachineID: "test"}).Mount,
	} {
		inst, err := mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		for _, number := range []int64{collectionsViewNumber, liveTVViewNumber, catchUpViewNumber} {
			view, _ := ids.GUID(ids.View, number)
			for path, want := range map[string]string{
				"/Users/" + user + "/Items/Latest?ParentId=": "[]",
				"/Users/" + user + "/Items/Resume?ParentId=": `"Items":[]`,
			} {
				r := httptest.NewRequest("GET", path+view, nil)
				r.Header.Set("X-Emby-Token", "token")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
					t.Errorf("%s %s%s: %d %s", name, path, view, w.Code, w.Body)
				}
			}
		}
	}
}
