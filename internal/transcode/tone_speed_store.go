package transcode

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("transcode", 5, `CREATE TABLE transcode_tone_speed (
 build TEXT NOT NULL, device_scope TEXT NOT NULL,
 source_range TEXT NOT NULL, encoder TEXT NOT NULL, ten_bit BOOLEAN NOT NULL, full_range BOOLEAN NOT NULL,
 input_height INTEGER NOT NULL, output_height INTEGER NOT NULL, fps DOUBLE PRECISION NOT NULL,
 gpu_method TEXT NOT NULL, cpu_factor DOUBLE PRECISION NOT NULL, gpu_factor DOUBLE PRECISION NOT NULL,
 software_decode BOOLEAN NOT NULL, hardware_scale BOOLEAN NOT NULL,
 PRIMARY KEY(build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps));`)
}

func toneSpeedScope(cache *decodeProbeCache, hw core.HWAccel, f features) string {
	// Use the same hardware identity as decode probes and keep independently
	// measured scaling options apart.
	// Earlier versions could store estimated rates from timed-out routes.
	variant := "v2"
	if hw.Name == AccelVAAPI && amdVAAPIMain10Unsafe(vaapiDevice(hw)) {
		variant += ":uhd-software-decode"
	}
	if hw.NoGPUScale {
		variant += ":cpu-scale"
	}
	if hw.Name == AccelVAAPI && vaapiVulkanDirectCandidate(f, hw) {
		// Copied Vulkan measurements do not describe the direct interop graph.
		variant += ":vulkan-direct"
	}
	return cache.storeKey(decodeKey{operation: "tone-speed", accel: hw.Name, device: hw.Device, variant: variant})
}

func (c *vaapiSpeedCache) loadStored(ctx context.Context, cache *decodeProbeCache) {
	if cache == nil || cache.db == nil || cache.retestAll {
		return
	}
	// Keep the identity lookup demand-only on installations with no saved
	// measurements. This startup path does not run any route calibration.
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	var found int
	err := cache.db.QueryRowContext(read, `SELECT 1 FROM transcode_tone_speed LIMIT 1`).Scan(&found)
	cancel()
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		c.logStoreError(ctx, "load", err)
		return
	}
	cache.buildOnce.Do(cache.identifyBuild)
	if cache.build == "" {
		return
	}
	read, cancel = context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := cache.db.QueryContext(read, `SELECT source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
 gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale
 FROM transcode_tone_speed WHERE build=? AND device_scope=?`, cache.build, toneSpeedScope(cache, c.hw.hw, c.hw.feat))
	if err != nil {
		c.logStoreError(ctx, "load", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key vaapiSpeedKey
		result := vaapiSpeedResult{restored: true}
		err := rows.Scan(&key.source, &key.encoder, &key.tenBit, &key.full, &key.input, &key.output, &key.fps,
			&result.method, &result.cpu, &result.gpu, &result.softwareDecode, &result.cpuScale)
		if err != nil {
			c.logStoreError(ctx, "load", err)
			continue
		}
		done := make(chan struct{})
		close(done)
		c.mu.Lock()
		if c.runs[key] == nil {
			c.runs[key] = &vaapiSpeedEntry{done: done, result: result}
			c.m.hardwareSpeedRevision.Add(1)
			if c.m.opts.hardwareCachePath != "" {
				if higher, ok := higherToneSpeedKey(key, result); ok && c.runs[higher] == nil {
					c.observeLocked(higher)
				}
			}
		}
		c.mu.Unlock()
	}
	c.logStoreError(ctx, "load", rows.Err())
}

func (c *vaapiSpeedCache) saveMeasurement(key vaapiSpeedKey, result vaapiSpeedResult) {
	st := c.state()
	cache, ok := st.feat.decode.(*decodeProbeCache)
	if !ok || cache.db == nil {
		return
	}
	cache.buildOnce.Do(cache.identifyBuild)
	if cache.build == "" || !result.current(st) {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	// A flag is bound as 0 or 1, which a boolean column of PostgreSQL refuses.
	_, err := cache.db.ExecContext(ctx, `INSERT INTO transcode_tone_speed (
 build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
 gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale)
 VALUES (?,?,?,?,?=1,?=1,?,?,?,?,?,?,?=1,?=1)
 ON CONFLICT (build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps)
 DO UPDATE SET gpu_method=excluded.gpu_method, cpu_factor=excluded.cpu_factor, gpu_factor=excluded.gpu_factor,
 software_decode=excluded.software_decode, hardware_scale=excluded.hardware_scale`,
		cache.build, toneSpeedScope(cache, st.hw, st.feat), key.source, key.encoder, key.tenBit, key.full, key.input, key.output, key.fps,
		result.method, result.cpu, result.gpu, result.softwareDecode, result.cpuScale)
	c.logStoreError(c.ctx, "save", err)
}

func (c *vaapiSpeedCache) logStoreError(ctx context.Context, operation string, err error) {
	if err != nil && ctx.Err() == nil && c.m.log != nil {
		c.m.log.Warn("tone-map speed persistence failed", "operation", operation, "accel", c.hw.hw.Name, "err", err)
	}
}
