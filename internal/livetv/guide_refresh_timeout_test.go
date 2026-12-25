package livetv

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestGuideRefreshTimesOutBehindAnActiveBuild(t *testing.T) {
	logged := make(snapshotRefreshLog, 1)
	s := &Service{o: Options{Logger: slog.New(slog.NewTextHandler(logged, nil))}}
	if err := s.virtualGuide.build.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.virtualGuide.build.release()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go s.runGuideRefresh(ctx, "guide", func(ctx context.Context) error {
		err := s.refreshVirtualGuide(ctx)
		result <- err
		return err
	})

	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("refresh error = %v, want deadline exceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not stop waiting for the previous build")
	}
	select {
	case line := <-logged:
		if !strings.Contains(line, "Live TV snapshot refresh timed out") || !strings.Contains(line, "snapshot=guide") {
			t.Fatalf("unexpected refresh log %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("refresh deadline was not logged")
	}
}

type snapshotRefreshLog chan string

func (l snapshotRefreshLog) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}
