package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// stepRunner counts live encoders against a hard limit, as a graphics card does.
type stepRunner struct {
	mu         sync.Mutex
	limit      int
	live, peak int
	encoders   []*stepEncoder
	tag        any
	origin     time.Time
	refuse     bool // optional steps
	fail       bool // every change
	tries      int
	hold       bool // changes wait for release
	held       []func()
}

type stepIndex struct {
	mu sync.Mutex
	stagedIndex
}

func (i *stepIndex) Latest() (transcode.Segment, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.stagedIndex.Latest()
}
func (i *stepIndex) Window(from, until time.Time) []transcode.Segment {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.stagedIndex.Window(from, until)
}
func (i *stepIndex) Since(seq int64, n int) []transcode.Segment {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.stagedIndex.Since(seq, n)
}
func (i *stepIndex) Generation(id uint64) (transcode.GenerationFormat, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.stagedIndex.Generation(id)
}

type stepEncoder struct {
	costEncoder
	runner *stepRunner
	media  *stepIndex
	req    transcode.EncoderRequest
	once   sync.Once
	speed  float64
}

func (r *stepRunner) StartDecoder(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
	return nil, core.ErrNotAvailable
}
func (r *stepRunner) StartEncoder(_ context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live >= r.limit {
		return nil, transcode.ErrTooManyTranscodes
	}
	r.live++
	r.peak = max(r.peak, r.live)
	index := &stepIndex{}
	index.name = req.SessionID
	id := index.run(r.tag, req.StartSeq, r.origin.Add(time.Duration(req.StartSeq)*2*time.Second), 3, req.Decision.MaxHeight)
	format := index.formats[id]
	format.Bandwidth = req.Decision.BitrateKbps * 1000
	index.formats[id] = format
	e := &stepEncoder{costEncoder: costEncoder{index: index}, runner: r, media: index, req: req, speed: 1}
	r.encoders = append(r.encoders, e)
	return e, nil
}
func (e *stepEncoder) Write(ctx context.Context, _ transcode.RawFrame) error { return ctx.Err() }
func (e *stepEncoder) RealtimeSpeed() float64 {
	e.runner.mu.Lock()
	defer e.runner.mu.Unlock()
	return e.speed
}
func (e *stepEncoder) Close() error {
	e.once.Do(func() {
		e.runner.mu.Lock()
		e.runner.live--
		e.runner.mu.Unlock()
		e.media.mu.Lock()
		e.media.ended = true
		e.media.mu.Unlock()
	})
	return nil
}
func (e *stepEncoder) Retune(to, _ transcode.RetuneStep) <-chan transcode.RetuneResult {
	done := make(chan transcode.RetuneResult, 1)
	e.runner.mu.Lock()
	defer e.runner.mu.Unlock()
	e.runner.tries++
	if e.runner.fail || e.runner.refuse && to.Work.Kind == transcode.ChannelWorkOptional {
		done <- transcode.RetuneResult{Err: transcode.ErrNoChannelCapacity}
		return done
	}
	if e.runner.hold {
		e.runner.held = append(e.runner.held, func() {
			e.runner.mu.Lock()
			defer e.runner.mu.Unlock()
			e.apply(to, done)
		})
		return done
	}
	e.apply(to, done)
	return done
}

func (e *stepEncoder) apply(to transcode.RetuneStep, done chan transcode.RetuneResult) {
	e.media.mu.Lock()
	defer e.media.mu.Unlock()
	last, _ := e.media.stagedIndex.Latest()
	e.media.run(e.runner.tag, last.Seq+1, last.Start.Add(last.Duration), 3, e.req.Decision.MaxHeight)
	last, _ = e.media.stagedIndex.Latest()
	format := e.media.formats[last.Generation]
	format.Bandwidth = to.BitrateKbps * 1000
	e.media.formats[last.Generation] = format
	done <- transcode.RetuneResult{Seq: last.Seq - 2}
}

type stepChannel struct {
	*stagedChannel
	runner *stepRunner
	reg    broadcastRegistry
}

// newStepChannel is a channel whose better picture is 1080p at 8000 kbps and
// whose baseline is 720p at 3000, as on a host without a graphics card.
func newStepChannel(t *testing.T, limit int) *stepChannel {
	return newStepOutput(newStagedChannel(t), limit)
}

// newStepOutput needs no service: enough to attach viewers, not to serve them.
func newStepOutput(c *stagedChannel, limit int) *stepChannel {
	h := &stepChannel{stagedChannel: c}
	h.runner = &stepRunner{limit: limit, tag: h.tag, origin: h.now}
	b := h.b
	b.runner, b.logger = h.runner, slog.New(slog.DiscardHandler)
	b.format = transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	b.picture = libraryPicture{height: 1080, kbps: 8000, upgraded: true}
	b.ladder = b.picture.ladder()
	h.reg.outputs = map[broadcastKey]*broadcast{{channelID: h.c.ID}: b}
	return h
}

// tune attaches a viewer limited to kbps (0 for no limit), as startBroadcastAttempt does.
func (h *stepChannel) tune(ctx context.Context, name string, kbps int) (*session, error) {
	caps := fmp4Caps
	caps.MaxBitrateKbps = kbps
	step := h.b.ladder.step(caps)
	lease, err := h.reg.acquire(ctx, broadcastKey{channelID: h.c.ID}, fmt.Sprintf("%d-%d", step.height, step.kbps), core.Decision{VideoCodec: "h264", MaxHeight: step.height, BitrateKbps: step.kbps},
		func() (*broadcast, error) { return nil, errors.New("the channel is already running") }, caps)
	if err == nil {
		if err = lease.awaitLimit(ctx); err != nil {
			lease.close()
		}
	}
	if err != nil {
		return nil, err
	}
	return &session{ctx: ctx, user: core.User{ID: 1, IsOwner: true}, ready: true, caps: caps, info: SessionInfo{ID: name, UserID: 1, Channel: h.c}, broadcast: lease}, nil
}

// running lists the pictures being encoded, highest bitrate first.
func (h *stepChannel) running() string {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	var rates []int
	for _, r := range h.b.renditions {
		rates = append(rates, r.now.kbps)
	}
	slices.Sort(rates)
	slices.Reverse(rates)
	return strings.Trim(fmt.Sprint(rates), "[]")
}

func (h *stepChannel) watching(ss *session) int {
	ss.broadcast.mu.Lock()
	defer ss.broadcast.mu.Unlock()
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	return ss.broadcast.attached.now.kbps
}

func (h *stepChannel) playlist(t *testing.T, ss *session) string {
	t.Helper()
	code, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
	if code != http.StatusOK {
		t.Fatalf("playlist: %d %s", code, body)
	}
	return body
}

// runs lists what a viewer is sent, one height and bitrate for each encoder run.
func (h *stepChannel) runs(t *testing.T, ss *session) (out []pictureStep) {
	t.Helper()
	h.playlist(t, ss)
	ss.delivery.mu.Lock()
	defer ss.delivery.mu.Unlock()
	for _, span := range ss.delivery.spans {
		_, _, height, bandwidth := span.format()
		out = append(out, pictureStep{height: height, kbps: bandwidth / 1000})
	}
	return out
}

func (h *stepChannel) stop() {
	h.b.close()
}

// The lab's four viewers use at most three encoders in every order, and two when
// there are only two. No limit is exceeded and
// nobody's picture changes size.
func TestViewersShareAFewPictures(t *testing.T) {
	orders := [][]int{}
	var permute func(done, rest []int)
	permute = func(done, rest []int) {
		if len(rest) == 0 {
			orders = append(orders, slices.Clone(done))
		}
		for i := range rest {
			permute(append(slices.Clone(done), rest[i]), slices.Delete(slices.Clone(rest), i, i+1))
		}
	}
	permute(nil, []int{0, 3000, 2500, 2000})
	for limit := 1; limit <= 4; limit++ {
		t.Run(fmt.Sprint("limit=", limit), func(t *testing.T) {
			for _, order := range orders {
				synctest.Test(t, func(t *testing.T) {
					h := newStepChannel(t, limit)
					defer h.stop()
					sessions := map[int]*session{}
					for _, kbps := range order {
						ss, err := h.tune(t.Context(), fmt.Sprint(kbps), kbps)
						if limit == 1 && kbps < 3000 && kbps > 0 && order[0] == 0 {
							// Beta 9 refuses a second picture too.
							if !errors.Is(err, transcode.ErrTooManyTranscodes) {
								t.Fatalf("order %v: %d: %v", order, kbps, err)
							}
							continue
						}
						if err != nil {
							t.Fatalf("order %v: %d was refused: %v", order, kbps, err)
						}
						sessions[kbps] = ss
					}
					synctest.Wait()
					h.runner.mu.Lock()
					peak := h.runner.peak
					h.runner.mu.Unlock()
					if want := map[bool]string{false: "8000 2000", true: "8000 3000 2000"}[limit > 2]; peak != min(limit, 3) || limit > 1 && h.running() != want {
						t.Fatalf("order %v: peak %d, running %s", order, peak, h.running())
					}
					for kbps, ss := range sessions {
						sent := h.runs(t, ss)
						for _, run := range sent {
							if kbps > 0 && run.kbps > kbps || run.height != sent[0].height {
								t.Fatalf("order %v: limit %d was sent %+v", order, kbps, sent)
							}
						}
					}
					h.b.mu.Lock()
					viewers, attached := h.b.viewers, 0
					for _, r := range h.b.renditions {
						attached += r.viewers
					}
					h.b.mu.Unlock()
					if viewers != len(sessions) || attached != len(sessions) {
						t.Fatalf("order %v: viewers=%d, on encoders=%d", order, viewers, attached)
					}
					for _, ss := range sessions {
						ss.broadcast.close()
						ss.delivery.close()
					}
				})
			}
		})
	}
}

// Without a free encoder, a viewer limited to 3000 has the full picture lowered to
// that, at its size, and it goes back up when they leave.
func TestFullPictureIsLoweredOnlyWhileAViewerNeedsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepChannel(t, 1)
		defer h.stop()
		full, err := h.tune(t.Context(), "full", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.runs(t, full); len(got) != 1 || got[0].kbps != 8000 {
			t.Fatalf("started at %+v", got)
		}
		limited, err := h.tune(t.Context(), "limited", 3000)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.runs(t, limited); len(got) != 1 || got[0].kbps != 3000 {
			t.Fatalf("the limited viewer was sent %+v", got)
		}
		if body := h.playlist(t, limited); strings.Contains(body, "DISCONTINUITY") {
			t.Fatalf("the limited viewer's playlist starts before their picture:\n%s", body)
		}
		time.Sleep(5 * time.Minute)
		if h.running() != "3000" {
			t.Fatalf("running %s while a limited viewer shares it", h.running())
		}
		limited.broadcast.close()
		time.Sleep(2 * time.Second)
		if h.running() != "8000" {
			t.Fatalf("running %s after the limited viewer left", h.running())
		}
		for _, run := range h.runs(t, full) {
			if run.height != 1080 {
				t.Fatalf("the picture changed size: %+v", h.runs(t, full))
			}
		}
		full.broadcast.close()
	})
}

// A viewer who joins a picture above their limit starts at once on what is there,
// if it is at most twice the limit. Nothing made after they joined exceeds it.
func TestLimitedViewerStartsOnMediaAlreadyThere(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kbps  int
		waits bool
	}{{"twice the limit", 6000, false}, {"more than twice", 6100, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newStepChannel(t, 1)
				defer h.stop()
				full, err := h.tune(t.Context(), "full", 0)
				if err != nil {
					t.Fatal(err)
				}
				h.runner.mu.Lock()
				h.runner.hold = true
				media := h.runner.encoders[0].media
				h.runner.mu.Unlock()
				size := func(from, kbps int) {
					media.mu.Lock()
					defer media.mu.Unlock()
					for i := from; i < len(media.segments); i++ {
						media.segments[i].Bytes = kbps * 1000 / 8 * 2
					}
				}
				size(0, tc.kbps)
				joined := make(chan *session, 1)
				go func() {
					ss, err := h.tune(t.Context(), "limited", 3000)
					if err != nil {
						t.Error(err)
					}
					joined <- ss
				}()
				synctest.Wait()
				if waiting := len(joined) == 0; waiting != tc.waits {
					t.Errorf("waiting=%v at %d kbps", waiting, tc.kbps)
				}
				if !tc.waits {
					ss := <-joined
					if n := strings.Count(h.playlist(t, ss), "#EXTINF"); n != 3 {
						t.Errorf("starts with %d segments", n)
					}
					// The same size again, but made after they joined.
					media.mu.Lock()
					last := media.segments[2]
					media.publish(h.tag, last.Generation, 3, last.Start.Add(2*time.Second), 1)
					media.mu.Unlock()
					size(3, tc.kbps)
					if n := strings.Count(h.playlist(t, ss), "#EXTINF"); n != 3 {
						t.Errorf("lists %d segments after one above the limit", n)
					}
					joined <- ss
				}
				h.runner.release()
				synctest.Wait()
				ss := <-joined
				if runs := h.runs(t, ss); runs[len(runs)-1].kbps != 3000 {
					t.Errorf("goes on with %+v", runs)
				}
				full.broadcast.close()
				ss.broadcast.close()
			})
		})
	}
}

// An encoder that falls behind works at a lower bitrate and the same size. A
// return that fails soon after waits twice as long; a refused one changes nothing.
func TestBusyPictureIsLoweredAndBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepChannel(t, 1)
		defer h.stop()
		full, err := h.tune(t.Context(), "full", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer full.broadcast.close()
		h.b.mu.Lock()
		r := h.b.renditions["1080-8000"]
		h.b.mu.Unlock()
		busy := func(on bool) { r.queue.mu.Lock(); r.queue.repeating = on; r.queue.mu.Unlock() }
		until := func(kbps string, limit time.Duration) time.Duration {
			t.Helper()
			for start := time.Now(); ; time.Sleep(time.Second) {
				if h.running() == kbps {
					return time.Since(start)
				}
				if time.Since(start) > limit {
					t.Fatalf("still %s after %s, want %s", h.running(), limit, kbps)
				}
			}
		}
		busy(true)
		if d := until("5000", 10*time.Second); d < 5*time.Second {
			t.Fatalf("lowered after %s on a passing dip", d)
		}
		time.Sleep(time.Minute)
		if h.running() != "5000" {
			t.Fatalf("lowered again to %s", h.running())
		}
		busy(false)
		if d := until("8000", 90*time.Second); d < 55*time.Second {
			t.Fatalf("returned after only %s", d)
		}
		busy(true)
		until("5000", 30*time.Second)
		busy(false)
		if d := until("8000", 3*time.Minute); d < 115*time.Second {
			t.Fatalf("a failed return was tried again after %s", d)
		}
		busy(true)
		until("5000", 30*time.Second)
		busy(false)
		h.runner.mu.Lock()
		h.runner.refuse = true
		h.runner.mu.Unlock()
		time.Sleep(15 * time.Minute)
		if h.running() != "5000" {
			t.Fatal("a refused return changed the picture")
		}
		h.runner.mu.Lock()
		h.runner.refuse = false
		h.runner.mu.Unlock()
		until("8000", 6*time.Minute)
		for _, run := range h.runs(t, full) {
			if run.height != 1080 {
				t.Fatalf("the picture changed size: %+v", h.runs(t, full))
			}
		}
	})
}

// The bitrate reported and encoded stay the same thing when a change fails, and a
// failure is not repeated every second.
func TestFailedLoweringLeavesTheBitrateAsItIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepChannel(t, 1)
		defer h.stop()
		full, err := h.tune(t.Context(), "full", 0)
		if err != nil {
			t.Fatal(err)
		}
		h.runner.mu.Lock()
		h.runner.fail = true
		h.runner.mu.Unlock()
		if _, err := h.tune(t.Context(), "limited", 3000); !errors.Is(err, transcode.ErrTooManyTranscodes) {
			t.Fatalf("a viewer was given more than their limit: %v", err)
		}
		h.b.mu.Lock()
		r := h.b.renditions["1080-8000"]
		viewers, limits := r.viewers, len(r.limits)
		h.b.mu.Unlock()
		if viewers != 1 || limits != 0 {
			t.Fatalf("the refused viewer left %d viewers and %d limits", viewers, limits)
		}
		r.queue.mu.Lock()
		r.queue.repeating = true
		r.queue.mu.Unlock()
		time.Sleep(2 * time.Minute)
		h.runner.mu.Lock()
		tries := h.runner.tries
		h.runner.mu.Unlock()
		h.b.mu.Lock()
		busy, now := r.busy, r.now.kbps
		h.b.mu.Unlock()
		if busy || now != 8000 {
			t.Fatalf("reports busy=%v at %d after no change succeeded", busy, now)
		}
		if tries < 3 || tries > 8 {
			t.Fatalf("tried %d times in two minutes", tries)
		}
		h.runner.mu.Lock()
		h.runner.fail = false
		h.runner.mu.Unlock()
		time.Sleep(2*time.Minute + 20*time.Second)
		if h.running() != "5000" {
			t.Fatalf("running %s once a change can succeed", h.running())
		}
		full.broadcast.close()
	})
}

// A raised encoder never exceeds the lowest limit on it, whoever joins or leaves.
func TestBitrateFollowsTheLowestViewer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepChannel(t, 1)
		defer h.stop()
		sessions := map[int]*session{}
		join := func(kbps int, want string) {
			t.Helper()
			ss, err := h.tune(t.Context(), fmt.Sprint(kbps), kbps)
			if err != nil {
				t.Fatal(err)
			}
			sessions[kbps] = ss
			if h.running() != want {
				t.Fatalf("%d joined: running %s, want %s", kbps, h.running(), want)
			}
		}
		leave := func(kbps int, want string) {
			t.Helper()
			sessions[kbps].broadcast.close()
			time.Sleep(15 * time.Second)
			if h.running() != want {
				t.Fatalf("%d left: running %s, want %s", kbps, h.running(), want)
			}
		}
		join(0, "8000")
		join(3000, "3000")
		join(5000, "3000")
		join(4000, "3000")
		leave(3000, "4000")
		leave(4000, "5000")
		for _, run := range h.runs(t, sessions[5000]) {
			if run.kbps > 5000 {
				t.Fatalf("limit 5000 was sent %+v", h.runs(t, sessions[5000]))
			}
		}
		leave(5000, "8000")
		sessions[0].broadcast.close()
	})
}

// Playback at the limit takes an encoder whose viewers another of the same size
// serves. They go on without a change of size.
func TestSpareEncoderIsOfferedToPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepChannel(t, 3)
		defer h.stop()
		h.b.picture = libraryPicture{hardware: true, height: 1080, kbps: 8000, upgraded: true}
		h.b.ladder = h.b.picture.ladder()
		sessions := map[int]*session{}
		for _, kbps := range []int{0, 3000, 2000} {
			ss, err := h.tune(t.Context(), fmt.Sprint(kbps), kbps)
			if err != nil {
				t.Fatal(err)
			}
			h.playlist(t, ss)
			sessions[kbps] = ss
		}
		if h.running() != "8000 3000 2000" {
			t.Fatalf("running %s", h.running())
		}
		h.b.mu.Lock()
		spare := h.b.spareLocked()
		only := 0
		for _, r := range h.b.renditions {
			if h.b.mateLocked(r) != nil {
				only++
			}
		}
		h.b.mu.Unlock()
		if spare == nil || spare.own.kbps != 3000 || only != 1 {
			t.Fatalf("offered %+v and %d in all", spare, only)
		}
		h.b.dropRendition(spare.id, spare) // what losing the slot ends in
		if h.runs(t, sessions[3000]); h.watching(sessions[3000]) != 2000 {
			t.Fatalf("the 3000 viewer went to %d", h.watching(sessions[3000]))
		}
		for _, ss := range sessions {
			ss.broadcast.close()
		}
	})
}

// Plex names the viewer's quality after the tune. It changes nothing for others,
// restarts nothing, and the first segment sent is within it.
func TestLateQualityAppliesBeforeTheFirstSegment(t *testing.T) {
	tune := func(t *testing.T, limit int, picture libraryPicture) (*stepChannel, *session) {
		transcoder := &spareTranscoder{limit: limit}
		h := newStepOutput(newStagedChannel(t, transcoder), limit)
		transcoder.runner, transcoder.steps = h.runner, h.runner
		h.b.picture, h.b.ladder = picture, picture.ladder()
		h.s.broadcasts.mu.Lock()
		h.s.broadcasts.outputs = h.reg.outputs
		h.s.broadcasts.mu.Unlock()
		ss, err := h.tune(t.Context(), "plex", 0)
		if err != nil {
			t.Fatal(err)
		}
		h.s.mu.Lock()
		h.s.sessions["plex"] = ss
		h.s.mu.Unlock()
		return h, ss
	}
	choose := func(t *testing.T, h *stepChannel, kbps, height int) {
		t.Helper()
		if _, err := h.s.SessionWithQuality(t.Context(), "plex", &core.User{ID: 1, IsOwner: true}, frontend.LiveTVPlaybackQuality{MaxBitrateKbps: kbps, MaxHeight: height, MaxWidth: height * 16 / 9}); err != nil {
			t.Fatal(err)
		}
	}
	within := func(t *testing.T, h *stepChannel, ss *session, kbps int) {
		t.Helper()
		runs := h.runs(t, ss)
		if len(runs) == 0 {
			t.Fatal("nothing to play")
		}
		for _, run := range runs {
			if run.kbps > kbps {
				t.Fatalf("limit %d was sent %+v", kbps, runs)
			}
		}
	}
	software := libraryPicture{height: 720, kbps: 5000, upgraded: true}
	hardware := libraryPicture{hardware: true, height: 1080, kbps: 8000, upgraded: true}
	t.Run("same picture", func(t *testing.T) {
		h, ss := tune(t, 1, software)
		defer h.stop()
		choose(t, h, 4000, 720)
		within(t, h, ss, 4000)
		if h.runner.peak != 1 || len(h.runner.encoders) != 1 {
			t.Fatalf("started %d encoders", len(h.runner.encoders))
		}
		// A retry without a quality keeps it; the menu can raise it again.
		choose(t, h, 0, 0)
		if h.running() != "4000" {
			t.Fatalf("running %s after a retry", h.running())
		}
	})
	t.Run("another viewer keeps their picture", func(t *testing.T) {
		h, ss := tune(t, 2, hardware)
		defer h.stop()
		other, err := h.tune(t.Context(), "other", 0)
		if err != nil {
			t.Fatal(err)
		}
		choose(t, h, 4000, 720)
		within(t, h, ss, 4000)
		if h.running() != "8000 3000" || h.watching(other) != 8000 {
			t.Fatalf("running %s", h.running())
		}
		h.b.mu.Lock()
		viewers := h.b.viewers
		h.b.mu.Unlock()
		if viewers != 2 {
			t.Fatalf("%d viewers counted for two", viewers)
		}
	})
	t.Run("the size they chose, with encoders to spare", func(t *testing.T) {
		h, ss := tune(t, 3, hardware)
		defer h.stop()
		if _, err := h.tune(t.Context(), "other", 0); err != nil {
			t.Fatal(err)
		}
		choose(t, h, 20000, 720)
		if got := h.runs(t, ss); len(got) != 1 || got[0].height != 720 || got[0].kbps != 5000 {
			t.Fatalf("chose 720p at 20000 and was sent %+v", got)
		}
	})
	t.Run("the running picture, when a movie needs the encoder", func(t *testing.T) {
		h, ss := tune(t, 2, hardware)
		defer h.stop()
		choose(t, h, 20000, 720)
		if got := h.runs(t, ss); len(got) != 1 || got[0].height != 1080 || h.runner.peak != 1 {
			t.Fatalf("chose 720p at 20000 and was sent %+v with %d encoders", got, h.runner.peak)
		}
	})
	t.Run("no encoder free", func(t *testing.T) {
		h, ss := tune(t, 1, hardware)
		defer h.stop()
		choose(t, h, 2000, 720)
		within(t, h, ss, 2000)
		if h.runner.peak != 1 {
			t.Fatalf("peak %d", h.runner.peak)
		}
	})
	t.Run("what is there is at most twice the limit", func(t *testing.T) {
		h, ss := tune(t, 1, software)
		defer h.stop()
		h.runner.mu.Lock()
		h.runner.hold = true // the lowered encoder has nothing yet
		media := h.runner.encoders[0].media
		h.runner.mu.Unlock()
		media.mu.Lock()
		for i := range media.segments {
			media.segments[i].Bytes = []int{2_100_000, 1_900_000, 800_000}[i] // 8400, 7600 and 3200 kbps
		}
		media.mu.Unlock()
		choose(t, h, 4000, 720)
		body := h.playlist(t, ss)
		if strings.Contains(body, "relay/0.") || !strings.Contains(body, "relay/1.") {
			t.Errorf("starts on the wrong segment:\n%s", body)
		}
		h.runner.release()
	})
	t.Run("no picture fits and others share the only encoder", func(t *testing.T) {
		h, ss := tune(t, 1, software)
		defer h.stop()
		other, err := h.tune(t.Context(), "other", 0)
		if err != nil {
			t.Fatal(err)
		}
		choose(t, h, 2000, 720)
		within(t, h, ss, 3000)
		if h.watching(other) != 3000 || h.runner.peak != 1 {
			t.Fatalf("the other viewer is on %d", h.watching(other))
		}
		other.broadcast.close()
		for runs := h.runs(t, ss); runs[len(runs)-1].kbps != 2000; runs = h.runs(t, ss) {
			time.Sleep(time.Millisecond) // alone now, with what they chose
		}
	})
	t.Run("too large before the change", func(t *testing.T) {
		h, ss := tune(t, 1, software)
		defer h.stop()
		h.runner.mu.Lock()
		h.runner.hold = true
		media := h.runner.encoders[0].media
		h.runner.mu.Unlock()
		media.mu.Lock()
		for i := range media.segments {
			media.segments[i].Bytes = 800_000
		}
		media.mu.Unlock()
		choose(t, h, 4000, 720)
		h.playlist(t, ss)
		media.mu.Lock()
		last := media.segments[2]
		media.publish(h.tag, last.Generation, 3, last.Start.Add(2*time.Second), 1)
		media.segments[3].Bytes = 1_250_000 // 5000 kbps
		media.mu.Unlock()
		if body := h.playlist(t, ss); strings.Count(body, "#EXTINF") != 3 {
			t.Errorf("listed a segment above the limit:\n%s", body)
		}
		h.runner.release()
		for h.running() != "4000" {
			time.Sleep(time.Millisecond)
		}
		// The lowered media follows, numbered on without a gap.
		body := h.playlist(t, ss)
		if !strings.Contains(body, "relay/2.m4s") || !strings.Contains(body, "#EXT-X-DISCONTINUITY\n") || !strings.Contains(body, "relay/3.m4s") {
			t.Errorf("does not continue:\n%s", body)
		}
		if _, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 3) }); !strings.HasSuffix(got, "m4s 4") {
			t.Errorf("segment 3 is %q", got)
		}
	})
	t.Run("nothing small enough yet", func(t *testing.T) {
		h, ss := tune(t, 1, software)
		defer h.stop()
		h.runner.mu.Lock()
		h.runner.hold = true
		h.runner.mu.Unlock()
		choose(t, h, 4000, 720) // answers without waiting
		if body := h.playlist(t, ss); strings.Contains(body, "relay/") {
			t.Errorf("sent media above the limit:\n%s", body)
		}
		h.runner.release()
		for h.running() != "4000" {
			time.Sleep(time.Millisecond)
		}
		within(t, h, ss, 4000)
	})
	t.Run("someone else's session", func(t *testing.T) {
		h, _ := tune(t, 1, software)
		defer h.stop()
		if _, err := h.s.SessionWithQuality(t.Context(), "plex", &core.User{ID: 2}, frontend.LiveTVPlaybackQuality{MaxBitrateKbps: 1000}); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("another user changed it: %v", err)
		}
		if h.running() != "5000" {
			t.Fatalf("running %s", h.running())
		}
	})
}

type spareTranscoder struct {
	fakeContinuousTranscoder
	limit int
	steps *stepRunner
}

func (t *spareTranscoder) VideoEncoderLimit() int { return t.limit }
func (t *spareTranscoder) EncodingCount() int {
	t.steps.mu.Lock()
	defer t.steps.mu.Unlock()
	return t.steps.live
}

func (r *stepRunner) release() {
	r.mu.Lock()
	r.hold = false
	held := r.held
	r.held = nil
	r.mu.Unlock()
	for _, apply := range held {
		apply()
	}
}
