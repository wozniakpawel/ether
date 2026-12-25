package loudness

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("loudness", 2, `
CREATE TABLE loudness_video_tracks (
	rating_key INTEGER NOT NULL,
	source TEXT NOT NULL,
	stream_index INTEGER NOT NULL,
	lufs REAL NOT NULL,
	peak_dbtp REAL NOT NULL,
	range_lu REAL NOT NULL,
	threshold_lufs REAL NOT NULL,
	PRIMARY KEY (rating_key, source, stream_index)
);`)
	store.Register("loudness", 4, `
ALTER TABLE loudness_video_tracks ADD COLUMN is_default INTEGER NOT NULL DEFAULT 0;
ALTER TABLE loudness_video_tracks ADD COLUMN measured_at BIGINT NOT NULL DEFAULT 0;`)
}

type videoTrackKey struct {
	key    core.RatingKey
	source string
	stream int
}

type videoMeasurement struct {
	value      core.Loudness
	isDefault  int
	measuredAt int64
}

func videoTrack(input core.VideoLoudnessInput) videoTrackKey {
	return videoTrackKey{input.Key, frontend.LoudnessSource(input.Size), input.Stream}
}

// VideoCompleted queues a measurement of the played stream. All storage and
// decoding run on the worker, and the queue never blocks playback.
func (s *Service) VideoCompleted(input core.VideoLoudnessInput) {
	if s == nil || s.o.DB == nil || s.o.FFmpeg == nil || input.Size <= 0 {
		return
	}
	k := videoTrack(input)
	s.videoMu.Lock()
	defer s.videoMu.Unlock()
	if existing, ok := s.video[k]; s.videoPending[k] || (ok && (!input.Default || existing.isDefault != 0)) {
		return
	}
	select {
	case s.videoQueue <- input:
		s.videoPending[k] = true
	default:
	}
}

// VideoTrackLoudness serves metadata and playback decisions from memory.
func (s *Service) VideoTrackLoudness(key core.RatingKey, source string, stream int) (core.Loudness, bool) {
	s.videoMu.RLock()
	defer s.videoMu.RUnlock()
	value, ok := s.video[videoTrackKey{key, source, stream}]
	return value.value, ok
}

// PageVideoLoudness uses the same in-memory measurements as playback.
// A card has no selected version or track, so it uses a measured default
// when known and otherwise the most recent measured track for the title.
func (s *Service) PageVideoLoudness(keys []core.RatingKey) map[core.RatingKey]core.Loudness {
	s.videoMu.RLock()
	defer s.videoMu.RUnlock()
	out := make(map[core.RatingKey]core.Loudness)
	for _, key := range keys {
		if track, ok := s.videoPage[key]; ok {
			out[key] = s.video[track].value
		}
	}
	return out
}

func betterVideoPageTrack(k videoTrackKey, value videoMeasurement, current videoTrackKey, old videoMeasurement) bool {
	if value.isDefault != old.isDefault {
		return value.isDefault > old.isDefault
	}
	if value.measuredAt != old.measuredAt {
		return value.measuredAt > old.measuredAt
	}
	// Legacy rows carry no time or default flag. Choose a stable measured track.
	if k.source != current.source {
		return k.source < current.source
	}
	return k.stream < current.stream
}

func (s *Service) loadVideo(ctx context.Context) error {
	if s.o.DB == nil {
		return nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT rating_key, source, stream_index, lufs, peak_dbtp, range_lu, threshold_lufs, is_default, measured_at FROM loudness_video_tracks`)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make(map[videoTrackKey]videoMeasurement)
	page := make(map[core.RatingKey]videoTrackKey)
	for rows.Next() {
		var k videoTrackKey
		var r Result
		var value videoMeasurement
		if err := rows.Scan(&k.key, &k.source, &k.stream, &r.LUFS, &r.PeakDBFS, &r.RangeLU, &r.ThresholdLUFS, &value.isDefault, &value.measuredAt); err != nil {
			return err
		}
		value.value = videoLoudness(r)
		values[k] = value
		if current, ok := page[k.key]; !ok || betterVideoPageTrack(k, value, current, values[current]) {
			page[k.key] = k
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.videoMu.Lock()
	s.video, s.videoPage = values, page
	s.videoMu.Unlock()
	return nil
}

func videoLoudness(r Result) core.Loudness {
	return core.Loudness{Source: core.LoudnessMeasured, LUFS: r.LUFS, PeakDBTP: r.PeakDBFS,
		TrackGainDB: r.GainDB(), TrackPeak: r.PeakLinear(), RangeLU: r.RangeLU, ThresholdLUFS: r.ThresholdLUFS}
}

func (s *Service) runVideo(ctx context.Context, input core.VideoLoudnessInput) {
	k := videoTrack(input)
	defer func() {
		s.videoMu.Lock()
		delete(s.videoPending, k)
		s.videoMu.Unlock()
	}()
	s.videoMu.RLock()
	value, exists := s.video[k]
	s.videoMu.RUnlock()
	var err error
	if exists {
		if !input.Default || value.isDefault != 0 {
			return
		}
		// A replay can identify a legacy measurement as the default without
		// reading or decoding the media again.
		_, err = s.o.DB.ExecContext(ctx, `UPDATE loudness_video_tracks SET is_default = 1
			WHERE rating_key = ? AND source = ? AND stream_index = ?`, int64(k.key), k.source, k.stream)
		value.isDefault = 1
	} else {
		var r Result
		r, err = s.measureVideo(ctx, input)
		if err == nil {
			value = videoMeasurement{value: videoLoudness(r), measuredAt: s.o.Now().Unix()}
			if input.Default {
				value.isDefault = 1
			}
			_, err = s.o.DB.ExecContext(ctx, `INSERT INTO loudness_video_tracks(rating_key, source, stream_index, lufs, peak_dbtp, range_lu, threshold_lufs, is_default, measured_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (rating_key, source, stream_index) DO UPDATE
				SET is_default = 1 WHERE excluded.is_default = 1`,
				int64(k.key), k.source, k.stream, r.LUFS, r.PeakDBFS, r.RangeLU, r.ThresholdLUFS, value.isDefault, value.measuredAt)
		}
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.o.Logger.Debug("loudness: video track not measured", "key", k.key, "stream", k.stream, "err", err)
		}
		return
	}
	s.videoMu.Lock()
	s.video[k] = value
	if current, ok := s.videoPage[k.key]; !ok || betterVideoPageTrack(k, value, current, s.video[current]) {
		s.videoPage[k.key] = k
	}
	s.videoMu.Unlock()
}

func (s *Service) measureVideo(ctx context.Context, input core.VideoLoudnessInput) (Result, error) {
	src, release, ok := input.Open()
	if !ok {
		return Result{}, core.ErrNotAvailable
	}
	defer release()
	// Use a seekable private input for containers with headers at the tail.
	// Reads bypass the playback timeline and use background priority.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	server := &http.Server{
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			reader := &videoAnalysisReader{ctx: core.WithUnattendedMedia(core.WithReadOrigin(req.Context(), "loudness", "measure watched title "+input.Key.String())),
				src: src, size: input.Size}
			http.ServeContent(w, req, src.Name(), time.Time{}, io.NewSectionReader(reader, 0, input.Size))
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	defer func() {
		cancel()
		_ = server.Shutdown(context.Background())
		<-done
	}()
	r, err := analyzeInput(ctx, s.o.FFmpeg(), "http://"+listener.Addr().String()+"/media", "0:"+strconv.Itoa(input.Stream), nil, videoTimeLimit)
	if err == nil && !core.ReachedWatchedThreshold(time.Duration(r.DurationMs)*time.Millisecond, input.Duration) {
		return Result{}, io.ErrUnexpectedEOF
	}
	return r, err
}

// Debrid download hosts count requests, not bytes. One read here is one
// request, so it covers as much as playback's own reading ahead.
const videoReadSize = 8 << 20

// videoTimeLimit is enough for a large film at the spacing debrid keeps
// between background reads.
const videoTimeLimit = time.Hour

// videoAnalysisReader reads a file front to back in large pieces. It serves
// one request of the analysis.
type videoAnalysisReader struct {
	ctx  context.Context
	src  core.MediaSource
	size int64

	piece []byte
	from  int64
}

func (r *videoAnalysisReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= r.size {
		return 0, io.EOF
	}
	if off < r.from || off >= r.from+int64(len(r.piece)) {
		if err := r.fill(off); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.piece[off-r.from:])
	if n < len(p) {
		if off+int64(n) >= r.size {
			return n, io.EOF
		}
		more, err := r.ReadAt(p[n:], off+int64(n))
		return n + more, err
	}
	return n, nil
}

func (r *videoAnalysisReader) fill(off int64) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	// The analysis reads a file's header and index in small steps first.
	size := int64(videoReadSize)
	if r.piece == nil {
		size = videoReadSize / 16
	}
	buf := make([]byte, min(size, r.size-off))
	n, err := r.read(buf, off)
	if n == 0 && err == nil {
		err = io.ErrNoProgress
	}
	if err != nil && (n == 0 || !errors.Is(err, io.EOF)) {
		return err
	}
	r.piece, r.from = buf[:n], off
	return nil
}

func (r *videoAnalysisReader) read(p []byte, off int64) (int, error) {
	if src, ok := r.src.(core.PrefetchReaderAt); ok {
		return src.ReadAtPrefetchContext(r.ctx, p, off)
	}
	if src, ok := r.src.(core.ContextReaderAt); ok {
		return src.ReadAtContext(r.ctx, p, off)
	}
	return r.src.ReadAt(p, off)
}
