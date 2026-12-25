package transcode

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type zeroSeekTestEncoderInput struct {
	*testEncoderInput
	projected string
	allowProj bool
	calls     atomic.Int32
}

func newZeroSeekTestEncoderInput(rawInput, projected string, allowProjected bool) *zeroSeekTestEncoderInput {
	base := newTestEncoderInput(rawInput, false)
	if allowProjected {
		base.allowed[projected] = true
	}
	return &zeroSeekTestEncoderInput{
		testEncoderInput: base,
		projected:        projected,
		allowProj:        allowProjected,
	}
}

func (z *zeroSeekTestEncoderInput) ZeroSeekInput(_ context.Context, input string) (string, bool) {
	z.calls.Add(1)
	if z.projected == "" {
		return "", false
	}
	return z.projected, true
}

func TestMaybeApplyZeroSeekInput(t *testing.T) {
	const rawInput = "http://127.0.0.1:12345/src/sess/tok"
	const projected = rawInput + "?cluster=4096"

	t.Run("applies at Start==0 without BigProbe", func(t *testing.T) {
		lease := newZeroSeekTestEncoderInput(rawInput, projected, true)
		if err := lease.ClaimInput(func(error) {}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.SealInput)

		spec := runSpec{Input: rawInput}
		if !maybeApplyZeroSeekInput(t.Context(), nil, lease, &spec, nil) {
			t.Fatal("maybeApplyZeroSeekInput returned false, want true")
		}
		if spec.Input != projected {
			t.Fatalf("spec.Input = %q, want %q", spec.Input, projected)
		}
		if len(spec.InputScopeHeaders) != 1 || spec.InputScopeHeaders[core.EncoderInputScopeHeader] == "" {
			t.Fatalf("spec.InputScopeHeaders = %v, want scope header", spec.InputScopeHeaders)
		}
		if lease.calls.Load() != 1 {
			t.Fatalf("ZeroSeekInput calls = %d, want 1", lease.calls.Load())
		}
	})

	t.Run("skips when Start>0 or BigProbe or incompatible flags", func(t *testing.T) {
		cases := []struct {
			name string
			spec runSpec
		}{
			{name: "Start>0", spec: runSpec{Input: rawInput, Start: 30 * time.Second}},
			{name: "BigProbe", spec: runSpec{Input: rawInput, BigProbe: true}},
			{name: "HasSeekFrom", spec: runSpec{Input: rawInput, HasSeekFrom: true}},
			{name: "LiveInput", spec: runSpec{Input: rawInput, LiveInput: true}},
			{name: "ArchiveInput", spec: runSpec{Input: rawInput, ArchiveInput: true}},
			{name: "LoopInput", spec: runSpec{Input: rawInput, LoopInput: true}},
			{name: "CopyTimestamps", spec: runSpec{Input: rawInput, CopyTimestamps: true}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lease := newZeroSeekTestEncoderInput(rawInput, projected, true)
				if err := lease.ClaimInput(func(error) {}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(lease.SealInput)

				spec := tc.spec
				if maybeApplyZeroSeekInput(t.Context(), nil, lease, &spec, nil) {
					t.Fatalf("%s: unexpectedly applied zero-seek input", tc.name)
				}
				if spec.Input != rawInput {
					t.Fatalf("%s: spec.Input changed to %q", tc.name, spec.Input)
				}
				if lease.calls.Load() != 0 {
					t.Fatalf("%s: ZeroSeekInput called %d times, want 0", tc.name, lease.calls.Load())
				}
			})
		}
	})

	t.Run("falls back to raw input when projected headers fail", func(t *testing.T) {
		lease := newZeroSeekTestEncoderInput(rawInput, projected, false)
		if err := lease.ClaimInput(func(error) {}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.SealInput)

		origHeaders, err := encoderScopeHeaders(lease, rawInput)
		if err != nil {
			t.Fatal(err)
		}
		spec := runSpec{Input: rawInput, InputScopeHeaders: origHeaders}
		if maybeApplyZeroSeekInput(t.Context(), nil, lease, &spec, nil) {
			t.Fatal("maybeApplyZeroSeekInput returned true despite rejected headers")
		}
		if spec.Input != rawInput {
			t.Fatalf("spec.Input = %q, want %q", spec.Input, rawInput)
		}
		if spec.InputScopeHeaders[core.EncoderInputScopeHeader] != origHeaders[core.EncoderInputScopeHeader] {
			t.Fatal("spec.InputScopeHeaders was clobbered on fallback")
		}
	})
}

func TestStartHLSUsesZeroSeekInputAtStartZeroAndSkipsOnSeek(t *testing.T) {
	t.Run("Start==0 uses projected input and hints raw input", func(t *testing.T) {
		fr := newFakeRunner()
		hintCh := make(chan string, 1)
		m := newTestManager(t, fr, config.Transcode{}, WithRunStartHandler(func(inputURL string, _, _ time.Duration) {
			select {
			case hintCh <- inputURL:
			default:
			}
		}))

		req := remuxRequest(t, "zero-seek-start0", time.Hour)
		rawInput := req.InputURL
		projected := rawInput + "?cluster=4096"
		lease := newZeroSeekTestEncoderInput(rawInput, projected, true)
		t.Cleanup(lease.SealInput)
		req.InputLease = lease

		s, outcome, err := m.StartHLSOwned(t.Context(), req)
		if err != nil {
			t.Fatalf("StartHLSOwned: %v", err)
		}
		t.Cleanup(func() {
			_ = s.Close()
			encoderSignal(t, outcome.EncoderDone())
		})

		args := fr.lastStart()
		idx := slices.Index(args, "-i")
		if idx < 0 || idx+1 >= len(args) {
			t.Fatalf("ffmpeg args missing -i: %v", args)
		}
		if got := args[idx+1]; got != projected {
			t.Fatalf("ffmpeg -i = %q, want projected %q", got, projected)
		}
		if lease.calls.Load() != 1 {
			t.Fatalf("ZeroSeekInput calls = %d, want 1", lease.calls.Load())
		}
		select {
		case hinted := <-hintCh:
			if hinted != rawInput {
				t.Fatalf("onRunStart inputURL = %q, want raw %q", hinted, rawInput)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("onRunStart was not called")
		}
	})

	t.Run("Start>0 skips ZeroSeekInput", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})

		req := remuxRequest(t, "zero-seek-start30", time.Hour)
		req.StartOffset = 30 * time.Second
		rawInput := req.InputURL
		projected := rawInput + "?cluster=4096"
		lease := newZeroSeekTestEncoderInput(rawInput, projected, true)
		t.Cleanup(lease.SealInput)
		req.InputLease = lease

		s, outcome, err := m.StartHLSOwned(t.Context(), req)
		if err != nil {
			t.Fatalf("StartHLSOwned: %v", err)
		}
		t.Cleanup(func() {
			_ = s.Close()
			encoderSignal(t, outcome.EncoderDone())
		})

		args := fr.lastStart()
		idx := slices.Index(args, "-i")
		if idx < 0 || idx+1 >= len(args) {
			t.Fatalf("ffmpeg args missing -i: %v", args)
		}
		if got := args[idx+1]; got != rawInput {
			t.Fatalf("ffmpeg -i = %q, want raw %q", got, rawInput)
		}
		if lease.calls.Load() != 0 {
			t.Fatalf("ZeroSeekInput calls = %d, want 0", lease.calls.Load())
		}
	})
}
