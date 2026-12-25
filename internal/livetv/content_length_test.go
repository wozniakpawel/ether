package livetv

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// contentGraphics declares one piece of content between programmes.
type contentGraphics struct{ declared time.Duration }

func (g contentGraphics) Duration(_, id string) (time.Duration, bool) {
	return g.declared, strings.HasPrefix(id, "plugin:") && g.declared > 0
}
func (g contentGraphics) Clip(_ context.Context, r core.ClipRequest) (core.ClipRef, bool) {
	return core.ClipRef{Hash: r.Moment, Duration: g.declared, Path: "/content"}, strings.HasPrefix(r.Moment, "plugin:")
}
func (contentGraphics) Ensure(context.Context, core.ClipRequest) {}

// Whatever somebody puts between programmes, half a minute (plugins declare whole
// multiples of four seconds) or twenty, longer or
// shorter than it says, broken or not there at all: every film begins at its time
// in the guide and is whole, and no picture stands but for what is missing.
func TestContentOfAnyLengthBetweenProgrammes(t *testing.T) {
	const film, m = 25 * time.Minute, time.Minute
	for name, tc := range map[string]struct {
		declared, real time.Duration // real 0: it doesn't open
	}{
		"half a minute":       {32 * time.Second, 32 * time.Second},
		"twenty minutes":      {20 * m, 20 * m},
		"longer than it says": {m, 3 * m},
		"shorter":             {m, 40 * time.Second},
		"broken":              {m, 0},
		"none":                {0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				titles := map[core.RatingKey]eveningTitle{}
				c := testChannel()
				c.Items, c.Look = nil, &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "segments", SegmentIDs: []string{"plugin:test/content"}, Placement: "insert", AfterBreak: []string{"none"}, AllowUnratedSegments: true}
				for i := range 3 {
					key := core.MovieKey(int64(i + 1))
					titles[key] = eveningTitle{listed: film, real: film}
					c.Items = append(c.Items, Item{Key: key, Title: strconv.Itoa(i + 1), DurationMS: film.Milliseconds()})
				}
				pb := &eveningPlayback{titles: titles, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}}}
				s := testService(t, Options{Playback: pb, Graphics: contentGraphics{tc.declared}})
				c, err := s.SaveChannel(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				s.ReconcileEnabled()
				s.noteVirtualGuideDemand(c.ID, false)
				if err := s.RefreshGuide(t.Context()); err != nil {
					t.Fatal(err)
				}
				runner := &broadcastFakeRunner{decoder: func(ctx context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
					decoder := &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 50}
					if r.InputURL == "/content" {
						if tc.real == 0 {
							return nil, errors.New("no picture")
						}
						return &eveningDecoder{decoder, int64(tc.real / f.FrameTime(1))}, nil
					}
					key, _ := strconv.ParseUint(r.InputURL[strings.LastIndexByte(r.InputURL, '/')+1:], 10, 64)
					decoder.value = 100 + byte(core.RatingKey(key)-core.MovieKey(0))
					return &eveningDecoder{decoder, int64((film - r.Offset) / f.FrameTime(1))}, nil
				}}
				planner := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				b, err := newBroadcast(t.Context(), runner, planner, f)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
					t.Fatal(err)
				}
				begin := time.Now()
				b.start()
				for range 2 * 60 {
					time.Sleep(m)
					s.noteVirtualGuideDemand(c.ID, false)
				}
				synctest.Wait()
				b.close()
				plan := slices.DeleteFunc(Schedule(s.graphicsChannel(c), begin, begin.Add(2*time.Hour)), func(p Programme) bool { return p.Item.Key == 0 })
				shown := map[byte]time.Duration{}
				last := byte(0)
				for _, frame := range runner.encoders[0].snapshot() {
					at, value := frame.OutputTime, frame.Video[0]
					shown[value] += f.FrameTime(1)
					if value != last {
						if at.Sub(begin) > m && value > 100 && !slices.ContainsFunc(plan, func(p Programme) bool {
							return p.Item.Title == strconv.Itoa(int(value-100)) && at.Sub(p.Start).Abs() < 2*time.Second
						}) {
							t.Errorf("film %d begins at %v, not at its time", value-100, at.Sub(begin))
						}
						last = value
					}
				}
				if (shown[50] > 0) != (tc.real > 0) {
					t.Errorf("the content was on for %v", shown[50])
				}
			})
		})
	}
}
