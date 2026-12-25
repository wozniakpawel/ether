package loudness

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// countedSource counts the reads that reach a provider.
type countedSource struct {
	core.MediaSource
	data  []byte
	reads atomic.Int32
}

func (s *countedSource) ReadAtPrefetchContext(_ context.Context, p []byte, off int64) (int, error) {
	s.reads.Add(1)
	n := copy(p, s.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// A download host counts requests. The analysis reads in small steps, the
// provider sees few large ones, and the bytes are the same.
func TestVideoReaderAsksForLargePieces(t *testing.T) {
	data := make([]byte, 3*videoReadSize+12345)
	for i := range data {
		data[i] = byte(i * 31 >> 7)
	}
	src := &countedSource{data: data}
	size := int64(len(data))
	r := &videoAnalysisReader{ctx: t.Context(), src: src, size: size}
	got, err := io.ReadAll(struct{ io.Reader }{io.NewSectionReader(r, 0, size)})
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d of %d bytes, %v", len(got), len(data), err)
	}
	if n := src.reads.Load(); n > 5 {
		t.Fatalf("%d requests for %d bytes", n, size)
	}
}
