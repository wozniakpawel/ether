package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// A server that is killed during its channel check must not start the same check
// again after every restart. It tries again later, more rarely each time. The
// owner's Re-test and a new release do not wait.
func TestKilledChannelCheckIsRepeatedRarely(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "channel-capability.json")
		start := func(id channelIdentity, measure func(context.Context) (ChannelCapability, error)) (*Manager, func(channelIdentity), func()) {
			m, _, _ := ledgerManager(8)
			m.log = slog.New(slog.DiscardHandler)
			set := fakeIdentity(m, id)
			m.channelCheck.measure = measure
			ctx, cancel := context.WithCancel(t.Context())
			m.StartChannelCheck(ctx, path)
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			return m, set, func() { cancel(); synctest.Wait() }
		}
		marked := func() bool { _, err := os.Stat(path + channelCheckMark); return err == nil }
		pass := func(context.Context) (ChannelCapability, error) { return withUHD(storedCheck(8, ""), 2.2), nil }
		id := channelIdentity{hardware: "card", check: "release 1"}

		// An orderly stop leaves nothing behind, also when the check returns late.
		var running []byte
		_, _, stop := start(id, func(ctx context.Context) (ChannelCapability, error) {
			var err error
			if running, err = os.ReadFile(path + channelCheckMark); err != nil {
				t.Errorf("the check started without its mark: %v", err)
			}
			<-ctx.Done()
			time.Sleep(time.Minute)
			return ChannelCapability{}, ctx.Err()
		})
		stop()
		if marked() {
			t.Fatal("an orderly stop counts as a kill")
		}
		m, _, stop := start(id, func(ctx context.Context) (ChannelCapability, error) {
			return ChannelCapability{}, ctx.Err()
		})
		stop()
		if m.channelCheck.runs.Load() == 0 {
			t.Fatal("the check did not run again after an orderly stop")
		}

		// Killed: what was on disk during the check is still there.
		killed := func() {
			if err := os.WriteFile(path+channelCheckMark, running, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// It is tried again ten minutes after the start that was killed, then a
		// day after, then a week, and each kill leaves its own mark.
		for kills, gap := range []time.Duration{10 * time.Minute, 24 * time.Hour, 7 * 24 * time.Hour} {
			if err := WriteCapabilityCache(path+channelCheckMark, channelCheckFormat, "release 1", channelCheckRun{"release 1", kills + 1, time.Now()}); err != nil {
				t.Fatal(err)
			}
			tries, again := 0, errors.New("no answer")
			m, _, stop := start(id, func(context.Context) (ChannelCapability, error) {
				first := tries == 0
				tries++
				if run, _ := readChannelCheckRun(path, "release 1"); first && run.Times != kills+2 {
					t.Errorf("the mark counts %d tries, want %d", run.Times, kills+2)
				}
				return ChannelCapability{}, again
			})
			time.Sleep(gap - 6*time.Minute)
			if m.channelCheck.runs.Load() != 0 {
				t.Fatalf("after %d kills the check ran before %v", kills+1, gap)
			}
			time.Sleep(2 * time.Minute)
			if m.channelCheck.runs.Load() == 0 {
				t.Fatalf("after %d kills the check was given up", kills+1)
			}
			stop()
		}
		running, _ = json.Marshal(map[string]any{"version": channelCheckFormat, "key": "release 1", "result": channelCheckRun{"release 1", 1, time.Now()}})
		killed()
		var set func(channelIdentity)
		m, set, stop = start(id, pass)
		if _, ok := m.ChannelCapability(); ok || m.channelCheck.runs.Load() != 0 {
			t.Fatalf("%d checks after one that killed the server", m.channelCheck.runs.Load())
		}
		set(channelIdentity{hardware: "card", check: "release 1", epoch: 1})
		time.Sleep(time.Minute)
		if _, ok := m.ChannelCapability(); !ok || m.channelCheck.runs.Load() != 1 || marked() {
			t.Fatalf("the owner's Re-test: %d checks, marked %t", m.channelCheck.runs.Load(), marked())
		}
		stop()

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		killed()
		m, _, stop = start(channelIdentity{hardware: "card", check: "release 2"}, pass)
		defer stop()
		if c, _ := m.ChannelCapability(); c.Checked != "release 2" || marked() {
			t.Fatalf("a new release: %+v, marked %t", c, marked())
		}
	})
}
