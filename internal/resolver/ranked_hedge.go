package resolver

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// The owner-preferred source gets a head start, but an already validated
// equivalent must not sit behind a provider's entire eight-second deadline.
const rankedSourceGrace = 2 * time.Second

// RankedSourceGrace is how long a lead source may stay in flight before an
// equivalent ready backup overtakes it or a stalled lead yields an extra slot.
const RankedSourceGrace = rankedSourceGrace

// RankedVideoLeadGrace gives a preferred picture the movie validation
// budget before a ready lower-quality backup can take over.
const RankedVideoLeadGrace = candidateBudget

// A health check that downloads an NZB (or a torrent file) spends one of the
// indexer's daily grabs. A second such check starts only as a hedge: when
// the one in flight fails, or has run longer than a healthy check usually
// takes. A healthy title then costs one grab, and a slow one still gets its
// backup well inside the grace a backup must wait anyway.
const (
	defaultHealthHedgeDelay = 1500 * time.Millisecond
	minHealthHedgeDelay     = 750 * time.Millisecond

	DefaultHealthHedgeDelay = defaultHealthHedgeDelay
	MinHealthHedgeDelay     = minHealthHedgeDelay
)

const (
	coldPlayCheckLimit = 3
	coldPlayGrabDelay  = 600 * time.Millisecond
)

func coldPlayCheckWidth(race int) int {
	if race > 0 {
		return min(race, coldPlayCheckLimit)
	}
	return coldPlayCheckLimit
}

// SpendsGrab reports whether opening rel downloads from its indexer (a Usenet
// NZB, or a torrent known only by its download link). Torrents with an info
// hash or magnet and direct HTTP sources do not spend an indexer grab.
func SpendsGrab(rel core.Release) bool {
	return spendsGrab(rel)
}

// spendsGrab reports whether checking rel downloads from its indexer: a
// Usenet NZB, or a torrent known only by its download link. Torrents with
// an info hash or magnet are checked at the debrid provider alone.
func spendsGrab(rel core.Release) bool {
	switch rel.Protocol {
	case core.ProtocolTorrent:
		return rel.InfoHash == "" && rel.MagnetURL == ""
	case core.ProtocolHTTP:
		return false
	}
	return true
}

// HealthHedgeDelay returns how long a grab-spending open should wait behind a
// single healthy-so-far in-flight open before joining as a hedge.
func (s *Service) HealthHedgeDelay(rel core.Release) time.Duration {
	return s.healthHedgeDelay(rel)
}

// healthHedgeDelay is how long a grab-spending check runs alone before a
// hedge starts: a quarter more than this protocol's usual startup once known,
// within [minHealthHedgeDelay, rankedSourceGrace].
func (s *Service) healthHedgeDelay(rel core.Release) time.Duration {
	if avg, ok := s.startupOf(protocolOf(rel)); ok {
		return min(rankedSourceGrace, max(minHealthHedgeDelay, avg+avg/4))
	}
	return defaultHealthHedgeDelay
}

// sameIPTVQuality keeps IPTV routing within the leading quality and playback band.
func sameIPTVQuality(a, b candidate) bool {
	return sameQuality(a, b) && sameStartupRankBand(a, b)
}

func (s *Service) preferredIPTV(rel core.Release) bool {
	return rel.IsIPTVVOD() && preferredSource(s.resolverCfg().SourcePreference) == PreferIPTV
}

func (s *Service) immediateCachedHedge(lead, backup candidate, margin float64) bool {
	return !s.preferredIPTV(lead.rel) && equivalentHedge(lead, backup, margin) && lead.keys.addonOrder == 0 &&
		protocolOf(lead.rel) == core.ProtocolTorrent && !s.knownCached(lead.rel) && s.knownCached(backup.rel)
}

const debridHealthyGrace = time.Second

// A source preference gets a short wait once a usable copy has passed
// health. Preserve explicit tiers, local priority and add-on ordering.
func debridHasHealthyUsenetBackup(lead, backup candidate, margin float64) bool {
	return protocolOf(lead.rel) == core.ProtocolTorrent && protocolOf(backup.rel) == core.ProtocolUsenet &&
		!lead.rel.OpensOnDemand() && !backup.rel.OpensOnDemand() &&
		lead.keys.addonOrder == 0 && backup.keys.addonOrder == 0 &&
		!lead.localFirst && !backup.localFirst &&
		!backup.fallback && !backup.belowScore && !backup.identityWeak && !backup.identityConflict &&
		!backup.audioUnverified && backup.langOK && !backup.starved && backup.bandwidth >= 0 &&
		sameTier(lead, backup) && backup.autoVideo <= lead.autoVideo && backup.rel.Score >= lead.rel.Score-margin &&
		(!lead.preferredStereo || backup.preferredStereo) &&
		core.SameReleaseCut(lead.rel.Info, backup.rel.Info) &&
		releasepolicy.Equivalent(lead.policy, backup.policy) && pluginKeysEqual(lead, backup)
}

// sameStartupRankBand covers the quality and policy keys that a faster
// health check cannot bypass. Provider speed and source protocol still break ties.
func sameStartupRankBand(a, b candidate) bool {
	return sameTier(a, b) && samePreferenceTier(a, b) &&
		releasepolicy.Equivalent(a.policy, b.policy) && pluginKeysEqual(a, b) &&
		a.bandwidth == b.bandwidth && a.identityWeak == b.identityWeak && a.identityConflict == b.identityConflict &&
		a.rel.Info.Edition == b.rel.Info.Edition && compareQualityRanks(a, b) == 0
}

func equivalentHedge(lead, backup candidate, margin float64) bool {
	return sameStartupRankBand(lead, backup) &&
		!lead.verified && !cachedUsenetPrecedes(lead, backup) && backup.rel.Score >= lead.rel.Score-margin
}

// graceHedge reports whether a ready backup may start once the lead has had
// rankedSourceGrace. On a viewer's Auto Play a few format points, a repack or
// a hybrid Dolby Vision copy are worth no longer wait than that.
func graceHedge(ctx context.Context, lead, backup candidate, margin float64) bool {
	if equivalentHedge(lead, backup, margin) {
		return true
	}
	if !coldPlay(ctx) || backup.bandwidth < lead.bandwidth || backup.playbackSlowness > lead.playbackSlowness {
		return false
	}
	backup.bandwidth, backup.playbackSlowness = lead.bandwidth, lead.playbackSlowness
	backup.cf, backup.keys.revision, backup.hybridDV = lead.cf, lead.keys.revision, lead.hybridDV
	return equivalentHedge(lead, backup, margin)
}

// playStartHedge returns when a ready backup may start although the lead is
// better in more than graceHedge allows, or zero while it has to wait for the
// lead. leadStarted is when the lead's check began.
func playStartHedge(ctx context.Context, lead, backup candidate, leadStarted time.Time) time.Time {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || p.playDeadline.IsZero() || !coldPlay(ctx) || lead.verified ||
		worseLanguageOrIdentity(lead, backup) || !p.identifying(lead.rel.ID) && !onlyWorsePicture(lead, backup) {
		return time.Time{}
	}
	end := p.playDeadline
	if fair := leadStarted.Add(minForegroundHealthCheck); fair.After(end) {
		end = fair
	}
	return end
}

// worseLanguageOrIdentity reports whether backup lacks the audio or the
// certainty of the right title that lead has. No start time makes up for it.
func worseLanguageOrIdentity(lead, backup candidate) bool {
	return lead.langOK != backup.langOK || lead.langRank != backup.langRank ||
		lead.trackPreference != backup.trackPreference || lead.audioPenalty != backup.audioPenalty ||
		backup.audioEvidence < lead.audioEvidence || backup.audioUnverified && !lead.audioUnverified ||
		backup.audioKnownWrong && !lead.audioKnownWrong ||
		backup.identityWeak && !lead.identityWeak || backup.identityConflict && !lead.identityConflict ||
		lead.seasonEvidence && !backup.seasonEvidence || !core.SameReleaseCut(lead.rel.Info, backup.rel.Info)
}

// onlyWorsePicture reports whether the owner's order of sources, tiers and
// rules treats both alike, so that picture quality alone puts lead first.
func onlyWorsePicture(lead, backup candidate) bool {
	return !lead.rel.OpensOnDemand() && lead.keys.addonOrder == 0 && backup.keys.addonOrder == 0 &&
		lead.keys.sourceBand == backup.keys.sourceBand && lead.localFirst == backup.localFirst &&
		lead.fallback == backup.fallback && lead.belowScore == backup.belowScore &&
		lead.preferredStereo == backup.preferredStereo && backup.autoVideo <= lead.autoVideo &&
		backup.playbackSlowness <= lead.playbackSlowness && backup.bandwidth >= lead.bandwidth &&
		(lead.starved || !backup.starved) &&
		releasepolicy.Equivalent(lead.policy, backup.policy) && pluginKeysEqual(lead, backup)
}

// equivalentGraceKey marks a viewer's Auto Play (set by Resolve). On it an
// already healthy equivalent backup that is no worse in audio or HDR
// (earlyEquivalent) waits less for a better-ranked lead still checking:
// the lead's grace counts from when source discovery began, not from its
// own late start, and once the backup is healthy the lead keeps at most
// its health hedge delay of what is left. Picked versions, pins and
// remembered choices never carry it, and the grace itself is unchanged.
type equivalentGraceKey struct{}

type equivalentGrace struct {
	origin time.Time // when source discovery began; zero when unknown
}

func withEquivalentGrace(ctx context.Context, origin time.Time) context.Context {
	return context.WithValue(ctx, equivalentGraceKey{}, equivalentGrace{origin: origin})
}

// equivalentGraceFrom reports whether ctx is an Auto Play with the shorter
// equivalent wait, and when its source discovery began (zero if unknown).
func equivalentGraceFrom(ctx context.Context) (time.Time, bool) {
	g, ok := ctx.Value(equivalentGraceKey{}).(equivalentGrace)
	return g.origin, ok
}

// earlyEquivalent reports whether backup, already equivalent to lead
// (equivalentHedge: same tier, i.e. resolution and HDR class, same edition,
// policy and preference tier, bandwidth and score margin), may also win
// sooner: it is no worse in HDR class, Atmos, audio codec class or channel
// count. The score margin alone could let a plain-audio copy pass a
// TrueHD Atmos lead, so an early win checks these directly. Unknown lead
// values ask nothing; an unknown backup value never passes a known lead.
func earlyEquivalent(lead, backup candidate) bool {
	l, b := lead.rel.Info, backup.rel.Info
	if hdrClass(b) < hdrClass(l) || l.Atmos && !b.Atmos {
		return false
	}
	if audioClass(b.AudioCodec) < audioClass(l.AudioCodec) {
		return false
	}
	return channelCount(b.Channels) >= channelCount(l.Channels)
}

func hdrClass(info core.ReleaseInfo) int {
	switch {
	case info.DolbyVision:
		return 2
	case info.HDR10:
		return 1
	}
	return 0
}

// audioClass ranks an audio codec: lossless, lossy surround, other, unknown.
func audioClass(codec string) int {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "":
		return -1
	case "truehd", "dtshd", "flac", "pcm", "lpcm":
		return 3
	case "eac3", "dts", "ac3":
		return 2
	}
	return 1
}

// channelCount is the channel count of a "5.1"-style string, or zero when
// it is unknown.
func channelCount(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return channelsFromString(s).count
}
