package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

// A device's declared playback caps decide what a detail page warms
// (WarmDetail) and plans (DetailPlan). Kept only in memory, every restart
// left each device's first detail page with no warm-up until it played
// again; Emby, which has no inferred-caps fallback, never warmed at all.
// The declaration is stored per viewer, surface and device with the same
// playCapsTTL, and read back when memory has none.
func init() {
	store.Register("sessions_play_caps", 1, `CREATE TABLE sessions_play_caps (
		viewer_id BIGINT NOT NULL,
		protocol TEXT NOT NULL,
		device_id TEXT NOT NULL,
		caps TEXT NOT NULL,
		updated_at BIGINT NOT NULL,
		PRIMARY KEY (viewer_id, protocol, device_id)
	);
	CREATE INDEX sessions_play_caps_updated ON sessions_play_caps(updated_at);`)
	store.Register("sessions_play_caps", 2, `ALTER TABLE sessions_play_caps ADD COLUMN failed_video TEXT NOT NULL DEFAULT '{}';`)
	// Legacy observations have no failure timestamp; updated_at tracks the
	// declaration and may have been refreshed long after the failure.
	store.Register("sessions_play_caps", 3, `UPDATE sessions_play_caps SET failed_video='{}' WHERE failed_video<>'{}';`)
	store.Register("sessions_play_caps", 4, `ALTER TABLE sessions_play_caps ADD COLUMN failure_caps TEXT NOT NULL DEFAULT '';
	UPDATE sessions_play_caps SET failed_video='{}' WHERE failed_video<>'{}';`)
	store.RegisterViewerTable("sessions_play_caps", "sessions_play_caps", "viewer_id", store.ViewerMergeMove, "protocol", "device_id")
}

// playCapsRewrite bounds how stale the stored declaration's time may be
// while the same declaration keeps arriving; a changed one is written at
// once. Reads apply playCapsTTL to the stored time.
const playCapsRewrite = time.Hour

// maxStoredPlayCaps bounds one stored declaration.
const maxStoredPlayCaps = 64 << 10

// storedPlayCaps is the declaration with the fields ClientCaps keeps out of
// JSON, so a stored declaration profiles exactly like the remembered one.
type storedPlayCaps struct {
	Caps                      core.ClientCaps        `json:"caps"`
	StaticRead                bool                   `json:"staticRead,omitempty"`
	DVProfilesForced          bool                   `json:"dvProfilesForced,omitempty"`
	ForcedOverrideApplied     bool                   `json:"forcedOverrideApplied,omitempty"`
	OwnerPlayback             core.OwnerPlaybackCaps `json:"ownerPlayback"`
	BroadcastBitrateKbps      int                    `json:"broadcastBitrateKbps,omitempty"`
	BroadcastLastResort       bool                   `json:"broadcastLastResort,omitempty"`
	BroadcastExclude          []string               `json:"broadcastExclude,omitempty"`
	BroadcastReadyRelease     string                 `json:"broadcastReadyRelease,omitempty"`
	NativeBrowserLiveHLS      bool                   `json:"nativeBrowserLiveHLS,omitempty"`
	MaxHeightSource           string                 `json:"maxHeightSource,omitempty"`
	DeviceMaxHeight           int                    `json:"deviceMaxHeight,omitempty"`
	DeviceMaxHeightCaptured   bool                   `json:"deviceMaxHeightCaptured,omitempty"`
	QualityRuleMaxHeight      int                    `json:"qualityRuleMaxHeight,omitempty"`
	QualityRuleMaxBitrateKbps int                    `json:"qualityRuleMaxBitrateKbps,omitempty"`
	UploadBudgetCapKbps       int                    `json:"uploadBudgetCapKbps,omitempty"`
}

func packPlayCaps(c core.ClientCaps) storedPlayCaps {
	return storedPlayCaps{Caps: c, StaticRead: c.StaticRead, DVProfilesForced: c.DVProfilesForced, ForcedOverrideApplied: c.ForcedOverrideApplied,
		OwnerPlayback: c.OwnerPlayback, BroadcastBitrateKbps: c.BroadcastBitrateKbps, BroadcastLastResort: c.BroadcastLastResort, BroadcastExclude: c.BroadcastExclude, BroadcastReadyRelease: c.BroadcastReadyRelease,
		NativeBrowserLiveHLS: c.NativeBrowserLiveHLS, MaxHeightSource: c.MaxHeightSource, DeviceMaxHeight: c.DeviceMaxHeight, DeviceMaxHeightCaptured: c.DeviceMaxHeightCaptured,
		QualityRuleMaxHeight: c.QualityRuleMaxHeight, QualityRuleMaxBitrateKbps: c.QualityRuleMaxBitrateKbps, UploadBudgetCapKbps: c.UploadBudgetCapKbps}
}

func (s storedPlayCaps) unpack() core.ClientCaps {
	c := s.Caps
	c.StaticRead, c.DVProfilesForced, c.ForcedOverrideApplied = s.StaticRead, s.DVProfilesForced, s.ForcedOverrideApplied
	c.OwnerPlayback = s.OwnerPlayback
	c.BroadcastLastResort = s.BroadcastLastResort
	c.BroadcastBitrateKbps, c.BroadcastExclude, c.BroadcastReadyRelease = s.BroadcastBitrateKbps, s.BroadcastExclude, s.BroadcastReadyRelease
	c.NativeBrowserLiveHLS, c.MaxHeightSource = s.NativeBrowserLiveHLS, s.MaxHeightSource
	c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = s.DeviceMaxHeight, s.DeviceMaxHeightCaptured
	c.QualityRuleMaxHeight, c.QualityRuleMaxBitrateKbps, c.UploadBudgetCapKbps = s.QualityRuleMaxHeight, s.QualityRuleMaxBitrateKbps, s.UploadBudgetCapKbps
	return c
}

// Only device declarations belong here. Per-play quality and network or
// owner limits can change between two requests from the same installation.
func startupCapsIdentity(c core.ClientCaps) string {
	height := c.MaxHeight
	if c.DeviceMaxHeightCaptured {
		height = c.DeviceMaxHeight
	}
	data, _ := json.Marshal(core.ClientCaps{
		Product: c.Product, Version: c.Version, Platform: c.Platform, PlatformVersion: c.PlatformVersion,
		MaxHeight:   height,
		VideoCodecs: c.VideoCodecs, AudioCodecs: c.AudioCodecs, SubtitleCodecs: c.SubtitleCodecs,
		Containers: c.Containers, HLSContainers: c.HLSContainers,
		TranscodeVideoCodecs: c.TranscodeVideoCodecs, TranscodeAudioCodecs: c.TranscodeAudioCodecs,
		TranscodeAACMaxChannels: c.TranscodeAACMaxChannels, AudioLimits: c.AudioLimits,
		VideoProfiles: c.VideoProfiles, VideoLevels: c.VideoLevels, Profiles: c.Profiles,
		HDR10: c.HDR10, ExplicitNoHDR: c.ExplicitNoHDR, HDRFormats: c.HDRFormats,
		DolbyVision: c.DolbyVision, DolbyVisionBaseOnly: c.DolbyVisionBaseOnly,
		DVProfiles: c.DVProfiles, DVProfilesExplicit: c.DVProfilesExplicit, DVProfileVariants: c.DVProfileVariants,
	})
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (b *Broker) playCapsLog() *slog.Logger {
	if b.deps.Logger != nil {
		return b.deps.Logger
	}
	return slog.Default()
}

// persistPlayCaps writes one device's declaration. It is best effort: a
// failed write only costs the first warm-up after a restart.
func (b *Broker) persistPlayCaps(ctx context.Context, key deviceKey, caps core.ClientCaps, at time.Time) {
	if b.deps.DB == nil {
		return
	}
	identity := startupCapsIdentity(caps)
	write := func(ctx context.Context) error {
		b.playCapsWriteMu.Lock()
		defer b.playCapsWriteMu.Unlock()
		b.mu.Lock()
		current, ok := b.playCapsByDevice[key]
		b.mu.Unlock()
		if ok {
			if current.failureIdentity != identity || !current.stored.Equal(at) {
				return nil // The queued declaration was superseded locally.
			}
			return b.writePlayCaps(ctx, key, current.caps, at, identity)
		}
		return b.writePlayCaps(ctx, key, caps, at, identity)
	}
	if b.deliveryWrites != nil {
		// Check and enqueue under the same lock so an older caller cannot
		// replace the newer declaration in the outbox.
		b.mu.Lock()
		current := b.playCapsByDevice[key]
		if current.failureIdentity == identity && current.stored.Equal(at) {
			b.deliveryWrites.Enqueue("play-caps/"+strconv.FormatInt(key.viewer, 10)+"/"+string(key.protocol)+"/"+key.device, write)
		}
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := write(ctx); err != nil {
		b.playCapsLog().Warn("play caps not stored", "protocol", key.protocol, "err", err)
	}
}

// writePlayCaps also recognizes a declaration fingerprint from before
// request-specific fields were removed from the identity.
func (b *Broker) writePlayCaps(ctx context.Context, key deviceKey, caps core.ClientCaps, at time.Time, identity string) error {
	data, err := json.Marshal(packPlayCaps(caps))
	if err != nil || len(data) > maxStoredPlayCaps {
		return err
	}
	var previous, declaration string
	err = b.deps.DB.QueryRowContext(ctx, `SELECT failure_caps,caps FROM sessions_play_caps
		WHERE viewer_id=? AND protocol=? AND device_id=? AND failed_video<>'{}' AND failure_caps<>?`,
		key.viewer, string(key.protocol), key.device, identity).Scan(&previous, &declaration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	compatible := previous != "" && storedStartupCapsIdentity(declaration) == identity
	_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at,failure_caps) VALUES(?,?,?,?,?,?)
		ON CONFLICT(viewer_id,protocol,device_id) DO UPDATE SET caps=excluded.caps,updated_at=excluded.updated_at,
		failed_video=CASE WHEN sessions_play_caps.failure_caps=excluded.failure_caps
			OR (?=1 AND sessions_play_caps.failure_caps=? AND sessions_play_caps.caps=?) THEN sessions_play_caps.failed_video ELSE '{}' END,
		failure_caps=excluded.failure_caps
		WHERE sessions_play_caps.updated_at<=excluded.updated_at`,
		key.viewer, string(key.protocol), key.device, string(data), at.UnixMilli(), identity, compatible, previous, declaration)
	return err
}

func storedStartupCapsIdentity(data string) string {
	var stored storedPlayCaps
	if json.Unmarshal([]byte(data), &stored) != nil {
		return ""
	}
	return startupCapsIdentity(stored.unpack())
}

// loadPlayCaps reads one device's stored declaration within playCapsTTL.
func (b *Broker) loadPlayCaps(ctx context.Context, key deviceKey) (core.ClientCaps, time.Time, bool) {
	if b.deps.DB == nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	started := time.Now()
	var data string
	var updated int64
	err := b.deps.DB.QueryRowContext(ctx, `SELECT caps,updated_at FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
		key.viewer, string(key.protocol), key.device).Scan(&data, &updated)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	at := time.UnixMilli(updated)
	age := b.deps.Now().Sub(at)
	if age > playCapsTTL || age < -time.Minute {
		return core.ClientCaps{}, time.Time{}, false
	}
	var stored storedPlayCaps
	if json.Unmarshal([]byte(data), &stored) != nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	b.playCapsLog().Info("play caps loaded from database", "protocol", key.protocol, "age_ms", age.Milliseconds(),
		"duration_ms", time.Since(started).Milliseconds())
	return stored.unpack(), at, true
}

const (
	startupFailureTTL       = 24 * time.Hour
	maxStartupVideoFailures = 16
)

type startupExpiryLogKey struct {
	device deviceKey
	name   string
	at     int64
}

type startupVideoFailure struct {
	Height int   `json:"height"`
	At     int64 `json:"at"`
}

func (f startupVideoFailure) current(now time.Time) bool {
	age := now.Sub(time.UnixMilli(f.At))
	return f.Height > 0 && age < startupFailureTTL && age >= -time.Minute
}

// Expiry is read-only. Remember logged expirations in a bounded process
// cache so repeated decisions do not each produce a log line.
func (b *Broker) logStartupVideoExpiry(key deviceKey, name string, f startupVideoFailure, now time.Time) {
	if f.Height <= 0 || now.Sub(time.UnixMilli(f.At)) < startupFailureTTL {
		return
	}
	logKey := startupExpiryLogKey{device: key, name: name, at: f.At}
	b.mu.Lock()
	if b.startupExpiryLogs == nil {
		b.startupExpiryLogs = lru.New(lru.Options[startupExpiryLogKey, struct{}]{MaxEntries: maxRememberedPlayCaps * maxStartupVideoFailures})
	}
	_, logged := b.startupExpiryLogs.Get(logKey)
	if !logged {
		b.startupExpiryLogs.Add(logKey, struct{}{})
	}
	b.mu.Unlock()
	if !logged {
		b.logStartupVideoObservation("Startup video failure expired", key, name, f.Height, "24-hour limit")
	}
}

func (b *Broker) logStartupVideoObservation(message string, key deviceKey, name string, height int, reason string) {
	b.playCapsLog().Info(message, "protocol", key.protocol, "viewer", key.viewer, "device", key.device,
		"entry", name, "height", height, "reason", reason)
}

func (b *Broker) startupVideoFailuresForVersion(ctx context.Context, key deviceKey, prefix, version string) map[string]int {
	b.mu.Lock()
	entry := b.playCapsByDevice[key]
	b.mu.Unlock()
	var observations map[string]startupVideoFailure
	if b.deps.DB == nil {
		observations = entry.failedVideo
	} else {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var data, identity, declaration string
		if err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video,failure_caps,caps FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=? AND failed_video<>'{}'`,
			key.viewer, string(key.protocol), key.device).Scan(&data, &identity, &declaration); err != nil {
			return nil
		}
		if entry.failureIdentity != "" && entry.failureIdentity != identity && entry.failureIdentity != storedStartupCapsIdentity(declaration) {
			return nil // A changed declaration is still being persisted.
		}
		if entry.failureIdentity == "" {
			var stored storedPlayCaps
			if json.Unmarshal([]byte(declaration), &stored) != nil {
				return nil
			}
			entry.caps = stored.Caps
		}
		if json.Unmarshal([]byte(data), &observations) != nil {
			return nil
		}
	}
	if version != "" && entry.caps.Version != version {
		return nil
	}
	now := b.deps.Now()
	failed := make(map[string]int, len(observations))
	for name, observation := range observations {
		codec, matches := strings.CutPrefix(name, prefix)
		if !observation.current(now) {
			b.logStartupVideoExpiry(key, name, observation, now)
		} else if matches && !strings.Contains(codec, "/") {
			failed[codec] = observation.Height
		}
	}
	return failed
}

func (b *Broker) rememberStartupVideoFailure(ctx context.Context, s *brokerSession, prefix, codec string, height int, reasons ...string) {
	if len(codec) > 32 {
		return
	}
	name := prefix + codec
	now := b.deps.Now()
	var expired map[string]startupVideoFailure
	stored := b.updateStartupVideoFailures(ctx, s, true, func(failed map[string]startupVideoFailure) bool {
		expired = nil // The compare-and-swap may rerun this callback.
		maps.DeleteFunc(failed, func(key string, f startupVideoFailure) bool {
			if f.current(now) {
				return false
			}
			if expired == nil {
				expired = make(map[string]startupVideoFailure)
			}
			expired[key] = f
			return true
		})
		if previous := failed[name]; previous.Height > 0 && previous.Height <= height {
			return false // Keep the original expiry when this adds no new evidence.
		}
		if failed[name].Height == 0 && len(failed) >= maxStartupVideoFailures {
			if prefix == "" {
				return false
			}
			// Replace the oldest observation so fresh retry evidence is
			// accepted even after several other titles failed.
			var oldest string
			for key, observation := range failed {
				if oldest == "" || observation.At < failed[oldest].At {
					oldest = key
				}
			}
			delete(failed, oldest)
		}
		failed[name] = startupVideoFailure{Height: height, At: now.UnixMilli()}
		return true
	})
	if stored {
		key := deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID}
		for name, f := range expired {
			b.logStartupVideoExpiry(key, name, f, now)
		}
		reason := "startup failure"
		if len(reasons) > 0 {
			reason = reasons[0]
		}
		b.logStartupVideoObservation("Startup video failure stored", key, name, height, reason)
	}
}

func (b *Broker) clearStartupVideoFailure(ctx context.Context, s *brokerSession, codec string, height int, confirmedAt time.Time) {
	cleared := b.updateStartupVideoFailures(ctx, s, false, func(failed map[string]startupVideoFailure) bool {
		f := failed[codec]
		if !f.current(b.deps.Now()) || height < f.Height || confirmedAt.UnixMilli() <= f.At {
			return false
		}
		delete(failed, codec)
		return true
	})
	if cleared {
		b.logStartupVideoObservation("Startup video failure cleared", deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID},
			codec, height, "playback advanced")
	}
}

func (b *Broker) updateStartupVideoFailures(ctx context.Context, s *brokerSession, create bool, update func(map[string]startupVideoFailure) bool) bool {
	if s.public.Device.ID == "" || len(s.public.Device.ID) > 1024 {
		return false
	}
	key := deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID}
	if b.deps.DB != nil && create {
		b.playCapsWriteMu.Lock()
		defer b.playCapsWriteMu.Unlock()
	}
	b.mu.Lock()
	entry, exists := b.playCapsByDevice[key]
	if entry.failureIdentity != "" && ((s.caps.Version != "" && entry.caps.Version != s.caps.Version) ||
		(!entry.changed.IsZero() && !s.public.StartedAt.IsZero() && s.public.StartedAt.Before(entry.changed))) {
		b.mu.Unlock()
		return false
	}
	if b.deps.DB == nil {
		defer b.mu.Unlock()
		if entry.failureIdentity == "" {
			entry.caps.Version = s.caps.Version
		}
		if b.playCapsByDevice == nil {
			b.playCapsByDevice = make(map[deviceKey]rememberedPlayCaps)
		}
		if !exists && (!create || len(b.playCapsByDevice) >= maxRememberedPlayCaps) {
			return false
		}
		entry.failedVideo = maps.Clone(entry.failedVideo)
		if entry.failedVideo == nil {
			entry.failedVideo = make(map[string]startupVideoFailure)
		}
		if update(entry.failedVideo) {
			if entry.at.IsZero() {
				entry.at = b.deps.Now()
			}
			b.playCapsByDevice[key] = entry
			return true
		}
		return false
	}
	at := b.deps.Now()
	b.mu.Unlock()
	// A startup failure is evidence the device's next start depends on, and
	// it often arrives as the player gives up. Record it however long a busy
	// database takes: detached from the request, bounded by the broker.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(b.lifetime(), cancel)()
	caps := s.caps
	if entry.failureIdentity != "" {
		caps = entry.caps
	}
	changed, err := b.persistStartupVideoFailures(ctx, key, caps, entry.failureIdentity, entry.stored, at, create, update)
	if err != nil {
		b.playCapsLog().Warn("playback decoder observation could not be updated", "protocol", key.protocol, "err", err)
	}
	return changed
}

func (b *Broker) persistStartupVideoFailures(ctx context.Context, key deviceKey, caps core.ClientCaps, identity string, declared, at time.Time, create bool, update func(map[string]startupVideoFailure) bool) (bool, error) {
	if create {
		data, err := json.Marshal(packPlayCaps(caps))
		if err != nil || len(data) > maxStoredPlayCaps {
			return false, err
		}
		insertedAt := declared
		if insertedAt.IsZero() {
			insertedAt = at
		}
		_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at,failure_caps)
			VALUES(?,?,?,?,?,?) ON CONFLICT(viewer_id,protocol,device_id) DO NOTHING`, key.viewer, string(key.protocol), key.device, string(data), insertedAt.UnixMilli(), startupCapsIdentity(caps))
		if err != nil {
			return false, err
		}
	}
	// Compare and swap protects concurrent observations on different nodes.
	for {
		var previous, currentIdentity, declaration string
		err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video,failure_caps,caps FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=? AND (?=1 OR failed_video<>'{}')`,
			key.viewer, string(key.protocol), key.device, create).Scan(&previous, &currentIdentity, &declaration)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if identity != "" && identity != currentIdentity && identity != storedStartupCapsIdentity(declaration) {
			if !create || declared.IsZero() {
				return false, nil
			}
			// A retry must see the observation immediately even when the
			// declaration is still in the delivery outbox.
			if err := b.writePlayCaps(ctx, key, caps, declared, identity); err != nil {
				return false, err
			}
			declared = time.Time{}
			continue
		}
		var stored storedPlayCaps
		if caps.Version != "" && (json.Unmarshal([]byte(declaration), &stored) != nil || stored.Caps.Version != caps.Version) {
			return false, nil
		}
		failed := make(map[string]startupVideoFailure)
		if err := json.Unmarshal([]byte(previous), &failed); err != nil {
			return false, err
		}
		if !update(failed) {
			return false, nil
		}
		data, err := json.Marshal(failed)
		if err != nil {
			return false, err
		}
		// Failure observations keep their row alive even when the client did
		// not recently send another declaration.
		updated := at.UnixMilli()
		result, err := b.deps.DB.ExecContext(ctx, `UPDATE sessions_play_caps SET failed_video=?,
			updated_at=CASE WHEN ?=1 AND updated_at<? THEN ? ELSE updated_at END
			WHERE viewer_id=? AND protocol=? AND device_id=? AND failed_video=? AND failure_caps=?`,
			string(data), create, updated, updated, key.viewer, string(key.protocol), key.device, previous, currentIdentity)
		if err != nil {
			return false, err
		}
		if rows, err := result.RowsAffected(); err != nil || rows > 0 {
			return rows > 0, err
		}
	}
}
