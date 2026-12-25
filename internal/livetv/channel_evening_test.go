package livetv

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// eveningTitle is a title as the lists have it and as its file is.
type eveningTitle struct {
	listed, real time.Duration
	unprobed     bool // the length isn't known when it opens
	missing      bool // there is no copy
	broken       bool // the only copy doesn't play
}

type eveningPlayback struct {
	programmeSourcePlayback
	titles map[core.RatingKey]eveningTitle
}

func (p *eveningPlayback) info(ps *core.PlaySession, known bool) *core.PlaySession {
	title := p.titles[ps.Key]
	ps.Info = core.MediaInfo{Duration: title.real}
	if title.unprobed && !known {
		ps.Info = core.MediaInfo{Duration: title.listed, Estimated: true}
	}
	return ps
}

func (p *eveningPlayback) PrepareChannel(ctx context.Context, u *core.User, k core.RatingKey, c core.ClientCaps, g string) (*core.PlaySession, error) {
	if len(c.BroadcastExclude) > 0 || p.titles[k].missing {
		return nil, core.ErrNotAvailable // there is one copy of each
	}
	ps, err := p.programmeSourcePlayback.PrepareChannel(ctx, u, k, c, g)
	return p.info(ps, false), err
}

func (p *eveningPlayback) Session(id string) (*core.PlaySession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ps := range p.prepared {
		if ps.ID == id && time.Since(p.starts[ps.Key]) > time.Minute {
			copied := *ps
			return p.info(&copied, true), true
		}
	}
	return nil, false
}

// eveningDecoder plays a file whose pictures all show its number, to its end.
type eveningDecoder struct {
	*broadcastFakeDecoder
	left int64
}

func (d *eveningDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.left <= 0 {
		return transcode.RawFrame{}, io.EOF
	}
	d.left--
	return d.broadcastFakeDecoder.Next(ctx)
}

// An evening on a channel whose files aren't as long as the lists say. One title
// follows the other. Where the length was known beforehand there is no gap at
// all, and else the card for the seconds in which the next one opens. The guide
// agrees with the picture at every boundary, and what was on doesn't move. Where a
// title can't be shown the next one follows after some seconds, for that time.
func TestAnEveningWithoutGaps(t *testing.T) {
	titles := map[core.RatingKey]eveningTitle{
		core.MovieKey(1): {listed: 30 * time.Minute, real: 27*time.Minute + 30*time.Second},
		core.MovieKey(2): {listed: 30 * time.Minute, real: 28 * time.Minute},
		core.MovieKey(3): {listed: 30 * time.Minute, real: 32 * time.Minute},
		core.MovieKey(4): {listed: 30 * time.Minute, real: 27*time.Minute + 10*time.Second, unprobed: true},
		core.MovieKey(5): {listed: 30 * time.Minute, real: 30*time.Minute + 5*time.Second},
		core.MovieKey(6): {listed: 30 * time.Minute, real: 30 * time.Minute, missing: true},
		core.MovieKey(8): {listed: 30 * time.Minute, real: 45 * time.Minute}, // another cut
		core.MovieKey(7): {listed: 30 * time.Minute, real: 30 * time.Minute, broken: true},
	}
	synctest.Test(t, func(t *testing.T) {
		f := smallBroadcastFormat()
		pb := &eveningPlayback{titles: titles, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}}}
		s := testService(t, Options{Playback: pb})
		c := testChannel()
		c.Items = nil
		for i := range len(titles) {
			key := core.MovieKey(int64(i + 1))
			c.Items = append(c.Items, Item{Key: key, Title: strconv.Itoa(i + 1), DurationMS: titles[key].listed.Milliseconds()})
		}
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
			key, _ := strconv.ParseUint(r.InputURL[strings.LastIndexByte(r.InputURL, '/')+1:], 10, 64)
			time.Sleep(time.Second) // a file takes a moment to open
			if titles[core.RatingKey(key)].broken {
				return nil, errors.New("no picture")
			}
			number := byte(core.RatingKey(key) - core.MovieKey(0))
			return &eveningDecoder{&broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 100 + number}, int64((titles[core.RatingKey(key)].real - r.Offset) / f.FrameTime(1))}, nil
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
		guide := func(at time.Time) Programme {
			ps := s.virtualProgrammes(c, at, at.Add(time.Second), "guide")
			if len(ps) == 0 {
				return Programme{}
			}
			return ps[0]
		}
		b.start()
		var told []Programme
		for range 5 * 60 {
			time.Sleep(time.Minute)
			s.noteVirtualGuideDemand(c.ID, false)
			p := guide(time.Now())
			if titles[p.Item.Key].missing || titles[p.Item.Key].broken {
				continue
			}
			if len(told) == 0 || told[len(told)-1].ID != p.ID {
				told = append(told, p)
			}
		}
		synctest.Wait()
		b.close()
		card, last := 0, byte(0)
		for _, frame := range runner.encoders[0].snapshot() {
			at, value := frame.OutputTime, frame.Video[0]
			if at.Sub(begin) < time.Minute {
				continue // the first one opens
			}
			if value < 100 {
				if card++; time.Duration(card)*f.FrameTime(1) > 40*time.Second {
					t.Fatalf("a card stands at %v", at.Sub(begin))
				}
			} else if value != last {
				card = 0
				p := guide(at)
				if p.Item.Title != strconv.Itoa(int(value-100)) || last != 0 && at.Sub(p.Start) > 15*time.Second {
					t.Errorf("at %v the picture is %d, the guide has %s since %v", at.Sub(begin), value-100, p.Item.Title, p.Start.Sub(begin))
				}
				t.Logf("%v: %s", at.Sub(begin).Round(time.Second/10), p.Item.Title)
				last = value
			}
		}
		// What a viewer read about the programme on air holds, but for its end.
		now := s.virtualProgrammes(c, begin, begin.Add(5*time.Hour), "guide")
		noHoles(t, now, begin, begin.Add(5*time.Hour))
		aired := slices.DeleteFunc(slices.Clone(now), func(p Programme) bool { return titles[p.Item.Key].missing || titles[p.Item.Key].broken })
		for i, p := range aired {
			if i >= len(told) || p.ID != told[i].ID || p.Item.Key != told[i].Item.Key {
				t.Fatalf("programme %d was %+v, is %+v", i, told[min(i, len(told)-1)], p)
			}
		}
		for i, p := range now {
			if titles[p.Item.Key].missing || titles[p.Item.Key].broken {
				if got := p.End.Sub(p.Start); got > 30*time.Second {
					t.Errorf("%s can't be shown and has %v", p.Item.Title, got)
				}
				continue
			}
			if real := titles[p.Item.Key].real; i > 0 && i < len(now)-1 && !sameLength(p.End.Sub(p.Start), real, 15*time.Second) {
				t.Errorf("%s has %v, its file %v", p.Item.Title, p.End.Sub(p.Start), real)
			}
		}
	})
}
