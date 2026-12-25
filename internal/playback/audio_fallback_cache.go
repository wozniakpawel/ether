package playback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("playback_audio_fallback", "playback")
	store.Register("playback_audio_fallback", 1, `
CREATE TABLE IF NOT EXISTS playback_audio_fallback (
	rating_key INTEGER NOT NULL,
	profile TEXT NOT NULL,
	release_id TEXT NOT NULL,
	langs TEXT NOT NULL,
	revision TEXT NOT NULL,
	eligibility TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (rating_key, profile, release_id, langs, revision, eligibility)
);
CREATE INDEX IF NOT EXISTS playback_audio_fallback_exp ON playback_audio_fallback(expires_at);
`)
	// The first schema did not identify which node checked the releases.
	// Rebuild the disposable cache so no node can inherit those verdicts.
	// Register translates INTEGER to BIGINT in PostgreSQL (including the
	// rating key and Unix expiry), and both engines use the same indexes.
	store.Register("playback_audio_fallback", 2, `
DROP TABLE playback_audio_fallback;
CREATE TABLE playback_audio_fallback (
	node_id TEXT NOT NULL,
	rating_key INTEGER NOT NULL,
	profile TEXT NOT NULL,
	release_id TEXT NOT NULL,
	langs TEXT NOT NULL,
	revision TEXT NOT NULL,
	eligibility TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (node_id, rating_key, profile, release_id, langs, revision, eligibility)
);
CREATE INDEX playback_audio_fallback_exp ON playback_audio_fallback(expires_at);
`)
	store.RegisterLocalTable("playback_audio_fallback")
}

const (
	audioFallbackTTL    = 6 * time.Hour
	audioFallbackMaxLen = 4096
)

// candidateRevisioner is an optional Resolver capability: a cheap per-title
// digest of the pool the resolver last ranked for the title (indexer, feed,
// library and rescue releases alike).
type candidateRevisioner interface {
	CandidateRevision(*core.Title) (string, bool)
}

// audioFallbackScope is everything a verdict depends on besides the title,
// profile and release: the languages searched, the candidate set searched, and
// the client limits that decide which candidates are eligible.
type audioFallbackScope struct {
	langs       string // every language the viewer's audio search accepts
	revision    string // candidate set the search ran against
	eligibility string // client limits that filter candidates
}

type audioFallbackKey struct {
	key       core.RatingKey
	profile   string
	releaseID string
	scope     audioFallbackScope
}

// audioFallbackScope returns the cache scope for a session, or ok=false when
// nothing sound can be keyed (no languages, the resolver has no candidate
// revision for the title, or the client's limits can't be identified). It
// reads only in-memory state: no library or indexer lookup.
func (m *Manager) audioFallbackScope(s *session, wanted []string) (sc audioFallbackScope, ok bool) {
	rv, can := m.deps.Resolver.(candidateRevisioner)
	if !can || s == nil || s.title == nil {
		return sc, false
	}
	sc.revision, ok = rv.CandidateRevision(s.title)
	if !ok || sc.revision == "" {
		return sc, false
	}
	all := slices.Clone(wanted)
	all = append(all, m.effectiveResolveUser(m.ctx, s.user).AudioLanguages...)
	for i := range all {
		all[i] = strings.ToLower(strings.TrimSpace(all[i]))
	}
	all = slices.DeleteFunc(all, func(l string) bool { return l == "" })
	if len(all) == 0 {
		return sc, false
	}
	// Order is preference order; adding or reordering a language must miss.
	sc.langs = strings.Join(all, ",")
	if sc.eligibility, ok = clientEligibility(s.caps); !ok {
		return sc, false
	}
	return sc, true
}

// clientEligibility digests the client capability and limit fields that filter
// candidates (height, bitrate, codecs, containers, HDR, ...), leaving out only
// identity and display fields. A stricter client's fallback must not be reused
// by a more capable one that could play a better release.
func clientEligibility(caps core.ClientCaps) (string, bool) {
	hidden := []*string{&caps.ClientIP, &caps.DeviceName, &caps.Model, &caps.ClientID, &caps.Version, &caps.MultiviewGroup}
	for _, f := range hidden {
		*f = ""
	}
	caps.MultiviewTile = 0
	b, err := json.Marshal(caps)
	if err != nil {
		return "", false
	}
	// Fields hidden from JSON still bound eligibility.
	// The excluded releases themselves, not their count: two different
	// one-item exclusion lists remove different candidates.
	excluded := slices.Clone(caps.BroadcastExclude)
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	extra := fmt.Sprintf("|%d|%d|%d|%d|%d|%q|%v|%v|%d|%d|%v", caps.DeviceMaxHeight, caps.QualityRuleMaxHeight, caps.QualityRuleMaxBitrateKbps,
		caps.UploadBudgetCapKbps, caps.BroadcastBitrateKbps, excluded, caps.DVProfilesForced, caps.DeviceMaxHeightCaptured, caps.PreferredSourceHeight, caps.ChannelPreloadMaxHeight(), caps.BroadcastLastResort)
	sum := sha256.Sum256(append(b, extra...))
	return hex.EncodeToString(sum[:12]), true
}

// rememberAudioFallback records that a completed search under `scope` on
// (key, profile) found nothing better than `releaseID`. Within
// audioFallbackTTL, replaying the same release skips the dead-end failover
// probe loop, while a changed candidate set, language list, client limit,
// profile or release misses and searches again.
func (m *Manager) rememberAudioFallback(key core.RatingKey, profile string, scope audioFallbackScope, releaseID string) {
	if key == 0 || scope.langs == "" || scope.revision == "" || scope.eligibility == "" || releaseID == "" {
		return
	}
	now := m.now()
	exp := now.Add(audioFallbackTTL)
	k := audioFallbackKey{key: key, profile: profile, releaseID: releaseID, scope: scope}
	m.cacheAudioFallback(k, now, exp)
	if m.playbackWrites != nil {
		m.playbackWrites.Enqueue(fmt.Sprintf("audio/%#v", k), func(ctx context.Context) error {
			return m.persistAudioFallback(ctx, k, now, exp)
		})
		return
	}
	if !m.hasAudioFallbackDB() {
		return
	}

	// Give the transaction the same write budget it gets in the outbox.
	ctx, cancel := context.WithTimeout(context.Background(), store.DefaultOutboxTimeout)
	defer cancel()
	if err := m.persistAudioFallback(ctx, k, now, exp); err != nil {
		logger := m.log
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("persist audio fallback failed", "key", key, "release", releaseID, "err", err)
	}
}

const audioFallbackReadTimeout = 250 * time.Millisecond

func (m *Manager) hasAudioFallbackDB() bool {
	return m.resume != nil && m.resume.db != nil && (m.deps.Cluster == nil || m.deps.Cluster.NodeID() != "")
}

func (m *Manager) audioFallbackArgs(k audioFallbackKey) []any {
	var node string
	if m.deps.Cluster != nil {
		node = m.deps.Cluster.NodeID()
	}
	// Candidate identity does not establish that two nodes saw the same
	// source health or had access to the same provider and payload state.
	return []any{node, int64(k.key), k.profile, k.releaseID, k.scope.langs, k.scope.revision, k.scope.eligibility}
}

func (m *Manager) persistAudioFallback(ctx context.Context, k audioFallbackKey, now, exp time.Time) error {
	db := m.resume.db
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize cache writes across nodes before pruning. SQLite serializes
	// writers itself. The PostgreSQL lock still allows point reads.
	if store.DialectOf(db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE playback_audio_fallback IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO playback_audio_fallback (node_id, rating_key, profile, release_id, langs, revision, eligibility, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (node_id, rating_key, profile, release_id, langs, revision, eligibility)
		DO UPDATE SET expires_at = excluded.expires_at
		WHERE playback_audio_fallback.expires_at < excluded.expires_at`, append(m.audioFallbackArgs(k), exp.Unix())...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playback_audio_fallback WHERE expires_at <= ?`, now.Unix()); err != nil {
		return err
	}
	// The cap applies to the whole table, including rows from retired nodes.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM playback_audio_fallback
		WHERE (node_id, rating_key, profile, release_id, langs, revision, eligibility) IN (
			SELECT node_id, rating_key, profile, release_id, langs, revision, eligibility
			FROM playback_audio_fallback
			ORDER BY expires_at DESC, node_id, rating_key, profile, release_id, langs, revision, eligibility
			LIMIT ? OFFSET ?
		)`, int64(1<<63-1), audioFallbackMaxLen); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *Manager) cacheAudioFallback(k audioFallbackKey, now, exp time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.audioFallbacks == nil {
		m.audioFallbacks = map[audioFallbackKey]time.Time{}
	}
	if old, ok := m.audioFallbacks[k]; ok {
		if old.Before(exp) {
			m.audioFallbacks[k] = exp
		}
		return
	}
	if len(m.audioFallbacks) >= audioFallbackMaxLen {
		for existing, existingExp := range m.audioFallbacks {
			if !now.Before(existingExp) {
				delete(m.audioFallbacks, existing)
			}
		}
		if len(m.audioFallbacks) >= audioFallbackMaxLen {
			clear(m.audioFallbacks)
		}
	}
	m.audioFallbacks[k] = exp
}

func (m *Manager) audioFallbackCached(ctx context.Context, key core.RatingKey, profile string, scope audioFallbackScope, releaseID string) bool {
	if key == 0 || scope.langs == "" || scope.revision == "" || scope.eligibility == "" || releaseID == "" {
		return false
	}
	now := m.now()
	k := audioFallbackKey{key: key, profile: profile, releaseID: releaseID, scope: scope}
	m.mu.Lock()
	exp, ok := m.audioFallbacks[k]
	if ok && !now.Before(exp) {
		delete(m.audioFallbacks, k)
		ok = false
	}
	m.mu.Unlock()
	if ok || !m.hasAudioFallbackDB() {
		return ok
	}

	ctx, cancel := context.WithTimeout(ctx, audioFallbackReadTimeout)
	defer cancel()
	var expUnix int64
	err := m.resume.db.QueryRowContext(ctx, `
		SELECT expires_at FROM playback_audio_fallback
		WHERE node_id = ? AND rating_key = ? AND profile = ? AND release_id = ?
		  AND langs = ? AND revision = ? AND eligibility = ? AND expires_at > ?`,
		append(m.audioFallbackArgs(k), now.Unix())...,
	).Scan(&expUnix)
	exp = time.Unix(expUnix, 0)
	now = m.now()
	if err != nil || !now.Before(exp) {
		return false
	}
	m.cacheAudioFallback(k, now, exp)
	return true
}
