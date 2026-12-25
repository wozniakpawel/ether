package resolver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type usenetRoutingKey struct{}

type usenetRouting struct {
	only, fallback, cooloff, preferLocal bool
	failedPreference, pinStatus          string
	first                                Trace
	firstOptimistic                      bool
	completedAnimePool                   *[]core.Release
	discoveryDeadline                    time.Time
	search                               *usenetSearchHandoff
	rescue                               *rescueAnswer
	compareQuality                       bool
	qualityFallback                      *core.Resolution
	more                                 error // the first pass left Usenet copies unchecked after its main slate
}

type usenetSearchHandoff struct {
	request  core.SearchRequest
	results  []core.Release
	live     *liveSearch
	first    time.Time
	coverage *core.SearchCoverage
	private  []string
}

func usenetDiscoveryDeadline(ctx context.Context) time.Time {
	if route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting); route != nil {
		return route.discoveryDeadline
	}
	return time.Time{}
}

func usenetFirstConfigured(cfg config.Resolver) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), PreferUsenet)
}

func usenetOnlyConfigured(cfg config.Resolver) bool {
	return cfg.SourceAlwaysFirst && usenetFirstConfigured(cfg)
}

// pinSkippedByRoutingNote is the pin status shown when "Always Usenet" skips a
// pin that is not a Usenet release.
const pinSkippedByRoutingNote = "skipped: Always Usenet only uses Usenet"

// pinExcludedByRouting reports whether "Always Usenet" excludes rel, so an
// owner pin on it cannot apply. It matches allowsExplicit when only is set.
// Resolver and playback both read pins through pinForResolve, so they agree.
func pinExcludedByRouting(cfg config.Resolver, rel core.Release) bool {
	return usenetOnlyConfigured(cfg) && rel.Protocol != core.ProtocolUsenet && !rel.OwnLocalFile()
}

func (r *usenetRouting) allows(rel core.Release) bool {
	if r == nil {
		return true
	}
	inFirst := rel.Protocol == core.ProtocolUsenet || (r.preferLocal && rel.GrantedLocalFile()) || (r.only && rel.OwnLocalFile())
	return inFirst != r.fallback
}

func (r *usenetRouting) allowsExplicit(rel core.Release) bool {
	if r == nil {
		return true
	}
	if r.only {
		return rel.Protocol == core.ProtocolUsenet || rel.OwnLocalFile()
	}
	// Under "Usenet first", explicit owner pins and saved viewer version choices
	// run once on the first pass regardless of source, and are skipped on fallback.
	return !r.fallback
}

func (r *usenetRouting) retry(ctx context.Context, err error) bool {
	var pinErr *core.PinnedReleaseError
	return r != nil && !r.only && !r.fallback && !r.cooloff && err != nil && ctx.Err() == nil &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, core.ErrPreparing) &&
		!errors.Is(err, core.ErrForegroundOnly) && (r.more != nil || !errors.Is(err, core.ErrMoreCandidates)) &&
		!errors.As(err, &pinErr)
}

func (s *Service) resolve(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, q config.Quality, dec profileDecision) (*core.Resolution, error) {
	// A positional (Plex) row's file is bound once for every pass.
	ctx = s.positionalSlotOffer(ctx, req)
	cfg := s.resolverCfg()
	if !usenetFirstConfigured(cfg) || (!cfg.SourceAlwaysFirst && !core.IsAutoVersionSelector(req.Prefer) && req.Prefer != core.MoreVersionsSelector) {
		return s.resolvePass(ctx, req, profile, q, dec, nil)
	}
	// A complete Usenet pass can reuse the usual discovery, early validation
	// and optimistic play paths. The fallback ranks the same discovery
	// answers under the opposite source filter.
	route := &usenetRouting{only: cfg.SourceAlwaysFirst, preferLocal: core.IsAutoVersionSelector(req.Prefer)}
	if !route.only && playbackSearch(ctx) && !core.IsBackgroundCheck(ctx) {
		route.discoveryDeadline = time.Now().Add(playStartDeadline)
	}
	res, err := s.resolvePass(ctx, req, profile, q, dec, route)
	if route.compareQuality {
		fallback := *route
		fallback.fallback, fallback.compareQuality, fallback.qualityFallback = true, false, res
		upgrade, upgradeErr := s.resolvePass(ctx, req, profile, q, dec, &fallback)
		if ctx.Err() != nil {
			if upgrade != nil {
				upgrade.StagedHealth.Cancel()
			}
			return nil, ctx.Err()
		}
		return upgrade, upgradeErr
	}
	if res != nil || !route.retry(ctx, err) {
		return res, err
	}
	fallback := *route
	fallback.fallback = true
	return s.resolvePass(ctx, req, profile, q, dec, &fallback)
}

func (r *usenetRouting) canCompareQuality(ctx context.Context, res *core.Resolution, profile core.QualityProfile) bool {
	if r == nil || r.only || r.fallback || res == nil || res.Release.Protocol != core.ProtocolUsenet ||
		ctx.Err() != nil || !time.Now().Before(r.discoveryDeadline) {
		return false
	}
	height := res.Release.Info.ResolutionTier()
	return height > 0 && height < profile.MinHeight
}

func routedReleases(ctx context.Context, releases []core.Release) []core.Release {
	route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting)
	if route == nil {
		return releases
	}
	return slices.DeleteFunc(slices.Clone(expandReleaseFallbacks(releases)), func(rel core.Release) bool {
		return !route.allows(rel)
	})
}

// fallbackHasPlayable ranks the search rows Pass 2 will inherit under its
// source filter. A torrent must already be ready to stream to save a rescue.
func (s *Service) fallbackHasPlayable(ctx context.Context, route *usenetRouting, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, rows []core.Release) bool {
	if route == nil || route.only || route.fallback || req.PreferredOnly || len(rows) == 0 || ctx.Err() != nil {
		return false
	}
	fallback := &usenetRouting{fallback: true, preferLocal: route.preferLocal}
	ctx = context.WithValue(ctx, usenetRoutingKey{}, fallback)
	ranked, _, err := s.rankCandidatesLocal(ctx, req, search, profile, rows, nil, "", false)
	if err != nil {
		return false
	}
	if autoVersion(req.Prefer) {
		ranked = acceptableVariantAudio(clearIdentityVariants(ranked))
	}
	return slices.ContainsFunc(ranked, func(c candidate) bool {
		switch c.rel.Protocol {
		case core.ProtocolTorrent:
			if s.recentlyUncachedTorrent(c.rel) {
				return false
			}
			if c.rel.Private || core.PrivateHashSeen(c.rel.InfoHash) || releaseparse.TorrentNeedsFileCacheConfirmation(c.rel) {
				// A hash-level cache hit can come from a hint or refer to a different file in a pack.
				s.route.mu.Lock()
				signals, ok := s.route.signals.(interface{ KnownCachedRelease(core.Release) bool })
				s.route.mu.Unlock()
				return ok && signals.KnownCachedRelease(c.rel)
			}
			return c.verified || s.candidateKnownCached(c)
		case core.ProtocolHTTP:
			return c.rel.StreamURL != "" && (!c.rel.OpensOnDemand() || s.lateSourceKnownCached(ctx, c.rel))
		default:
			return c.rel.GrantedLocalFile() || c.verified
		}
	})
}
