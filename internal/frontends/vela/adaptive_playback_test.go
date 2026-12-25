package vela

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	brokersessions "github.com/braedonsaunders/ether/internal/sessions"
)

type adaptiveOutputFixture struct {
	outputFixture
	cap     atomic.Int64
	opening string
}

func (f *adaptiveOutputFixture) AdaptiveRungs() []core.HLSRung {
	if cap := f.cap.Load(); cap > 0 {
		return frontend.AdaptiveRungsAtOrBelow(f.rungs, int(cap))
	}
	return f.rungs
}

func (f *adaptiveOutputFixture) AdaptiveBitrateLimit() int { return int(f.cap.Load()) }

func (f *adaptiveOutputFixture) PreferredOpeningRenditionID() string { return f.opening }

func TestAdaptivePlanReportsPreferredRendition(t *testing.T) {
	output := &adaptiveOutputFixture{opening: "720p-hdr", outputFixture: outputFixture{rungs: []core.HLSRung{
		{ID: "base", Bandwidth: 40_000_000, Width: 3840, Height: 2160, DynamicRange: "hdr10", Codec: "hevc"},
		{ID: "720p-hdr", Bandwidth: 6_000_000, Width: 1280, Height: 720, DynamicRange: "hdr10", Codec: "hevc"},
	}}}
	sessions := &frontendtest.Sessions{TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true }}
	i := &instance{host: frontend.Host{Sessions: sessions}}
	path := object{"transport": "hls", "url": "/sessions/media/id/grant/master.m3u8?start=opening"}
	s := &playSession{plan: object{"paths": []object{path}}}
	s.client.Features.AdaptiveHLS = true
	i.refreshOutput(t.Context(), "id", s)
	if path["adaptive"] != true || path["initialRenditionId"] != output.opening {
		t.Fatalf("adaptive plan did not advertise the preferred rendition: %+v", path)
	}
}

func TestVelaAdaptivePlaybackPaths(t *testing.T) {
	const reportedTitle = "000000000000000100038d7ea4cf6b8a"
	for _, route := range []string{"fresh", "resume_source", "source_below_4k", "remembered_choice", "original", "original_switch", "original_version", "original_no_hls", "original_hdr", "original_local_copy", "original_no_transcoding", "original_gate_error", "original_gate_recovers", "original_auto", "original_stall", "original_waits", "original_windows", "original_windows_slow", "original_windows_kept", "original_windows_start", "original_windows_hiccup", "original_windows_failed", "original_windows_failed_no_hls"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			original := strings.HasPrefix(route, "original")
			output := &adaptiveOutputFixture{outputFixture: outputFixture{rungs: []core.HLSRung{
				{ID: "base", Bandwidth: 6700000, Width: 1920, Height: 1080},
				{ID: "720p", Bandwidth: 4600000, Width: 1280, Height: 720},
				{ID: "480p", Bandwidth: 1800000, Width: 854, Height: 480},
			}}}
			var requests []frontend.StreamRequest
			hlsStarts := func() int {
				n := 0
				for _, req := range requests {
					if req.Format == frontend.StreamHLS {
						n++
					}
				}
				return n
			}
			sessions := frontendtest.Sessions{
				TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true },
				PlanFunc: func(_ context.Context, _ frontend.PlanRequest) (frontend.PlayPlan, error) {
					decision := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true}
					audio := "aac"
					if original {
						decision.Kind, decision.Reason = core.DecisionDirectPlay, "original_runtime"
						audio = "truehd"
					}
					plan := frontend.PlayPlan{ID: "plan", HLS: true, DirectStream: true, Transcoding: true, ETag: "edition", Decision: decision,
						Media: core.MediaInfo{Container: "mkv", Duration: time.Hour, BitrateKbps: 8000, Streams: []core.StreamInfo{
							{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
							{Type: "audio", Codec: audio, Channels: 2},
						}}}
					if route == "original_no_hls" {
						plan.HLS = false
					}
					if route == "resume_source" {
						plan.AutoSelectionReason = frontend.AutoResumeSource
					}
					if route == "source_below_4k" {
						plan.AutoSelectionReason = frontend.AutoSourceBelow4K
					}
					return plan, nil
				},
				OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
					return frontend.Session{ID: "session"}, nil
				},
				StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
					requests = append(requests, req)
					if req.Format == frontend.StreamDirect {
						return "/sessions/media/session/grant/file", nil
					}
					output.cap.Store(int64(req.AdaptiveMaxBitrate))
					return "/sessions/media/session/grant/master.m3u8", nil
				},
			}
			i := &instance{ctx: ctx, host: frontend.Host{Identity: identityFake{}, Sessions: sessions, Capabilities: frontendtest.Capabilities{}}, sessions: map[string]*playSession{}}
			// The broker's answer from decisions alone, asked once per offer.
			// Production wiring: the broker reaches Vela through its surface binding.
			gateCalls, gateReason := 0, map[string]string{
				"original_hdr": "dynamic_range_unavailable", "original_local_copy": "local_video_copy", "original_no_transcoding": "transcoding_disabled",
			}[route]
			var gateErr error
			gate := adaptiveGateSessions{sessionFake: sessions, calls: &gateCalls, reason: &gateReason, err: &gateErr}
			if route == "original_gate_error" || route == "original_gate_recovers" {
				gateErr = frontend.ErrNotAvailable
			}
			if original {
				i.host.Sessions = brokersessions.BindSurface(gate, "vela")
			}
			if route == "original_hdr" {
				// Track changes need the session's stream decision.
				i.host.Sessions = brokersessions.BindSurface(adaptiveTrackSessions{gate}, "vela")
			}
			if route == "original_version" {
				i.host.Sessions = brokersessions.BindSurface(adaptiveVersionSessions{gate}, "vela")
				i.host.Editions = &versionsEditionsFake{}
				i.host.VersionHandles = &versionsHandlesFake{}
				i.host.Experience = frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{}, frontend.ErrNotFound
				}}
			}
			call := func(handler http.HandlerFunc, payload object) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(payload)
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.SetPathValue("id", "session")
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", "device")
				r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(raw)))
				w := httptest.NewRecorder()
				handler(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("%v: %d %s", payload["kind"], w.Code, w.Body.String())
				}
				return w
			}
			c := object{"device": object{"id": "device", "platform": "android"}, "hls": true, "videoCodecs": []string{"h264", "hevc"},
				"audioCodecs": []string{"aac", "ac3", "eac3"}, "maxWidth": 1920, "maxHeight": 1080, "features": object{"adaptiveHLS": true}}
			if original {
				c["device"].(object)["platform"] = "ios"
				c["originalPlayback"] = object{"version": 1, "range": true, "demuxContainers": []string{"mkv"}, "videoDecoders": []string{"h264"}, "audioDecoders": []string{"truehd", "aac"}}
			}
			if strings.HasPrefix(route, "original_windows") {
				c["device"].(object)["platform"] = "windows"
				delete(c, "features")
			}
			payload := object{"titleId": reportedTitle, "positionSeconds": 90, "client": c}
			if route == "remembered_choice" {
				payload["versionId"] = "remembered"
			}
			if route == "remembered_choice" {
				i.host.Editions = &versionsEditionsFake{}
				i.host.VersionHandles = &versionsHandlesFake{}
				i.host.Experience = frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{}, frontend.ErrNotFound
				}}
			}
			initial := call(i.playback, payload)
			if !strings.Contains(initial.Body.String(), `"decisionReasonCode":`) {
				t.Fatal("playback plan omitted the delivery reason code")
			}
			if route == "resume_source" && !strings.Contains(initial.Body.String(), `"code":"resume_source"`) {
				t.Fatal("admitted Auto reason was omitted without a version menu")
			}
			if route == "source_below_4k" && !strings.Contains(initial.Body.String(), `"code":"source_below_4k","message":"Ether selected a source below 4K`) {
				t.Fatal("localized source fallback was omitted without a version menu")
			}
			s := i.sessions["session"]
			assertPaths := func() []object {
				t.Helper()
				s.mu.Lock()
				defer s.mu.Unlock()
				paths := s.outputSnapshot().plan["paths"].([]object)
				for _, path := range paths {
					if strings.HasPrefix(route, "original_windows") || path["transport"] != "hls" || path["adaptive"] == true {
						continue
					}
					why, _ := path["adaptiveUnavailable"].(object)
					if why["reason"] == nil || why["message"] == nil || why["message"] == "" {
						t.Fatalf("silent nonadaptive HLS path: %+v", path)
					}
				}
				return paths
			}
			paths := assertPaths()
			if strings.HasPrefix(route, "original_windows") {
				// These apps and Vela for Mac do not adapt themselves. They get a fixed quality.
				s.mu.Lock()
				s.qualityRungs = map[string]string{"quality-720p": "720p", "quality-480p": "480p"}
				for _, rung := range output.rungs[1:] {
					s.plan["paths"] = append(s.plan["paths"].([]object), object{
						"id": "quality-" + rung.ID, "kind": "transcode", "transport": "hls", "readiness": "on-demand",
						"quality": qualityTarget(rung),
					})
				}
				s.canHandoff = route != "original_windows_kept"
				s.mu.Unlock()
				if route == "original_windows_start" || route == "original_windows_hiccup" {
					// The film needs five seconds for its first bytes, or it stops
					// once, and the player has measured next to nothing meanwhile.
					states := []string{"buffering", "buffering"}
					if route == "original_windows_hiccup" {
						states = []string{"buffering", "playing", "buffering", "playing"}
					}
					for n, state := range states {
						if n > 0 {
							s.mu.Lock()
							d := &s.directDelivery
							for _, at := range []*time.Time{&d.buffering, &d.previousBuffer, &d.stalls[1], &d.stalls[2], &d.observed} {
								if !at.IsZero() {
									*at = at.Add(-2500 * time.Millisecond * time.Duration(3-min(n, 2)))
								}
							}
							s.mu.Unlock()
						}
						observation := object{"sourceGeneration": 1, "seekGeneration": 1, "sequence": n + 1, "positionSeconds": 90, "state": state, "selectedPathId": "primary"}
						if state == "buffering" {
							observation["throughputBps"] = 400000
						}
						call(i.observe, observation)
					}
					if path := selectedPlaybackPath(s.plan, assertPaths()); path["id"] != "primary" || len(requests) != 1 {
						t.Fatalf("the film goes on as %s for good", path["id"])
					}
					return
				}
				if strings.HasPrefix(route, "original_windows_failed") {
					// The player gives up while it has measured next to nothing.
					// It keeps the film's own picture where that is possible.
					want := "fallback-hls"
					if route == "original_windows_failed_no_hls" {
						want = "quality-480p"
						s.mu.Lock()
						for _, path := range s.plan["paths"].([]object) {
							if path["id"] == "fallback-hls" {
								path["readiness"] = "unavailable"
							}
						}
						s.mu.Unlock()
					}
					call(i.observe, object{"sourceGeneration": 1, "seekGeneration": 1, "sequence": 1, "positionSeconds": 257, "state": "buffering", "selectedPathId": "primary",
						"throughputBps": 400000, "error": object{"class": "decoder", "message": "no decoder"}})
					if path := selectedPlaybackPath(s.plan, assertPaths()); path["id"] != want {
						t.Fatalf("the film goes on as %s, want %s", path["id"], want)
					}
					return
				}
				var log bytes.Buffer
				defer slog.SetDefault(slog.Default())
				slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
				for n, state := range []string{"buffering", "playing", "buffering", "playing", "buffering", "playing", "buffering"} {
					if s.source != 1 {
						break
					}
					observation := object{"sourceGeneration": 1, "seekGeneration": 1, "sequence": n + 1,
						"positionSeconds": 257 + n, "state": state, "selectedPathId": "primary"}
					if route == "original_windows_slow" {
						// A player that waits for bytes measures next to nothing.
						observation["throughputBps"] = 400000
					}
					call(i.observe, observation)
				}
				if route == "original_windows_kept" {
					if len(requests) != 1 || strings.Count(log.String(), "not stepped down") != 1 || !strings.Contains(log.String(), "conversion is off") {
						t.Fatalf("%d requests, log %s", len(requests), log.String())
					}
					return
				}
				want, at := "quality-720p", 261*time.Second
				if route == "original_windows_slow" {
					want = "quality-480p"
				}
				if !strings.Contains(log.String(), "stepped down") {
					t.Fatalf("a step down left no line in the log: %s", log.String())
				}
				req := requests[len(requests)-1]
				path := selectedPlaybackPath(s.plan, assertPaths())
				if len(requests) != 2 || req.AdaptiveHLS || !req.ReencodeVideo || req.Position != at ||
					path["id"] != want || s.source != 2 || s.seek != 2 {
					t.Fatalf("fixed HLS handoff: %+v, %s, %d/%d", req, path["id"], s.source, s.seek)
				}
				return
			}
			if !original && !requests[len(requests)-1].AdaptiveHLS {
				t.Fatal("HLS request lost opt-in")
			}
			// The original plays at once; the adaptive master is offered on demand
			// and starts only when a switch or the server's handoff needs it.
			onDemand := func(paths []object) {
				t.Helper()
				if hlsStarts() != 0 {
					t.Fatalf("plan started HLS for an unused adaptive path: %+v", requests)
				}
				if paths[0]["transport"] != "file" || paths[0]["original"] != true || len(paths) < 2 || paths[1]["id"] != adaptivePathID ||
					paths[1]["adaptive"] != true || paths[1]["readiness"] != "on-demand" || paths[1]["url"] != nil || paths[1]["timelineOriginSeconds"] != nil {
					t.Fatalf("original did not offer an on-demand adaptive master: %+v", paths)
				}
			}
			if route == "original_no_hls" {
				if len(requests) != 1 || len(paths) != 1 || paths[0]["original"] != true || s.plan["serverHandoff"] != nil {
					t.Fatalf("original without HLS: %+v, %+v", requests, paths)
				}
				return
			}
			generations := func() object {
				s.mu.Lock()
				defer s.mu.Unlock()
				return object{"sourceGeneration": s.source, "seekGeneration": s.seek}
			}
			command := func(payload object) {
				for k, v := range generations() {
					payload[k] = v
				}
				call(i.command, payload)
			}
			if gateErr != nil {
				if hlsStarts() != 0 || gateCalls != 1 || len(paths) != 1 || paths[0]["original"] != true {
					t.Fatalf("unavailable adaptive offer: %d starts, %+v", hlsStarts(), paths)
				}
				if route == "original_gate_recovers" {
					// A passing failure keeps the last answer; the next answer restores the offer and the handoff.
					gateErr = errors.New("temporary")
					command(object{"kind": "switch", "pathId": "primary"})
					if paths := assertPaths(); gateCalls != 2 || len(paths) != 1 {
						t.Fatalf("passing failure: %d calls, %+v", gateCalls, paths)
					}
					gateErr = nil
					command(object{"kind": "switch", "pathId": "primary"})
					if adaptive := assertPaths()[1]; gateCalls != 3 || adaptive["readiness"] != "on-demand" || adaptive["adaptive"] != true || adaptive["adaptiveUnavailable"] != nil {
						t.Fatalf("recovered check did not restore the offer: %d calls, %+v", gateCalls, adaptive)
					}
					observation := generations()
					observation["sequence"], observation["positionSeconds"], observation["state"], observation["selectedPathId"] = 1, 300, "buffering", "primary"
					observation["error"] = object{"class": "transient", "message": "Core startup made no byte, packet or PCM progress for 8 seconds"}
					call(i.observe, observation)
					if path := selectedPlaybackPath(s.plan, assertPaths()); path["id"] != adaptivePathID || path["readiness"] != "ready" || s.plan["serverHandoff"] != "completed" {
						t.Fatalf("recovered offer did not hand off: %+v, %s", path, s.plan["serverHandoff"])
					}
					gateErr = context.Canceled
					command(object{"kind": "switch", "pathId": "primary"})
					if adaptive := assertPaths()[1]; gateCalls != 4 || adaptive["readiness"] != "on-demand" || adaptive["adaptive"] != true {
						t.Fatalf("passing failure withdrew the offer: %d calls, %+v", gateCalls, adaptive)
					}
				}
				return
			}
			if gateReason != "" {
				adaptive := paths[1]
				why, _ := adaptive["adaptiveUnavailable"].(object)
				want := gateReason
				if hlsStarts() != 0 || gateCalls != 1 || adaptive["id"] != adaptivePathID || adaptive["readiness"] != "on-demand" || adaptive["url"] != nil ||
					adaptive["adaptive"] != nil || why["reason"] != want || why["message"] == "" {
					t.Fatalf("known unavailable adaptive offer: %d starts, %+v", hlsStarts(), adaptive)
				}
				if route != "original_hdr" {
					return
				}
				// A seek keeps the reason; the server's handoff re-encodes and still serves the offer.
				call(i.command, object{"kind": "seek", "positionSeconds": 240, "sourceGeneration": 1, "seekGeneration": 1})
				adaptive = assertPaths()[1]
				why, _ = adaptive["adaptiveUnavailable"].(object)
				if hlsStarts() != 0 || adaptive["adaptive"] != nil || why["reason"] != want || s.plan["serverHandoff"] != "pending" {
					t.Fatalf("seek lost the known reason: %+v, %s", adaptive, s.plan["serverHandoff"])
				}
				call(i.observe, object{"sourceGeneration": 1, "seekGeneration": 2, "sequence": 1, "positionSeconds": 257, "state": "buffering", "selectedPathId": "primary",
					"error": object{"class": "transient", "message": "Core startup made no byte, packet or PCM progress for 8 seconds"}})
				req := requests[len(requests)-1]
				path := selectedPlaybackPath(s.plan, assertPaths())
				if hlsStarts() != 1 || !req.ReencodeVideo || req.Position != 257*time.Second || path["id"] != adaptivePathID || path["readiness"] != "ready" ||
					path["timelineOriginSeconds"] != float64(257) || s.plan["serverHandoff"] != "completed" || s.source != 2 || s.seek != 3 {
					t.Fatalf("handoff from a known single-variant offer: %+v, %+v, %d/%d", req, path, s.source, s.seek)
				}
				// Returning to the original asks again: the decisions may have changed.
				gateReason = ""
				call(i.command, object{"kind": "switch", "pathId": "primary", "sourceGeneration": 2, "seekGeneration": 3})
				adaptive = assertPaths()[1]
				if gateCalls != 2 || adaptive["readiness"] != "on-demand" || adaptive["adaptive"] != true || adaptive["adaptiveUnavailable"] != nil {
					t.Fatalf("switch back to the original kept a stale reason: %d calls, %+v", gateCalls, adaptive)
				}
				// A track change on a fixed rung asks again: a burned subtitle can end a video copy.
				s.mu.Lock()
				s.qualityRungs = map[string]string{"quality-720p": "720p"}
				s.plan["paths"] = append(s.plan["paths"].([]object), object{"id": "quality-720p", "kind": "transcode", "transport": "hls", "readiness": "ready", "url": "/sessions/media/session/grant/720p/index.m3u8"})
				s.plan["selectedPathId"] = "quality-720p"
				s.plan["audioTracks"] = []object{{"id": "1"}, {"id": "2"}}
				s.mu.Unlock()
				gateReason = "local_video_copy"
				command(object{"kind": "tracks", "audioTrackId": "2"})
				adaptive = assertPaths()[1]
				why, _ = adaptive["adaptiveUnavailable"].(object)
				if gateCalls != 3 || s.plan["selectedPathId"] != "quality-720p" || adaptive["readiness"] != "on-demand" || adaptive["adaptive"] != nil || why["reason"] != "local_video_copy" {
					t.Fatalf("track change kept a stale offer: %d calls, %+v", gateCalls, adaptive)
				}
				return
			}
			if original {
				onDemand(paths)
			}
			if route == "original_switch" {
				call(i.command, object{"kind": "switch", "pathId": adaptivePathID, "atSeconds": 120, "sourceGeneration": 1, "seekGeneration": 1})
				req := requests[len(requests)-1]
				path := selectedPlaybackPath(s.plan, assertPaths())
				if hlsStarts() != 1 || !req.AdaptiveHLS || req.PrepareOnly || req.ReencodeVideo || req.Position != 120*time.Second ||
					path["id"] != adaptivePathID || path["readiness"] != "ready" || path["url"] != "/sessions/media/session/grant/master.m3u8" ||
					path["timelineOriginSeconds"] != float64(120) || len(path["qualities"].([]object)) != 3 || s.source != 2 || s.seek != 2 {
					t.Fatalf("switch to the on-demand adaptive path: %+v, %+v, %d/%d", req, path, s.source, s.seek)
				}
				return
			}
			generation := 1
			if route == "original_version" {
				call(i.command, object{"kind": "version", "versionId": "other", "positionSeconds": 200, "sourceGeneration": 1, "seekGeneration": 1})
				generation = 2
				paths = assertPaths()
				onDemand(paths)
				if s.source != 2 || s.seek != 2 || len(requests) != 2 || requests[1].Format != frontend.StreamDirect {
					t.Fatalf("version change: %+v, %d/%d", requests, s.source, s.seek)
				}
			}
			if route == "original_waits" {
				// Ether waits 20 s for the server that refused a read. The player
				// has nothing to play in that time and loses its patience.
				s.sourceWaits(true)
				for n := range 5 {
					s.mu.Lock()
					s.directDelivery.observed = time.Now().Add(-5 * time.Second)
					if !s.directDelivery.buffering.IsZero() {
						s.directDelivery.buffering = s.directDelivery.buffering.Add(-5 * time.Second)
					}
					s.mu.Unlock()
					observation := object{"sourceGeneration": 1, "seekGeneration": 1, "sequence": n + 1, "positionSeconds": 257, "state": "buffering", "selectedPathId": paths[0]["id"]}
					if n == 4 {
						observation["error"] = object{"class": "transient", "message": "Core startup made no byte, packet or PCM progress for 8 seconds"}
					}
					call(i.observe, observation)
				}
				if path := selectedPlaybackPath(s.plan, assertPaths()); hlsStarts() != 0 || path["id"] != paths[0]["id"] || !s.directDelivery.buffering.IsZero() || s.directDelivery.stalls != [3]time.Time{} {
					t.Fatalf("the original was given up while Ether waited: %+v, %+v", path, s.directDelivery)
				}
				return
			}
			if route == "original_auto" || route == "original_stall" || route == "original_version" {
				if !strings.Contains(initial.Body.String(), `"serverHandoff":"pending"`) || s.plan["serverHandoff"] != "pending" {
					t.Fatal("original did not signal that a handoff was armed")
				}
				observation := object{"sourceGeneration": generation, "seekGeneration": generation, "sequence": 1,
					"positionSeconds": 257, "state": "buffering", "selectedPathId": paths[0]["id"]}
				if route == "original_stall" || route == "original_version" {
					observation["error"] = object{"class": "transient", "message": "Core startup made no byte, packet or PCM progress for 8 seconds"}
				} else {
					call(i.observe, observation)
					if hlsStarts() != 0 {
						t.Fatal("one buffering observation switched away from direct play")
					}
					s.mu.Lock()
					// Model consecutive delivered ranges without sleeping for the sample window.
					now := time.Now()
					begin := now.Add(-20 * time.Second)
					s.directDelivery.buffering = begin
					for n := range 4 {
						start := begin.Add(time.Duration(n) * 5 * time.Second)
						s.directDelivery.add(start, start.Add(5*time.Second), 250000)
					}
					s.directDelivery.clientBps, s.directDelivery.clientAt = 8000000, now
					s.mu.Unlock()
					observation["sequence"] = 2
					call(i.observe, observation)
					if hlsStarts() != 0 {
						t.Fatal("server estimate overrode fresh client throughput")
					}
					s.mu.Lock()
					s.directDelivery.clientAt = begin
					s.mu.Unlock()
					observation["sequence"] = 3
				}
				call(i.observe, observation)
				req := requests[len(requests)-1]
				path := selectedPlaybackPath(s.plan, assertPaths())
				if hlsStarts() != 1 || req.Format != frontend.StreamHLS || !req.AdaptiveHLS || req.PrepareOnly ||
					!req.ReencodeVideo || req.AdaptiveMaxBitrate != 0 || req.Position != 257*time.Second ||
					path["id"] != adaptivePathID || path["readiness"] != "ready" || path["url"] != "/sessions/media/session/grant/master.m3u8?start=low" ||
					path["timelineOriginSeconds"] != float64(257) || len(path["qualities"].([]object)) != 3 || s.plan["serverHandoff"] != "completed" ||
					s.source != uint64(generation+1) || s.seek != uint64(generation+1) {
					t.Fatalf("automatic adaptive handoff: %+v, %s, %d/%d", req, s.plan["selectedPathId"], s.source, s.seek)
				}
				call(i.command, object{"kind": "switch", "pathId": "primary", "sourceGeneration": generation + 1, "seekGeneration": generation + 1})
				for _, path := range assertPaths() {
					if path["id"] == adaptivePathID && (path["adaptive"] != true || path["readiness"] != "on-demand") {
						t.Fatalf("returning to primary lost the Automatic offer: %+v", path)
					}
				}
				return
			}
			checkMaster := func(paths []object, cap int) {
				t.Helper()
				for _, path := range paths {
					if path["id"] != adaptivePathID {
						continue
					}
					url, _ := path["url"].(string)
					rungs := path["qualities"].([]object)
					if !strings.Contains(url, "master.m3u8") || path["adaptive"] != true || len(rungs) != 2 {
						t.Fatalf("expected a capped adaptive master: %+v", path)
					}
					for _, rung := range rungs {
						if rung["bitrate"].(int) > cap {
							t.Fatalf("rendition exceeded cap: %+v", rung)
						}
					}
					return
				}
				t.Fatal("missing adaptive path")
			}
			call(i.command, object{"kind": "prepare-fallback", "maxBitrate": 5000000, "sourceGeneration": 1, "seekGeneration": 1})
			checkMaster(assertPaths(), 5000000)
			call(i.command, object{"kind": "switch", "maxBitrate": 5000000, "sourceGeneration": 1, "seekGeneration": 1})
			checkMaster(assertPaths(), 5000000)
			if req := requests[len(requests)-1]; req.AdaptiveMaxBitrate != 5000000 || req.PrepareOnly {
				t.Fatalf("switch did not commit the peak cap: %+v", req)
			}

			// Simulate the encoder tightening the master after down-failover.
			// Work through the same private refresh snapshot as GET/SSE.
			output.cap.Store(2000000)
			s.mu.Lock()
			copy := s.outputSnapshot()
			s.mu.Unlock()
			if !i.refreshOutput(ctx, "session", copy) {
				t.Fatal("down-failover did not change the output plan")
			}
			s.mu.Lock()
			s.applyOutput(copy)
			s.mu.Unlock()
			assertPaths()

			call(i.observe, object{"sourceGeneration": 2, "seekGeneration": 2, "sequence": 1,
				"positionSeconds": 257, "state": "playing", "selectedPathId": adaptivePathID})
			call(i.command, object{"kind": "switch", "pathId": adaptivePathID, "sourceGeneration": 2, "seekGeneration": 2})
			if req := requests[len(requests)-1]; req.Position != 257*time.Second {
				t.Fatalf("path switch lost observed position: %+v", req)
			}
		})
	}
}

// Racing an explicit switch to the on-demand adaptive path against a stalling
// observation handoff must serialize via commandMu and start HLS at most once.
func TestVelaAdaptiveSwitchAndHandoffRace(t *testing.T) {
	const reportedTitle = "000000000000000100038d7ea4cf6b8a"
	for _, winner := range []string{"switch", "handoff"} {
		t.Run(winner+"_wins", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			output := &adaptiveOutputFixture{outputFixture: outputFixture{rungs: []core.HLSRung{
				{ID: "base", Bandwidth: 6700000, Width: 1920, Height: 1080},
				{ID: "720p", Bandwidth: 4600000, Width: 1280, Height: 720},
			}}}
			entered := make(chan struct{})
			release := make(chan struct{})
			var hlsMu sync.Mutex
			var hlsReqs []frontend.StreamRequest
			sessions := frontendtest.Sessions{
				TranscodeForFunc: func(context.Context, string) (core.HLSSession, bool) { return output, true },
				PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
					return frontend.PlayPlan{
						ID: "plan", HLS: true, DirectStream: true, Transcoding: true, ETag: "edition",
						Decision: core.Decision{Kind: core.DecisionDirectPlay, Reason: "original_runtime", VideoCopy: true, AudioCopy: true},
						Media: core.MediaInfo{Container: "mkv", Duration: time.Hour, BitrateKbps: 8000, Streams: []core.StreamInfo{
							{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
							{Type: "audio", Codec: "truehd", Channels: 2},
						}},
					}, nil
				},
				OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
					return frontend.Session{ID: "session"}, nil
				},
				StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
					if req.Format == frontend.StreamDirect {
						return "/sessions/media/session/grant/file", nil
					}
					hlsMu.Lock()
					first := len(hlsReqs) == 0
					hlsReqs = append(hlsReqs, req)
					hlsMu.Unlock()
					if first {
						close(entered)
						<-release
					}
					return "/sessions/media/session/grant/master.m3u8", nil
				},
			}
			var gateCalls int
			var gateReason string
			var gateErr error
			gate := adaptiveGateSessions{sessionFake: sessions, calls: &gateCalls, reason: &gateReason, err: &gateErr}
			i := &instance{ctx: ctx, host: frontend.Host{Identity: identityFake{}, Sessions: brokersessions.BindSurface(gate, "vela"), Capabilities: frontendtest.Capabilities{}}, sessions: map[string]*playSession{}}

			post := func(handler http.HandlerFunc, payload object) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(payload)
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.SetPathValue("id", "session")
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", "device")
				r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(raw)))
				w := httptest.NewRecorder()
				handler(w, r)
				return w
			}

			initResp := post(i.playback, object{
				"titleId": reportedTitle, "positionSeconds": 90,
				"client": object{
					"device": object{"id": "device", "platform": "ios"}, "hls": true,
					"videoCodecs": []string{"h264", "hevc"}, "audioCodecs": []string{"aac"},
					"maxWidth": 1920, "maxHeight": 1080, "features": object{"adaptiveHLS": true},
					"originalPlayback": object{"version": 1, "range": true, "demuxContainers": []string{"mkv"}, "videoDecoders": []string{"h264"}, "audioDecoders": []string{"truehd", "aac"}},
				},
			})
			if initResp.Code != http.StatusOK {
				t.Fatalf("playback: %d %s", initResp.Code, initResp.Body.String())
			}

			switchPayload := object{"kind": "switch", "pathId": adaptivePathID, "atSeconds": 120, "sourceGeneration": 1, "seekGeneration": 1}
			stallPayload := object{
				"sourceGeneration": 1, "seekGeneration": 1, "sequence": 1,
				"positionSeconds": 257, "state": "buffering", "selectedPathId": "primary",
				"error": object{"class": "transient", "message": "Core startup made no byte, packet or PCM progress for 8 seconds"},
			}

			firstDone := make(chan *httptest.ResponseRecorder, 1)
			secondDone := make(chan *httptest.ResponseRecorder, 1)
			if winner == "switch" {
				go func() { firstDone <- post(i.command, switchPayload) }()
				<-entered
				// Stalling observation sees commandActive and completes without a second HLS start.
				secondDone <- post(i.observe, stallPayload)
				close(release)
			} else {
				go func() { firstDone <- post(i.observe, stallPayload) }()
				<-entered
				// Switch blocks on commandMu until handoff finishes, then rejects with stale_generation.
				go func() { secondDone <- post(i.command, switchPayload) }()
				close(release)
			}

			firstResp := <-firstDone
			secondResp := <-secondDone
			if firstResp.Code != http.StatusOK {
				t.Fatalf("%s failed: %d %s", winner, firstResp.Code, firstResp.Body.String())
			}
			if winner == "switch" && secondResp.Code != http.StatusOK {
				t.Fatalf("concurrent observe failed: %d %s", secondResp.Code, secondResp.Body.String())
			}
			if winner == "handoff" && secondResp.Code != http.StatusConflict {
				t.Fatalf("losing switch got %d, want 409 conflict: %s", secondResp.Code, secondResp.Body.String())
			}

			hlsMu.Lock()
			got := append([]frontend.StreamRequest(nil), hlsReqs...)
			hlsMu.Unlock()
			if len(got) != 1 {
				t.Fatalf("expected 1 HLS StartStream, got %d: %+v", len(got), got)
			}
			if wantReencode := winner == "handoff"; got[0].ReencodeVideo != wantReencode {
				t.Fatalf("ReencodeVideo = %v, want %v", got[0].ReencodeVideo, wantReencode)
			}

			s := i.sessions["session"]
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.plan["selectedPathId"] != adaptivePathID || s.source != 2 || s.seek != 2 {
				t.Fatalf("unexpected session state: selected=%v gen=%d/%d", s.plan["selectedPathId"], s.source, s.seek)
			}
			if winner == "handoff" && s.plan["serverHandoff"] != "completed" {
				t.Fatalf("handoff winner did not mark serverHandoff completed: %v", s.plan["serverHandoff"])
			}
			if winner == "switch" && s.plan["serverHandoff"] != nil {
				t.Fatalf("switch winner left serverHandoff=%v", s.plan["serverHandoff"])
			}
		})
	}
}

// adaptiveGateSessions answers the broker's decision-only adaptive check.
type adaptiveGateSessions struct {
	sessionFake
	reason *string
	err    *error
	calls  *int
}

func (s adaptiveGateSessions) AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error) {
	*s.calls++
	return *s.reason, *s.err
}

type adaptiveTrackSessions struct{ adaptiveGateSessions }

func (adaptiveTrackSessions) StreamDecision(context.Context, frontend.SessionAccess, string) (core.Decision, error) {
	return core.Decision{Kind: core.DecisionTranscode}, nil
}

// adaptiveVersionSessions switches to another release that also plays as the original.
type adaptiveVersionSessions struct{ adaptiveGateSessions }

func (s adaptiveVersionSessions) SwitchVersion(ctx context.Context, _ frontend.SessionAccess, _, _ string, _ time.Duration) (frontend.PlayPlan, error) {
	plan, err := s.Plan(ctx, frontend.PlanRequest{})
	plan.ETag = "other"
	return plan, err
}
