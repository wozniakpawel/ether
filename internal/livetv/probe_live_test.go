package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type fixtureLiveProber struct {
	core.Transcoder
	calls int
	err   error
}

func (p *fixtureLiveProber) ProbeLive(context.Context, string) (*core.MediaInfo, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, nil
}

func TestLiveCodecCacheExpiresAndDoesNotCacheFailures(t *testing.T) {
	now := time.Unix(100, 0)
	p := &fixtureLiveProber{}
	clock := &testClock{now: now}
	s := testService(t, Options{Transcoder: p, Now: clock.Now})
	for i := 0; i < 2; i++ {
		info, err := s.probeLiveInput(context.Background(), "https://fixture.invalid/channel")
		if err != nil || info.Video() == nil {
			t.Fatal(err)
		}
		info.Duration = time.Hour // caller changes must not alter the cache
	}
	if p.calls != 1 {
		t.Fatal("retune repeated the expensive live probe")
	}
	clock.Set(now.Add(liveProbeTTL + time.Second))
	s.probeLiveInput(context.Background(), "https://fixture.invalid/channel")
	if p.calls != 2 {
		t.Fatal("expired live metadata was reused")
	}
	p.err = errors.New("temporary upstream failure")
	for i := 0; i < 2; i++ {
		if _, err := s.probeLiveInput(context.Background(), "https://fixture.invalid/other"); err == nil {
			t.Fatal("failed probe succeeded")
		}
	}
	if p.calls != 4 {
		t.Fatal("failed analysis was cached")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.probeLiveInput(ctx, "https://fixture.invalid/channel"); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled tune ignored cancellation")
	}
}

func TestLiveProbeSingleflight(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	p := &blockingProber{entered: entered, release: release}
	s := testService(t, Options{Transcoder: p, Now: func() time.Time { return time.Unix(100, 0) }})
	var wg sync.WaitGroup
	errc := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.probeLiveInput(context.Background(), "https://fixture.invalid/channel")
			errc <- err
		}()
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("probe did not start")
	}
	if p.calls != 1 {
		t.Fatalf("concurrent tunes probed %d times", p.calls)
	}
	close(release)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	if p.calls != 1 {
		t.Fatalf("shared probe was repeated: %d", p.calls)
	}
}

type blockingProber struct {
	fixtureLiveProber
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockingProber) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	p.calls++
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, nil
}

func TestIPTVProbeOverlapsThePlaylistPrefix(t *testing.T) {
	var inPrefix atomic.Bool
	var overlapped atomic.Bool
	prefixEntered := make(chan struct{})
	probeObserved := make(chan struct{})
	var prefixOnce sync.Once
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inPrefix.Store(true)
		defer inPrefix.Store(false)
		prefixOnce.Do(func() { close(prefixEntered) })
		select {
		case <-probeObserved:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nsegment.ts\n")
	}))
	defer up.Close()
	prober := &overlapProber{
		fakeTranscoder: &fakeTranscoder{},
		inPrefix:       &inPrefix,
		overlapped:     &overlapped,
		prefixEntered:  prefixEntered,
		probeObserved:  probeObserved,
	}
	s := testService(t, Options{Transcoder: prober, HTTPClient: up.Client(), Now: func() time.Time { return time.Unix(100, 0) }})
	saved, err := s.SaveChannel(context.Background(), Channel{Name: "News", Number: "4", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/live"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Tune(context.Background(), &core.User{ID: 1}, saved.ID, core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}); err != nil {
		t.Fatal(err)
	}
	if !overlapped.Load() {
		t.Fatal("codec probe waited until the playlist prefix finished")
	}
}

type overlapProber struct {
	*fakeTranscoder
	inPrefix      *atomic.Bool
	overlapped    *atomic.Bool
	prefixEntered <-chan struct{}
	probeObserved chan struct{}
	probeOnce     sync.Once
}

func (p *overlapProber) ProbeLive(ctx context.Context, _ string) (*core.MediaInfo, error) {
	defer p.probeOnce.Do(func() { close(p.probeObserved) })
	select {
	case <-p.prefixEntered:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.inPrefix.Load() {
		p.overlapped.Store(true)
	}
	return &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}, {Type: "audio", Codec: "aac"}}}, nil
}

type lateTSProber struct {
	fakeTranscoder
	calls atomic.Int32
}

func (p *lateTSProber) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	if p.calls.Add(1) == 1 {
		return nil, context.DeadlineExceeded
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
		return nil, errors.New("missing bounded retry deadline")
	}
	return &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Type: "audio", Codec: "aac", Channels: 2},
	}}, nil
}

func TestIPTVLateTSRetriesExpiredProbeOnSameInput(t *testing.T) {
	var opens atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opens.Add(1)
		time.Sleep(2100 * time.Millisecond)
		w.Header().Set("Content-Type", "video/mp2t")
		for range 512 {
			w.Write(makeValidTSPacket())
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	tc := &lateTSProber{}
	s := testService(t, Options{Transcoder: tc, HTTPClient: up.Client()})
	defer s.Close()
	ctx := context.Background()
	ch, err := s.SaveChannel(ctx, Channel{Number: "1", Name: "Slow", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1}
	info, err := s.Tune(ctx, u, ch.ID, core.ClientCaps{VideoCodecs: []string{"h264"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx, info.ID, u)
	if tc.calls.Load() != 2 || opens.Load() != 1 || info.MediaInfo == nil {
		t.Fatalf("probes=%d provider opens=%d media=%v", tc.calls.Load(), opens.Load(), info.MediaInfo)
	}
}
