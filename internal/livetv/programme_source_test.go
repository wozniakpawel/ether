package livetv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type programmeSourcePlayback struct {
	fakePlayback
	caps     []core.ClientCaps
	sourceMu sync.Mutex
	ready    map[core.RatingKey]string
	delays   map[core.RatingKey]time.Duration
	starts   map[core.RatingKey]time.Time
}

func (p *programmeSourcePlayback) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	p.sourceMu.Lock()
	p.caps = append(p.caps, c)
	if p.starts == nil {
		p.starts = map[core.RatingKey]time.Time{}
	}
	p.starts[k] = time.Now()
	delay := p.delays[k]
	p.sourceMu.Unlock()
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	ps, err := p.fakePlayback.PrepareChannel(ctx, u, k, c, g)
	if k != core.MovieKey(1) {
		ps.Info.Duration = 2 * time.Hour
	}
	id := ps.ID
	if c.BroadcastReadyRelease != "" {
		id = c.BroadcastReadyRelease
	}
	ps.Resolution = &core.Resolution{Release: core.Release{ID: id}}
	return ps, err
}

func (p *programmeSourcePlayback) InputURL(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ps := range p.prepared {
		if ps.ID == id {
			return "http://source/movie/" + strconv.FormatUint(uint64(ps.Key), 10)
		}
	}
	return ""
}

func (p *programmeSourcePlayback) ChannelReadyRelease(_ context.Context, _ *core.User, k core.RatingKey, _ core.ClientCaps) (string, bool) {
	if p.ready == nil {
		return "ready-2", k == core.MovieKey(2)
	}
	id, ok := p.ready[k]
	return id, ok
}

type programmeSourceDecoder struct {
	*broadcastFakeDecoder
	life    context.Context
	blocked bool
}

func (d *programmeSourceDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.blocked {
		<-ctx.Done()
		return transcode.RawFrame{}, ctx.Err()
	}
	if d.life.Err() != nil {
		return transcode.RawFrame{}, d.life.Err()
	}
	return d.broadcastFakeDecoder.Next(ctx)
}
func TestProgrammeSourceRecovery(t *testing.T) {
	t.Run("cold acquisition races ready sources while title airs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			origin := time.Now()
			f := smallBroadcastFormat()
			pb := &programmeSourcePlayback{ready: map[core.RatingKey]string{core.MovieKey(2): "verified-ghost", core.MovieKey(3): "verified-diehard"}, delays: map[core.RatingKey]time.Duration{core.MovieKey(1): 13 * time.Second, core.MovieKey(2): time.Second, core.MovieKey(3): 6 * time.Second}}
			s := testService(t, Options{Playback: pb})
			c := testChannel()
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			c.Items[1].DurationMS = 2 * 60 * 60 * 1000
			c.Fallback = []Item{c.Items[1], {Key: core.MovieKey(3), Title: "Third", DurationMS: 2 * 60 * 60 * 1000}, {Key: core.MovieKey(4), Title: "Unverified", DurationMS: 2 * 60 * 60 * 1000}}
			runner := &broadcastFakeRunner{decoder: func(ctx context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
				blocked := strings.HasSuffix(r.InputURL, "/"+strconv.FormatUint(uint64(core.MovieKey(2)), 10))
				return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: ctx, blocked: blocked}, nil
			}}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, joinAt: origin.Add(4 * time.Second)}
			prog := Programme{ID: "scheduled", ChannelID: c.ID, Start: origin.Add(-18 * time.Minute), End: origin.Add(time.Hour), Item: c.Items[0]}
			plan := p.programme(prog)
			look := titleStartupPlanner{coldHoldPlanner{elementBroadcastPlanner: elementBroadcastPlanner{plan}, screenPlan: broadcastPlan{id: "offair", open: coldHoldOpen(f, 10, 0)}, card: broadcastPlan{id: "title", element: "tonight", open: coldHoldOpen(f, 30, 0)}}}
			b, err := newBroadcast(t.Context(), runner, look, f)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
				t.Fatal(err)
			}
			b.start()
			time.Sleep(12 * time.Second)
			synctest.Wait()
			b.close()
			for _, key := range []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)} {
				if at, ok := pb.starts[key]; !ok || at.Sub(origin) > 200*time.Millisecond {
					t.Fatalf("source %d was not acquired at tune time: %s", key, at)
				}
			}
			if _, ok := pb.starts[core.MovieKey(4)]; ok {
				t.Fatal("unverified substitute started discovery")
			}
			first := time.Duration(-1)
			for _, frame := range runner.encoders[0].snapshot() {
				if frame.Video[0] == 10 {
					t.Fatal("off air during cold race")
				}
				if frame.Video[0] == 90 && first < 0 {
					first = frame.OutputTime.Sub(origin)
				}
			}
			if first < 4*time.Second || first > 12*time.Second {
				t.Fatalf("first programme picture %s: want title end + <=8s", first)
			}
			pb.mu.Lock()
			defer pb.mu.Unlock()
			if len(pb.stopped) != 2 {
				t.Fatalf("losing source or winner leaked: stops=%v", pb.stopped)
			}
		})
	})
	t.Run("duration offset substitutes without seeking EOF", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			f := smallBroadcastFormat()
			pb := &programmeSourcePlayback{}
			s := testService(t, Options{Playback: pb})
			c := testChannel()
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			c.Items[1].DurationMS = 2 * 60 * 60 * 1000
			c.Fallback = []Item{c.Items[1]}
			runner := &broadcastFakeRunner{decoder: func(ctx context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
				if strings.HasSuffix(r.InputURL, "/"+strconv.FormatUint(uint64(core.MovieKey(1)), 10)) {
					return nil, fmt.Errorf("scheduled source sought at EOF")
				}
				return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: ctx}, nil
			}}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner}
			// Its files have an hour of two and a half: cut off, not over.
			prog := Programme{ID: "expired-runtime", ChannelID: c.ID, Start: now.Add(-time.Hour), End: now.Add(90 * time.Minute), Item: c.Items[0]}
			d, release, err := p.programme(prog).open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			defer release()
			if d.(*overlayDecoder).policy.programme.Item.Key != c.Items[1].Key {
				t.Fatal("duration-length offset did not substitute")
			}
		})
	})
	t.Run("runtime retry retains scheduled offset", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			f := smallBroadcastFormat()
			pb := &programmeSourcePlayback{ready: map[core.RatingKey]string{}}
			s := testService(t, Options{Playback: pb})
			c := testChannel()
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			var offsets []time.Duration
			runner := &broadcastFakeRunner{decoder: func(ctx context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
				offsets = append(offsets, r.Offset)
				return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: ctx}, nil
			}}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner}
			prog := Programme{ID: "scheduled", ChannelID: c.ID, Start: now.Add(-18 * time.Minute), End: now.Add(time.Hour), Item: c.Items[0]}
			plan := p.programme(prog)
			d, release, err := plan.open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			d.Close()
			release()
			if retry := plan.failed(errors.New("decoder stalled")); time.Until(retry) > time.Second {
				t.Fatal("runtime failover delayed")
			}
			time.Sleep(time.Second)
			d, release, err = plan.open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			defer release()
			if len(pb.caps[1].BroadcastExclude) != 1 {
				t.Fatal("retry reused failed release")
			}
			if offsets[1] < 18*time.Minute || offsets[1] > 19*time.Minute {
				t.Fatalf("retry sought outside programme position: %v", offsets)
			}
		})
	})
	t.Run("stalled programme never airs off air", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			origin := time.Now()
			f := smallBroadcastFormat()
			programmeReady := make(chan struct{})
			programme := broadcastPlan{id: "programme", programme: true, mediaKey: core.MovieKey(1), start: origin, end: origin.Add(time.Hour), open: func(ctx context.Context) (transcode.Decoder, func(), error) {
				select {
				case <-programmeReady:
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
				return &broadcastFakeDecoder{origin: origin, format: f, closed: make(chan struct{}), value: 90, stall: true}, nil, nil
			}}
			planner := coldHoldPlanner{
				elementBroadcastPlanner: elementBroadcastPlanner{programme},
				screenPlan:              broadcastPlan{id: "offair", open: coldHoldOpen(f, 10, 0)},
				card:                    broadcastPlan{id: "moment-card", element: "ident", open: coldHoldOpen(f, 30, 0)},
			}
			b, runner := newColdHoldBroadcast(t, planner, f)
			defer b.close()
			encoder := runner.encoders[0]
			// Keep the programme stalled until the first picture is on air.
			ctx, cancel := context.WithDeadline(t.Context(), origin.Add(b.openingHoldBudget()))
			defer cancel()
			if err := encoder.waitForFrames(ctx, 0, func(frame transcode.RawFrame) bool {
				if frame.Video[0] != 30 {
					t.Errorf("frame 0: want recovery card 30, got %d", frame.Video[0])
				}
				return true
			}); err != nil {
				t.Fatalf("waiting for the opening recovery card: %v", err)
			}
			close(programmeReady)
			time.Sleep(time.Until(origin.Add(25 * time.Second)))
			synctest.Wait()
			b.close()
			frames := encoder.snapshot()
			if len(frames) < 700 {
				t.Fatal("channel clock stopped")
			}
			recovered := false
			for n, frame := range frames {
				// After that the screen says that the channel is reconnecting.
				if frame.Video[0] == 10 && f.FrameTime(int64(n)+1) < broadcastColdProgrammeWait {
					t.Fatalf("off air at frame %d during recovery", n)
				}
				recovered = recovered || frame.Video[0] == 90
			}
			if !recovered {
				t.Fatal("programme never replaced the recovery card")
			}
		})
	})
}

func TestProgrammeAcquisitionTimeoutAdvancesToColdStandIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		f := smallBroadcastFormat()
		c := testChannel()
		first, next := c.Items[0].Key, c.Items[1].Key
		pb := &programmeSourcePlayback{
			ready:  map[core.RatingKey]string{},
			delays: map[core.RatingKey]time.Duration{first: programmeSourceDeadline + time.Second},
		}
		s := testService(t, Options{Playback: pb})
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		c.Fallback = []Item{c.Items[1]}
		runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
			return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
		}}
		p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner}
		prog := Programme{ID: "scheduled", ChannelID: c.ID, Start: now.Add(-18 * time.Minute), End: now.Add(time.Hour), Item: c.Items[0]}
		plan := p.programme(prog)
		if _, _, err := plan.open(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first acquisition returned %v", err)
		} else {
			plan.failed(err)
		}
		d, release, err := plan.open(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		defer release()
		if got := d.(*overlayDecoder).policy.programme.Item.Key; got != next {
			t.Fatalf("prepared %d, want %d", got, next)
		}
		if len(pb.caps) != 2 || pb.caps[1].BroadcastReadyRelease != "" {
			t.Fatalf("expected one cold attempt for each item, got %+v", pb.caps)
		}
	})
}

func TestNextProgrammeUsesItsBestCopy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		starts  time.Duration // from now
		delay   time.Duration // to open any copy
		refuse  bool          // the best copy does not open
		full    []bool        // BroadcastPreloadSource per attempt
		readyBy time.Duration
	}{
		{name: "prepared before it starts", starts: 3 * time.Minute, delay: 20 * time.Second, full: []bool{true}, readyBy: 20 * time.Second},
		{name: "on air already", starts: -time.Minute, full: []bool{false}, readyBy: 0},
		{name: "starts too soon", starts: 40 * time.Second, full: []bool{false}, readyBy: 0},
		{name: "does not open", starts: 3 * time.Minute, refuse: true, full: []bool{true, false}, readyBy: 0},
		{name: "never finishes opening", starts: 3 * time.Minute, delay: 2 * time.Minute, full: []bool{true, false}, readyBy: 73 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				f := smallBroadcastFormat()
				key := core.MovieKey(1)
				pb := &bestCopyPlayback{refuse: tc.refuse, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}, delays: map[core.RatingKey]time.Duration{key: tc.delay}}}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				d, release, err := p.programme(Programme{ID: "next", ChannelID: c.ID, Start: now.Add(tc.starts), End: now.Add(time.Hour), Item: c.Items[0]}).open(t.Context())
				took := time.Since(now)
				if err == nil {
					d.Close()
					release()
				} else if tc.delay < time.Minute {
					t.Fatal(err)
				}
				var full []bool
				pb.sourceMu.Lock()
				for _, caps := range pb.caps {
					full = append(full, caps.BroadcastPreloadSource)
					if caps.BroadcastBitrateKbps != 3000 {
						t.Fatalf("channel limit changed to %d", caps.BroadcastBitrateKbps)
					}
				}
				pb.sourceMu.Unlock()
				if fmt.Sprint(full) != fmt.Sprint(tc.full) || took > tc.readyBy+time.Second {
					t.Fatalf("attempts %v after %s, want %v within %s", full, took, tc.full, tc.readyBy)
				}
				if tc.starts > 0 && time.Now().After(now.Add(tc.starts)) {
					t.Fatal("preparation ran past the programme's start")
				}
			})
		})
	}
}

type bestCopyPlayback struct {
	programmeSourcePlayback
	refuse bool
	least  int    // kbps of the smallest copy there is
	only   string // the one copy there is
	gone   bool   // there is none
}

func (p *bestCopyPlayback) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	if p.gone || p.only != "" && slices.Contains(c.BroadcastExclude, p.only) {
		p.sourceMu.Lock()
		p.caps = append(p.caps, c)
		p.sourceMu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if p.refuse && c.BroadcastPreloadSource || c.BroadcastBitrateKbps < p.least {
		p.sourceMu.Lock()
		p.caps = append(p.caps, c)
		p.sourceMu.Unlock()
		return nil, errors.Join(core.ErrNotAvailable, &core.ChannelSourceLimitError{NeedsKbps: p.least})
	}
	ps, err := p.programmeSourcePlayback.PrepareChannel(ctx, u, k, c, g)
	if err == nil && p.only != "" {
		ps.Resolution = &core.Resolution{Release: core.Release{ID: p.only}}
	}
	return ps, err
}

// Someone who tunes in while a programme is on gets a copy that looks like the
// channel's picture. One that doesn't open or stalls gives way to a smaller one.
func TestFirstCopyOfARunningProgrammeMayBeLarger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		f := smallBroadcastFormat()
		pb := &bestCopyPlayback{programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}, delays: map[core.RatingKey]time.Duration{}}}
		s := testService(t, Options{Playback: pb})
		c := testChannel()
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
			return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
		}}
		p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 6000, firstKbps: firstCopyKbps(true)}
		programme := Programme{ID: "on", ChannelID: c.ID, Start: now.Add(-20 * time.Minute), End: now.Add(time.Hour), Item: c.Items[0]}
		open := func() int {
			t.Helper()
			d, release, err := p.programme(programme).open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			d.Close()
			release()
			pb.sourceMu.Lock()
			defer pb.sourceMu.Unlock()
			return pb.caps[len(pb.caps)-1].BroadcastBitrateKbps
		}
		if kbps := open(); kbps != firstCopyHardwareKbps {
			t.Fatalf("the first copy may have %d kbps", kbps)
		}
		p.sourceMu.Lock()
		for _, state := range p.sources {
			state.excluded[programme.Item.Key] = []string{"stalled"}
		}
		p.sourceMu.Unlock()
		if kbps := open(); kbps != 6000 {
			t.Fatalf("after a copy that stalled the next may have %d kbps", kbps)
		}
	})
}

// A channel is never empty while its programme has a copy: with none within the
// limit the smallest is opened, and one that stalled is opened again. Without
// any it looks for one less and less often.
func TestProgrammeWithOnlyLargeCopiesIsShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		f := smallBroadcastFormat()
		pb := &bestCopyPlayback{least: 12000, only: "only", programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}, delays: map[core.RatingKey]time.Duration{}}}
		s := testService(t, Options{Playback: pb})
		c := testChannel()
		c.Items = c.Items[:1]
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
			return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
		}}
		p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000, firstKbps: firstCopyKbps(false)}
		plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: now.Add(-20 * time.Minute), End: now.Add(time.Hour), Item: c.Items[0]})
		tried := func() string {
			var out []int
			pb.sourceMu.Lock()
			for _, caps := range pb.caps {
				out = append(out, caps.BroadcastBitrateKbps)
			}
			pb.caps = nil
			pb.sourceMu.Unlock()
			return fmt.Sprint(out)
		}
		// play opens the programme as the channel does, until it has a picture.
		play := func(within time.Duration) {
			t.Helper()
			for began := time.Now(); ; {
				d, release, err := plan.open(t.Context())
				if err == nil {
					d.Close()
					release()
					return
				}
				if time.Since(began) > within {
					t.Fatalf("empty for %v: %v", within, err)
				}
				time.Sleep(time.Until(plan.failed(err)))
			}
		}
		play(0)
		if got := tried(); got != "[10000 12000]" {
			t.Fatalf("limits tried %s", got)
		}
		time.Sleep(time.Until(plan.failed(errors.New("stalled"))))
		play(5 * time.Second)

		// On a line that stays too slow it doesn't stall all the time.
		opened := 0
		for began := time.Now(); time.Since(began) < 5*time.Minute; opened++ {
			time.Sleep(time.Until(plan.failed(errors.New("stalled"))))
			play(programmeCopiesAgain + 5*time.Second)
		}
		if opened > 12 {
			t.Fatalf("opened %d times in five minutes", opened)
		}

		tried()
		pb.gone = true
		for began := time.Now(); time.Since(began) < 10*time.Minute; {
			if _, _, err := plan.open(t.Context()); err != nil {
				time.Sleep(time.Until(plan.failed(err)))
			}
		}
		if n := strings.Count(tried(), " ") + 1; n > 30 {
			t.Fatalf("%d searches in ten minutes without a copy", n)
		}
		pb.gone = false
		play(programmeCopiesAgain + 5*time.Second)
	})
}

// refusingPlayback refuses every copy, or hands out copies that never play.
type refusingPlayback struct {
	programmeSourcePlayback
	refuse func(asked int) error
	asked  int
}

func (p *refusingPlayback) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	p.sourceMu.Lock()
	p.asked++
	err := p.refuse(p.asked)
	p.sourceMu.Unlock()
	time.Sleep(time.Millisecond)
	if err != nil {
		return nil, err
	}
	return p.programmeSourcePlayback.PrepareChannel(ctx, u, k, c, g)
}

// Whatever a provider answers, and however fast, a channel asks for a film only
// so often.
func TestRefusedProgrammeIsNotAskedForWithoutEnd(t *testing.T) {
	for name, refuse := range map[string]func(int) error{
		"refused":     func(int) error { return errors.New("refused") },
		"no copy":     func(int) error { return core.ErrNotAvailable },
		"never plays": func(int) error { return nil },
		"always bigger": func(asked int) error {
			return errors.Join(core.ErrNotAvailable, &core.ChannelSourceLimitError{NeedsKbps: 20000 + asked})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				pb := &refusingPlayback{refuse: refuse}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000, firstKbps: firstCopyKbps(false)}
				start := time.Now().Add(programmePrewarm)
				plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: start, End: start.Add(2 * time.Hour), Item: c.Items[0]})
				// ask opens the programme as the channel does and counts the requests.
				ask := func(until time.Time) int {
					before := pb.asked
					for time.Now().Before(until) {
						d, release, err := plan.open(t.Context())
						if err == nil {
							d.Close()
							release()
							err = errors.New("stalled")
						}
						retry := time.Now().Add(time.Second)
						if !time.Now().Before(start) {
							retry = plan.failed(err)
						}
						time.Sleep(time.Until(retry))
					}
					return pb.asked - before
				}
				if n := ask(start); n > 80 {
					t.Errorf("%d requests before the start", n)
				}
				if n := ask(start.Add(time.Minute)); n > 60 {
					t.Errorf("%d requests in the first minute", n)
				}
				if n := ask(start.Add(time.Hour)); n > 300 {
					t.Errorf("%d requests in the first hour", n)
				}
				t.Logf("%d requests in all", pb.asked)
			})
		})
	}
}

// shortEpisodes has files of 22 minutes, listed in the guide with 30.
type shortEpisodes struct {
	programmeSourcePlayback
	measured bool // the length is known by the time the file ends
	copies   int  // there are, if not any number
	cut      int  // so many of them are cut off, the others run 30 minutes
	unprobed int  // so many sessions open before the length of their file is known
}

func (p *shortEpisodes) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	ps, err := p.programmeSourcePlayback.PrepareChannel(ctx, u, k, c, g)
	if p.copies > 0 && len(c.BroadcastExclude) >= p.copies {
		return nil, core.ErrNotAvailable
	}
	ps.Info.Duration = 22 * time.Minute
	if p.cut > 0 && len(c.BroadcastExclude) >= p.cut {
		ps.Info.Duration = 30 * time.Minute
	}
	if len(p.caps) <= p.unprobed {
		ps.Info.Duration, ps.Info.Estimated = 30*time.Minute, true
	}
	return ps, err
}

func (p *shortEpisodes) Session(string) (*core.PlaySession, bool) {
	return &core.PlaySession{Info: core.MediaInfo{Duration: 22 * time.Minute}}, p.measured
}

// Where an episode is shorter than the guide says, the card for the next one
// fills the rest, also for somebody who tunes in then, and after a file whose
// length wasn't known. A second copy has to say the same, unless there is none:
// the first may be cut off. No other episode is tried: they are all as short.
func TestShortEpisodeIsFollowedByTheNextCard(t *testing.T) {
	for name, tc := range map[string]struct {
		into, unprobed, copies, cut int
		asked                       int // for a copy; the last answer can be that there is none
		plays                       bool
	}{
		"tuned in after its end":           {into: 25, asked: 2},
		"the only copy":                    {into: 25, copies: 1, asked: 2},
		"the first copy is cut off":        {into: 25, cut: 1, asked: 2, plays: true},
		"ended with an unknown length":     {into: 20, unprobed: 1, asked: 2},
		"the only copy, an unknown length": {into: 20, unprobed: 1, copies: 1, asked: 2},
		"cut off, with an unknown length":  {into: 20, unprobed: 1, cut: 1, asked: 2, plays: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				pb := &shortEpisodes{unprobed: tc.unprobed, copies: tc.copies, cut: tc.cut, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}}}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				c.Items = nil
				for i := range 20 {
					c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprint("Episode ", i+1), DurationMS: (30 * time.Minute).Milliseconds()})
				}
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				start := time.Now().Add(-time.Duration(tc.into) * time.Minute)
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: start, End: start.Add(30 * time.Minute), Item: c.Items[0]})
				d, release, err := plan.open(t.Context())
				if err == nil {
					d.Close()
					release()
					if tc.plays && tc.unprobed == 0 {
						return
					}
					time.Sleep(time.Until(start.Add(22 * time.Minute)))
					pb.measured = true
					input := &broadcastInput{source: d.(*overlayDecoder).source, lastFrameAt: time.Now()}
					input.decodedFrames = int64(2 * time.Minute / f.FrameTime(1))
					if (&broadcast{planner: p, format: f, logger: s.o.Logger}).finishedProgramme(plan, input, time.Now()) {
						t.Fatal("no other copy was asked for")
					}
					time.Sleep(time.Until(plan.failed(io.EOF)))
					d, release, err = plan.open(t.Context())
					if tc.plays && err == nil {
						d.Close()
						release()
						return
					}
				}
				if tail, ok := p.tailPlan(plan.id); !ok || tail.element != "break" || !tail.end.Equal(plan.end) || time.Since(tail.start) > time.Second {
					t.Fatalf("after %v: %+v", err, tail)
				}
				if len(pb.caps) != tc.asked {
					t.Errorf("%d files opened, want %d", len(pb.caps), tc.asked)
				}
			})
		})
	}
}

// ownCopies has the first title in copies of these lengths; every other title is
// long and ready at once.
type ownCopies struct {
	programmeSourcePlayback
	lengths []time.Duration
	slow    time.Duration // the time each copy after the first takes to open
	unknown bool          // no length is ever known
	listed  time.Duration // what the library says then
	opened  int
}

func (p *ownCopies) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	n := 0
	if own := k == core.MovieKey(1); own {
		for n < len(p.lengths) && slices.Contains(c.BroadcastExclude, fmt.Sprint("copy", n)) {
			n++
		}
		if n > 0 {
			select {
			case <-time.After(p.slow):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if n == len(p.lengths) {
			return nil, core.ErrNotAvailable
		}
		p.opened++
	}
	ps, err := p.programmeSourcePlayback.PrepareChannel(ctx, u, k, c, g)
	if err == nil && k == core.MovieKey(1) {
		ps.Info.Duration, ps.Info.Estimated = p.lengths[n], p.unknown
		ps.Resolution = &core.Resolution{Release: core.Release{ID: fmt.Sprint("copy", n)}}
		if p.unknown {
			ps.Info.Duration = cmp.Or(p.listed, 11*time.Minute)
		}
	}
	return ps, err
}

func (p *ownCopies) Session(string) (*core.PlaySession, bool) { return nil, false }

// Another title never takes the place of one that has a whole copy, however much
// the first is cut off, nor of one that is over: its card stands then.
func TestOwnCopiesComeBeforeAnotherTitle(t *testing.T) {
	const m = time.Minute
	for name, tc := range map[string]struct {
		lengths []time.Duration // each file, at most 11 minutes
		into    time.Duration
		watched time.Duration // a viewer sees the first copy up to here
		slow    time.Duration
		opened  int
		card    bool // instead of the title's own picture
	}{
		"the first cut off":                    {lengths: []time.Duration{3 * m, 11 * m}, into: 270 * time.Second, opened: 2},
		"the second slow":                      {lengths: []time.Duration{3 * m, 11 * m}, into: 270 * time.Second, slow: 9 * time.Second, opened: 2},
		"two cut off":                          {lengths: []time.Duration{3 * m, 2 * m, 11 * m}, into: 270 * time.Second, opened: 3},
		"both over":                            {lengths: []time.Duration{6 * m, 6 * m}, into: 7 * m, opened: 2, card: true},
		"the only one over":                    {lengths: []time.Duration{6 * m}, into: 7 * m, opened: 1, card: true},
		"unknown lengths, watched, both over":  {lengths: []time.Duration{10 * m, 10 * m}, into: m, watched: 10 * m, slow: 5 * time.Second, opened: 2, card: true},
		"unknown length, watched, the only":    {lengths: []time.Duration{10 * m}, into: m, watched: 10 * m, opened: 2, card: true},
		"unknown lengths, watched, the first":  {lengths: []time.Duration{2 * m, 11 * m}, into: m, watched: 2 * m, slow: 5 * time.Second, opened: 2},
		"unknown length, breaks off, the only": {lengths: []time.Duration{11 * m}, into: m, watched: 2 * m, opened: 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				pb := &ownCopies{lengths: tc.lengths, slow: tc.slow, unknown: tc.watched > 0, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{core.MovieKey(2): "ready-2", core.MovieKey(3): "ready-3"}}}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				c.Items = nil
				for i := range 3 {
					c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprint("Episode ", i+1), DurationMS: (11 * m).Milliseconds()})
				}
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
					if own := strings.HasSuffix(r.InputURL, "/"+strconv.FormatUint(uint64(core.MovieKey(1)), 10)); own && r.Offset >= tc.lengths[(pb.opened-1)%len(tc.lengths)] {
						return nil, fmt.Errorf("no picture: %w", io.EOF)
					}
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				start := time.Now().Add(-tc.into)
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: start, End: start.Add(11 * m), Item: c.Items[0]})
				d, release, err := plan.open(t.Context())
				if tc.watched > 0 {
					if err != nil {
						t.Fatal(err)
					}
					d.Close()
					release()
					time.Sleep(time.Until(start.Add(tc.watched)))
					input := &broadcastInput{source: d.(*overlayDecoder).source, lastFrameAt: time.Now()}
					input.decodedFrames = int64((tc.watched - tc.into) / f.FrameTime(1))
					if (&broadcast{planner: p, format: f, logger: s.o.Logger}).finishedProgramme(plan, input, time.Now()) {
						t.Fatal("over after one file of unknown length")
					}
					time.Sleep(time.Until(plan.failed(io.EOF)))
					d, release, err = plan.open(t.Context())
				}
				if err == nil {
					defer d.Close()
					defer release()
					if on := d.(*overlayDecoder).policy.programme.Item.Key; tc.card || on != core.MovieKey(1) {
						t.Errorf("title %d is on", on.TMDB())
					}
				}
				if _, card := p.tailPlan(plan.id); card != tc.card {
					t.Errorf("card %t: %v", card, err)
				}
				if pb.opened != tc.opened {
					t.Errorf("%d files opened, want %d", pb.opened, tc.opened)
				}
			})
		})
	}
}

// A film of unknown length whose line breaks off at a third, and again when it is
// opened anew, isn't over: it goes on when the line is back, and no other title
// plays until then. After many tries one does.
func TestFilmGoesOnWhenTheLineIsBack(t *testing.T) {
	for name, back := range map[string]time.Duration{"after seconds": 5 * time.Second, "after a minute": time.Minute, "never": 0} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const m = time.Minute
				f := smallBroadcastFormat()
				pb := &ownCopies{lengths: []time.Duration{120 * m}, listed: 120 * m, unknown: true, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{core.MovieKey(2): "ready-2"}}}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				c.Items = nil
				for i := range 2 {
					c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprint("Film ", i+1), DurationMS: (120 * m).Milliseconds()})
				}
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				down := false
				runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
					if down && strings.HasSuffix(r.InputURL, "/"+strconv.FormatUint(uint64(core.MovieKey(1)), 10)) {
						return nil, fmt.Errorf("Stream ends prematurely: %w", io.EOF)
					}
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				start := time.Now().Add(-30 * m)
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: start, End: start.Add(120 * m), Item: c.Items[0]})
				d, release, err := plan.open(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				d.Close()
				release()
				time.Sleep(time.Until(start.Add(40 * m)))
				down = true
				broke := time.Now()
				input := &broadcastInput{source: d.(*overlayDecoder).source, lastFrameAt: broke}
				input.decodedFrames = int64(10 * m / f.FrameTime(1))
				if (&broadcast{planner: p, format: f, logger: s.o.Logger}).finishedProgramme(plan, input, broke) {
					t.Fatal("the film counts as over")
				}
				for err = io.EOF; err != nil; d, release, err = plan.open(t.Context()) {
					time.Sleep(time.Until(plan.failed(err)))
					down = back == 0 || time.Since(broke) < back
					if _, card := p.tailPlan(plan.id); card || time.Since(broke) > 10*m {
						t.Fatalf("after %v: card %t, %v", time.Since(broke), card, err)
					}
				}
				defer d.Close()
				defer release()
				want := core.MovieKey(1)
				if back == 0 {
					want = core.MovieKey(2)
				}
				after := time.Since(broke)
				if on := d.(*overlayDecoder).policy.programme.Item.Key; on != want || back > 0 && after > back+30*time.Second || pb.opened > slowProgrammeOpens/2 {
					t.Fatalf("film %d is on after %v and %d openings", on.TMDB(), after, pb.opened)
				}
				t.Logf("film on after %v and %d openings", after, pb.opened)
			})
		})
	}
}

// Only the end of the file is an end. A stream that breaks off before goes on
// from the next copy at the same place, also when the length isn't known.
func TestProgrammeThatBreaksOffGoesOn(t *testing.T) {
	for name, unprobed := range map[string]int{"known length": 0, "length known since": 1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				pb := &shortEpisodes{unprobed: unprobed, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}}}
				s := testService(t, Options{Playback: pb})
				c := testChannel()
				c.Items[0].Key = core.EpisodeKey(7, 1, 1)
				c.Items[0].DurationMS = (30 * time.Minute).Milliseconds()
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				var offsets []time.Duration
				runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
					offsets = append(offsets, r.Offset.Round(time.Second))
					return &programmeSourceDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, life: t.Context()}, nil
				}}
				p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				start := time.Now()
				plan := p.programme(Programme{ID: "on", ChannelID: c.ID, Start: start, End: start.Add(30 * time.Minute), Item: c.Items[0]})
				b := &broadcast{planner: p, format: f, logger: s.o.Logger}
				// watch opens the programme and reads it up to a minute of the file.
				watch := func(until time.Duration) bool {
					t.Helper()
					d, release, err := plan.open(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					defer d.Close()
					input := &broadcastInput{source: d.(*overlayDecoder).source, lastFrameAt: time.Now()}
					input.decodedFrames = int64((until - input.source.offset) / f.FrameTime(1))
					time.Sleep(time.Until(start.Add(until)))
					pb.measured = true
					return b.finishedProgramme(plan, input, time.Now())
				}
				if watch(10 * time.Minute) {
					t.Fatal("a stream that broke off counts as finished")
				}
				time.Sleep(time.Until(plan.failed(io.EOF)))
				if !watch(22 * time.Minute) {
					t.Fatal("the end of the file counts as a broken stream")
				}
				if tail, ok := p.tailPlan(plan.id); !ok || !tail.end.Equal(plan.end) {
					t.Fatalf("after the end: %+v", tail)
				}
				if fmt.Sprint(offsets) != "[0s 10m0s]" || len(pb.caps[1].BroadcastExclude) != 1 {
					t.Fatalf("opened at %v, without %v", offsets, pb.caps[1].BroadcastExclude)
				}
			})
		})
	}
}
