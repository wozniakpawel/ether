package debrid

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
)

func (s *httpSource) MediaRelayReason() string {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.pl.Kind == config.DebridTorBox {
		return "TorBox files always play through Ether."
	}
	return ""
}

// DirectURL implements core.DirectURLSource. The link is the file's current
// route and must still be fresh by the engine's own margin: an expired
// signature is worse for a client than a relayed read, because a player has no
// way to ask Ether for a new one.
func (s *httpSource) DirectURL() (core.DirectSourceLink, bool) {
	f := s.f
	f.mu.Lock()
	p, unavailable := f.pl, f.closed || f.expiredGen == f.gen
	f.mu.Unlock()
	if unavailable || !directKind(p) || (!p.IsDirect() && p.Provider == "") || p.OnReplayEdge || p.Zip != nil || !f.e.svc.fresh(p) {
		return core.DirectSourceLink{}, false
	}
	if p.directUnresolved || p.DirectRedirectUnsafe || !f.e.svc.safeProviderPayloadLinks(p) {
		return core.DirectSourceLink{}, false
	}
	dest, err := url.Parse(p.URL)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil {
		return core.DirectSourceLink{}, false
	}
	if p.IsDirect() {
		if !strings.HasPrefix(p.Link, "https://") || dest.ForceQuery || dest.RawQuery != "" || dest.Fragment != "" || strings.Contains(p.URL, "#") {
			return core.DirectSourceLink{}, false
		}
		initial, err := url.Parse(p.Link)
		if err != nil || initial.Host == "" {
			return core.DirectSourceLink{}, false
		}
		if proxy, _, err := egress.Current().Connection(egress.CapStremio, initial, false); err != nil || proxy != "" {
			return core.DirectSourceLink{}, false
		}
	}
	cached := f.nblocks > 0 && f.present(0)
	return core.DirectSourceLink{URL: p.URL, Provider: payloadOrigin(p), Edge: dest.Hostname(),
		Expires: p.Expires, Addon: p.IsDirect(), CachedHead: cached}, true
}

// directKind reports whether the provider vouches that a player can fetch the
// link unaided.
func directKind(p Payload) bool {
	switch p.Kind {
	case KindHTTP:
		return p.PlainAddonStream && !p.MediaLink && !p.PluginStream && p.StreamProvider == "" && len(p.Headers) == 0
	case config.DebridDebridge:
		return p.Redirectable
	}
	return false
}
