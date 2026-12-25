package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	indexedHeaderLimit  = 8 << 20
	zeroSeekInitialRead = 256 << 10

	ebmlIDSegment  = 0x18538067
	ebmlIDSeekHead = 0x114d9b74
	ebmlIDInfo     = 0x1549a966
	ebmlIDTracks   = 0x1654ae6b
	ebmlIDCues     = 0x1c53bb6b
	ebmlIDCluster  = 0x1f43b675
)

// IndexedInput prepares a bounded Matroska projection: original codec headers,
// then the indexed keyframe cluster. All provider I/O happens in the caller's
// background prepare. The returned loopback URL cannot address arbitrary bytes:
// its cluster is verified against this generation's published container index.
func (m *Manager) IndexedInput(ctx context.Context, input string, at time.Duration) (string, time.Duration, bool) {
	g := m.generationFor(input)
	if g == nil || at <= 0 || !g.acquire() {
		return "", 0, false
	}
	defer g.release()
	info := g.infoSnapshot()
	if info.Container != "mkv" && info.Container != "matroska" && info.Container != "webm" {
		return "", 0, false
	}
	tm := g.timeMapSnapshot()
	if len(tm.Points) == 0 {
		return "", 0, false
	}
	point, ok := indexedClusterAt(tm, at)
	if !ok {
		return "", 0, false
	}
	m.WarmInput(input, at, at+8*time.Second)
	header := g.matroskaProjectionHeader(ctx, tm.Points[0].Offset)
	if len(header) == 0 {
		return "", 0, false
	}
	u, e := url.Parse(input)
	if e != nil {
		return "", 0, false
	}
	q := u.Query()
	q.Set("cluster", strconv.FormatInt(point.Offset, 10))
	u.RawQuery = q.Encode()
	m.log.Debug("indexed decoder input", "session", g.sess.id, "target", at, "cluster", point.Offset, "keyframe", point.Time, "forwardTrim", at-point.Time, "headerBytes", len(header))
	return u.String(), at - point.Time, true
}

// ZeroSeekInput prepares a Matroska projection for Start==0 encoder runs by
// patching the already-cached container header (Segment size -> unknown,
// SeekHead/Cues -> Void) up to the first Cluster. This avoids FFmpeg seeking
// to the tail of a cold MKV to read Cues and then seeking back to Cluster 0.
func (m *Manager) ZeroSeekInput(ctx context.Context, input string) (string, bool) {
	u, err := url.Parse(input)
	if err != nil || u.RawQuery != "" {
		return "", false
	}
	g := m.generationFor(input)
	if g == nil || g.src == nil || !g.acquire() {
		return "", false
	}
	defer g.release()
	info := g.infoSnapshot()
	container := info.Container
	if container == "" {
		container = containerFromName(g.src.Name())
	}
	if container != "mkv" && container != "matroska" && container != "webm" {
		return "", false
	}
	header, cluster := g.matroskaZeroSeekHeader(ctx)
	if len(header) == 0 || cluster <= 0 {
		return "", false
	}
	q := u.Query()
	q.Set("cluster", strconv.FormatInt(cluster, 10))
	u.RawQuery = q.Encode()
	m.log.Debug("zero-seek matroska input", "session", g.sess.id, "cluster", cluster, "headerBytes", len(header))
	return u.String(), true
}

func indexedClusterAt(tm TimeMap, at time.Duration) (IndexPoint, bool) {
	i := sort.Search(len(tm.Points), func(i int) bool { return tm.Points[i].Time > at })
	if i == 0 {
		return IndexPoint{}, false
	}
	point := tm.Points[i-1]
	return point, point.Offset > 0 && point.Offset < tm.Size
}

func (g *generation) matroskaProjectionHeader(ctx context.Context, first int64) []byte {
	g.indexedMu.Lock()
	defer g.indexedMu.Unlock()
	if len(g.indexedHeader) != 0 {
		return g.indexedHeader
	}
	if first <= 0 || first > indexedHeaderLimit {
		return nil
	}
	header := make([]byte, int(first))
	if n, err := readMetadata(ctx, g, header, 0); err != nil || n != len(header) || !indexedMatroskaHeader(header) {
		return nil
	}
	g.indexedHeader = header
	return header
}

func (g *generation) matroskaZeroSeekHeader(ctx context.Context) ([]byte, int64) {
	if g == nil || g.src == nil {
		return nil, 0
	}
	fileSize := g.src.Size()
	if fileSize <= 0 {
		return nil, 0
	}
	g.indexedMu.Lock()
	if g.zeroSeekCluster > 0 && len(g.indexedHeader) > 0 && int64(len(g.indexedHeader)) == g.zeroSeekCluster {
		header, cluster := g.indexedHeader, g.zeroSeekCluster
		g.indexedMu.Unlock()
		return header, cluster
	}
	existing := g.indexedHeader
	g.indexedMu.Unlock()

	readCtx := core.WithReadOrigin(ctx, "playback.zero_seek", "Matroska header")
	if len(existing) > 0 {
		cluster := int64(len(existing))
		if cluster >= fileSize || !matroskaHeaderHasInfoAndTracksWithoutCluster(existing) {
			return nil, 0
		}
		var probe [4]byte
		if !readFullMetadata(readCtx, g, probe[:], cluster) {
			return nil, 0
		}
		id, idLen := ebml.Vint(probe[:], true)
		if idLen != 4 || id != ebmlIDCluster {
			return nil, 0
		}
		g.indexedMu.Lock()
		if len(g.indexedHeader) == len(existing) {
			g.zeroSeekCluster = cluster
			header := g.indexedHeader
			g.indexedMu.Unlock()
			return header, cluster
		}
		g.indexedMu.Unlock()
		return nil, 0
	}

	limit := min(fileSize, int64(indexedHeaderLimit))
	want := min(limit, int64(zeroSeekInitialRead))
	var buf []byte
	for {
		if want <= int64(len(buf)) {
			return nil, 0
		}
		prev := len(buf)
		nextBuf := make([]byte, int(want))
		copy(nextBuf, buf)
		if !readFullMetadata(readCtx, g, nextBuf[prev:], int64(prev)) {
			return nil, 0
		}
		buf = nextBuf

		firstCluster, needMore, nextNeed := findMatroskaFirstCluster(buf, limit)
		if firstCluster > 0 {
			if firstCluster >= fileSize || firstCluster > int64(indexedHeaderLimit) {
				return nil, 0
			}
			header := bytes.Clone(buf[:firstCluster])
			if !indexedMatroskaHeader(header) {
				return nil, 0
			}
			g.indexedMu.Lock()
			if len(g.indexedHeader) == 0 {
				g.indexedHeader = header
				g.zeroSeekCluster = firstCluster
				g.indexedMu.Unlock()
				return header, firstCluster
			}
			if int64(len(g.indexedHeader)) == firstCluster {
				g.zeroSeekCluster = firstCluster
				h := g.indexedHeader
				g.indexedMu.Unlock()
				return h, firstCluster
			}
			g.indexedMu.Unlock()
			return nil, 0
		}
		if !needMore || int64(len(buf)) >= limit {
			return nil, 0
		}
		want = min(limit, max(int64(len(buf))*2, nextNeed))
	}
}

func readFullMetadata(ctx context.Context, g *generation, p []byte, off int64) bool {
	for got := 0; got < len(p); {
		n, err := readMetadata(ctx, g, p[got:], off+int64(got))
		got += n
		if got == len(p) && (err == nil || errors.Is(err, io.EOF)) {
			return true
		}
		if err != nil || n <= 0 {
			return false
		}
	}
	return true
}

// findMatroskaFirstCluster scans top-level EBML elements inside Segment until
// the first Cluster. Both Info and Tracks MUST appear before the first Cluster;
// otherwise projection is refused so the caller falls back to the raw input.
func findMatroskaFirstCluster(buf []byte, limit int64) (clusterOff int64, needMore bool, nextNeed int64) {
	segment := false
	seenInfo := false
	seenTracks := false
	for at, steps := 0, 0; steps < 4096; steps++ {
		if at >= len(buf) {
			if int64(at) >= limit {
				return 0, false, 0
			}
			return 0, true, int64(at) + 64
		}
		idWidth := ebml.Width(buf[at])
		if idWidth < 1 || idWidth > 4 {
			return 0, false, 0
		}
		if at+idWidth > len(buf) {
			if int64(at+idWidth) > limit {
				return 0, false, 0
			}
			return 0, true, int64(at + idWidth + 64)
		}
		id, idLen := ebml.Vint(buf[at:], true)
		if idLen < 1 || idLen > 4 {
			return 0, false, 0
		}
		if segment && id == ebmlIDCluster {
			if !seenInfo || !seenTracks || at <= 0 {
				return 0, false, 0
			}
			return int64(at), false, 0
		}
		if at+idLen >= len(buf) {
			if int64(at+idLen+1) > limit {
				return 0, false, 0
			}
			return 0, true, int64(at + idLen + 64)
		}
		sizeWidth := ebml.Width(buf[at+idLen])
		if sizeWidth < 1 || sizeWidth > 8 {
			return 0, false, 0
		}
		if at+idLen+sizeWidth > len(buf) {
			if int64(at+idLen+sizeWidth) > limit {
				return 0, false, 0
			}
			return 0, true, int64(at + idLen + sizeWidth + 64)
		}
		size, sizeLen := ebml.Vint(buf[at+idLen:], false)
		if sizeLen < 1 {
			return 0, false, 0
		}
		head := idLen + sizeLen
		if id == ebmlIDSegment {
			if segment {
				return 0, false, 0
			}
			segment = true
			at += head
			continue
		}
		if ebml.Unknown(size, sizeLen) {
			return 0, false, 0
		}
		if size > uint64(limit) || uint64(at)+uint64(head)+size > uint64(limit) {
			return 0, false, 0
		}
		if segment {
			switch id {
			case ebmlIDInfo:
				seenInfo = true
			case ebmlIDTracks:
				seenTracks = true
			}
		}
		next := at + head + int(size)
		if next > len(buf) {
			return 0, true, int64(next) + 64
		}
		at = next
	}
	return 0, false, 0
}

func matroskaHeaderHasInfoAndTracksWithoutCluster(header []byte) bool {
	segment := false
	seenInfo := false
	seenTracks := false
	for at, steps := 0, 0; at < len(header) && steps < 4096; steps++ {
		id, idLen := ebml.Vint(header[at:], true)
		if idLen < 1 || idLen > 4 {
			return false
		}
		size, sizeLen := ebml.Vint(header[at+idLen:], false)
		if sizeLen < 1 {
			return false
		}
		head := idLen + sizeLen
		if id == ebmlIDSegment {
			if segment {
				return false
			}
			segment = true
			at += head
			continue
		}
		if ebml.Unknown(size, sizeLen) || size > uint64(len(header)-at-head) {
			return false
		}
		if segment {
			switch id {
			case ebmlIDCluster:
				return false
			case ebmlIDInfo:
				seenInfo = true
			case ebmlIDTracks:
				seenTracks = true
			}
		}
		at += head + int(size)
	}
	return segment && seenInfo && seenTracks
}

// Preserve header byte coordinates while disabling original-file seeks. A
// projection's segment is unknown-sized; SeekHead/Cues become bounded Void.
func indexedMatroskaHeader(header []byte) bool {
	segment := false
	for at, steps := 0, 0; at < len(header) && steps < 4096; steps++ {
		id, idLen := ebml.Vint(header[at:], true)
		if idLen < 1 || idLen > 4 {
			return false
		}
		size, sizeLen := ebml.Vint(header[at+idLen:], false)
		if sizeLen < 1 {
			return false
		}
		head := idLen + sizeLen
		if id == ebmlIDSegment {
			for n := 0; n < sizeLen; n++ {
				header[at+idLen+n] = 255
			}
			header[at+idLen] = byte((1 << uint(9-sizeLen)) - 1)
			segment = true
			at += head
			continue
		}
		if ebml.Unknown(size, sizeLen) || size > uint64(len(header)-at-head) {
			return false
		}
		total := head + int(size)
		if segment && (id == ebmlIDSeekHead || id == ebmlIDCues) {
			if !fillIndexedVoid(header[at : at+total]) {
				return false
			}
		}
		at += total
		if at == len(header) {
			return segment
		}
	}
	return false
}
func fillIndexedVoid(b []byte) bool {
	for width := 1; width <= 8; width++ {
		payload := len(b) - 1 - width
		if payload < 0 {
			continue
		}
		if uint64(payload) >= (uint64(1)<<uint(width*7))-1 {
			continue
		}
		clear(b)
		b[0] = 0xec
		value := uint64(payload)
		for n := width; n > 0; n-- {
			b[n] = byte(value)
			value >>= 8
		}
		b[1] |= byte(1 << uint(8-width))
		return true
	}
	return false
}

func (g *generation) validIndexedCluster(cluster int64) ([]byte, bool) {
	if g == nil || cluster <= 0 {
		return nil, false
	}
	g.indexedMu.Lock()
	header := g.indexedHeader
	zeroSeek := g.zeroSeekCluster
	g.indexedMu.Unlock()
	if len(header) == 0 || cluster < int64(len(header)) {
		return nil, false
	}
	if zeroSeek > 0 && cluster == zeroSeek {
		return header, true
	}
	if slices.ContainsFunc(g.timeMapSnapshot().Points, func(point IndexPoint) bool { return point.Offset == cluster }) {
		return header, true
	}
	return nil, false
}

func (m *Manager) serveIndexedLoopback(w http.ResponseWriter, r *http.Request, g *generation, raw string) {
	cluster, e := strconv.ParseInt(raw, 10, 64)
	var header []byte
	valid := false
	if e == nil {
		header, valid = g.validIndexedCluster(cluster)
	}
	if !valid || !g.acquire() {
		http.Error(w, "invalid indexed input", http.StatusBadRequest)
		return
	}
	defer g.release()
	size := int64(len(header)) + g.src.Size() - cluster
	rep := representation{size: size, etag: fmt.Sprintf(`"%s-index-%d"`, g.releaseID(), cluster), contentType: "video/x-matroska"}
	rep.body = func(w io.Writer, start, length int64) error {
		if start < int64(len(header)) {
			n := min(length, int64(len(header))-start)
			if _, e := w.Write(header[start : start+n]); e != nil {
				return e
			}
			start += n
			length -= n
		}
		if length <= 0 {
			return nil
		}
		offset := cluster + start - int64(len(header))
		_, readErr, writeErr := m.copyEncoderInput(context.WithValue(withViewPolicy(r.Context(), r), encoderRangeKey{}, true),
			func(ctx context.Context, g *generation, off, length int64) (int64, error, error) {
				return m.copyFrom(ctx, w, g, off, length, func(n int) { g.sess.bytes.Add(int64(n)) }, false)
			}, g, offset, length)
		if writeErr != nil {
			return writeErr
		}
		return readErr
	}
	if e := serveRepresentation(w, r, rep); e != nil && r.Context().Err() == nil {
		m.log.Debug("indexed loopback response ended early", "session", g.sess.id, "err", e)
	}
}
