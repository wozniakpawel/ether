package vela

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestDirectStartupRateRequiresBufferingAndFreshMeasurements(t *testing.T) {
	now := time.Unix(1000, 0)
	d := directDeliveryWindow{
		buffering: now.Add(-time.Second),
		clientAt:  now,
		clientBps: 18_900_000,
	}
	if got := d.startupRate(now); got != 0 {
		t.Fatalf("first short stall: got %v, want no early handoff evidence", got)
	}
	d.stalls[1] = now.Add(-5 * time.Second)
	if got := d.startupRate(now); got != d.clientBps {
		t.Fatalf("repeated startup stall: got %v, want %v", got, d.clientBps)
	}
	d.clientAt = now.Add(-time.Minute)
	d.first, d.last, d.bytes, d.samples = now.Add(-4*time.Second), now, 8_000_000, 4
	if got := d.startupRate(now); got != 16_000_000 {
		t.Fatalf("fresh server samples: got %v, want 16000000", got)
	}
	d.buffering = time.Time{}
	if got := d.startupRate(now); got != 0 {
		t.Fatalf("playing: got %v, want no early handoff evidence", got)
	}
}

// An app that gives a stalled session up and opens the film again goes on
// having pauses. They count together, and filling up at a start does not.
func TestStallsCountAcrossSessions(t *testing.T) {
	type step struct {
		after time.Duration
		state string
	}
	pause := []step{{8 * time.Second, "buffering"}, {4 * time.Second, "playing"}}
	begin := []step{{0, "buffering"}, {2 * time.Second, "playing"}}
	for _, tc := range []struct {
		name     string
		title    string // of the second session
		between  time.Duration
		first    []step
		second   []step
		repeated bool // at the end of the second session's last buffering
	}{
		{"four pauses in 64 seconds", "film", 2 * time.Second, append(append(begin, pause...), pause...), append(append(begin, pause...), step{8 * time.Second, "buffering"}), true},
		{"one pause, then one", "film", 2 * time.Second, append(begin, pause...), append(begin, step{8 * time.Second, "buffering"}), false},
		{"opened again and again", "film", time.Second, begin, begin[:1], false},
		{"another film", "other", 2 * time.Second, append(append(begin, pause...), pause...), append(begin, step{8 * time.Second, "buffering"}), false},
		{"another path since", "film", 2 * time.Second, append(append(begin, pause...), pause...), append(begin, step{8 * time.Second, "buffering"}), false},
		{"much later", "film", 3 * time.Minute, append(append(begin, pause...), pause...), append(begin, step{8 * time.Second, "buffering"}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, now := &instance{}, time.Unix(1000, 0)
			play := func(title string, steps []step) *playSession {
				s := &playSession{scope: "family", device: "tv", titleID: title, canHandoff: true, source: 1, seek: 1}
				i.carryStalls(s, now)
				for _, st := range steps {
					now = now.Add(st.after)
					pos := s.position
					if st.state == "buffering" {
						pos += st.after // it played until now
					}
					s.observeDirectDelivery(now, st.state, pos, 0)
					i.noteStalls(s, now)
					s.position = pos
				}
				return s
			}
			play("film", tc.first)
			if tc.name == "another path since" {
				i.forgetStalls(&playSession{scope: "family", device: "tv", titleID: "film"})
			}
			now = now.Add(tc.between)
			s := play(tc.title, tc.second)
			if got := s.directDelivery.repeatedlyStalled(now); got != tc.repeated {
				t.Errorf("repeatedly stalled: %v, want %v (%+v)", got, tc.repeated, s.directDelivery.stalls)
			}
		})
	}
}

// While Ether holds a read of the file back, the plan says so, once however
// many reads wait, and takes it back when the last one is over.
func TestPlanShowsWaitingSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := object{"id": "primary", "transport": "file", "readiness": "ready"}
		s := &playSession{plan: object{"selectedPathId": "primary", "paths": []object{file}}, signal: make(chan struct{})}
		shown := func(want string, events int) {
			t.Helper()
			synctest.Wait()
			if file["readiness"] != want || len(s.events) != events {
				t.Errorf("readiness %v after %d events, want %s after %d", file["readiness"], len(s.events), want, events)
			}
		}
		s.sourceWaits(true)
		s.sourceWaits(true)
		shown("preparing", 1)
		s.sourceWaits(false)
		shown("preparing", 1)
		s.sourceWaits(false)
		shown("ready", 2)
		file["transport"] = "hls" // its playlist waits by itself
		s.sourceWaits(true)
		shown("ready", 2)
		s.sourceWaits(false)
		shown("ready", 2)
	})
}

// Right after a jump, or after Ether waited for the server, the first bytes come
// on one connection and the player stops once more before the others are ready.
// That is no reason to give up the original. A line that stays too slow is one.
func TestStopsAfterJumpKeepTheOriginal(t *testing.T) {
	const film, line = 28.1e6, 14.6e6 // bits per second
	type report struct {
		at    float64
		state string
		pos   float64
		waits bool
	}
	for _, tc := range []struct {
		name    string
		reports []report
		down    float64 // the report that steps down, 0 for none
	}{
		// Vela on a Google TV, as its server saw it.
		{"healthy server", []report{{39.7, "buffering", 435.3, false}, {45.1, "playing", 435.4, false}, {45.9, "buffering", 435.8, false}, {47.3, "playing", 435.8, false}, {60, "playing", 448.5, false}}, 0},
		{"after 20 s of refusal", []report{{22.6, "buffering", 444.5, true}, {40, "buffering", 444.5, true}, {41, "buffering", 444.5, false}, {44, "playing", 444.5, false}, {46, "buffering", 445.6, false}, {47.3, "playing", 445.6, false}, {60, "playing", 458.3, false}}, 0},
		{"jump out of a pause", []report{{35, "paused", 34, false}, {39.7, "buffering", 435.3, false}, {45.1, "playing", 435.4, false}, {45.9, "buffering", 435.8, false}, {47.3, "playing", 435.8, false}}, 0},
		{"jump while paused", []report{{35, "paused", 34, false}, {36, "paused", 435.3, false}, {39.7, "buffering", 435.3, false}, {45.1, "playing", 435.4, false}, {45.9, "buffering", 435.8, false}, {47.3, "playing", 435.8, false}}, 0},
		{"on after a long pause, nothing in hand", []report{{35, "paused", 34, false}, {335, "buffering", 34, false}, {340.4, "playing", 34, false}, {341.2, "buffering", 34.5, false}, {342.6, "playing", 34.5, false}}, 0},
		{"on after a long pause, slow line", []report{{35, "paused", 34, false}, {335, "buffering", 34, false}, {340, "playing", 34, false}, {344, "buffering", 38, false}, {348, "playing", 38, false}, {352, "buffering", 42, false}, {356, "playing", 42, false}, {360, "buffering", 46, false}}, 352},
		{"paused before the first picture, slow line", []report{{0, "paused", 0, false}, {1, "buffering", 0, false}, {5, "playing", 0, false}, {8, "buffering", 3, false}}, 8},
		{"slow line", []report{{39.7, "buffering", 435.3, false}, {45.1, "playing", 435.4, false}, {48.6, "buffering", 438.9, false}, {52.5, "playing", 438.9, false}, {56.3, "buffering", 442.7, false}, {60, "playing", 442.7, false}, {64, "buffering", 446.7, false}, {68, "playing", 446.7, false}, {72, "buffering", 450.7, false}}, 56.3},
		{"slow line from the start", []report{{0, "buffering", 0, false}, {4, "playing", 0, false}, {7, "buffering", 3, false}}, 7},
	} {
		for _, adapts := range []bool{true, false} {
			start := time.Unix(1000, 0)
			at := func(seconds float64) time.Time { return start.Add(time.Duration(seconds * float64(time.Second))) }
			s := &playSession{canHandoff: true, source: 1, seek: 1}
			s.client.Features.AdaptiveHLS = adapts
			last := 0.0
			if tc.reports[0].at > 0 { // it has played well until now
				for t := 0.0; t < tc.reports[0].at; t++ {
					s.observeDirectDelivery(at(t), "playing", time.Duration(t*float64(time.Second)), 0)
					s.position, last = time.Duration(t*float64(time.Second)), t
				}
			}
			down := 0.0
			for _, r := range tc.reports {
				s.waitingReads.Store(0)
				if r.waits {
					s.waitingReads.Store(1)
				}
				for t := last; t+1 <= r.at; t++ { // what the server sent meanwhile
					s.directDelivery.add(at(t), at(t+1), int64(line/8))
				}
				pos := time.Duration(r.pos * float64(time.Second))
				s.observeDirectDelivery(at(r.at), r.state, pos, 0)
				s.position, last = pos, r.at
				if _, slow := s.lineTooSlow(at(r.at), film); slow && down == 0 {
					down = r.at
				}
			}
			if !adapts && tc.down > 50 {
				tc.down = map[float64]float64{56.3: 64, 352: 360}[tc.down] // it needs one stop more
			}
			if down != tc.down {
				t.Errorf("%s, player adapts itself %v: steps down at %v, want %v", tc.name, adapts, down, tc.down)
			}
		}
	}
}

// The next quality is chosen for what this server sent. The player's own number
// counts only while it plays, or when there is no other.
func TestLineRate(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name                 string
		served, player, want float64
		plays                time.Duration // before its report
	}{
		{"an app that reports five times too much", 8e6, 40e6, 8e6, 10 * time.Second},
		{"a proxy takes it faster than it passes it on", 40e6, 8e6, 8e6, 10 * time.Second},
		{"a player that waits", 14e6, 0.4e6, 14e6, 0},
		{"a player that has just gone on", 14e6, 0.4e6, 14e6, time.Second},
		{"only the player knows", 0, 8e6, 8e6, 10 * time.Second},
		{"only a waiting player knows", 0, 8e6, 8e6, 0},
		{"only the server knows", 8e6, 0, 8e6, 10 * time.Second},
		{"nobody knows", 0, 0, 0, 10 * time.Second},
	} {
		s := &playSession{canHandoff: true, source: 1, seek: 1}
		start := now.Add(-20 * time.Second)
		s.observeDirectDelivery(start, "playing", 0, 0)
		s.observeDirectDelivery(start.Add(5*time.Second), "buffering", 5*time.Second, 0)
		s.position = 5 * time.Second
		for i := range 8 {
			s.directDelivery.add(now.Add(time.Duration(i-9)*time.Second), now.Add(time.Duration(i-8)*time.Second), int64(tc.served/8))
		}
		if tc.plays > 0 {
			s.observeDirectDelivery(now.Add(-tc.plays), "playing", 5*time.Second, 0)
		}
		state := "playing"
		if tc.plays == 0 {
			state = "buffering"
		}
		s.position = 5*time.Second + tc.plays
		s.observeDirectDelivery(now, state, s.position, tc.player)
		if got := s.directDelivery.lineRate(now); got != tc.want {
			t.Errorf("%s: %.1f Mbit/s, want %.1f", tc.name, got/1e6, tc.want/1e6)
		}
	}
}
