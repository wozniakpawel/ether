package playback

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

// A Plex client keeps the variant Part id of the version it was shown and
// plays it on every open, long after the release behind it failed its
// health check (the resolver then rejects it for a cooldown, so it is "not
// among candidates"). Each open used to ask the resolver for that release
// again, fall back to a fresh normal ranking that skips the warm entry, and
// so play a different release from the one the opening prefetch warmed.
//
// When a non-exact pick falls back, the Manager forgets it for
// stalePreferTTL: later opens of that version are the automatic choice
// (which the warm-up and resume already hold). After the TTL one open asks
// for the picked release again. A refreshed search with a matching candidate
// clears the cooldown on the next open, without waiting for that TTL.
const (
	stalePreferTTL  = 10 * time.Minute
	slowSourceTTL   = 2 * time.Minute
	maxStalePrefers = 1024
)

type stalePreference struct {
	at               time.Time
	ttl              time.Duration
	title            *core.Title
	played           string
	reason           string
	release          core.Release
	transientAttempt bool
}

type stalePreferKey struct {
	key     core.RatingKey
	release string
}

// staleContentRelease extracts exact payload/content identity keys from res
// while omitting Name, so SameReleaseContent skips identical NZB/payload
// mirrors across indexers without blocking an independent healthy repost that
// shares the same scene release name.
func staleContentRelease(res *core.Resolution) core.Release {
	if res == nil {
		return core.Release{}
	}
	rel := core.Release{
		ID:         res.Release.ID,
		ContentID:  res.Release.EffectiveContentID(),
		InfoHash:   res.Release.InfoHash,
		SourceHash: res.Release.SourceHash,
		StreamURL:  res.Release.StreamURL,
		GUID:       res.Release.GUID,
		Indexer:    res.Release.Indexer,
	}
	if len(res.NZB) > 0 {
		if rel.SourceHash == "" {
			rel.SourceHash = fmt.Sprintf("%x", sha256.Sum256(res.NZB))
		}
		if rel.ContentID == "" {
			if cid := nzb.ContentID(res.NZB); cid != "" {
				rel.ContentID = cid
			}
		}
	}
	return rel
}

func excludedResolution(exclusions core.ReleaseExclusions, res *core.Resolution) bool {
	return exclusions.Match(res.Release) != core.ReleaseNotExcluded ||
		exclusions.HasContent() && exclusions.MatchesContent(staleContentRelease(res))
}

// preferenceStaleLocked reports a picked concrete release that recently fell
// back. Menu slots (ether-slot:v1:...) are never latched here: stale-pick
// memory is keyed per concrete release so a repeat pick moves on to the next
// copy. The caller holds m.mu.
func (m *Manager) preferenceStaleLocked(ctx context.Context, key core.RatingKey, release string, now time.Time) bool {
	if release == "" || core.IsExplicitVersionSlotSelector(release) {
		return false
	}
	entry, ok := m.stalePrefers[stalePreferKey{key, release}]
	if !ok {
		return false
	}
	if now.Sub(entry.at) >= entry.ttl {
		delete(m.stalePrefers, stalePreferKey{key, release})
		return false
	}
	if observer, ok := m.deps.Resolver.(core.PreferenceFallbackObserver); entry.ttl == stalePreferTTL && ok && observer.PreferredVersionRecovered(ctx, entry.title, release, entry.played, entry.at) {
		delete(m.stalePrefers, stalePreferKey{key, release})
		m.log.Info("picked version found in refreshed search; retrying the pick", "key", key, "title", entry.title.Title, "prefer", release)
		return false
	}
	return true
}

// pickedPreferenceStaleLocked is preferenceStaleLocked for the prepare latch
// that converts a viewer's non-exact pick into the automatic choice. Entries
// recorded from transient attempt failures (an Auto press or a tap prewarm
// the viewer never picked) must never latch a pick the viewer made: transient
// memory only steers automatic choices through the exclusion lists. The
// caller holds m.mu.
func (m *Manager) pickedPreferenceStaleLocked(ctx context.Context, key core.RatingKey, release string, now time.Time) bool {
	if entry, ok := m.stalePrefers[stalePreferKey{key, release}]; ok && entry.transientAttempt && now.Sub(entry.at) < entry.ttl {
		return false
	}
	return m.preferenceStaleLocked(ctx, key, release, now)
}

// isReleaseStale reports whether a concrete release for key is inside the
// stale-pick window.
func (m *Manager) isReleaseStale(ctx context.Context, key core.RatingKey, release string) bool {
	if release == "" || core.IsExplicitVersionSlotSelector(release) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preferenceStaleLocked(ctx, key, release, m.now())
}

// preparedSourceCoolingDownLocked applies the same cooldowns to a warm or
// saved source as discovery does. A slot selects a tier, not a concrete copy:
// recovery can cool down one copy without changing the viewer's selected tier.
func (m *Manager) preparedSourceCoolingDownLocked(ctx context.Context, key core.RatingKey, selector string, res *core.Resolution, now time.Time) bool {
	if res == nil || (!isAutoVersionSelector(selector) && !core.IsExplicitVersionSlotSelector(selector)) {
		return false
	}
	ids, _, rels := m.staleExclusionsLocked(ctx, key, selector, "", now)
	return excludedResolution((core.ResolveRequest{Exclude: ids, ExcludeReleases: rels}).ReleaseExclusions(), res)
}

func (m *Manager) preparedSourceCoolingDown(ctx context.Context, key core.RatingKey, selector string, res *core.Resolution) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preparedSourceCoolingDownLocked(ctx, key, selector, res, m.now())
}

// staleExclusionsLocked returns active cooldown IDs for the selector, the
// subset from transient startup attempts, and the startup payload identities.
// The caller holds m.mu.
func (m *Manager) staleExclusionsLocked(ctx context.Context, key core.RatingKey, selector, ownerPreference string, now time.Time) (ids, transientIDs []string, releases []core.Release) {
	if len(m.stalePrefers) == 0 {
		return nil, nil, nil
	}
	for k, entry := range m.stalePrefers {
		if k.key != key || k.release == "" || core.IsExplicitVersionSlotSelector(k.release) {
			continue
		}
		if now.Sub(entry.at) >= entry.ttl {
			delete(m.stalePrefers, k)
			continue
		}
		if observer, ok := m.deps.Resolver.(core.PreferenceFallbackObserver); entry.ttl == stalePreferTTL && ok && observer.PreferredVersionRecovered(ctx, entry.title, k.release, entry.played, entry.at) {
			delete(m.stalePrefers, k)
			if entry.title != nil {
				m.log.Info("picked release found in refreshed search; retrying", "key", key, "title", entry.title.Title, "release", k.release)
			}
			continue
		}
		// In particular, do not send a transient content exclusion for a
		// picked slot: another ID may turn out to be its exact NZB mirror.
		if k.release == ownerPreference || k.release == selector ||
			entry.transientAttempt && !isAutoVersionSelector(selector) {
			continue
		}
		ids = append(ids, k.release)
		if entry.transientAttempt {
			transientIDs = append(transientIDs, k.release)
			if entry.release.ID != "" {
				releases = append(releases, entry.release)
			}
		}
	}
	return ids, transientIDs, releases
}

// sourceSelectionExclusions builds one exclusion snapshot for discovery and
// direct alternate opens. The second snapshot drops only startup memory:
// already-tried copies, previous slot failures, and a prepared delivery
// fallback remain excluded.
func (m *Manager) sourceSelectionExclusions(ctx context.Context, req core.ResolveRequest, key core.RatingKey, ownerPreference string) (withMemory, withoutTransient core.ResolveRequest, transient bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	req.Exclude = slices.Clone(req.Exclude)
	for id := range m.openFailures[key] {
		if id != ownerPreference && !slices.Contains(req.Exclude, id) {
			req.Exclude = append(req.Exclude, id)
		}
	}
	withoutTransient = req
	if req.PreferredOnly {
		return req, withoutTransient, false
	}
	ids, transientIDs, content := m.staleExclusionsLocked(ctx, key, req.Prefer, ownerPreference, m.now())
	for _, id := range ids {
		if slices.Contains(req.Exclude, id) {
			continue
		}
		req.Exclude = append(req.Exclude, id)
		if slices.Contains(transientIDs, id) {
			transient = true
		} else {
			withoutTransient.Exclude = append(slices.Clip(withoutTransient.Exclude), id)
		}
	}
	req.ExcludeReleases = append(slices.Clone(req.ExcludeReleases), content...)
	return req, withoutTransient, transient || len(content) > 0
}

// A cancelable child (such as a race against a warm open) can report Canceled
// when the underlying startup clock expires. Its cause preserves the event.
func playbackAttemptTimedOut(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(context.Cause(ctx), core.ErrPlaybackSourceTimeout) ||
		errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

// noteStaleRelease records a single concrete release failure for stalePreferTTL
// so repeat picks of the same menu slot skip it rather than latching the slot.
func (m *Manager) noteStaleRelease(key core.RatingKey, release string, title *core.Title, played, reason string) (stalePreference, bool) {
	return m.noteStaleReleaseFor(key, release, title, played, reason, stalePreferTTL)
}

func (m *Manager) noteStaleReleaseFor(key core.RatingKey, release string, title *core.Title, played, reason string, ttl time.Duration) (stalePreference, bool) {
	return m.noteStaleReleaseDetails(key, release, core.Release{}, title, played, reason, ttl, false)
}

func (m *Manager) noteStaleReleaseDetails(key core.RatingKey, release string, content core.Release, title *core.Title, played, reason string, ttl time.Duration, transientAttempt bool) (stalePreference, bool) {
	if release == "" || core.IsExplicitVersionSlotSelector(release) {
		return stalePreference{}, false
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	k := stalePreferKey{key, release}
	if old, ok := m.stalePrefers[k]; ok && now.Sub(old.at) < old.ttl {
		// An Auto timeout must not turn a slot recovery cooldown into a
		// hint a slot can ignore. A new recovery can supersede an Auto hint.
		if !old.transientAttempt && transientAttempt ||
			old.transientAttempt == transientAttempt && old.at.Add(old.ttl).After(now.Add(ttl)) {
			return old, true
		}
	}
	if m.stalePrefers == nil {
		m.stalePrefers = map[stalePreferKey]stalePreference{}
	}
	if len(m.stalePrefers) >= maxStalePrefers {
		var oldest stalePreferKey
		var oldestAt time.Time
		for k, entry := range m.stalePrefers {
			at := entry.at
			if now.Sub(at) >= entry.ttl {
				delete(m.stalePrefers, k)
			} else if oldestAt.IsZero() || at.Before(oldestAt) {
				oldest, oldestAt = k, at
			}
		}
		if len(m.stalePrefers) >= maxStalePrefers {
			delete(m.stalePrefers, oldest)
		}
	}
	entry := stalePreference{
		at:               now,
		ttl:              ttl,
		title:            title,
		played:           played,
		reason:           reason,
		release:          content,
		transientAttempt: transientAttempt,
	}
	m.stalePrefers[k] = entry
	return entry, true
}

func shouldRememberTransientOpenFailure(err error, fromResume bool) bool {
	if err == nil || permanentSourceFailure(err) || errors.Is(err, errStartupArriving) {
		return false
	}
	if errors.Is(err, core.ErrPlaybackSourceTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// A saved source can fail quickly on resume. Try the next candidate
	// for this play; only an actual timeout should carry to future Auto starts.
	if fromResume || !core.SourceRetryAt(err).IsZero() {
		return false
	}
	var mismatch *runtimeMismatchError
	if errors.As(err, &mismatch) || isPlaybackFileFailure(err) || errors.Is(err, errChannelSourceLimit) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, core.ErrLocalRootOffline) ||
		errors.Is(err, releasehealth.ErrBlocked) ||
		errors.Is(err, core.ErrVersionUnavailable) ||
		errors.Is(err, core.ErrReleaseIdentity) ||
		errors.Is(err, core.ErrNotCached) ||
		errors.Is(err, core.ErrStreamLimit) ||
		errors.Is(err, core.ErrPreparing) ||
		errors.Is(err, core.ErrDownloadQueued) ||
		errors.Is(err, core.ErrDownloadLimit) ||
		errors.Is(err, core.ErrDownloadRefused) ||
		transientDatabaseOpen(err) {
		return false
	}
	return true
}

// noteTransientAttemptFailure remembers a candidate whose playback open or
// probe failed transiently or consumed the attempt until its deadline, using
// the short in-memory slowSourceTTL cooldown without marking the release bad
// or writing to the database.
func (m *Manager) noteTransientAttemptFailure(key core.RatingKey, title *core.Title, res *core.Resolution, err error) {
	if res == nil || res.Release.ID == "" || core.IsExplicitVersionSlotSelector(res.Release.ID) {
		return
	}
	reason := "playback open timed out"
	if err != nil {
		reason = err.Error()
	}
	content := staleContentRelease(res)
	m.noteStaleReleaseDetails(key, res.Release.ID, content, title, "", reason, slowSourceTTL, true)
	if forgetter, ok := m.deps.Resolver.(interface {
		ForgetTransientPick(core.RatingKey, core.Release)
	}); ok {
		forgetter.ForgetTransientPick(key, content)
	}
}

func (m *Manager) notePreferenceStale(ctx context.Context, s *session, played, reason string) {
	key, release := s.ident.key, s.prefer
	entry, ok := m.noteStaleRelease(key, release, s.title, played, reason)
	if !ok {
		return
	}
	m.recordPreferenceFallback(ctx, key, release, entry, stalePreferTTL, false)
}

// forgetStalePrefersLocked drops a title's stale picks (InvalidateTitle:
// the owner pinned, blocked or re-searched it). The caller holds m.mu.
func (m *Manager) forgetStalePrefersLocked(key core.RatingKey) {
	for k := range m.stalePrefers {
		if titleIncludes(key, k.key) {
			delete(m.stalePrefers, k)
		}
	}
}

func (m *Manager) recordPreferenceFallback(ctx context.Context, key core.RatingKey, prefer string, entry stalePreference, retry time.Duration, latched bool) {
	title := ""
	if entry.title != nil {
		title = entry.title.Title
	}
	m.log.Info("picked version unavailable; playing the automatic choice until it recovers", "key", key, "title", title, "prefer", prefer, "release", entry.played, "reason", entry.reason, "retry_after", retry, "cooldown_active", latched)
	if observer, ok := m.deps.Resolver.(core.PreferenceFallbackObserver); ok {
		observer.RecordPreferenceFallback(ctx, core.ResolveRequest{Title: entry.title, Prefer: prefer}, entry.played, entry.reason, retry)
	}
}
