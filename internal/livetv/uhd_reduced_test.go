package livetv

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A channel at 1080p shows a film that exists only in 4K, where the server is
// able to play 4K channels. Any other copy comes first, without the 4K one being
// opened at all.
func TestSmallerChannelShowsTheOnlyUHDCopy(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name     string
		pb       *openingPlayback
		measured *transcode.ChannelCapability
		broken   bool
		want     string
		opens    int // decoders
		busy     bool
	}{
		{"the only copy", &openingPlayback{known: true, ordinary: s, uhd: s, noOrdinary: true}, uhdMeasured(2.4), false, "uhd", 1, false},
		{"an ordinary copy, slow to open", &openingPlayback{known: true, ordinary: 9 * s}, uhdMeasured(2.4), false, "ordinary", 1, false},
		{"a server too slow for 4K", &openingPlayback{known: true, ordinary: s, noOrdinary: true}, uhdMeasured(1.3), false, "", 0, false},
		{"a server that was not checked", &openingPlayback{known: true, ordinary: s, noOrdinary: true}, nil, false, "", 0, false},
		{"no 4K copy known", &openingPlayback{ordinary: s, noOrdinary: true}, uhdMeasured(2.4), false, "", 0, false},
		{"the graphics card decodes 4K for someone else", &openingPlayback{known: true, ordinary: s, noOrdinary: true}, uhdMeasured(2.4), false, "uhd", 2, true},
		{"the graphics card can't convert it now", &openingPlayback{known: true, ordinary: s, noOrdinary: true}, uhdMeasured(2.4), true, "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
				var opened []transcode.DecoderRequest
				runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
					opened = append(opened, r)
					if tc.broken {
						return nil, errors.New("hwdownload failed")
					}
					if tc.busy && !r.SoftwareDecode {
						return nil, fmt.Errorf("UHD decoder busy: %w", transcode.ErrTooManyTranscodes)
					}
					return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
				}}
				c := testChannel()
				p := &scheduleBroadcastPlanner{s: testService(t, Options{Playback: tc.pb, Now: time.Now, Transcoder: &pictureTranscoder{hw: uhdHardware, cores: 8, measured: tc.measured}}),
					channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 6000}
				if _, err := p.s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				plan := p.programme(Programme{ID: "film", ChannelID: c.ID, Start: now.Add(-time.Minute), End: now.Add(time.Hour), Item: c.Items[0]})
				open := func() string {
					d, release, err := plan.open(t.Context())
					if err != nil {
						return ""
					}
					if got := d.(*overlayDecoder).reducedUHD; got != (tc.want == "uhd") {
						t.Errorf("marked as a 4K copy: %v", got)
					}
					d.Close()
					release()
					return p.sourceStateLocked(plan.id).release
				}
				if got := open(); got != tc.want || len(opened) != tc.opens {
					t.Fatalf("opened %q with %d decoders, want %q with %d", got, len(opened), tc.want, tc.opens)
				}
				for i, r := range opened {
					if r.Convert != (tc.want != "ordinary") || r.SoftwareDecode != (i > 0) || r.DecodeOwner == "" {
						t.Errorf("decoder: convert %v, on the processor %v", r.Convert, r.SoftwareDecode)
					}
				}
				if tc.want != "uhd" {
					return
				}
				// It stalls every time: once more at once, then the card for a while.
				aired := 1
				for time.Since(now) < 4*time.Minute {
					time.Sleep(time.Until(plan.failed(errors.New("decoder stalled"))))
					if open() != "" {
						aired++
					}
				}
				if aired != 2 {
					t.Errorf("a copy that can't keep up was on air %d times in four minutes, want 2", aired)
				}
				time.Sleep(2 * time.Minute)
				if open() != "uhd" {
					t.Error("the copy never gets another chance")
				}
			})
		})
	}
}
