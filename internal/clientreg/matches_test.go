package clientreg

import (
	"fmt"
	"slices"
	"testing"
)

// A remembered app gets the same answer as one that is matched anew, also after
// more apps than are remembered.
func TestRememberedMatchesAreThose(t *testing.T) {
	anew := func(id Identity) []bool {
		var hit []bool
		for i := range loaded.Definitions {
			hit = append(hit, loaded.Definitions[i].Match.ok(id))
		}
		return hit
	}
	var apps []Identity
	for i := range 2*matchesKept + 1 {
		apps = append(apps, Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: []string{"SHIELD Android TV", "AFTMM", "BRAVIA"}[i%3], Version: fmt.Sprint("10.", i)})
	}
	apps = append(apps, Identity{}, Identity{Product: "Plex Web", Platform: "Safari"}, Identity{Product: "Plex for iOS", Platform: "iOS", Device: "iPhone"})
	for range 2 {
		for _, id := range apps {
			if got, want := matches(id), anew(id); !slices.Equal(got, want) {
				t.Fatalf("%+v: %v, want %v", id, got, want)
			}
		}
	}
	if len(known.apps) > matchesKept {
		t.Errorf("%d apps are remembered", len(known.apps))
	}
}
