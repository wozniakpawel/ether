package playback

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) alwaysUsenet() bool {
	cfg := m.config().Resolver
	return cfg.SourceAlwaysFirst && strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), "usenet")
}

// Cached resolutions and backups can outlive a routing change. Native local
// files remain eligible through the resolver's local-file path.
func (m *Manager) sourceAllowedByAlwaysUsenet(release core.Release) bool {
	return release.Protocol == core.ProtocolUsenet || release.GrantedLocalFile() || !m.alwaysUsenet()
}

// A remembered release must not bypass an owner's explicit source choice.
// Resolve again when it belongs to the other source: the resolver still applies
// quality policy, pins and availability, and can fall back when needed.
func (m *Manager) resumeSourceAllowed(release core.Release) bool {
	if release.OwnLocalFile() {
		return true // the owner's own file is no source to choose among
	}
	cfg := m.config().Resolver
	switch strings.ToLower(strings.TrimSpace(cfg.SourcePreference)) {
	case "iptv":
		return release.IsIPTVVOD()
	case "debrid":
		return release.Protocol == core.ProtocolTorrent || release.Protocol == core.ProtocolHTTP
	case "usenet":
		if cfg.SourceAlwaysFirst {
			return release.Protocol == core.ProtocolUsenet
		}
		return release.Protocol != core.ProtocolTorrent && release.Protocol != core.ProtocolHTTP
	default:
		return true
	}
}

// sameCut reports two lengths of the same version of a film, so that a place in
// one is the same scene in the other.
func sameCut(a, b time.Duration) bool {
	return a > 0 && b > 0 && (a-b).Abs() <= max(2*time.Second, a/100)
}

// ownFileToResume is the owner's own file for a film that was begun on a copy
// from the net, because the file came later or could not be read then. The film
// goes on there at the same place. The copy goes on when the file is another
// cut, when one of the two lengths is unknown, or when the file cannot be opened.
func (m *Manager) ownFileToResume(ctx context.Context, s *session) *core.Resolution {
	own, ok := m.deps.Resolver.(interface {
		ResolveOwnFile(context.Context, core.ResolveRequest) *core.Resolution
	})
	if !ok || m.deps.ExternalMediaInfo == nil || m.deps.State == nil {
		return nil
	}
	watched, err := m.deps.State.Get(ctx, s.ident.userID, s.ident.key)
	if err != nil || watched.Duration <= 0 {
		return nil
	}
	u := m.effectiveResolveUser(ctx, s.user)
	// A file that opens but broke in the film stays out as long as elsewhere.
	req, _, _ := m.sourceSelectionExclusions(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &u, Prefer: s.prefer}, s.ident.key, "")
	file := own.ResolveOwnFile(ctx, req)
	if file == nil {
		return nil
	}
	facts, known := m.deps.ExternalMediaInfo(s.title, file.Release, "") // from the scan of the library
	if !known || !sameCut(watched.Duration, facts.Duration) {
		return nil
	}
	return file
}
