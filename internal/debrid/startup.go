package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type playCacheOnlyKey struct{}
type atomicPlayCacheKey struct{}

// WithPlayCacheOnly limits the torrent side of a Play race to existing
// items and providers that can serve cached content without a trial download.
func WithPlayCacheOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, playCacheOnlyKey{}, true)
}

// PlayCacheOnly reports whether an acquisition can race an opening NZB.
func PlayCacheOnly(ctx context.Context) bool {
	return ctx.Value(playCacheOnlyKey{}) != nil
}

// ErrPlayCacheDeferred means regular acquisition may still serve this torrent.
var ErrPlayCacheDeferred = errors.New("torrent acquisition deferred while Usenet is checking")

type quickTorrentDescriptorKey struct{}

const quickTorrentDescriptorBudget = 600 * time.Millisecond

// ErrTorrentDescriptorDeferred leaves an unresolved descriptor eligible for
// the ordinary validation budget if the quick automatic Play pass finds no source.
var ErrTorrentDescriptorDeferred = errors.New("torrent descriptor needs more time")

// WithQuickTorrentDescriptors limits only the indexer descriptor lookup.
// Provider acquisition and media health keep the caller's ordinary budgets.
func WithQuickTorrentDescriptors(ctx context.Context) context.Context {
	return context.WithValue(ctx, quickTorrentDescriptorKey{}, true)
}

func quickTorrentDescriptors(ctx context.Context) bool {
	return ctx.Value(quickTorrentDescriptorKey{}) != nil
}

// reusablePayload uses stable release and episode identities before a tracker
// lookup. Some indexers only return a detail URL; resolving that URL again must
// not hide a complete descriptor already persisted by an earlier play.
func (s *Service) reusablePayload(ctx context.Context, rel core.Release) (Payload, bool) {
	p, ok := s.storedPayload(ctx, payloadKey(rel))
	if !ok || !s.matchesReusablePayload(ctx, p, rel) {
		return Payload{}, false
	}
	e := s.entryByID(p.Provider)
	if e == nil || e.refusesHash(p.InfoHash) {
		return Payload{}, false
	}
	if pace := e.api; pace != nil {
		if pace.answer(ctx, answerKey{hash: p.InfoHash}, pace.now()).verdict == answerBlockedHash ||
			pace.answer(ctx, fileAnswerKey(p.InfoHash, p.Path, p.Size, p.FileID), pace.now()).verdict == answerBlockedFile {
			pace.noteRemembered()
			return Payload{}, false
		}
	}
	if s.checkMediaPaused(p.Provider, p.URL) != nil && !s.isStored(p) {
		return Payload{}, false
	}
	if !s.reusePlayTrial(ctx, p, false) {
		return Payload{}, false
	}
	p.Target = rel.Target
	return p, true
}

func (s *Service) matchesReusablePayload(ctx context.Context, p Payload, rel core.Release) bool {
	if p.ReleaseID != rel.ID || ((p.Kind == config.DebridDebridge || PlayCacheOnly(ctx)) && !s.fresh(p)) {
		return false
	}
	if hash := strings.ToLower(rel.InfoHash); hash != "" && hash != p.InfoHash {
		return false
	}
	return fileIdentityMatches(File{Path: p.Path}, rel.Target) && chosenFileMatchesTarget(p.Path, rel.Target) &&
		(!p.isCompressedZip() || rel.Target != nil && rel.Target.AllowNonVideo)
}

// CachedPlaybackPayload reads a previously issued playback descriptor. A
// provider cache hint alone never starts an acquisition in this path.
func (x *Indexer) CachedPlaybackPayload(ctx context.Context, rel core.Release) []byte {
	if x == nil || x.svc == nil || rel.Protocol != core.ProtocolTorrent {
		return nil
	}
	if p, ok := x.svc.reusablePayload(WithPlayCacheOnly(ctx), rel); ok {
		return p.Encode()
	}
	return nil
}

// ReusablePlaybackProviders identifies the concrete account behind a saved
// torrent payload. It is a ranking hint based on local state. Acquisition
// still checks the provider and can fall through to the other accounts.
func (x *Indexer) ReusablePlaybackProviders(ctx context.Context, releases []core.Release) map[string]string {
	s := x.svc
	if len(releases) == 0 || s.db == nil {
		return nil
	}
	byKey := make(map[string]core.Release, len(releases))
	keys := make([]string, 0, len(releases))
	for _, r := range releases {
		key := payloadKey(r)
		if _, exists := byKey[key]; !exists {
			keys = append(keys, key)
		}
		byKey[key] = r
	}
	out := make(map[string]string)
	cutoff := s.now().Add(-s.opts.PayloadTTL)
	active := make(map[string]*entry)
	for _, e := range s.active() {
		active[e.config().ID] = e
	}
	add := func(key, raw string, at int64) {
		if time.Unix(at, 0).Before(cutoff) {
			return
		}
		p, err := DecodePayload([]byte(raw))
		e := active[p.Provider]
		rel := byKey[key]
		if err == nil && e != nil && !e.refusesHash(p.InfoHash) &&
			s.matchesReusablePayload(ctx, p, rel) && s.checkMediaPaused(p.Provider, p.URL) == nil {
			out[rel.ID] = p.Provider
		}
	}
	for keys := range store.Chunks(keys, 500) {
		args := make([]any, 0, len(keys)+1)
		args = append(args, cutoff.Unix())
		for _, key := range keys {
			if pending, ok := s.verdictWriter.payload(key); ok && pending.raw != "" {
				add(key, pending.raw, pending.at)
			} else {
				args = append(args, key)
			}
		}
		if len(args) == 1 {
			continue
		}
		rows, err := s.db.QueryContext(ctx, `
SELECT release_key, payload, updated_at FROM debrid_payloads
WHERE updated_at>=? AND release_key IN (`+store.Placeholders(len(args)-1)+`)`, args...)
		if err != nil {
			return nil
		}
		for rows.Next() {
			var key, raw string
			var at int64
			if err := rows.Scan(&key, &raw, &at); err != nil {
				rows.Close()
				return nil
			}
			if pending, ok := s.verdictWriter.payload(key); ok && pending.raw == "" {
				p, _ := DecodePayload([]byte(raw))
				if pending.removes(p) {
					continue
				}
			}
			add(key, raw, at)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil
		}
	}
	return out
}

// fetchTorrent shares descriptor lookup and provider work across concurrent
// detail/Play requests. Work stays on the leading caller's goroutine/context;
// a cancelled leader releases waiters to retry rather than stranding a stream
// or starting an unowned background acquisition.
func (x *Indexer) fetchTorrent(ctx context.Context, rel core.Release) ([]byte, error) {
	if rel.ID == "" {
		return x.fetchTorrentOnce(ctx, rel)
	}
	key := payloadKey(rel) + "\x00" + strings.ToLower(rel.InfoHash) + "\x00" + rel.MagnetURL
	if core.KeepWork(ctx) {
		key += "\x00keep"
	} else if lowPriority(ctx) {
		key += "\x00background"
	}
	if PlayCacheOnly(ctx) {
		key += "\x00play-cache-only"
	}
	if core.IsReleaseHealthCheck(ctx) {
		key += "\x00health"
	}
	if rel.InfoHash == "" && quickTorrentDescriptors(ctx) {
		key += "\x00quick-descriptor"
	}
	if rel.Target != nil {
		target, _ := json.Marshal(rel.Target)
		key += "\x00" + string(target)
	}
	data, err := x.flights.Do(ctx, key, func(ctx context.Context) ([]byte, error) {
		return x.fetchTorrentOnce(ctx, rel)
	})
	if p, decodeErr := DecodePayload(data); decodeErr == nil && !x.svc.reusePlayTrial(ctx, p, false) {
		return nil, ErrGone
	}
	return append([]byte(nil), data...), err
}
