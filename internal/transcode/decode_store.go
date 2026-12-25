package transcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("transcode", 1, `CREATE TABLE transcode_decode_caps (
 build TEXT NOT NULL, source TEXT NOT NULL, supported INTEGER NOT NULL,
 reason TEXT NOT NULL, PRIMARY KEY(build, source));`)
	store.Register("transcode", 2, `
 ALTER TABLE transcode_decode_caps ADD COLUMN retry_at BIGINT NOT NULL DEFAULT 0;
 ALTER TABLE transcode_decode_caps ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;`)
}

type capabilityRetry struct {
	at       time.Time
	attempts int
}

// Build bytes distinguish differently patched FFmpeg
// binaries with the same version.
func (c *decodeProbeCache) identifyBuild() {
	c.identifyBuildFor(c.ctx)
}

func (c *decodeProbeCache) identifyBuildFor(ctx context.Context) {
	if c.db == nil {
		return
	}
	var identity string
	if c.identity != nil {
		identity = c.identity(ctx)
		if identity == "" {
			return // Never persist against an unverified device identity.
		}
	}
	if build := capabilityBinaryHash(c.ffmpeg); build != "" {
		c.mu.Lock()
		c.build = build
		c.deviceIdentity = identity
		c.mu.Unlock()
	}
}

func capabilityBinaryHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Version 4 retires all results written by the runtime-rejection logic.
// Keep the measurement version independent of Ether releases and key formats.
const decodeProbeVersion = 4
const capabilityKeyFormat = "hardware"

func (c *decodeProbeCache) storeKey(k decodeKey) string {
	if k.codec == "av1" && !c.encoders["libaom-av1"] && c.encoders["libsvtav1"] {
		return capabilityStoreKey(c.node, c.deviceIdentity, k, "libsvtav1")
	}
	return capabilityStoreKey(c.node, c.deviceIdentity, k)
}

func capabilityStoreKey(node, deviceIdentity string, k decodeKey, extra ...any) string {
	key := []any{capabilityKeyFormat, decodeProbeVersion, node, deviceIdentity,
		k.operation, k.variant, k.accel, k.device, k.codec, k.profile, k.pixel, k.depth}
	key = append(key, extra...)
	b, _ := json.Marshal(key)
	return string(b)
}

func (c *decodeProbeCache) loadResult(k decodeKey) (bool, string, capabilityRetry, bool) {
	var retry capabilityRetry
	if c.db == nil || c.build == "" {
		return false, "", retry, false
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	var supported int
	var reason string
	var retryAt int64
	err := c.db.QueryRowContext(ctx, `SELECT supported, reason, retry_at, attempts FROM transcode_decode_caps WHERE build=? AND source=?`, c.build, c.storeKey(k)).Scan(&supported, &reason, &retryAt, &retry.attempts)
	if err != nil {
		return false, "", capabilityRetry{}, false
	}
	retry.at = time.Unix(retryAt, 0)
	ok := supported != 0
	return ok, "stored: " + reason, retry, ok || c.now().Before(retry.at)
}

func (c *decodeProbeCache) saveResult(k decodeKey, ok bool, reason string, retry capabilityRetry) {
	if c.db == nil || c.build == "" {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	supported := 0
	if ok {
		supported = 1
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO transcode_decode_caps(build, source, supported, reason, retry_at, attempts) VALUES(?,?,?,?,?,?) ON CONFLICT(build, source) DO UPDATE SET supported=excluded.supported, reason=excluded.reason, retry_at=excluded.retry_at, attempts=excluded.attempts`,
		c.build, c.storeKey(k), supported, strings.TrimPrefix(reason, "stored: "), retry.at.Unix(), retry.attempts)
	if err != nil && c.log != nil && c.ctx.Err() == nil {
		c.log.Warn("hardware capability persistence failed", "error", err)
	}
}

// Called under mu.
func (c *decodeProbeCache) logResult(k decodeKey, ok bool, reason string) {
	if previous, exists := c.logged[k]; exists && previous == ok {
		return
	}
	c.logged[k] = ok
	if c.log != nil {
		message := "hardware decode capability"
		if k.operation != "" {
			message = "hardware tone-map capability"
			if k.accel == AccelQSV && !ok {
				c.log.Warn("QSV hardware HDR tone-mapping unavailable; keeping software tone-mapping",
					"device", k.device, "reason", reason, "ffmpegBuild", c.build)
				return
			}
		}
		c.log.Info(message, "enabled", ok, "reason", reason,
			"accel", k.accel, "device", k.device, "codec", k.codec, "profile", k.profile,
			"pixelFormat", k.pixel, "bitDepth", k.depth, "ffmpegBuild", c.build)
	}
}

func capabilityMethod(reason string) string {
	method, _, _ := strings.Cut(strings.TrimPrefix(reason, "stored: "), ":")
	return method
}
