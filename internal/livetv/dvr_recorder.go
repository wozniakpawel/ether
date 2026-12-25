package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	dvrPartialSuffix = ".partial"
	// dvrStall re-tunes a session that has produced no new segment.
	dvrStall = time.Minute
)

const dvrMediaPrefixSize = 4096

var errDVRMediaUnavailable = errors.New("cannot find the original recording file")

// dvrCaps asks a live session for MPEG-TS segments in the codecs IPTV
// carries, so the session copies the stream instead of transcoding it.
var dvrCaps = core.ClientCaps{
	Product:       "Ether DVR",
	Platform:      "Server",
	Device:        "Recorder",
	DeviceName:    "Ether DVR",
	VideoCodecs:   []string{"h264", "hevc", "mpeg2video"},
	AudioCodecs:   []string{"aac", "ac3", "eac3", "mp2", "mp3"},
	Containers:    []string{"mpegts"},
	HLSContainers: []string{"mpegts"},
	HDR10:         true, // Live playback uses this capability for HDR10 and HLG.
}

// dvrRecorder records one job. It is an in-process client of an ordinary
// live session: the session does source selection, failover and provider
// connection limits exactly as for a viewer, and the recorder appends the
// session's segments to the file within the job's capture window.
type dvrRecorder struct {
	d        *dvrRuntime
	job      dvr.Job
	lease    dvr.Lease
	end      time.Time
	endAsked time.Time // when the guide is asked for the end again
	realEnd  time.Time // of a programme that turned out shorter than planned
	userID   int64
	session  atomic.Pointer[string]
	waitFor  func(context.Context, time.Duration)

	mu      sync.Mutex
	cancel  context.CancelFunc
	stopped bool
}

func (r *dvrRecorder) requestStop() {
	r.mu.Lock()
	r.stopped = true
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *dvrRecorder) stopRequested() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

type dvrProgress struct {
	bytes    int64
	duration time.Duration
	capture  dvr.CaptureProgress
	gaps     int
	lastErr  string
}

func (r *dvrRecorder) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	r.cancel = cancel
	stopped := r.stopped
	r.mu.Unlock()
	defer cancel()
	defer r.d.releaseSpace(r.job.ID)
	s := r.d.s
	bg := context.WithoutCancel(parent)
	if stopped {
		r.cancelBeforeStart(bg)
		return
	}
	log := s.logger().With("dvrJob", r.job.ID, "channel", r.job.Programme.ChannelID)
	var user *core.User
	for ctx.Err() == nil && s.o.Now().Before(r.end) {
		var err error
		user, err = s.dvrUser(ctx, r.job.UserID)
		if err == nil {
			break
		}
		if err == core.ErrNotFound {
			if ctx.Err() == nil {
				r.finishOrFail(bg, "the account that scheduled this recording is gone")
			}
			return
		}
		if ctx.Err() == nil {
			log.Warn("dvr account lookup failed", "error", err)
		}
		if err := r.d.store.WithLease(bg, r.lease, dvrLeaseFor, func(dvr.LeaseTx) error { return nil }); err != nil {
			return
		}
		r.wait(ctx, 5*time.Second, r.end)
	}
	if r.stopRequested() {
		r.cancelBeforeStart(bg)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !s.o.Now().Before(r.end) {
		r.finishOrFail(bg, "could not find the account in time to record")
		return
	}
	if err := s.DVRRecordAccess(ctx, user); err != nil {
		if r.stopRequested() {
			r.cancelBeforeStart(bg)
			return
		}
		if errors.Is(err, ErrDVRNotAllowed) {
			r.finishOrFail(bg, "the viewer can no longer record Live TV")
		}
		return
	}
	if reason := r.d.preflight(ctx, r.job); reason != "" {
		if r.stopRequested() {
			r.cancelBeforeStart(bg)
			return
		}
		if parent.Err() != nil {
			return
		}
		r.finishOrFail(bg, reason)
		return
	}
	if r.stopRequested() {
		r.cancelBeforeStart(bg)
		return
	}
	rec, f, err := r.open(bg)
	if err != nil {
		log.Warn("dvr cannot write recording", "error", err)
		if errors.Is(err, errDVRMediaUnavailable) {
			r.waitForMedia(bg, rec)
			return
		}
		r.finishOrFail(bg, "cannot open the recording file")
		return
	}
	if f == nil {
		r.finishInterrupted(bg, rec)
		return
	}
	log.Debug("dvr recording file ready", "path", rec.Path)
	prog := dvrProgress{bytes: rec.SizeBytes, duration: time.Duration(rec.DurationMS) * time.Millisecond, gaps: rec.Gaps}
	if rec.Capture != nil {
		prog.capture = *rec.Capture
	} else if prog.bytes > 0 {
		// Older partials have no source clock. Keep their bytes and resume
		// from this attempt rather than copying rewind history into them.
		prog.capture.End = s.o.Now()
	}
	if prog.bytes > 0 && rec.Capture == nil {
		prog.gaps++
	}
	writeErr := r.pull(ctx, user, f, &rec, &prog, log)
	// Close only this attempt's descriptor. All writes were synchronous
	// under the lease, so closing after a takeover cannot flush stale data.
	closeErr := f.Close()
	if errors.Is(writeErr, dvr.ErrLeaseLost) {
		return
	}
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr == nil && parent.Err() != nil && !r.stopRequested() && s.o.Now().Before(r.end) {
		if err := r.checkpoint(bg, &rec, prog); err != nil {
			log.Warn("dvr progress save failed", "error", err)
		}
		return
	}
	if writeErr != nil {
		prog.gaps++
		prog.lastErr = "writing the file failed"
		log.Warn("dvr write failed", "error", writeErr)
	}
	r.finish(bg, rec, prog)
}

// waitForMedia lets another node resume on the original volume. Once the
// window closes, keep the reservation and its checkpoint for recovery.
func (r *dvrRecorder) waitForMedia(ctx context.Context, rec dvr.Recording) {
	r.job.Reason = "cannot open the recording file"
	log := r.d.s.logger().With("dvrJob", r.job.ID)
	if r.d.s.o.Now().Before(r.end) && !r.stopRequested() {
		if err := r.updateJob(ctx); err != nil {
			log.Warn("dvr could not report missing recording file", "error", err)
		}
		return
	}
	err := r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
		if rec.ID != "" {
			rec.Status = dvr.JobFailed
			rec.Gaps++
			if err := tx.SaveRecording(&rec); err != nil {
				return err
			}
		}
		r.job.Status = dvr.JobFailed
		return tx.UpdateJob(&r.job)
	})
	if err != nil {
		log.Warn("dvr could not close job with missing recording file", "error", err)
		return
	}
	r.d.recordingsChanged()
}

func (r *dvrRecorder) checkpoint(ctx context.Context, rec *dvr.Recording, prog dvrProgress) error {
	return r.d.store.WithLease(ctx, r.lease, dvrLeaseFor, func(tx dvr.LeaseTx) error {
		return saveDVRProgress(tx, rec, prog)
	})
}

func saveDVRProgress(tx dvr.LeaseTx, rec *dvr.Recording, prog dvrProgress) error {
	rec.SizeBytes, rec.DurationMS, rec.Gaps = prog.bytes, prog.duration.Milliseconds(), prog.gaps
	rec.Capture = &prog.capture
	return tx.SaveRecording(rec)
}

// cancelBeforeStart marks a job cancelled/skipped when a stop arrived before
// recording opened a file, or finalizes an interrupted file if resuming.
func (r *dvrRecorder) cancelBeforeStart(ctx context.Context) {
	rec, err := r.d.store.RecordingForJob(ctx, r.job.ID)
	if err == nil {
		r.finishInterrupted(ctx, rec)
		return
	}
	if !errors.Is(err, core.ErrNotFound) {
		return
	}
	if !r.job.Status.Pending() {
		return
	}
	if r.job.RuleID == "" {
		r.job.Status = dvr.JobCancelled
	} else {
		r.job.Status = dvr.JobSkipped
	}
	r.job.Reason = dvr.ReasonCancelled
	if err := r.updateJob(ctx); err != nil {
		r.d.s.logger().Warn("dvr job cancel update failed", "dvrJob", r.job.ID, "error", err)
	}
}

// open resumes the job's recording, or creates its file and row.
func (r *dvrRecorder) open(ctx context.Context) (dvr.Recording, *os.File, error) {
	dir := r.d.settings().Dir
	if dir == "" || !filepath.IsAbs(dir) {
		return dvr.Recording{}, nil, fmt.Errorf("no recordings folder is set")
	}
	rec, err := r.d.store.RecordingForJob(ctx, r.job.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return dvr.Recording{}, nil, err
	}
	fresh := rec.ID == ""
	if fresh {
		name := dvrRelPath(r.job.Programme)
		ext := filepath.Ext(name)
		id := randomID()
		// Persist the reservation before creating anything on disk. The
		// unique name lets recovery distinguish this job's file from others.
		name = strings.TrimSuffix(name, ext) + " (" + id[:dvrFileIDLength] + ")" + ext
		rec = dvr.Recording{ID: id, UserID: r.job.UserID, JobID: r.job.ID, RuleID: r.job.RuleID, MatchKey: r.job.MatchKey, Path: filepath.Join(dir, name), Programme: r.job.Programme, Status: dvr.JobRecording}
	}
	if !dvrInside(dir, rec.Path) {
		if dvrHasCheckpoint(rec) {
			return rec, nil, errDVRMediaUnavailable
		}
		return rec, nil, os.ErrPermission
	}
	// Commit the reservation before creating the partial file so recovery
	// can always find it if the process stops during open.
	updateJob := func(tx dvr.LeaseTx) error {
		r.job.Status, r.job.Reason, r.job.RecordingID, r.job.Node = dvr.JobRecording, "", rec.ID, r.d.holder
		return tx.UpdateJob(&r.job)
	}
	if fresh {
		err = r.d.store.WithLease(ctx, r.lease, dvrLeaseFor, func(tx dvr.LeaseTx) error {
			if err := tx.SaveRecording(&rec); err != nil {
				return err
			}
			return updateJob(tx)
		})
		if err != nil {
			return dvr.Recording{}, nil, err
		}
	}

	var f *os.File
	err = r.d.store.WithLease(ctx, r.lease, dvrLeaseFor, func(tx dvr.LeaseTx) error {
		var err error
		f, err = openDVRFile(dir, &rec)
		if err != nil {
			return err
		}
		if !fresh {
			return updateJob(tx)
		}
		return nil
	})
	if err != nil && f != nil {
		_ = f.Close()
		f = nil
	}
	return rec, f, err
}

func dvrHasCheckpoint(rec dvr.Recording) bool {
	return rec.SizeBytes > 0 || rec.DurationMS > 0 || rec.MediaPrefix != nil
}

func openDVRFile(dir string, rec *dvr.Recording) (*os.File, error) {
	hasMedia := dvrHasCheckpoint(*rec)
	if !hasMedia {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if hasMedia && os.IsNotExist(err) {
			return nil, errDVRMediaUnavailable
		}
		return nil, err
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, rec.Path)
	if err != nil {
		return nil, err
	}
	final, err := checkedDVRFinalSize(root, rel, *rec)
	if err != nil || final > 0 {
		// The former process may have renamed the file before committing.
		return nil, err
	}
	partial := rel + dvrPartialSuffix
	size, err := checkedDVRFileSize(root, partial, *rec)
	if err != nil {
		return nil, err
	}
	flags := os.O_WRONLY | os.O_APPEND
	if size < 0 {
		if hasMedia {
			return nil, errDVRMediaUnavailable
		}
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := root.OpenFile(partial, flags, 0o644)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != max(size, 0) {
		_ = f.Close()
		return nil, errDVRMediaUnavailable
	}
	if rec.Capture != nil && info.Size() > rec.SizeBytes {
		// Replay bytes written before the source checkpoint committed.
		if err := f.Truncate(rec.SizeBytes); err != nil {
			_ = f.Close()
			return nil, err
		}
	} else {
		rec.SizeBytes = info.Size()
	}
	return f, nil
}

// A final file with data must match the checkpoint. An empty final
// does not establish ownership and may be replaced by a verified partial.
func checkedDVRFinalSize(root *os.Root, path string, rec dvr.Recording) (int64, error) {
	size, err := recordingFileSize(root, path)
	if err != nil || size <= 0 {
		return size, err
	}
	return validateDVRFileSize(root, path, size, rec)
}

// checkedDVRFileSize checks the checkpoint before any append or rename.
// Older reservations use their unique pathname and recorded byte count.
func checkedDVRFileSize(root *os.Root, path string, rec dvr.Recording) (int64, error) {
	size, err := recordingFileSize(root, path)
	if err != nil || size < 0 {
		return size, err
	}
	return validateDVRFileSize(root, path, size, rec)
}

func validateDVRFileSize(root *os.Root, path string, size int64, rec dvr.Recording) (int64, error) {
	if size < rec.SizeBytes || (size == 0 && rec.DurationMS > 0) {
		return 0, errDVRMediaUnavailable
	}
	if rec.MediaPrefix != nil && size > 0 {
		n := rec.MediaPrefix.Size
		if n <= 0 || n > dvrMediaPrefixSize || int64(n) > size {
			return 0, errDVRMediaUnavailable
		}
		file, err := root.Open(path)
		if err != nil {
			return 0, err
		}
		defer file.Close()
		data := make([]byte, n)
		if _, err := io.ReadFull(file, data); err != nil {
			return 0, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != rec.MediaPrefix.Hash {
			return 0, errDVRMediaUnavailable
		}
	}
	return size, nil
}

// windowEnd is when the recording ends. On an own channel a programme runs as long
// as its file, which can be learned while it is on: the recording ends at its real
// end, too, plus the viewer's margin.
func (r *dvrRecorder) windowEnd() time.Time {
	recorded := r.job.Programme
	c, now := Channel{ID: recorded.ChannelID}, r.d.s.o.Now()
	if now.Before(r.endAsked) || !r.d.s.PlanMoves(c.ID) {
		return r.end // a provider's channel, or a plan that never moved
	}
	r.endAsked = now.Add(10 * time.Second)
	var found *Programme
	for _, p := range r.d.s.virtualProgrammes(c, recorded.Start.Add(-2*time.Hour), recorded.End.Add(2*time.Hour), "guide") {
		if p.Item.Slate != "" || dvr.EpisodeKey(dvrProgramme(p, "")) != dvr.EpisodeKey(recorded) && p.ID != recorded.ID {
			continue
		}
		if found == nil || p.Start.Sub(recorded.Start).Abs() < found.Start.Sub(recorded.Start).Abs() {
			found = &p
		}
	}
	if found != nil {
		r.realEnd = found.End
		if !found.titleEnd.IsZero() {
			r.realEnd = found.titleEnd // commercials follow it
		}
		r.end = r.realEnd.Add(r.job.PostPad)
	}
	return r.end
}

// programmeEnd is where a whole recording of the programme has its last picture.
func (r *dvrRecorder) programmeEnd() time.Time {
	if end := r.job.Programme.End; r.realEnd.IsZero() || end.Before(r.realEnd) {
		return end
	}
	return r.realEnd
}

// pull copies segments until the window ends or the job is stopped.
// It retries stream failures and returns on write failure or lease loss.
func (r *dvrRecorder) pull(ctx context.Context, user *core.User, f *os.File, rec *dvr.Recording, prog *dvrProgress, log interface {
	Warn(string, ...any)
}) error {
	s := r.d.s
	bg := context.WithoutCancel(ctx)
	windowStart, _ := r.job.Window()
	sessionID, variant, lastMap := "", "", ""
	var lastSeq, lastSpan int64
	haveLast := false
	const clockPrecision = time.Millisecond
	lastNew := s.o.Now()
	failures := 0
	leaseAt := s.o.Now()
	closeSession := func() {
		if sessionID != "" {
			_ = s.Stop(bg, sessionID, user)
			sessionID = ""
			r.session.Store(nil)
		}
	}
	defer closeSession()
	for ctx.Err() == nil {
		now := s.o.Now()
		end := r.windowEnd()
		if !now.Before(end) {
			return nil
		}
		if now.Sub(leaseAt) >= dvrLeaseFor/4 {
			if err := s.DVRRecordAccess(ctx, user); errors.Is(err, ErrDVRNotAllowed) {
				prog.lastErr = "the viewer can no longer record Live TV"
				prog.gaps++
				return nil
			}
			// Checkpoint the size so storage limits see this recording.
			written := prog.bytes - rec.SizeBytes
			if err := r.checkpoint(bg, rec, *prog); err != nil {
				log.Warn("dvr progress save failed", "error", err)
				return dvr.ErrLeaseLost
			}
			leaseAt = now
			if r.d.diskFull(bg, r.job.ID, written) {
				prog.lastErr = "the disk filled up"
				prog.gaps++
				return nil
			}
		}
		if sessionID == "" {
			// A resumed job has no session until this attempt tunes again.
			if r.job.Status == dvr.JobRecording {
				if err := r.waitForTuner(bg); err != nil {
					return err
				}
			}
			caps := dvrCaps
			caps.ClientID = "ether-dvr-" + r.job.ID + "-" + r.lease.Generation
			info, err := r.d.tune(context.WithValue(ctx, dvrTuneKey{}, true), user, r.job.Programme.ChannelID, caps, caps.ClientID)
			if err != nil {
				if ctx.Err() == nil {
					prog.lastErr = "could not tune the channel"
					log.Warn("dvr tune failed", "error", err)
					if errors.Is(err, core.ErrStreamLimit) || errors.Is(err, transcode.ErrTooManyTranscodes) {
						prog.lastErr = "no tuner became available"
						if err := r.waitForTuner(bg); err != nil {
							return err
						}
					}
				}
				r.wait(ctx, 10*time.Second, end)
				continue
			}
			sessionID, variant, lastMap, lastNew, failures = info.ID, "", "", now, 0
			haveLast = false
			id := info.ID
			r.session.Store(&id)
			r.job.Status, r.job.Reason = dvr.JobRecording, ""
			if err := r.updateJob(bg); err != nil {
				log.Warn("dvr recording state update failed", "error", err)
				return dvr.ErrLeaseLost
			}
		}
		pl, err := r.playlist(ctx, user, sessionID, &variant)
		if err != nil {
			failures++
			if failures >= 3 || now.Sub(lastNew) > dvrStall {
				if ctx.Err() == nil {
					prog.lastErr = "the stream stopped: " + err.Error()
					if prog.duration > 0 {
						prog.gaps++
					}
				}
				closeSession()
			}
			r.wait(ctx, 2*time.Second, end)
			continue
		}
		for _, seg := range pl.segments {
			if seg.duration <= 0 || seg.start.IsZero() || (haveLast && seg.n <= lastSeq) {
				continue
			}
			segEnd := seg.start.Add(seg.duration)
			if !segEnd.After(windowStart) || !seg.start.Before(end) {
				continue
			}
			watermark := prog.capture.End
			sameSpan := haveLast && seg.span == lastSpan
			// Sequence and discontinuity numbers are local to the tune.
			// Across tunes or spans, skip whole fragments that would
			// replay captured time. Inside a span, allow HLS rounding.
			head := watermark
			if sameSpan && seg.n == lastSeq+1 {
				head = head.Add(-clockPrecision)
			}
			if !segEnd.After(watermark) || seg.start.Before(head) {
				continue
			}
			data, err := r.segment(ctx, user, sessionID, seg)
			if err != nil || len(data) == 0 {
				break
			}
			var init []byte
			if seg.init != "" && (!sameSpan || seg.init != lastMap) {
				init, err = r.resource(ctx, user, sessionID, seg.init)
				if err != nil || len(init) == 0 {
					break
				}
			}
			if ctx.Err() != nil {
				return nil
			}
			next := *prog
			next.bytes += int64(len(init)) + int64(len(data))
			next.duration += seg.duration
			next.capture.End = segEnd
			next.capture.Target = max(next.capture.Target, pl.target, seg.duration)
			from := latestDVRTime(latestDVRTime(seg.start, watermark), r.job.Programme.Start)
			to := segEnd
			if r.job.Programme.End.Before(to) {
				to = r.job.Programme.End
			}
			next.capture.Coverage += max(0, to.Sub(from))
			if (sameSpan && seg.n > lastSeq+1) || (!watermark.IsZero() && seg.start.Sub(watermark) > clockPrecision) {
				next.gaps++
			}
			// Fetch both objects before taking the lease. Checkpoint the
			// source boundary in the same fence as the file append.
			if prog.bytes == 0 {
				// Persist the identity before writing the first fragment so
				// another node can verify media left by an interrupted write.
				first := data
				if len(init) > 0 {
					first = init
				}
				n := min(len(first), dvrMediaPrefixSize)
				sum := sha256.Sum256(first[:n])
				rec.MediaPrefix = &dvr.MediaPrefix{Size: n, Hash: hex.EncodeToString(sum[:])}
				if err := r.d.store.WithLease(bg, r.lease, 0, func(tx dvr.LeaseTx) error {
					return tx.SaveRecording(rec)
				}); err != nil {
					return err
				}
			}

			saved := *rec
			err = r.d.store.WithLease(bg, r.lease, 0, func(tx dvr.LeaseTx) error {
				for _, part := range [][]byte{init, data} {
					if len(part) != 0 {
						if _, err := f.Write(part); err != nil {
							return errors.Join(err, f.Truncate(prog.bytes))
						}
					}
				}
				if err := saveDVRProgress(tx, &saved, next); err != nil {
					return errors.Join(err, f.Truncate(prog.bytes))
				}
				return nil
			})
			if err != nil {
				return err
			}
			*rec, *prog = saved, next
			lastSeq, lastSpan, lastMap, haveLast = seg.n, seg.span, seg.init, true
			lastNew, failures = s.o.Now(), 0
		}
		if s.o.Now().Sub(lastNew) > dvrStall {
			prog.lastErr = "the stream stalled"
			if prog.duration > 0 {
				prog.gaps++
			}
			closeSession()
			continue
		}
		pause := pl.target / 2
		if pause < time.Second {
			pause = time.Second
		}
		if pause > 3*time.Second {
			pause = 3 * time.Second
		}
		r.wait(ctx, pause, end)
	}
	return nil
}

func (r *dvrRecorder) waitForTuner(ctx context.Context) error {
	const reason = "waiting for a tuner"
	if r.job.Status == dvr.JobConflict && r.job.Reason == reason {
		return nil
	}
	r.job.Status, r.job.Reason = dvr.JobConflict, reason
	if err := r.updateJob(ctx); err != nil {
		r.d.s.logger().Warn("dvr tuner wait update failed", "dvrJob", r.job.ID, "error", err)
		return dvr.ErrLeaseLost
	}
	return nil
}

func latestDVRTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (r *dvrRecorder) wait(ctx context.Context, d time.Duration, end time.Time) {
	if left := end.Sub(r.d.s.o.Now()); left < d {
		d = max(left, 0)
	}
	if r.waitFor != nil {
		r.waitFor(ctx, d)
		return
	}
	t := r.d.s.newTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// finish publishes the file and closes both rows while holding the lease.
func (r *dvrRecorder) finish(ctx context.Context, rec dvr.Recording, prog dvrProgress) {
	log := r.d.s.logger().With("dvrJob", r.job.ID)
	dir := r.d.settings().Dir
	if !dvrInside(dir, rec.Path) {
		if dvrHasCheckpoint(rec) {
			r.waitForMedia(ctx, rec)
			return
		}
		r.fail(ctx, "the file is outside the recordings folder")
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if dvrHasCheckpoint(rec) {
			r.waitForMedia(ctx, rec)
			return
		}
		// Open can fail before the directory was created. Leave the
		// reservation intact so recovery can still find any media.
		r.fail(ctx, "cannot open the recordings folder")
		return
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, rec.Path)
	if err != nil {
		r.fail(ctx, "cannot find the recording file")
		return
	}
	expected := rec
	expected.SizeBytes = max(rec.SizeBytes, prog.bytes)
	err = r.d.store.WithLease(context.WithoutCancel(ctx), r.lease, dvrLeaseFor, func(tx dvr.LeaseTx) error {
		// If a prior attempt renamed the file but could not commit, use
		// that file if it contains data. An empty final can be replaced
		// by a recoverable partial.
		final, err := checkedDVRFinalSize(root, rel, expected)
		if err != nil {
			return err
		}
		if final > 0 {
			prog.bytes = final
		} else {
			partial := rel + dvrPartialSuffix
			size, err := checkedDVRFileSize(root, partial, expected)
			if err != nil {
				return err
			}
			if size < 0 && dvrHasCheckpoint(expected) {
				return errDVRMediaUnavailable
			}
			prog.bytes = max(size, 0)
			if size > 0 {
				if err := root.Rename(partial, rel); err != nil {
					return err
				}
			} else if size == 0 {
				if err := root.Remove(partial); err != nil {
					return err
				}
			}
		}
		if prog.bytes == 0 {
			if final == 0 {
				if err := root.Remove(rel); err != nil {
					return err
				}
			}
			if err := tx.DeleteRecording(rec.ID); err != nil {
				return err
			}
			reason := prog.lastErr
			if reason == "" {
				reason = "no video was received"
			}
			r.job.Status, r.job.Reason, r.job.RecordingID = dvr.JobFailed, reason, ""
			return tx.UpdateJob(&r.job)
		}
		status, reason := dvr.JobCompleted, ""
		now := r.d.s.o.Now()
		switch {
		case prog.lastErr != "" && prog.gaps > 0:
			status, reason = dvr.JobPartial, prog.lastErr
		case prog.gaps > 0:
			status, reason = dvr.JobPartial, "the stream dropped and was tuned again"
		case r.stopRequested() && now.Before(r.programmeEnd().Add(-time.Minute)):
			status, reason = dvr.JobPartial, "stopped early"
		case prog.capture.Coverage == 0 || prog.capture.Coverage+prog.capture.Target < r.programmeEnd().Sub(r.job.Programme.Start):
			status, reason = dvr.JobPartial, "some of the programme was missed"
			if prog.lastErr != "" {
				reason = prog.lastErr
			}
		}
		rec.Status, rec.SizeBytes, rec.DurationMS, rec.Gaps = status, prog.bytes, prog.duration.Milliseconds(), prog.gaps
		rec.Capture = nil
		if err := tx.SaveRecording(&rec); err != nil {
			return err
		}
		r.job.Status, r.job.Reason, r.job.RecordingID = status, reason, rec.ID
		return tx.UpdateJob(&r.job)
	})
	if errors.Is(err, errDVRMediaUnavailable) {
		r.waitForMedia(ctx, rec)
		return
	}
	if err != nil {
		log.Warn("dvr finalization failed", "error", err)
		return
	}
	if r.job.Status == dvr.JobFailed {
		log.Warn("dvr recording failed", "reason", r.job.Reason)
		return
	}
	log.Info("dvr recording finished", "status", rec.Status, "bytes", rec.SizeBytes, "gaps", prog.gaps, "path", rec.Path)
	r.d.recordingsChanged()
	// A new recording is what makes "keep the latest N" drop an older one.
	if rec.RuleID != "" {
		if rule, err := r.d.store.Rule(ctx, rec.RuleID); err == nil {
			if err := r.d.applyRuleRetention(ctx, rule); err != nil && ctx.Err() == nil {
				log.Warn("dvr retention failed", "rule", rule.ID, "error", err)
			}
		}
	}
}

// recordingFileSize returns -1 for a missing file, including paths reserved
// by older versions whose names the filesystem could never create.
func recordingFileSize(root *os.Root, path string) (int64, error) {
	info, err := root.Lstat(path)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENAMETOOLONG) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, os.ErrPermission
	}
	return info.Size(), nil
}

func (r *dvrRecorder) finishInterrupted(ctx context.Context, rec dvr.Recording) {
	r.finish(ctx, rec, dvrProgress{
		duration: time.Duration(rec.DurationMS) * time.Millisecond,
		gaps:     rec.Gaps + 1, lastErr: "the server stopped during the recording",
	})
}

func (r *dvrRecorder) finishOrFail(ctx context.Context, reason string) {
	rec, err := r.d.store.RecordingForJob(ctx, r.job.ID)
	switch {
	case err == nil:
		r.finish(ctx, rec, dvrProgress{
			duration: time.Duration(rec.DurationMS) * time.Millisecond,
			gaps:     rec.Gaps + 1, lastErr: reason,
		})
	case errors.Is(err, core.ErrNotFound):
		r.fail(ctx, reason)
	default:
		r.d.s.logger().Warn("dvr recording lookup failed", "dvrJob", r.job.ID, "error", err)
	}
}

func (r *dvrRecorder) updateJob(ctx context.Context) error {
	return r.d.store.WithLease(ctx, r.lease, dvrLeaseFor, func(tx dvr.LeaseTx) error {
		return tx.UpdateJob(&r.job)
	})
}

func (r *dvrRecorder) fail(ctx context.Context, reason string) {
	r.job.Status, r.job.Reason = dvr.JobFailed, reason
	if err := r.updateJob(ctx); err != nil {
		r.d.s.logger().Warn("dvr job update failed", "dvrJob", r.job.ID, "error", err)
		return
	}
	r.d.s.logger().Warn("dvr recording failed", "dvrJob", r.job.ID, "reason", reason)
}

// dvrResponse captures an in-process session response.
type dvrResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *dvrResponse) Header() http.Header { return w.header }
func (w *dvrResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *dvrResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}

func (r *dvrRecorder) call(ctx context.Context, path string, serve func(http.ResponseWriter, *http.Request)) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ether-dvr.invalid"+path, nil)
	if err != nil {
		return nil, err
	}
	req.RemoteAddr = "127.0.0.1:0"
	w := &dvrResponse{header: http.Header{}}
	serve(w, req)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status != http.StatusOK {
		return nil, fmt.Errorf("session answered %d", w.status)
	}
	return w.body.Bytes(), nil
}

func (r *dvrRecorder) playlist(ctx context.Context, user *core.User, id string, variant *string) (dvrPlaylist, error) {
	s := r.d.s
	var body []byte
	var err error
	if *variant != "" {
		body, err = r.resource(ctx, user, id, *variant)
	} else {
		body, err = r.call(ctx, "/livetv/sessions/"+id+"/0/index.m3u8", func(w http.ResponseWriter, req *http.Request) { s.ServePlaylist(w, req, id, user) })
	}
	if err != nil {
		return dvrPlaylist{}, err
	}
	pl := parseDVRPlaylist(string(body))
	if pl.variant != "" && *variant == "" {
		*variant = pl.variant
		return r.playlist(ctx, user, id, variant)
	}
	return pl, nil
}

func (r *dvrRecorder) resource(ctx context.Context, user *core.User, id, name string) ([]byte, error) {
	s := r.d.s
	return r.call(ctx, "/livetv/sessions/"+id+"/0/resource/"+name, func(w http.ResponseWriter, req *http.Request) { s.ServeResource(w, req, id, name, user) })
}

func (r *dvrRecorder) segment(ctx context.Context, user *core.User, id string, seg dvrSegment) ([]byte, error) {
	s := r.d.s
	return r.call(ctx, "/livetv/sessions/"+id+"/0/relay/"+strconv.FormatInt(seg.n, 10)+seg.ext, func(w http.ResponseWriter, req *http.Request) { s.ServeRelaySegment(w, req, id, int(seg.n), user) })
}

type dvrSegment struct {
	n        int64
	start    time.Time
	duration time.Duration
	span     int64
	init     string
	ext      string
}

type dvrPlaylist struct {
	target   time.Duration
	variant  string
	segments []dvrSegment
}

// parseDVRPlaylist uses the same timing, map and discontinuity metadata as
// the relay. Resolve media objects through the session's own routes only.
func parseDVRPlaylist(body string) dvrPlaylist {
	media := parseHLSMedia([]byte(body), nil)
	pl := dvrPlaylist{target: media.target}
	if media.master {
		for _, seg := range media.segs {
			if pl.variant = dvrResourceName(seg.url); pl.variant != "" {
				break
			}
		}
		return pl
	}
	span := media.disc
	for _, seg := range media.segs {
		if seg.disc {
			span++
		}
		if n, ok := dvrSegmentNumber(seg.url); ok {
			pl.segments = append(pl.segments, dvrSegment{
				n: n, start: seg.pdt, duration: seg.dur, span: span,
				init: dvrResourceName(seg.mapURI), ext: filepath.Ext(dvrStripQuery(seg.url)),
			})
		}
	}
	return pl
}

func dvrStripQuery(uri string) string {
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		uri = uri[:i]
	}
	return uri
}

func dvrSegmentNumber(uri string) (int64, bool) {
	uri = dvrStripQuery(uri)
	i := strings.LastIndex(uri, "relay/")
	if i < 0 {
		return 0, false
	}
	n, ok := transcode.ParseSegmentName(uri[i+len("relay/"):])
	if !ok || n < 0 {
		return 0, false
	}
	return int64(n), true
}

func dvrResourceName(uri string) string {
	uri = dvrStripQuery(uri)
	i := strings.LastIndex(uri, "resource/")
	if i < 0 {
		return ""
	}
	name := uri[i+len("resource/"):]
	if un, err := url.PathUnescape(name); err == nil {
		name = un
	}
	return name
}
