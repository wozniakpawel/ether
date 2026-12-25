package playback

import (
	"context"
	"sync"
	"testing"
	"time"
)

// oneplaceSource is an own file on a mount that follows it at one place only,
// like rclone. It counts the reads that begin elsewhere than the last one ended.
type oneplaceSource struct {
	*fakeSource
	hold chan struct{} // the first read waits for it

	mu               sync.Mutex
	next, end        int64
	jumps            int
	inFlight, atOnce int
}

func (s *oneplaceSource) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	s.mu.Lock()
	if off != s.next {
		s.jumps++
	}
	s.next = off + int64(len(p))
	s.inFlight++
	s.atOnce = max(s.atOnce, s.inFlight)
	s.mu.Unlock()
	<-s.hold
	n, err := s.ReadAt(p, off)
	s.mu.Lock()
	s.inFlight--
	s.end = max(s.end, off+int64(n))
	s.mu.Unlock()
	return n, err
}

// The film's beginning is read ahead as soon as Play is pressed, and further
// once the encoder starts. On an own file that is one reader going forward.
func TestOwnFileIsWarmedFromOnePlace(t *testing.T) {
	rel := mkv("local:own", 200<<20, 100*time.Second)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, rel.ID)
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	src := &oneplaceSource{fakeSource: h.engine.sources[len(h.engine.sources)-1], hold: make(chan struct{})}
	g.src = src

	h.m.warmGenerationOpening(g)
	h.m.WarmInput(h.m.urlFor(g), 0, 10*time.Second)
	time.Sleep(100 * time.Millisecond) // a second reader would be there by now
	close(src.hold)
	_, want := g.warmSpan(0, 10*time.Second)
	if want <= 2*warmPartBytes {
		t.Fatalf("the range of %d bytes is one part only", want)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		src.mu.Lock()
		end, jumps, atOnce := src.end, src.jumps, src.atOnce
		src.mu.Unlock()
		if end >= want {
			if jumps > 0 || atOnce > 1 {
				t.Fatalf("%d jumps and %d reads at once, want one reader going forward", jumps, atOnce)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("read up to %d of %d", end, want)
		}
	}
}

// After a jump the encoder reads the header, the index and the film from there
// on by itself, one after the other. Nothing reads beside it: what was read ahead
// from the beginning stops, and nothing is read ahead at the new place.
func TestNothingReadsAnOwnFileBesideTheEncoderAfterAJump(t *testing.T) {
	rel := mkv("local:own", 200<<20, 100*time.Second)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, rel.ID)
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	src := &oneplaceSource{fakeSource: h.engine.sources[len(h.engine.sources)-1], hold: make(chan struct{})}
	g.src = src

	h.m.warmGenerationOpening(g)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		src.mu.Lock()
		reading := src.inFlight
		src.mu.Unlock()
		if reading > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the beginning is not read ahead")
		}
	}
	h.m.WarmInput(h.m.urlFor(g), 60*time.Second, 70*time.Second)
	close(src.hold)
	warm := &g.sess.warm
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		warm.mu.Lock()
		active := warm.active
		warm.mu.Unlock()
		if !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reading ahead goes on")
		}
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.jumps > 0 || src.end > warmOwnFilePiece {
		t.Fatalf("%d jumps, read up to %d; want the piece that was under way", src.jumps, src.end)
	}
}

// A viewer who goes on in the middle needs nothing from the beginning beside the
// encoder. One who starts over after all gets it read ahead with the encoder.
func TestNothingIsReadAheadAtTheStartOfAHalfWatchedOwnFile(t *testing.T) {
	rel := mkv("local:own", 200<<20, 100*time.Second)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, rel.ID)
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	src := &oneplaceSource{fakeSource: h.engine.sources[len(h.engine.sources)-1], hold: make(chan struct{})}
	close(src.hold)
	g.src = src
	ahead := func() bool { return h.m.warmOwnFileFromStart(g, g.openingWarmSpan()) }

	h.state.set(owner.ID, movieKey, 40*time.Second)
	if ahead() {
		t.Fatal("the beginning of a film that goes on in the middle is read")
	}
	h.m.WarmInput(h.m.urlFor(g), 0, 10*time.Second)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		src.mu.Lock()
		end := src.end
		src.mu.Unlock()
		if end > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing is read ahead for a viewer who starts over")
		}
	}

	// The jump can come before the reading ahead has begun.
	h.state.set(owner.ID, movieKey, 0)
	h.m.WarmInput(h.m.urlFor(g), 60*time.Second, 70*time.Second)
	if ahead() {
		t.Fatal("the beginning is read after a jump")
	}
}
