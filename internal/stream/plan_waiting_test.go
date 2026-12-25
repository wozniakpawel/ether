package stream

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// starvedBodyFetcher never answers background reads, as a provider whose
// connections are all taken by playback would.
type starvedBodyFetcher struct {
	*fakeFetcher
	asked chan struct{}
}

func (f *starvedBodyFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio == core.PriorityPrefetch {
		select {
		case f.asked <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, core.ArticlePart{}, ctx.Err()
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// A viewer who needs the file layout a background job is reading does not
// wait for that job, and the job goes on with the viewer's layout.
func TestViewerTakesOverBackgroundPlan(t *testing.T) {
	const part = 16 << 10
	f := &starvedBodyFetcher{fakeFetcher: newFakeFetcher(), asked: make(chan struct{}, 1)}
	doc := post(t, f.fakeFetcher, part, postFile{name: "movie.mkv", data: mkvBytes(11, 40*part)})
	e := newTestEngine(t, f, nil, Options{})
	type opened struct {
		src core.MediaSource
		err error
	}
	background := make(chan opened, 1)
	go func() {
		src, err := e.OpenForProbe(t.Context(), "rel", doc)
		background <- opened{src, err}
	}()
	<-f.asked
	src, err := e.Open(t.Context(), "rel", doc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	job := <-background
	if job.err != nil {
		t.Fatalf("the background job lost its open: %v", job.err)
	}
	_ = job.src.Close()
}
