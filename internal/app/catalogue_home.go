package app

import (
	"net/http"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/hoststat"
	"golang.org/x/sync/semaphore"
)

var smallCatalogueHost = sync.OnceValue(func() bool {
	capacity := hoststat.ResolveMemoryCapacity("", hoststat.PhysicalMemory()).Effective()
	return capacity > 0 && capacity <= 2<<30
})

// smallHostReads lets three lists be read at once on a small server, over all
// mounts, so that memory stays bounded. The others wait in the order they came.
var smallHostReads = semaphore.NewWeighted(3)

func smallHostHomeRoute(surface string, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch surface {
	case "jellyfin", "emby":
		path := mediaBrowserCataloguePath(surface, r.URL.Path)
		return mediaBrowserLatestPath(path) || path == "userviews" ||
			strings.HasPrefix(path, "users/") && strings.HasSuffix(path, "/views")
	case "plex":
		switch r.URL.Path {
		case "/hubs", "/hubs/promoted", "/hubs/search", "/hubs/search/voice",
			"/library/sections", "/library/sections/all", "/search", "/library/search":
			return true
		}
		section, ok := strings.CutPrefix(r.URL.Path, "/hubs/sections/")
		return ok && section != "" &&
			(!strings.Contains(section, "/") || strings.Count(section, "/") == 1 && strings.HasSuffix(section, "/promoted"))
	}
	return false
}

func plexHubOverview(surface string, r *http.Request) bool {
	if surface != "plex" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if r.URL.Path == "/hubs" || r.URL.Path == "/hubs/promoted" {
		return true
	}
	section, ok := strings.CutPrefix(r.URL.Path, "/hubs/sections/")
	if ok {
		section = strings.TrimSuffix(section, "/promoted")
	} else {
		section, ok = strings.CutPrefix(r.URL.Path, "/library/sections/")
		if !ok {
			return false
		}
		section, ok = strings.CutSuffix(section, "/recommended")
	}
	return ok && section != "" && !strings.Contains(section, "/")
}
