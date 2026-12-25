package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

// pacedRemuxer reads the source as ffmpeg does, at a given speed.
type pacedRemuxer struct {
	core.DownloadRemuxer
	h     *harness
	queue time.Duration // before the first read: other downloads run
	rate  float64       // bytes per second
	size  int64
	read  int64
}

func (p *pacedRemuxer) RemuxDownload(ctx context.Context, req core.DownloadRemuxRequest, _ func(float64)) (string, int64, error) {
	select {
	case <-time.After(p.queue):
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
	// ffmpeg opens the source again whenever it moves in the file.
	for first := true; first || p.read < p.size; first = false {
		n, err := p.piece(ctx, req.InputURL)
		p.read += n
		if err != nil {
			return "", 0, err
		}
	}
	return "done", p.read, nil
}

func (p *pacedRemuxer) piece(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", p.read, min(p.read+p.size/20, p.size)-1))
	resp, err := p.h.tr.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return 0, errors.New(resp.Status)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return n, err
	}
	select {
	case <-time.After(time.Duration(float64(n) / p.rate * float64(time.Second))):
		return n, nil
	case <-ctx.Done():
		return n, ctx.Err()
	}
}

// A download took 198 seconds and ended after 133, because no player reports
// for it and the source counted as left alone.
func TestDownloadKeepsItsSourceUntilItEnds(t *testing.T) {
	// The reported film and speed, a thousandth of both.
	const size, rate = 3_775_722, 19_100
	for _, tc := range []struct {
		name   string
		queue  time.Duration
		rate   float64
		cancel time.Duration
	}{
		{name: "as reported", rate: rate},
		{name: "for hours", rate: size / (3 * time.Hour).Seconds()},
		{name: "after others", rate: rate, queue: 20 * time.Minute},
		{name: "cancelled", rate: rate, cancel: 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := store.OpenTest(t)
				h := newBubbleHarness(t, []*fakeRelease{mkv("film", size, 90*time.Minute)}, []string{"film"}, func(h *harness, o *Options) {
					h.db = db
					o.Now = time.Now
				})
				remuxer := &pacedRemuxer{h: h, queue: tc.queue, rate: tc.rate, size: size}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel > 0 {
					time.AfterFunc(tc.cancel, cancel)
				}
				began := time.Now()
				_, n, err := sessions.DownloadJob{Playback: h.m, Remuxer: remuxer}.Run(ctx, frontend.DownloadRequest{
					Viewer: owner, Item: movieKey, Caps: defaultCaps("phone"), Run: 1,
					NoRelease: func(error) bool { return false },
					Prepared:  func(*core.PlaySession) (core.DecideOptions, error) { return core.DecideOptions{}, nil },
				})
				if tc.cancel > 0 {
					if !errors.Is(err, context.Canceled) || time.Since(began) > tc.cancel+time.Second {
						t.Fatalf("cancelled after %v: %v", time.Since(began), err)
					}
				} else if err != nil || n != size {
					t.Fatalf("%d of %d bytes after %v: %v", n, size, time.Since(began), err)
				}
				if open := h.m.Sessions(); len(open) != 0 {
					t.Fatalf("%d sessions stay open after the download", len(open))
				}
			})
		})
	}
}

// The source of a download stops on the way, once or for good. The second try
// opens it anew, and there is no third.
func TestDownloadOpensItsSourceAnew(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int
		err   error
		tries int
	}{
		{"once", 1, &core.DownloadSourceError{EndedAt: time.Minute, Err: errors.New("cut")}, 2},
		{"for good", 9, &core.DownloadSourceError{Err: errors.New("cut")}, 2},
		{"another fault", 9, core.ErrDownloadBudget, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("film", 100_000, 90*time.Minute)}, []string{"film"})
			remuxer := &failingRemuxer{h: h, fails: tc.fails, err: tc.err}
			path, _, err := sessions.DownloadJob{Playback: h.m, Remuxer: remuxer}.Run(t.Context(), frontend.DownloadRequest{
				Viewer: owner, Item: movieKey, Caps: defaultCaps("phone"), Run: 1,
				NoRelease: func(error) bool { return false },
				Prepared:  func(*core.PlaySession) (core.DecideOptions, error) { return core.DecideOptions{}, nil },
			})
			if (tc.fails < tc.tries) != (err == nil && path == "done") || err != nil && !errors.Is(err, tc.err) {
				t.Errorf("%q, %v", path, err)
			}
			if len(remuxer.inputs) != tc.tries || tc.tries == 2 && remuxer.inputs[0].InputURL == remuxer.inputs[1].InputURL {
				t.Errorf("tries: %+v", remuxer.inputs)
			}
			var source *core.DownloadSourceError
			if errors.As(tc.err, &source) && remuxer.inputs[1].EndedAt != source.EndedAt {
				t.Errorf("the second try was not told where the first ended")
			}
		})
	}
}

type failingRemuxer struct {
	core.DownloadRemuxer
	h      *harness
	fails  int
	err    error
	inputs []core.DownloadRemuxRequest
}

func (r *failingRemuxer) RemuxDownload(ctx context.Context, req core.DownloadRemuxRequest, _ func(float64)) (string, int64, error) {
	r.inputs = append(r.inputs, req)
	resp, err := http.Get(req.InputURL) // the address works in every try
	if err != nil {
		return "", 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, errors.New(resp.Status)
	}
	if len(r.inputs) <= r.fails {
		return "", 0, r.err
	}
	return "done", 1, nil
}
