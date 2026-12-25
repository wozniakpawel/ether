package reqmemo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A memo serves its response for as long as the response runs, and a
// response that becomes a stream reads fresh from then on.
func TestMemoLivesForTheResponseAndEndsWhenItStreams(t *testing.T) {
	ctx := With(context.Background())
	value := 1
	load := func() (int, error) { return value, nil }
	if v, _ := Do(ctx, "k", load); v != 1 {
		t.Fatal(v)
	}
	value = 2
	if v, _ := Do(ctx, "k", load); v != 1 {
		t.Fatalf("one response read %d after 1", v)
	}
	if v, _ := Do(Detach(ctx), "k", load); v != 2 {
		t.Fatalf("a detached read served %d", v)
	}
	if Active(Detach(ctx)) {
		t.Fatal("a detached context still has a memo")
	}

	recorder := httptest.NewRecorder()
	w := Writer(ctx, recorder)
	w.(http.Flusher).Flush()
	if !recorder.Flushed {
		t.Fatal("the flush did not reach the writer below")
	}
	if v, _ := Do(ctx, "k", load); v != 2 {
		t.Fatalf("a stream read %d", v)
	}
	value = 3
	if v, _ := Do(ctx, "k", load); v != 3 {
		t.Fatalf("a stream kept %d", v)
	}
	if _, ok := Lookup[int](ctx, "k"); ok {
		t.Fatal("a stream remembered a value")
	}
	snap := WithPageSnapshot(ctx)
	if v, _ := Snapshot(snap, "k", load); v != 3 {
		t.Fatal(v)
	}
	value = 4
	if v, _ := Snapshot(snap, "k", load); v != 4 {
		t.Fatalf("a stream snapshot kept %d", v)
	}
	if Writer(context.Background(), recorder) != recorder {
		t.Fatal("a request without a memo got a wrapped writer")
	}
}

func TestPointReadAndPageReadShareOneLoad(t *testing.T) {
	loads := 0
	load := func() (int, error) { loads++; return 7, nil }
	ctx := With(context.Background())
	snap := WithPageSnapshot(ctx)
	if v, _ := Do(ctx, "k", load); v != 7 {
		t.Fatal(v)
	}
	if v, _ := Snapshot(snap, "k", load); v != 7 || loads != 1 {
		t.Fatalf("a page read after a point read: value %d, %d loads; want one", v, loads)
	}
	if v, _ := Snapshot(snap, "j", load); v != 7 {
		t.Fatal(v)
	}
	if v, _ := Do(ctx, "j", load); v != 7 || loads != 2 {
		t.Fatalf("a point read after a page read: value %d, %d loads; want two in all", v, loads)
	}
	Forget(ctx, "j")
	_, _ = Do(ctx, "j", load)
	_, _ = Snapshot(snap, "j", load)
	if loads != 3 {
		t.Fatalf("after Forget: %d loads, want one more for both reads", loads)
	}
}

// A reader with little time gives up on a read that many share. The next one, who has
// more, reads again, and everybody after that shares it.
func TestSnapshotForgetsAReadThatWasCutOff(t *testing.T) {
	ctx := WithPageSnapshot(With(t.Context()))
	short, cancel := context.WithCancel(ctx)
	cancel()
	reads := 0
	read := func(ctx context.Context) (int, error) {
		return Snapshot(ctx, "rules", func() (int, error) { reads++; return 7, ctx.Err() })
	}
	if _, err := read(short); !errors.Is(err, context.Canceled) {
		t.Fatalf("the short one got %v", err)
	}
	for range 2 {
		if v, err := read(ctx); v != 7 || err != nil {
			t.Fatalf("%d, %v", v, err)
		}
	}
	if reads != 2 {
		t.Errorf("%d reads, want 2", reads)
	}
}
