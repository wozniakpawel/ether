package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	// Durable cross-viewer, cross-indexer container probe cache keyed by
	// release content identity (W116 nzb:<sha256>, bt:<infoHash>, pre:...).
	store.Register("playback_release_probe", 1, `CREATE TABLE release_probes (
	content_key TEXT PRIMARY KEY,
	info_json TEXT NOT NULL,
	updated_at BIGINT NOT NULL
);
CREATE INDEX release_probes_updated ON release_probes(updated_at);`)
	// Durable cross-play, cross-viewer container keyframe index cache keyed by
	// verified release content identity (nzb:<sha256>, bt:<infoHash>, kind:...).
	store.Register("playback_release_index", 1, `CREATE TABLE release_indexes (
	content_key TEXT PRIMARY KEY,
	size INTEGER NOT NULL,
	source TEXT NOT NULL,
	points_blob BLOB NOT NULL,
	updated_at BIGINT NOT NULL
);
CREATE INDEX release_indexes_updated ON release_indexes(updated_at);`)
}

const (
	maxReleaseProbeCache   = 8192
	versionProbeCooldown   = 5 * time.Minute
	versionProbePerTimeout = 10 * time.Second
)

type versionProbeResult uint8

const (
	versionProbePending versionProbeResult = iota
	versionProbeUnavailable
	versionProbeFailed
	versionProbeProbed
)

type versionProbeAttempt struct {
	result versionProbeResult
	cached bool
	at     time.Time
}

func (a versionProbeAttempt) canRetry(cached bool) bool {
	return a.result != versionProbeProbed && cached && !a.cached
}

type versionProbeCandidate struct {
	title  core.RatingKey
	source viewerProbeSelection
}

func versionHeaderCandidate(v core.ReleaseVariant, title *core.Title) (rel core.Release, cached bool, ok bool) {
	rel = probeReleaseForTitle(v.Release, title)
	ok = rel.ID != "" && !strings.HasPrefix(rel.ID, core.VersionSelectorPrefix)
	cached = v.Availability == core.VersionCached || v.Availability == core.VersionInstant || len(rel.DebridCached) > 0
	return rel, cached, ok
}

func (m *Manager) versionHeaderKnown(ctx context.Context, viewer int64, key core.RatingKey, rel core.Release) bool {
	if _, ok := m.cachedReleaseProbe(ctx, rel); ok {
		return true
	}
	_, ok := m.cachedSelectedVariantInfo(ctx, viewer, key, rel)
	return ok
}

func releaseProbeContentKeys(rel core.Release, rawPayload []byte, contentIDOf func(string) string) []string {
	rel.InfoHash = rel.TorrentInfoHash()
	if rel.Info.FullSeason && !rel.HasFileOrEpisodeScope() {
		return nil
	}
	var out []string
	add := func(k string) {
		if k == "" {
			return
		}
		for _, existing := range out {
			if existing == k {
				return
			}
		}
		out = append(out, k)
	}
	add(payloadReleaseProbeKey(rel, rawPayload))
	if vk := releaseProbeVaultKey(rel); vk != "" {
		add(rel.ScopedContentID(string(vk)))
	}
	if contentIDOf != nil && rel.ID != "" && !hasReleaseProbeBinding(rel) && !rel.HasExplicitFileTarget() {
		if cid := contentIDOf(rel.ID); cid != "" {
			// resolver.ContentIDForRelease already returns a scoped key for
			// episode-targeted packs (hex TargetReleaseID); only scope raw
			// unscoped nzb:/upload: keys so episode keys are never double-hashed.
			if strings.HasPrefix(cid, nzb.ContentIDPrefix) || strings.HasPrefix(cid, core.UploadContentIDPrefix) || strings.HasPrefix(cid, "bt:") {
				add(rel.ScopedContentID(cid))
			} else {
				add(cid)
			}
		}
	}
	for _, k := range rel.ProbeContentKeys() {
		add(k)
	}
	return out
}

func payloadReleaseProbeKey(rel core.Release, payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if !bytes.HasPrefix(payload, []byte(debridPayloadPrefix)) {
		if id := nzb.ContentID(payload); id != "" {
			return rel.ScopedContentID(id)
		}
	}
	if !hasReleaseProbeBinding(rel) {
		return rel.ScopedContentID("payload:" + nzbHash(payload))
	}
	return ""
}

// A resolver link or release alias is a hint indexed by release ID alone.
func hasReleaseProbeBinding(rel core.Release) bool {
	return rel.TorrentInfoHash() != "" || rel.ContentID != "" || vault.KeyOf(rel) != ""
}

func releaseProbeVaultKey(rel core.Release) vault.Key {
	key := vault.KeyOf(rel)
	if hash := rel.TorrentInfoHash(); hash != "" && key != vault.TorrentKey(hash) {
		return ""
	}
	return key
}

func vaultTrackTarget(rel core.Release, rawPayload []byte, contentIDOf func(string) string) (vault.Key, int, int) {
	if rel.HasExplicitFileTarget() || (rel.Info.FullSeason && !rel.HasFileOrEpisodeScope()) {
		return "", 0, 0
	}
	var vk vault.Key
	switch {
	case releaseProbeVaultKey(rel) != "":
		vk = releaseProbeVaultKey(rel)
	case strings.HasPrefix(rel.ContentID, nzb.ContentIDPrefix):
		vk = vault.Key(rel.ContentID)
	case len(rawPayload) > 0 && !bytes.HasPrefix(rawPayload, []byte(debridPayloadPrefix)):
		if cid := nzb.ContentID(rawPayload); cid != "" {
			vk = vault.Key(cid)
		}
	case rel.TorrentInfoHash() != "":
		vk = vault.TorrentKey(rel.TorrentInfoHash())
	case contentIDOf != nil && rel.ID != "" && !hasReleaseProbeBinding(rel):
		if cid := contentIDOf(rel.ID); strings.HasPrefix(cid, nzb.ContentIDPrefix) {
			vk = vault.Key(cid)
		}
	}
	if vk == "" {
		return "", 0, 0
	}
	if season, episode, ok := rel.EpisodeScope(); ok {
		return vk, season, episode
	}
	return vk, 0, 0
}

func (m *Manager) registerReleaseProbeCache() {
	releaseProbePublication.Lock()
	defer releaseProbePublication.Unlock()
	releaseProbePublication.managers[weak.Make(m)] = struct{}{}
}

// mergeKnownTrailerFacts preserves deferred trailer facts (chapters and
// per-track bitrates) already stored for the same content key so an async
// pre-trailer resume save cannot clobber a completed trailer fill.
func mergeKnownTrailerFacts(dst *core.MediaInfo, prev core.MediaInfo) {
	if prev.Size != dst.Size || prev.Duration != dst.Duration {
		return
	}
	if prev.ChaptersProbed && !dst.ChaptersProbed {
		dst.Chapters = append([]core.Chapter(nil), prev.Chapters...)
		dst.ChaptersProbed = true
	}
	for i := range dst.Streams {
		if dst.Streams[i].BitrateKbps == 0 && i < len(prev.Streams) &&
			prev.Streams[i].Index == dst.Streams[i].Index &&
			prev.Streams[i].Type == dst.Streams[i].Type &&
			prev.Streams[i].Codec == dst.Streams[i].Codec &&
			prev.Streams[i].BitrateKbps > 0 {
			dst.Streams[i].BitrateKbps = prev.Streams[i].BitrateKbps
		}
	}
}

// noteReleaseProbeMemory updates the in-memory content-ID probe cache without
// performing any disk or database I/O (safe on the play path).
func (m *Manager) noteReleaseProbeMemory(rel core.Release, rawPayload []byte, info core.MediaInfo) (core.MediaInfo, []string, bool) {
	rel = releaseProbePayloadScope(rel, rawPayload)
	facts, ok := persistedProbeFacts(info)
	if !ok {
		return core.MediaInfo{}, nil, false
	}
	if m.deps.OnChaptersProbed != nil && facts.Video() != nil && (facts.ChaptersProbed || len(facts.Chapters) > 0) {
		m.deps.OnChaptersProbed(rel, len(facts.Chapters) > 0)
	}
	keys := releaseProbeContentKeys(rel, rawPayload, m.deps.ContentIDOf)
	if len(keys) == 0 {
		return core.MediaInfo{}, nil, false
	}
	facts = m.mergeAndCacheReleaseProbe(keys, verifiedReleaseProbeKeys(rel, keys, len(rawPayload) > 0), facts, rel.ScopedContentID(rel.ID))
	return facts, keys, true
}

// noteSelectionProbe makes newly observed tracks visible to the picker even
// when playback moves on to another release.
func (m *Manager) noteSelectionProbe(key core.RatingKey, res *core.Resolution, info core.MediaInfo) {
	if _, _, ok := m.noteReleaseProbeMemory(res.Release, res.NZB, info); ok && m.deps.OnVersionProbed != nil {
		m.deps.OnVersionProbed(key, res.Release)
	}
}

// persistReleaseProbe writes sanitized probe facts durably to release_probes
// and, when vaulted, to vault.TrackStore.
func (m *Manager) persistReleaseProbe(ctx context.Context, rel core.Release, rawPayload []byte, info core.MediaInfo) {
	m.saveReleaseProbe(ctx, rel, rawPayload, info, false)
}

func (m *Manager) saveReleaseProbe(ctx context.Context, rel core.Release, rawPayload []byte, info core.MediaInfo, deferred bool) {
	rel = releaseProbePayloadScope(rel, rawPayload)
	facts, ok := persistedProbeFacts(info)
	keys := releaseProbeContentKeys(rel, rawPayload, m.deps.ContentIDOf)
	if !ok || len(keys) == 0 {
		return
	}
	verified := verifiedReleaseProbeKeys(rel, keys, len(rawPayload) > 0)
	alias := rel.ScopedContentID(rel.ID)
	ts, _ := m.deps.Vault.(vault.TrackStore)
	vk, season, episode := vaultTrackTarget(rel, rawPayload, m.deps.ContentIDOf)
	write := func(wctx context.Context) error {
		merged, err := m.writeReleaseProbeFacts(wctx, keys, verified, core.CloneMediaInfo(facts), alias)
		if err != nil || ts == nil || vk == "" {
			return err
		}
		return ts.SetTracks(wctx, vk, season, episode, merged)
	}
	if len(info.Keyframes) > 0 && facts.Size > 0 {
		m.saveReleaseIndex(ctx, false, 0, rel, rawPayload, facts.Size, indexPointsOf(info.Keyframes), info.KeyframesSource, deferred)
	}
	if deferred && m.playbackWrites != nil {
		m.mergeAndCacheReleaseProbe(keys, verified, core.CloneMediaInfo(facts), alias)
		m.playbackWrites.Enqueue("probe/"+keys[0]+"/"+alias, write)
		return
	}
	_ = write(context.WithoutCancel(ctx))
}

// RecordReleaseProbe caches probed container facts in memory and durably by
// content identity (and into the NZB vault's TrackStore when vaulted).
func (m *Manager) RecordReleaseProbe(ctx context.Context, rel core.Release, rawPayload []byte, info core.MediaInfo) {
	m.persistReleaseProbe(ctx, rel, rawPayload, info)
	if m.deps.OnVersionProbed != nil {
		m.deps.OnVersionProbed(0, rel)
	}
}

// releaseProbePublication serializes durable merges and cache registration.
// Peers are weakly held, so a closed manager or test store can be collected.
var releaseProbePublication = struct {
	sync.Mutex
	managers   map[weak.Pointer[Manager]]struct{}
	generation atomic.Uint64
}{managers: make(map[weak.Pointer[Manager]]struct{})}

func (m *Manager) bindReleaseProbeAliasLocked(id, key string) {
	if id == "" {
		return
	}
	if m.releaseProbeKeys == nil {
		m.releaseProbeKeys = lru.New(lru.Options[string, string]{MaxEntries: maxReleaseProbeCache})
	}
	m.releaseProbeKeys.Add(id, key)
}

func (m *Manager) recentReleaseProbeLocked(key string) (core.MediaInfo, bool) {
	if m.releaseProbes == nil {
		return core.MediaInfo{}, false
	}
	return m.releaseProbes.Peek(key)
}

func (m *Manager) cacheReleaseProbeLocked(key string, facts core.MediaInfo) {
	if m.releaseProbes == nil {
		m.releaseProbes = lru.New(lru.Options[string, core.MediaInfo]{MaxEntries: maxReleaseProbeCache})
	}
	m.releaseProbes.Add(key, core.CloneMediaInfo(facts))
}

func verifiedReleaseProbeKeys(rel core.Release, keys []string, opened bool) []string {
	if !hasReleaseProbeBinding(rel) {
		if opened {
			// releaseProbeContentKeys puts the opened payload key first.
			return keys[:1]
		}
		return nil
	}
	upload := rel.UploadContentID()
	if !slices.Contains(keys, upload) {
		return keys
	}
	var verified []string
	for _, key := range keys {
		if key != upload {
			verified = append(verified, key)
		}
	}
	return verified
}

func (m *Manager) mergeAndCacheReleaseProbe(keys, verified []string, facts core.MediaInfo, aliasID string) core.MediaInfo {
	m.releaseProbeMu.Lock()
	defer m.releaseProbeMu.Unlock()
	for _, key := range verified {
		if prev, ok := m.recentReleaseProbeLocked(key); ok {
			mergeKnownTrailerFacts(&facts, prev)
		}
	}
	for _, key := range keys {
		m.cacheReleaseProbeLocked(key, facts)
	}
	m.bindReleaseProbeAliasLocked(aliasID, keys[0])
	return facts
}

func (m *Manager) writeReleaseProbeFacts(ctx context.Context, keys, verified []string, facts core.MediaInfo, aliasID string) (core.MediaInfo, error) {
	if m.deps.DB == nil {
		return m.mergeAndCacheReleaseProbe(keys, verified, facts, aliasID), nil
	}
	releaseProbePublication.Lock()
	defer releaseProbePublication.Unlock()

	// Merge durable enrichment for the verified keys before saving the new facts.
	if len(verified) > 0 {
		previous, err := m.loadReleaseProbeKeys(ctx, verified)
		if err != nil {
			return m.mergeAndCacheReleaseProbe(keys, verified, facts, aliasID), err
		}
		for _, key := range verified {
			if prev := previous[key]; len(prev.Streams) > 0 {
				mergeKnownTrailerFacts(&facts, prev)
			}
		}
	}
	facts = m.mergeAndCacheReleaseProbe(keys, verified, facts, aliasID)
	b, err := json.Marshal(probeFactsRecord{FactsVersion: core.ProbeFactsVersion, Info: facts})
	if err != nil || len(b) > maxPersistedProbeBytes {
		return facts, nil
	}
	now := m.now().UnixMilli()
	for _, key := range keys {
		if _, err := m.deps.DB.ExecContext(ctx, `INSERT INTO release_probes(content_key, info_json, updated_at) VALUES(?, ?, ?)
ON CONFLICT(content_key) DO UPDATE SET info_json=excluded.info_json, updated_at=excluded.updated_at`, key, string(b), now); err != nil {
			return facts, err
		}
		releaseProbePublication.generation.Add(1)
		for ref := range releaseProbePublication.managers {
			peer := ref.Value()
			if peer == nil {
				delete(releaseProbePublication.managers, ref)
			} else if peer != m && peer.deps.DB == m.deps.DB {
				peer.releaseProbeMu.Lock()
				peer.cacheReleaseProbeLocked(key, facts)
				if key == keys[0] {
					peer.bindReleaseProbeAliasLocked(aliasID, key)
				}
				peer.releaseProbeMu.Unlock()
			}
		}
	}
	return facts, nil
}

func decodeReleaseProbeFacts(raw string) (core.MediaInfo, bool) {
	if len(raw) <= maxPersistedProbeBytes {
		if info, ok := decodePersistedProbe(raw); ok {
			return persistedProbeFacts(info)
		}
	}
	return core.MediaInfo{}, false
}

// CachedProbeByKeys returns facts for the first matching durable key in keys.
func (m *Manager) CachedProbeByKeys(keys []string) (core.MediaInfo, bool) {
	if m == nil {
		return core.MediaInfo{}, false
	}
	return m.cachedProbeByKeys(context.Background(), keys)
}

// CachedProbesByKeys reads durable probe facts for an entire card page.
func (m *Manager) CachedProbesByKeys(ctx context.Context, keys []string) map[string]core.MediaInfo {
	out := make(map[string]core.MediaInfo)
	var missing []string
	seen := make(map[string]bool)
	generation := releaseProbePublication.generation.Load()
	page := requestReleaseProbePage(ctx)
	m.releaseProbeMu.RLock()
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		if info, ok := m.recentReleaseProbeLocked(key); ok {
			out[key] = core.CloneMediaInfo(info)
		} else if info, ok := preloadedProbe(ctx, page, key, generation); ok {
			if len(info.Streams) != 0 {
				out[key] = core.CloneMediaInfo(info)
			}
		} else {
			missing = append(missing, key)
		}
	}
	m.releaseProbeMu.RUnlock()
	if len(missing) != 0 && m.deps.DB != nil {
		probes, _ := m.readReleaseProbeKeys(ctx, missing, generation)
		page.add(probes, generation)
		for key, info := range probes {
			if len(info.Streams) != 0 {
				out[key] = info
			}
		}
	}
	return out
}

func (m *Manager) cachedProbeByKeys(ctx context.Context, keys []string) (core.MediaInfo, bool) {
	generation := releaseProbePublication.generation.Load()
	page := requestReleaseProbePage(ctx)
	m.releaseProbeMu.RLock()
	var fallback core.MediaInfo
	var missing []string
	for _, key := range keys {
		if key == "" {
			continue
		}
		if info, ok := m.recentReleaseProbeLocked(key); ok {
			fallback = info
			break
		}
		if info, ok := preloadedProbe(ctx, page, key, generation); ok {
			if len(info.Streams) != 0 {
				fallback = info
				break
			}
			continue
		}
		missing = append(missing, key)
	}
	m.releaseProbeMu.RUnlock()

	if len(missing) != 0 && m.deps.DB != nil {
		probes, err := m.readReleaseProbeKeys(ctx, missing, generation)
		page.add(probes, generation)
		if err == nil {
			for _, key := range missing {
				if info := probes[key]; len(info.Streams) != 0 {
					return info, true
				}
			}
		}
	}
	if len(fallback.Streams) != 0 {
		return core.CloneMediaInfo(fallback), true
	}
	return core.MediaInfo{}, false
}

// RecordProbeByKeys caches probed container facts under each non-empty key.
func (m *Manager) RecordProbeByKeys(ctx context.Context, keys []string, info core.MediaInfo) {
	if m == nil || len(keys) == 0 {
		return
	}
	facts, ok := persistedProbeFacts(info)
	if !ok {
		return
	}
	var unique []string
	for _, key := range keys {
		if key != "" && !slices.Contains(unique, key) {
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return
	}
	if core.LocalResponse(ctx) {
		m.mergeAndCacheReleaseProbe(unique, unique, facts, "")
		return
	}
	m.writeReleaseProbeFacts(ctx, unique, unique, facts, "")
}

func itemProbeContentKey(key core.RatingKey) string {
	if key == 0 {
		return ""
	}
	return "item:" + key.String()
}

// noteItemProbeMemory caches probed container facts for a plugin item in
// memory without disk or database I/O.
func (m *Manager) noteItemProbeMemory(key core.RatingKey, info core.MediaInfo) (core.MediaInfo, string, bool) {
	if m == nil || !key.IsPluginKey() {
		return core.MediaInfo{}, "", false
	}
	facts, ok := persistedProbeFacts(info)
	if !ok {
		return core.MediaInfo{}, "", false
	}
	ck := itemProbeContentKey(key)
	return m.mergeAndCacheReleaseProbe([]string{ck}, nil, facts, ""), ck, true
}

// persistItemProbe durably stores probed container facts (including streams
// and chapters) for a plugin item in release_probes so detail pages can list
// probed chapters even across restarts without re-probing or calling /resolve.
func (m *Manager) persistItemProbe(ctx context.Context, key core.RatingKey, info core.MediaInfo) {
	if m != nil && key.IsPluginKey() {
		if facts, ok := persistedProbeFacts(info); ok {
			m.writeReleaseProbeFacts(ctx, []string{itemProbeContentKey(key)}, nil, facts, "")
		}
	}
}

// CachedItemProbe returns probed MediaInfo (including Chapters and Streams)
// for a plugin item from live sessions, the preloaded in-memory release_probes
// cache, or release_probes on disk without any network or plugin /resolve I/O.
func (m *Manager) CachedItemProbe(key core.RatingKey) (core.MediaInfo, bool) {
	if m == nil || !key.IsPluginKey() {
		return core.MediaInfo{}, false
	}
	liveInfo, liveFound := m.liveItemProbe(key)
	if liveFound && len(liveInfo.Chapters) > 0 {
		return core.CloneMediaInfo(liveInfo), true
	}

	if info, ok := m.CachedProbeByKeys([]string{itemProbeContentKey(key)}); ok &&
		(!liveFound || len(info.Chapters) > len(liveInfo.Chapters)) {
		return info, true
	}
	if liveFound {
		return core.CloneMediaInfo(liveInfo), true
	}
	return core.MediaInfo{}, false
}

// CachedItemProbes reads durable facts for a set of plugin containers.
func (m *Manager) CachedItemProbes(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]core.MediaInfo {
	out := make(map[core.RatingKey]core.MediaInfo)
	if m == nil {
		return out
	}
	var pending []core.RatingKey
	var contentKeys []string
	for _, key := range keys {
		if info, ok := m.liveItemProbe(key); ok {
			out[key] = info
			if len(info.Chapters) > 0 {
				continue
			}
		}
		pending = append(pending, key)
		contentKeys = append(contentKeys, itemProbeContentKey(key))
	}
	durable := m.CachedProbesByKeys(ctx, contentKeys)
	for i, key := range pending {
		if info, ok := durable[contentKeys[i]]; ok && len(info.Chapters) > len(out[key].Chapters) {
			out[key] = info
		}
	}
	return out
}

func (m *Manager) liveItemProbe(key core.RatingKey) (core.MediaInfo, bool) {
	var liveInfo core.MediaInfo
	var liveFound bool
	var liveAt time.Time
	m.mu.Lock()
	var matching []*session
	for _, s := range m.sessions {
		if s != nil && !s.closed && s.ident.key == key {
			matching = append(matching, s)
		}
	}
	m.mu.Unlock()
	for _, s := range matching {
		s.mu.Lock()
		g, closed, started := s.cur, s.closed, s.startedAt
		s.mu.Unlock()
		if g == nil || closed {
			continue
		}
		if facts, ok := persistedProbeFacts(g.infoSnapshot()); ok {
			if !liveFound || len(facts.Chapters) > len(liveInfo.Chapters) || (len(facts.Chapters) == len(liveInfo.Chapters) && started.After(liveAt)) {
				liveInfo = facts
				liveFound = true
				liveAt = started
			}
		}
	}
	return core.CloneMediaInfo(liveInfo), liveFound
}

// CachedReleaseProbe returns known facts from the local release and vault caches.
func (m *Manager) CachedReleaseProbe(rel core.Release) (core.MediaInfo, bool) {
	return m.cachedReleaseProbe(context.Background(), rel)
}

type preloadedReleaseProbesKey struct{}
type preloadedVaultTracksKey struct{}

// WithReleaseProbePage batches durable probe facts for a menu or candidate pool.
func (m *Manager) WithReleaseProbePage(ctx context.Context, pool []core.Release) context.Context {
	ctx = m.withPreloadedReleaseProbes(ctx, pool)
	ts, ok := m.deps.Vault.(vault.BatchTrackStore)
	if !ok {
		return ctx
	}
	// Targets an enclosing page already read are not read again.
	outer, _ := ctx.Value(preloadedVaultTracksKey{}).(map[vault.TrackTarget]core.MediaInfo)
	var targets []vault.TrackTarget
	seen := make(map[vault.TrackTarget]bool)
	for _, rel := range pool {
		key, season, episode := vaultTrackTarget(rel, nil, m.deps.ContentIDOf)
		target := vault.TrackTarget{Key: key, Season: season, Episode: episode}
		if _, read := outer[target]; key != "" && !read && !seen[target] {
			seen[target] = true
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return ctx
	}
	facts, err := ts.TracksMany(ctx, targets)
	if err != nil {
		return ctx
	}
	for _, target := range targets {
		if _, ok := facts[target]; !ok {
			facts[target] = core.MediaInfo{}
		}
	}
	for target, info := range outer {
		if _, ok := facts[target]; !ok {
			facts[target] = info
		}
	}
	return context.WithValue(ctx, preloadedVaultTracksKey{}, facts)
}

// CachedReleaseProbeIn reads release facts using any probe page carried by ctx.
func (m *Manager) CachedReleaseProbeIn(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	return m.cachedReleaseProbe(ctx, rel)
}

type preloadedReleaseProbes struct {
	generation uint64
	facts      map[string]core.MediaInfo
}

// withPreloadedReleaseProbes batches cold durable probe reads for a candidate pool.
func (m *Manager) withPreloadedReleaseProbes(ctx context.Context, pool []core.Release) context.Context {
	if m.deps.DB == nil {
		return ctx
	}
	var keys []string
	seen := make(map[string]bool)
	for _, rel := range pool {
		for _, key := range m.orderedReleaseProbeKeys(rel) {
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	generation := releaseProbePublication.generation.Load()
	page := requestReleaseProbePage(ctx)
	outer, _ := ctx.Value(preloadedReleaseProbesKey{}).(preloadedReleaseProbes)
	if outer.generation != generation {
		outer = preloadedReleaseProbes{}
	}
	// Keys this request already read, on an enclosing page of cards or an
	// earlier ranking pass, are not read again.
	read := make(map[string]core.MediaInfo)
	m.releaseProbeMu.RLock()
	keys = slices.DeleteFunc(keys, func(key string) bool {
		if _, resident := m.recentReleaseProbeLocked(key); resident {
			return true
		}
		if _, ok := outer.facts[key]; ok {
			return true
		}
		if info, ok := page.lookup(key, generation); ok {
			read[key] = info
			return true
		}
		return false
	})
	m.releaseProbeMu.RUnlock()
	if len(keys) == 0 && len(read) == 0 {
		return ctx
	}
	if len(keys) != 0 {
		probes, err := m.readReleaseProbeKeys(ctx, keys, generation)
		if err != nil {
			return ctx
		}
		page.add(probes, generation)
		maps.Copy(read, probes)
	}
	facts := make(map[string]core.MediaInfo, len(outer.facts)+len(read))
	maps.Copy(facts, outer.facts)
	maps.Copy(facts, read)
	return context.WithValue(ctx, preloadedReleaseProbesKey{}, preloadedReleaseProbes{generation: generation, facts: facts})
}

// readReleaseProbeKeys fills the hot cache with the facts a request needs.
func (m *Manager) readReleaseProbeKeys(ctx context.Context, keys []string, generation uint64) (map[string]core.MediaInfo, error) {
	probes, err := m.loadReleaseProbeKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	m.releaseProbeMu.Lock()
	defer m.releaseProbeMu.Unlock()
	if generation == releaseProbePublication.generation.Load() {
		for _, key := range keys {
			facts := probes[key]
			if _, resident := m.recentReleaseProbeLocked(key); !resident && len(facts.Streams) != 0 {
				m.cacheReleaseProbeLocked(key, facts)
			}
		}
	}
	return probes, nil
}

func (m *Manager) loadReleaseProbeKeys(ctx context.Context, keys []string) (map[string]core.MediaInfo, error) {
	probes := make(map[string]core.MediaInfo, len(keys))
	for _, key := range keys {
		probes[key] = core.MediaInfo{}
	}
	if len(keys) == 0 {
		return probes, nil
	}
	encoded, _ := json.Marshal(keys)
	keyRows := "SELECT value FROM json_each(?)"
	if store.DialectOf(m.deps.DB) == store.Postgres {
		keyRows = "SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb))"
	}
	rows, err := m.deps.DB.QueryContext(ctx, `SELECT content_key, info_json FROM release_probes WHERE content_key IN (`+keyRows+`)`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if facts, ok := decodeReleaseProbeFacts(raw); ok {
			probes[key] = facts
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return probes, nil
}

func (m *Manager) orderedReleaseProbeKeys(rel core.Release) []string {
	keys := releaseProbeContentKeys(rel, nil, m.deps.ContentIDOf)
	if rel.ID == "" || len(keys) == 0 {
		return keys
	}
	aliasID := rel.ScopedContentID(rel.ID)
	m.releaseProbeMu.RLock()
	if m.releaseProbeKeys == nil {
		m.releaseProbeMu.RUnlock()
		return keys
	}
	alias, _ := m.releaseProbeKeys.Peek(aliasID)
	m.releaseProbeMu.RUnlock()
	if alias == "" {
		return keys
	}
	if hasReleaseProbeBinding(rel) {
		// An explicit new binding must also retire the old hint for later
		// offers that carry only the release ID.
		if !slices.Contains(keys, alias) {
			m.releaseProbeMu.Lock()
			if current, _ := m.releaseProbeKeys.Peek(aliasID); current == alias {
				m.releaseProbeKeys.Remove(aliasID)
			}
			m.releaseProbeMu.Unlock()
		}
	} else if len(keys) == 1 && keys[0] == rel.ScopedContentID("rel:"+rel.ID) && keys[0] != alias {
		keys = append([]string{alias}, keys...)
	}
	return keys
}

func (m *Manager) cachedReleaseProbe(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	if m == nil {
		return core.MediaInfo{}, false
	}
	keys := m.orderedReleaseProbeKeys(rel)
	if info, ok := m.cachedProbeByKeys(ctx, keys); ok {
		return info, true
	}
	if ts, ok := m.deps.Vault.(vault.TrackStore); ok {
		if vk, season, episode := vaultTrackTarget(rel, nil, m.deps.ContentIDOf); vk != "" {
			batch, _ := ctx.Value(preloadedVaultTracksKey{}).(map[vault.TrackTarget]core.MediaInfo)
			if info, covered := batch[vault.TrackTarget{Key: vk, Season: season, Episode: episode}]; covered {
				return core.CloneMediaInfo(info), len(info.Streams) != 0
			}
			if info, hit, err := ts.Tracks(ctx, vk, season, episode); err == nil && hit {
				return core.CloneMediaInfo(info), true
			}
		}
	}
	return core.MediaInfo{}, false
}

// cachedReleaseProbeForPayload returns durable container facts for an opened
// release+payload using only content-verified keys (NZB message-ID hashes,
// vault keys, and torrent info-hashes, scoped to the selected file/episode).
func (m *Manager) cachedReleaseProbeForPayload(ctx context.Context, rel core.Release, rawPayload []byte, size int64, protocol core.Protocol) (core.MediaInfo, bool) {
	if m == nil {
		return core.MediaInfo{}, false
	}
	keys := strongReleaseContentKeys(rel, rawPayload, m.deps.ContentIDOf)
	if info, ok := m.cachedProbeByKeys(ctx, keys); ok {
		if facts, valid := validCachedPlaybackProbe(info, size, protocol); valid {
			return facts, true
		}
		// An earlier key can describe a former file in a torrent. Keep
		// looking for a correctly scoped row before opening ffprobe.
		for _, key := range keys {
			if info, found := m.cachedProbeByKeys(ctx, []string{key}); found {
				if facts, valid := validCachedPlaybackProbe(info, size, protocol); valid {
					return facts, true
				}
			}
		}
	}
	if ts, ok := m.deps.Vault.(vault.TrackStore); ok {
		if vk, season, episode := vaultTrackTarget(rel, rawPayload, m.deps.ContentIDOf); vk != "" {
			if info, hit, err := ts.Tracks(ctx, vk, season, episode); err == nil && hit {
				return validCachedPlaybackProbe(info, size, protocol)
			}
		}
	}
	return core.MediaInfo{}, false
}

func releaseProbePayloadScope(rel core.Release, rawPayload []byte) core.Release {
	if p, err := debrid.DecodePayload(rawPayload); err == nil && !p.IsDirect() {
		if rel.TorrentInfoHash() == "" && p.InfoHash != "" {
			rel.InfoHash = p.InfoHash
		}
		if !rel.HasFileOrEpisodeScope() && p.Target != nil && (core.Release{Target: p.Target}).HasFileOrEpisodeScope() {
			rel.Target = p.Target
		}
	}
	return rel
}

// strongReleaseContentKeys returns content-verified probe/index keys (exact
// NZB message-ID hashes, vault keys, and torrent info-hashes, scoped to the
// selected file/episode). Heuristic pre-fetch keys, bare release IDs, and
// opaque non-NZB payload hashes are excluded so live playback never trusts a
// payload-changed or heuristic cache entry.
func strongReleaseContentKeys(rel core.Release, rawPayload []byte, contentIDOf func(string) string) []string {
	rel = releaseProbePayloadScope(rel, rawPayload)
	rel.InfoHash = rel.TorrentInfoHash()
	if rel.Info.FullSeason && !rel.HasFileOrEpisodeScope() {
		return nil
	}
	if len(rawPayload) > 0 && !bytes.HasPrefix(rawPayload, []byte(debridPayloadPrefix)) {
		if id := nzb.ContentID(rawPayload); id != "" {
			if scoped := rel.ScopedContentID(id); scoped != "" {
				return []string{scoped}
			}
			return nil
		}
	}
	var out []string
	add := func(k string) {
		if k == "" || slices.Contains(out, k) {
			return
		}
		out = append(out, k)
	}
	if vk := releaseProbeVaultKey(rel); vk != "" {
		add(rel.ScopedContentID(string(vk)))
	}
	if rel.ContentID != "" && !strings.HasPrefix(rel.ContentID, core.UploadContentIDPrefix) {
		add(rel.ScopedContentID(rel.ContentID))
	}
	if rel.InfoHash != "" {
		add(rel.ScopedContentID("bt:" + rel.InfoHash))
	}
	if contentIDOf != nil && rel.ID != "" && !hasReleaseProbeBinding(rel) && !rel.HasExplicitFileTarget() {
		if cid := contentIDOf(rel.ID); cid != "" && !strings.HasPrefix(cid, core.UploadContentIDPrefix) {
			if strings.HasPrefix(cid, nzb.ContentIDPrefix) || strings.HasPrefix(cid, "bt:") {
				add(rel.ScopedContentID(cid))
			} else if !strings.HasPrefix(cid, "rel:") && !strings.HasPrefix(cid, "payload:") {
				add(cid)
			}
		}
	}
	return out
}

func validCachedPlaybackProbe(info core.MediaInfo, size int64, protocol core.Protocol) (core.MediaInfo, bool) {
	if size <= 0 || info.Size != size {
		return core.MediaInfo{}, false
	}
	facts, ok := persistedProbeFacts(info)
	if !ok || facts.Size != size {
		return core.MediaInfo{}, false
	}
	if protocol == "vela" && facts.Duration <= 0 {
		return core.MediaInfo{}, false
	}
	return facts, true
}

func kindProbeKey(key core.RatingKey, rel core.Release) string {
	if rel.ID == "" {
		return ""
	}
	scoped := rel.ScopedContentID(rel.ID)
	if key != 0 {
		return "kind:" + key.String() + ":" + scoped
	}
	return "kind:" + scoped
}

func (m *Manager) kindProbeKeys(key core.RatingKey, rel core.Release) []string {
	var keys []string
	if kk := kindProbeKey(key, rel); kk != "" {
		keys = append(keys, kk)
	}
	for _, k := range strongReleaseContentKeys(rel, nil, m.deps.ContentIDOf) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func (m *Manager) cachedKindProbe(ctx context.Context, s *session, rel core.Release, size int64) *probeCache {
	if m == nil || size <= 0 {
		return nil
	}
	keys := m.kindProbeKeys(s.ident.key, rel)
	if len(keys) == 0 {
		return nil
	}
	info, ok := m.cachedProbeByKeys(ctx, keys)
	if !ok && hasReleaseProbeBinding(rel) {
		if ts, okTS := m.deps.Vault.(vault.TrackStore); okTS {
			if vk, season, episode := vaultTrackTarget(rel, nil, m.deps.ContentIDOf); vk != "" {
				if vinfo, hit, err := ts.Tracks(ctx, vk, season, episode); err == nil && hit {
					info, ok = core.CloneMediaInfo(vinfo), true
				}
			}
		}
	}
	if !ok {
		return nil
	}
	facts, valid := validCachedPlaybackProbe(info, size, s.caps.Protocol)
	if !valid {
		return nil
	}
	return &probeCache{
		releaseID:    rel.ID,
		info:         facts,
		needsAugment: true,
		fileScope:    encodeFileScope(rel.SelectedFileScope()),
	}
}

func (m *Manager) recordKindProbe(ctx context.Context, key core.RatingKey, rel core.Release, size int64, info core.MediaInfo) {
	if m == nil || size <= 0 || info.Size != size {
		return
	}
	facts, ok := persistedProbeFacts(info)
	if !ok || facts.Size != size {
		return
	}
	keys := m.kindProbeKeys(key, rel)
	if len(keys) == 0 {
		return
	}
	write := func(wctx context.Context) error {
		_, err := m.writeReleaseProbeFacts(wctx, keys, keys, core.CloneMediaInfo(facts), "")
		return err
	}
	if len(info.Keyframes) > 0 {
		m.saveReleaseIndexKeys(ctx, keys, size, indexPointsOf(info.Keyframes), info.KeyframesSource, true)
	}
	if m.playbackWrites != nil {
		m.mergeAndCacheReleaseProbe(keys, keys, core.CloneMediaInfo(facts), "")
		m.playbackWrites.Enqueue("kind-probe/"+keys[0], write)
		return
	}
	_ = write(context.WithoutCancel(ctx))
}

const (
	maxReleaseIndexCache   = 256
	maxReleaseIndexRows    = 1024
	maxPersistedIndexBytes = 4 << 20
)

type cachedReleaseIndex struct {
	size   int64
	source core.KeyframeIndexSource
	points []IndexPoint
}

type managerReleaseIndexes struct {
	mu    sync.RWMutex
	cache *lru.Cache[string, cachedReleaseIndex]
}

var releaseIndexRegistry = struct {
	mu       sync.Mutex
	managers map[weak.Pointer[Manager]]*managerReleaseIndexes
	writes   atomic.Uint64
}{managers: make(map[weak.Pointer[Manager]]*managerReleaseIndexes)}

func (m *Manager) releaseIndexStore() *managerReleaseIndexes {
	ref := weak.Make(m)
	releaseIndexRegistry.mu.Lock()
	defer releaseIndexRegistry.mu.Unlock()
	if s := releaseIndexRegistry.managers[ref]; s != nil {
		return s
	}
	for k := range releaseIndexRegistry.managers {
		if k.Value() == nil {
			delete(releaseIndexRegistry.managers, k)
		}
	}
	s := &managerReleaseIndexes{
		cache: lru.New(lru.Options[string, cachedReleaseIndex]{MaxEntries: maxReleaseIndexCache}),
	}
	releaseIndexRegistry.managers[ref] = s
	return s
}

func cloneIndexPoints(pts []IndexPoint) []IndexPoint {
	if len(pts) == 0 {
		return nil
	}
	return append([]IndexPoint(nil), pts...)
}

func encodeReleaseIndex(points []IndexPoint, source core.KeyframeIndexSource) ([]IndexPoint, core.KeyframeIndexSource, []byte, bool) {
	if len(points) == 0 {
		return nil, "", nil, false
	}
	kf := keyframesOf(points)
	persistedSource := persistedIndexSource(kf, source)
	if len(kf) > maxResumeKeyframes {
		kf = kf[:maxResumeKeyframes]
		points = points[:maxResumeKeyframes]
	}
	blob, err := json.Marshal(kf)
	if err != nil || len(blob) == 0 || len(blob) > maxPersistedIndexBytes {
		return nil, "", nil, false
	}
	return cloneIndexPoints(points), persistedSource, blob, true
}

func decodeReleaseIndex(blob []byte, rawSource string) ([]IndexPoint, core.KeyframeIndexSource, bool) {
	if len(blob) == 0 || len(blob) > maxPersistedIndexBytes {
		return nil, "", false
	}
	var kf []core.KeyframePoint
	if err := json.Unmarshal(blob, &kf); err != nil || len(kf) == 0 {
		return nil, "", false
	}
	source := persistedIndexSource(kf, core.KeyframeIndexSource(rawSource))
	if len(kf) > maxResumeKeyframes {
		kf = kf[:maxResumeKeyframes]
	}
	return indexPointsOf(kf), source, true
}

func (m *Manager) releaseIndexContentKeys(isKind bool, itemKey core.RatingKey, rel core.Release, rawPayload []byte) []string {
	if isKind {
		return m.kindProbeKeys(itemKey, rel)
	}
	return strongReleaseContentKeys(rel, rawPayload, m.deps.ContentIDOf)
}

func (m *Manager) saveReleaseIndex(ctx context.Context, isKind bool, itemKey core.RatingKey, rel core.Release, rawPayload []byte, size int64, points []IndexPoint, source core.KeyframeIndexSource, deferred bool) {
	if m == nil || size <= 0 || len(points) == 0 {
		return
	}
	keys := m.releaseIndexContentKeys(isKind, itemKey, rel, rawPayload)
	if len(keys) == 0 {
		return
	}
	m.saveReleaseIndexKeys(ctx, keys, size, points, source, deferred)
}

func (m *Manager) saveReleaseIndexKeys(ctx context.Context, keys []string, size int64, points []IndexPoint, source core.KeyframeIndexSource, deferred bool) {
	if m == nil || size <= 0 || len(keys) == 0 || len(points) == 0 {
		return
	}
	var unique []string
	for _, key := range keys {
		if key != "" && !slices.Contains(unique, key) {
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return
	}
	cleanPts, persistedSrc, blob, ok := encodeReleaseIndex(points, source)
	if !ok {
		return
	}

	idxStore := m.releaseIndexStore()
	idxStore.mu.Lock()
	for _, key := range unique {
		idxStore.cache.Add(key, cachedReleaseIndex{
			size:   size,
			source: persistedSrc,
			points: cloneIndexPoints(cleanPts),
		})
	}
	idxStore.mu.Unlock()

	if m.deps.DB == nil {
		return
	}

	// Invalidate any stale in-memory entry on peer managers sharing this DB.
	releaseIndexRegistry.mu.Lock()
	for ref, peerStore := range releaseIndexRegistry.managers {
		peer := ref.Value()
		if peer == nil {
			delete(releaseIndexRegistry.managers, ref)
			continue
		}
		if peer != m && peer.deps.DB == m.deps.DB {
			peerStore.mu.Lock()
			for _, key := range unique {
				peerStore.cache.Remove(key)
			}
			peerStore.mu.Unlock()
		}
	}
	releaseIndexRegistry.mu.Unlock()

	now := m.now().UnixMilli()
	write := func(wctx context.Context) error {
		for _, key := range unique {
			if _, err := m.deps.DB.ExecContext(wctx, `INSERT INTO release_indexes(content_key, size, source, points_blob, updated_at) VALUES(?, ?, ?, ?, ?)
ON CONFLICT(content_key) DO UPDATE SET size=excluded.size, source=excluded.source, points_blob=excluded.points_blob, updated_at=excluded.updated_at`,
				key, size, string(persistedSrc), blob, now); err != nil {
				return err
			}
		}
		if releaseIndexRegistry.writes.Add(1)%64 == 0 {
			_, _ = m.deps.DB.ExecContext(wctx, `DELETE FROM release_indexes WHERE content_key NOT IN (
SELECT content_key FROM release_indexes ORDER BY updated_at DESC LIMIT ?
)`, maxReleaseIndexRows)
		}
		return nil
	}
	if deferred && m.playbackWrites != nil {
		m.playbackWrites.Enqueue("index/"+unique[0], write)
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := write(wctx); err != nil && !store.IsUnavailable(err) {
		m.log.Debug("save release keyframe index failed", "key", unique[0], "err", err)
	}
}

func (m *Manager) cachedReleaseIndexForPayload(ctx context.Context, isKind bool, itemKey core.RatingKey, rel core.Release, rawPayload []byte, size int64) ([]IndexPoint, core.KeyframeIndexSource, bool) {
	if m == nil || size <= 0 {
		return nil, "", false
	}
	keys := m.releaseIndexContentKeys(isKind, itemKey, rel, rawPayload)
	if len(keys) == 0 {
		return nil, "", false
	}
	return m.cachedReleaseIndexKeys(ctx, keys, size)
}

func (m *Manager) cachedReleaseIndexKeys(ctx context.Context, keys []string, size int64) ([]IndexPoint, core.KeyframeIndexSource, bool) {
	if m == nil || size <= 0 || len(keys) == 0 {
		return nil, "", false
	}
	var unique []string
	for _, key := range keys {
		if key != "" && !slices.Contains(unique, key) {
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return nil, "", false
	}

	idxStore := m.releaseIndexStore()
	idxStore.mu.RLock()
	for _, key := range unique {
		if entry, ok := idxStore.cache.Peek(key); ok && entry.size == size && len(entry.points) > 0 {
			pts := cloneIndexPoints(entry.points)
			src := entry.source
			idxStore.mu.RUnlock()
			return pts, src, true
		}
	}
	idxStore.mu.RUnlock()

	if m.deps.DB == nil {
		return nil, "", false
	}

	args := make([]any, 0, len(unique)+1)
	for _, key := range unique {
		args = append(args, key)
	}
	args = append(args, size)
	rows, err := m.deps.DB.QueryContext(ctx,
		`SELECT content_key, source, points_blob FROM release_indexes WHERE content_key IN (`+store.Placeholders(len(unique))+`) AND size = ?`,
		args...)
	if err != nil {
		return nil, "", false
	}
	found := make(map[string]cachedReleaseIndex, len(unique))
	for rows.Next() {
		var key, rawSource string
		var blob []byte
		if err := rows.Scan(&key, &rawSource, &blob); err != nil {
			continue
		}
		if pts, src, ok := decodeReleaseIndex(blob, rawSource); ok {
			found[key] = cachedReleaseIndex{size: size, source: src, points: pts}
		}
	}
	rows.Close()

	for _, key := range unique {
		if entry, ok := found[key]; ok {
			idxStore.mu.Lock()
			idxStore.cache.Add(key, cachedReleaseIndex{
				size:   size,
				source: entry.source,
				points: cloneIndexPoints(entry.points),
			})
			idxStore.mu.Unlock()
			return cloneIndexPoints(entry.points), entry.source, true
		}
	}
	return nil, "", false
}

// enrichEstimatedFromDebridMeta uses the selected debrid file's name and size
// to refine an estimate before a container probe is available.
func enrichEstimatedFromDebridMeta(v *core.ReleaseVariant, title *core.Title, filePath string, size int64) {
	if v == nil || !v.Info.Estimated {
		return
	}
	if size > 0 {
		v.Info.FileSize = size
		if v.Info.Size <= 0 {
			v.Info.Size = size
		}
	}
	if filePath == "" {
		return
	}
	parsed := releaseparse.Parse(filePath)
	if container, codec := core.AudioFileHint(filePath); container != "" && isAudioOnlyTitle(title) {
		v.Info.Container = container
		if size > 0 {
			v.Info.Size = size
			if v.Info.Duration > 0 {
				v.Info.BitrateKbps = int(float64(size) * 8 / v.Info.Duration.Seconds() / 1000)
			}
		}
		if codec == "" {
			codec = parsed.AudioCodec
		}
		if codec != "" {
			// Format evidence from the actual selected file outranks a release
			// name or a client-based estimate. Other stream facts remain unknown.
			v.Info.Streams = []core.StreamInfo{{Type: "audio", Codec: codec}}
		}
	}
	var extra []string
	for _, lang := range parsed.Languages {
		if lang == "" || lang == releaseparse.LanguageMulti || lang == releaseparse.LanguageDual {
			continue
		}
		code := langtag.CanonicalBCP47(lang)
		if code == "" {
			continue
		}
		dup := false
		for _, e := range extra {
			if e == code {
				dup = true
				break
			}
		}
		if !dup {
			extra = append(extra, code)
		}
	}
	if len(extra) == 0 {
		return
	}
	v.Info.Streams = slices.Clone(v.Info.Streams)
	existing := map[string]bool{}
	var template core.StreamInfo
	hasTemplate := false
	maxIdx := -1
	unknownIdx := -1
	for i, st := range v.Info.Streams {
		if st.Index > maxIdx {
			maxIdx = st.Index
		}
		if st.Type != "audio" {
			continue
		}
		if !hasTemplate {
			template = st
			hasTemplate = true
		}
		if st.Language == "" || strings.EqualFold(st.Language, "und") {
			if unknownIdx < 0 {
				unknownIdx = i
			}
			continue
		}
		if c := langtag.CanonicalBCP47(releaseparse.LanguageName(st.Language)); c != "" {
			existing[c] = true
		}
		existing[strings.ToLower(st.Language)] = true
	}
	for _, iso := range extra {
		if existing[iso] {
			continue
		}
		existing[iso] = true
		if unknownIdx >= 0 {
			v.Info.Streams[unknownIdx].Language = iso
			unknownIdx = -1
			continue
		}
		maxIdx++
		st := core.StreamInfo{
			Index:    maxIdx,
			Type:     "audio",
			Language: iso,
		}
		if hasTemplate {
			st.Codec = template.Codec
			st.Channels = template.Channels
			st.ChannelLayout = template.ChannelLayout
			st.Profile = template.Profile
			st.BitrateKbps = template.BitrateKbps
		} else if parsed.AudioCodec != "" {
			st.Codec = parsed.AudioCodec
		}
		v.Info.Streams = append(v.Info.Streams, st)
	}
}

// BackgroundBusy reports how many background version-probe runs are active.
func (m *Manager) BackgroundBusy() int {
	if m == nil {
		return 0
	}
	m.versionProbeMu.Lock()
	defer m.versionProbeMu.Unlock()
	return len(m.versionProbes)
}

func (m *Manager) isBackgroundBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed || m.draining || m.hasActivePlaybackLocked()
}

func (m *Manager) cancelVersionProbes() {
	m.versionProbeMu.Lock()
	cancel := m.versionProbeCancel
	m.versionProbeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) closeVersionProbes() {
	m.versionProbeMu.Lock()
	m.versionProbeClosed = true
	cancel := m.versionProbeCancel
	m.versionProbeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// episodeVersionMenuContext carries only accounting from a Plex episode read
// into a worker that can enumerate the menu after the response has returned.
func episodeVersionMenuContext(ctx, request context.Context, key core.RatingKey, caps core.ClientCaps) context.Context {
	if caps.Protocol == "plex" && key.Kind() == core.KindEpisode {
		ctx = store.CaptureQueryAttribution(request).WithContext(ctx)
		ctx = perftrace.CarryBackgroundWork(ctx, request)
	}
	return ctx
}

func (m *Manager) supportsVersionProbes() bool {
	_, variants := m.deps.Resolver.(core.VariantResolver)
	return variants && m.deps.Catalog != nil && (m.deps.OpenVaulted != nil || m.deps.OpenCachedDebrid != nil)
}

// scheduleVersionProbes launches a single low-priority, bounded container
// header probe pass for a title's Play Version menu entries when a viewer opens
// the title's details page. It never searches indexers, never grabs NZBs, runs
// at most one probe at a time per title (and globally), and yields immediately
// to active playback.
func (m *Manager) scheduleVersionProbes(request context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) {
	if m == nil || user == nil || key == 0 || !m.supportsVersionProbes() {
		return
	}
	cfg := m.config().Cache
	if cfg.DisableSpeculation || cfg.Mode == "off" || cfg.DetailWarmup == "off" {
		return
	}
	if m.isBackgroundBusy() {
		return
	}

	m.versionProbeMu.Lock()
	if m.versionProbeClosed || m.versionProbes[key] {
		m.versionProbeMu.Unlock()
		return
	}
	if m.versionProbeSem == nil {
		m.versionProbeSem = make(chan struct{}, 1)
	}
	if m.versionProbes == nil {
		m.versionProbes = make(map[core.RatingKey]bool)
	}
	m.versionProbes[key] = true
	m.versionProbeWG.Add(1)
	m.versionProbeMu.Unlock()

	u := *user
	menu := episodeVersionMenuContext(m.ctx, request, key, caps)
	finishMenu := sync.OnceFunc(perftrace.BeginBackgroundWork(menu))
	go func() {
		defer m.versionProbeWG.Done()
		defer func() {
			m.versionProbeMu.Lock()
			delete(m.versionProbes, key)
			m.versionProbeMu.Unlock()
		}()
		defer finishMenu()
		m.runVersionProbes(menu, finishMenu, &u, key, caps)
	}()
}

type versionSlotResolver interface {
	VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error)
}

type versionSlotWatcher interface {
	WatchVersionSlots(context.Context, core.ResolveRequest, int, <-chan struct{}, func([]core.ReleaseVariant)) error
}

func (m *Manager) versionProbeRequest(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) core.ResolveRequest {
	req := core.ResolveRequest{
		Title:  title,
		User:   user,
		Client: caps,
	}
	if _, rel, sel, ok := m.ResumedVersionForTitle(ctx, user, title, caps); ok {
		req.PlayedRelease = rel.ID
		req.PlayedSelector = sel
		relCopy := rel
		req.PlayedReleaseRecord = &relCopy
		req.ResumePlayback = m.ResumeInProgress(ctx, user.ID, title.Key)
	}
	return req
}

func (m *Manager) offeredVariantsForProbing(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) ([]core.ReleaseVariant, error) {
	req := m.versionProbeRequest(ctx, user, title, caps)
	var variants []core.ReleaseVariant
	var err error
	if slots, ok := m.deps.Resolver.(versionSlotResolver); ok {
		variants, err = slots.VersionSlots(ctx, req, core.MaxVariants, true)
	} else if vr, ok := m.deps.Resolver.(core.VariantResolver); ok {
		variants, err = vr.Variants(ctx, req, core.MaxVariants)
	} else {
		return nil, nil
	}
	return variants, err
}

var _ core.VersionHeaderProber = (*Manager)(nil)

// ProbeVersionHeaders runs bounded, parallel container header probes on any
// unprobed non-Auto offered versions of key that can be opened without indexer
// searches or NZB grabs (already-cached debrid torrents, direct HTTP streams,
// or vaulted Usenet NZBs). When the resolver supports live slot observation,
// each version's header probe starts as soon as its slot fills from the search
// cache or arriving search batches instead of waiting for the full indexer
// fleet to finish (#678, #715).
func (m *Manager) ProbeVersionHeaders(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) error {
	if m == nil || user == nil || key == 0 {
		return nil
	}
	if m.deps.OpenVaulted == nil && m.deps.OpenCachedDebrid == nil {
		return nil
	}
	if m.deps.Catalog == nil || m.deps.Resolver == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	title, err := m.deps.Catalog.Get(core.WithLocalResponse(ctx), key)
	if err != nil || title == nil {
		return err
	}

	ctx = reqmemo.With(ctx)
	budget := m.deps.HeaderProbeBudget
	if budget <= 0 {
		budget = transcode.DefaultHeaderProbeBudget
	}
	sem := make(chan struct{}, 4)
	type work struct {
		versionProbeAttempt
		retry *core.Release
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	attempts := make(map[viewerProbeSelection]*work)

	schedule := func(variants []core.ReleaseVariant) {
		for n, v := range variants {
			if n >= core.MaxVariants && !v.EditionSlot {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			// Auto is independently handled by ProbePlayMetadata.
			if v.Auto {
				continue
			}
			rel, cached, ok := versionHeaderCandidate(v, title)
			if !ok {
				continue
			}
			id := selectedViewerProbe(rel)
			mu.Lock()
			prev := attempts[id]
			if prev != nil && prev.result == versionProbePending {
				if prev.canRetry(cached) {
					prev.retry = &rel
				}
				mu.Unlock()
				continue
			}
			if prev != nil && !prev.canRetry(cached) {
				mu.Unlock()
				continue
			}
			job := &work{versionProbeAttempt: versionProbeAttempt{cached: cached}}
			attempts[id] = job
			mu.Unlock()

			// Mark the source pending before checking the caches, so repeated
			// slot emissions can upgrade its availability without duplicating it.
			if m.versionHeaderKnown(ctx, user.ID, key, rel) {
				mu.Lock()
				job.result = versionProbeProbed
				job.retry = nil
				mu.Unlock()
				continue
			}
			wg.Add(1)
			go func(r core.Release, job *work) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				for ctx.Err() == nil {
					result := m.probeOneVersionHeaderWithYield(ctx, key, r, budget, m.isShuttingDown)
					mu.Lock()
					if result != versionProbeProbed && job.retry != nil {
						r, job.retry = *job.retry, nil
						job.cached = true
						mu.Unlock()
						continue
					}
					job.result = result
					job.retry = nil
					mu.Unlock()
					return
				}
			}(rel, job)
		}
	}

	if core.LocalResponse(ctx) {
		var variants []core.ReleaseVariant
		variants, err = m.offeredVariantsForProbing(ctx, user, title, caps)
		schedule(variants)
	} else if watcher, ok := m.deps.Resolver.(versionSlotWatcher); ok {
		req := m.versionProbeRequest(ctx, user, title, caps)
		err = watcher.WatchVersionSlots(
			core.WithoutLocalResponse(ctx),
			req,
			core.MaxVariants,
			core.VersionProbeSearchWait(ctx),
			schedule,
		)
	} else {
		var variants []core.ReleaseVariant
		variants, err = m.offeredVariantsForProbing(core.WithoutLocalResponse(ctx), user, title, caps)
		schedule(variants)
	}
	wg.Wait()
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (m *Manager) isShuttingDown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed || m.draining
}

func (m *Manager) runVersionProbes(menu context.Context, finishMenu func(), user *core.User, key core.RatingKey, caps core.ClientCaps) {
	// Acquire the single global background header-probe slot, yielding if
	// playback starts or the manager closes while waiting.
	select {
	case m.versionProbeSem <- struct{}{}:
		defer func() { <-m.versionProbeSem }()
	case <-m.ctx.Done():
		return
	default:
		// Another title's header probe is already running; do not queue a
		// backlog of background probes.
		return
	}
	if m.isBackgroundBusy() {
		return
	}

	runCtx, cancel := context.WithCancel(m.ctx)
	m.versionProbeMu.Lock()
	m.versionProbeCancel = cancel
	m.versionProbeMu.Unlock()
	defer func() {
		cancel()
		m.versionProbeMu.Lock()
		m.versionProbeCancel = nil
		m.versionProbeMu.Unlock()
	}()

	// Check once more after publishing cancel so a concurrent reserveLocked
	// cannot race past us.
	if m.isBackgroundBusy() {
		return
	}

	localCtx := reqmemo.With(core.WithLocalResponse(runCtx))
	menuCtx := episodeVersionMenuContext(localCtx, menu, key, caps)
	title, err := m.deps.Catalog.Get(menuCtx, key)
	if err != nil || title == nil {
		return
	}
	variants, err := m.offeredVariantsForProbing(menuCtx, user, title, caps)
	// Menu enumeration can start a resolver refresh with its own completion
	// signal. Subsequent header reads use the probe worker's context.
	finishMenu()
	if err != nil {
		m.log.Debug("version enumeration failed", "key", key, "err", err)
	}
	if len(variants) == 0 {
		return
	}

	budget := m.deps.HeaderProbeBudget
	if budget <= 0 {
		budget = transcode.DefaultHeaderProbeBudget
	}

	for n, v := range variants {
		if n >= core.MaxVariants && !v.EditionSlot {
			continue
		}
		if runCtx.Err() != nil || m.isBackgroundBusy() {
			return
		}
		rel, cached, ok := versionHeaderCandidate(v, title)
		if !ok {
			continue
		}
		id := versionProbeCandidate{title: key, source: selectedViewerProbe(rel)}
		// Only the goroutine holding versionProbeSem accesses the history.
		if prev, exists := m.versionProbeAttempts[id]; exists && m.now().Sub(prev.at) < versionProbeCooldown && !prev.canRetry(cached) {
			continue
		}
		if m.versionHeaderKnown(localCtx, user.ID, key, rel) {
			continue
		}
		result := m.probeOneVersionHeaderWithYield(runCtx, key, rel, budget, m.isBackgroundBusy)
		if runCtx.Err() != nil || m.isBackgroundBusy() {
			return
		}
		m.recordVersionProbeAttempt(id, versionProbeAttempt{result: result, cached: cached, at: m.now()})
	}
}

func (m *Manager) recordVersionProbeAttempt(id versionProbeCandidate, attempt versionProbeAttempt) {
	if m.versionProbeAttempts == nil {
		m.versionProbeAttempts = make(map[versionProbeCandidate]versionProbeAttempt)
	}
	if _, exists := m.versionProbeAttempts[id]; !exists && len(m.versionProbeAttempts) >= maxReleaseProbeCache {
		for old := range m.versionProbeAttempts {
			delete(m.versionProbeAttempts, old)
			break
		}
	}
	m.versionProbeAttempts[id] = attempt
}

func (m *Manager) probeOneVersionHeaderWithYield(ctx context.Context, key core.RatingKey, rel core.Release, budget int, yield func() bool) versionProbeResult {
	info, payload, result := m.readVersionHeader(ctx, rel, budget, yield)
	if result == versionProbeProbed {
		m.persistReleaseProbe(ctx, rel, payload, info)
		if m.deps.OnVersionProbed != nil {
			m.deps.OnVersionProbed(key, rel)
		}
	}
	return result
}

// ReadTitlePageTorrent reads only a cached torrent's header. It shares the
// version probe reader and never opens the Usenet path.
func (m *Manager) ReadTitlePageTorrent(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	if rel.Protocol != core.ProtocolTorrent {
		return core.MediaInfo{}, false
	}
	budget := m.deps.HeaderProbeBudget
	if budget <= 0 {
		budget = transcode.DefaultHeaderProbeBudget
	}
	ctx = core.WithUnattendedSearch(ctx)
	info, payload, result := m.readVersionHeader(ctx, rel, budget, m.isShuttingDown)
	if result != versionProbeProbed {
		return core.MediaInfo{}, false
	}
	m.persistReleaseProbe(ctx, rel, payload, info)
	return info, true
}

func (m *Manager) readVersionHeader(ctx context.Context, rel core.Release, budget int, yield func() bool) (core.MediaInfo, []byte, versionProbeResult) {
	bgCtx := ctx
	if !core.IsBackgroundCheck(bgCtx) {
		bgCtx = core.WithBackgroundBudget(bgCtx, func(context.Context, string, string, int64) error { return nil })
	}
	probeCtx, cancel := context.WithTimeout(bgCtx, versionProbePerTimeout)
	defer cancel()

	var (
		src        core.MediaSource
		rawPayload []byte
		err        error
	)
	switch rel.Protocol {
	case core.ProtocolTorrent, core.ProtocolHTTP:
		if m.deps.OpenCachedDebrid == nil {
			return core.MediaInfo{}, nil, versionProbeUnavailable
		}
		src, err = m.deps.OpenCachedDebrid(probeCtx, rel)
	case core.ProtocolUsenet:
		if m.deps.OpenVaulted == nil {
			return core.MediaInfo{}, nil, versionProbeUnavailable
		}
		src, rawPayload, err = m.deps.OpenVaulted(probeCtx, rel)
	default:
		return core.MediaInfo{}, nil, versionProbeUnavailable
	}
	if errors.Is(err, core.ErrNotAvailable) || (err == nil && src == nil) {
		return core.MediaInfo{}, nil, versionProbeUnavailable
	}
	if err != nil {
		return core.MediaInfo{}, nil, versionProbeFailed
	}
	defer func() { _ = src.Close() }()
	probeCtx = core.WithReadOrigin(probeCtx, "playback.version_header", "tracks for a title page or version menu")

	if probeCtx.Err() != nil || (yield != nil && yield()) {
		return core.MediaInfo{}, nil, versionProbeFailed
	}
	size := src.Size()
	if size <= 0 {
		return core.MediaInfo{}, nil, versionProbeFailed
	}
	reader := &budgetedHeaderReader{
		src:   src,
		yield: yield,
	}
	reader.remaining.Store(int64(budget))

	info, err := transcode.ProbeHeader(probeCtx, reader, size, budget)
	if err != nil || info == nil || probeCtx.Err() != nil || (yield != nil && yield()) {
		return core.MediaInfo{}, nil, versionProbeFailed
	}
	mi := core.CloneMediaInfo(*info)
	if mi.Size <= 0 {
		mi.Size = size
	}
	if mi.Container == "" {
		mi.Container = containerFromName(src.Name())
	}
	mi.Estimated = false

	return mi, rawPayload, versionProbeProbed
}

type prefetchReaderAt interface {
	ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error)
}

type metadataReaderAt interface {
	ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error)
}

type budgetedHeaderReader struct {
	src       core.MediaSource
	remaining atomic.Int64
	yield     func() bool
}

func (r *budgetedHeaderReader) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if r.yield != nil && r.yield() {
		return 0, context.Canceled
	}
	if r.remaining.Add(-int64(len(p))) < 0 {
		return 0, transcode.ErrProbeIncomplete
	}
	var (
		n   int
		err error
	)
	if pr, ok := r.src.(prefetchReaderAt); ok {
		n, err = pr.ReadAtPrefetchContext(ctx, p, off)
	} else if mr, ok := r.src.(metadataReaderAt); ok {
		n, err = mr.ReadMetadataAtContext(ctx, p, off)
	} else {
		n, err = r.src.ReadAt(p, off)
	}
	if r.yield != nil && r.yield() {
		return 0, context.Canceled
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return n, err
	}
	return n, err
}

func (r *budgetedHeaderReader) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadMetadataAtContext(context.Background(), p, off)
}
