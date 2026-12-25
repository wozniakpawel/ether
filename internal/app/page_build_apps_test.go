package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// An ordinary server has no apps in its configuration. Their pages are prepared all the
// same.
func TestAppsThatAreOnByThemselves(t *testing.T) {
	for name, tc := range map[string]struct {
		frontends map[string]config.Frontend
		served    string
	}{
		"nobody has set any up": {nil, "plex vela "},
		"Jellyfin beside Plex":  {map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true}}, "plex vela jellyfin "},
		"without Plex":          {map[string]config.Frontend{"jellyfin": {Enabled: true}, "vela": {}}, "jellyfin "},
	} {
		served := ""
		for _, app := range []string{"plex", "vela", "jellyfin", "emby"} {
			if frontendDesired(config.Config{Frontends: tc.frontends}, frontend.Protocol(app)) {
				served += app + " "
			}
		}
		if served != tc.served {
			t.Errorf("%s: %q, want %q", name, served, tc.served)
		}
	}
}
