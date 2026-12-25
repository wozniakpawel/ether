package plex

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// homeStampPart is one named input of a Home stamp.
func homeStampPart(name string, value any) string { return fmt.Sprintf("\x1f%s\x1e%v", name, value) }

// The counters of experience.ViewerRevision.Home, in its order.
var viewerStampParts = []string{"watched", "hidden", "playlists", "watchlist", "favorites", "not interested", "viewer rules", "pending watch"}

// changedHomeInputs names the inputs in which two stamps differ, and never
// their values: they contain the viewer.
func changedHomeInputs(from, to homeStamp, pluginItems bool) []string {
	parts := func(stamp homeStamp) map[string]string {
		out := map[string]string{"recommendations": fmt.Sprint(stamp.recommendations), "catalogue": fmt.Sprint(stamp.sectionCatalogue)}
		if pluginItems {
			out["plugin sync"] = fmt.Sprint(stamp.kindSync)
		}
		for part := range strings.SplitSeq(stamp.authorization, "\x1f") {
			name, value, _ := strings.Cut(part, "\x1e")
			if name != "viewer" {
				out[name] = value
				continue
			}
			for i, count := range strings.SplitN(value, ".", len(viewerStampParts)+1) {
				if i < len(viewerStampParts) {
					out[viewerStampParts[i]] = count
				} else {
					out["home rows"] = count
				}
			}
		}
		return out
	}
	before, now := parts(from), parts(to)
	var names []string
	for name, value := range now {
		if old, ok := before[name]; !ok || old != value {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// logHomeRebuild tells why a stored screen is not shown at once: no says why it
// cannot be, or the viewer changed something.
func (s *Server) logHomeRebuild(ctx context.Context, route string, e *homeEntry, now homeStamp, no string) {
	if !s.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	age := time.Since(e.builtAt).Round(time.Second)
	attrs := []any{"route", route, "age", age, "unfinished", e.partial}
	if changed := changedHomeInputs(e.hard, now, e.pluginItems); len(changed) != 0 {
		attrs = append(attrs, "changed", strings.Join(changed, ", "))
	}
	if !responseexpiry.Valid(e.until, s.now()) {
		attrs = append(attrs, "expired", s.now().Sub(e.until).Round(time.Second))
	}
	if failed := e.checks.Failed(ctx); len(failed) != 0 {
		slices.Sort(failed)
		attrs = append(attrs, "check", strings.Join(slices.Compact(failed), ", "))
	}
	if no != "" {
		attrs = append(attrs, "why", no)
	}
	s.log.DebugContext(ctx, "stored Plex Home is built again", attrs...)
}
