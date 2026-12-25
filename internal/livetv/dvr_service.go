package livetv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// DVRSettings is the recording configuration the app supplies.
type DVRSettings struct {
	// Dir is the recordings folder.
	Dir string
	// Placed marks a worker that may see rows for recordings on other disks.
	Placed bool
	// PrePad and PostPad are the defaults for new rules and one-offs.
	PrePad, PostPad time.Duration
	// MaxBytes caps the recordings folder; 0 is no cap.
	MaxBytes int64
	// MinFreeBytes is the free space kept on the disk; 0 uses the DVR disk floor.
	MinFreeBytes int64
}

const (
	dvrPlanEvery  = time.Hour
	dvrTick       = 15 * time.Second
	dvrLeaseFor   = 2 * time.Minute
	dvrStartEarly = 30 * time.Second
)

// dvrRuntime is the Live TV service's recorder: the rule planner and the
// jobs recording on this node.
type dvrRuntime struct {
	s       *Service
	store   *dvr.Store
	planner *dvr.Planner
	holder  string
	wake    chan struct{}
	replan  chan struct{}

	mu     sync.Mutex
	active map[string]*dvrRecorder

	storageMu     sync.Mutex
	reserved      map[string]int64
	watchedCursor map[string]dvr.Recording

	// tune opens the live session a job records; tests replace it.
	tune func(context.Context, *core.User, string, core.ClientCaps, string) (SessionInfo, error)
	// watched reports a recording's watch state for retention; nil keeps
	// "until watched" recordings.
	watched dvr.WatchedFunc
	// changed is told when a recording finishes or is deleted, so the
	// recordings library follows.
	changed atomic.Pointer[func()]
}

// SetDVRRecordingsChanged registers the callback the recordings library
// uses to follow finished and deleted recordings.
func (s *Service) SetDVRRecordingsChanged(fn func()) {
	if s == nil || s.recorder == nil {
		return
	}
	s.recorder.changed.Store(&fn)
}

// SetDVRWatched supplies the watch state of the recording's library item.
func (s *Service) SetDVRWatched(fn dvr.WatchedFunc) {
	if s == nil || s.recorder == nil {
		return
	}
	s.recorder.storageMu.Lock()
	s.recorder.watched = fn
	s.recorder.storageMu.Unlock()
}

func (d *dvrRuntime) recordingsChanged() {
	if fn := d.changed.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

func newDVRRuntime(s *Service) *dvrRuntime {
	if s.o.DVR == nil {
		return nil
	}
	st := dvr.NewStore(s.o.DB, s.o.Now)
	d := &dvrRuntime{s: s, store: st, holder: randomID(), wake: make(chan struct{}, 1), replan: make(chan struct{}, 1), active: map[string]*dvrRecorder{}, watchedCursor: map[string]dvr.Recording{}, reserved: map[string]int64{}}
	d.planner = &dvr.Planner{Store: st, Guide: dvrGuide{s}, Location: time.Local, Now: s.o.Now}
	d.tune = s.tuneWithSession
	return d
}

func (d *dvrRuntime) settings() DVRSettings {
	cfg := d.s.o.DVR()
	if cfg.PrePad <= 0 {
		cfg.PrePad = dvr.DefaultPrePad
	}
	if cfg.PostPad <= 0 {
		cfg.PostPad = dvr.DefaultPostPad
	}
	return cfg
}

// DVRDefaultPadding returns the effective padding used for new recordings.
func (s *Service) DVRDefaultPadding() (pre, post time.Duration) {
	if s == nil || s.recorder == nil {
		return dvr.DefaultPrePad, dvr.DefaultPostPad
	}
	cfg := s.recorder.settings()
	return cfg.PrePad, cfg.PostPad
}

func dvrSignal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Replan asks the recorder to expand rules again soon (a rule changed).
func (d *dvrRuntime) Replan() { dvrSignal(d.replan) }

// Wake asks the recorder to look for due jobs now (a job changed).
func (d *dvrRuntime) Wake() { dvrSignal(d.wake) }

// dvrLoop plans rules and starts due jobs while Live TV runs. Canceling the
// service context interrupts active recorders so jobs can resume on restart.
func (s *Service) dvrLoop() {
	defer s.wg.Done()
	d := s.recorder
	steps := s.maintenanceSteps()
	ctx := perftrace.WithOrigin(s.serviceContext(), "live tv recordings")
	var planned, cleaned time.Time
	timer := s.newTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-d.wake:
		case <-d.replan:
			planned = time.Time{}
		}
		now := s.o.Now()
		if planned.IsZero() || now.Sub(planned) >= dvrPlanEvery {
			planned = now
			steps("dvrPlan", func() {
				if _, err := d.planner.Run(ctx); err != nil && ctx.Err() == nil {
					s.logger().Warn("dvr plan incomplete", "error", err)
				}
			})
		}
		steps("dvrStartDue", func() { d.startDue(ctx) })
		steps("dvrLatest", func() {
			if err := d.processLatest(ctx); err != nil && ctx.Err() == nil {
				s.logger().Warn("dvr keep count check failed", "error", err)
			}
		})
		if now.Sub(cleaned) >= dvrStorageEvery {
			cleaned = now
			steps("dvrStorage", func() {
				d.recordingsChanged()
				if err := d.sweepStorage(ctx); err != nil && ctx.Err() == nil {
					s.logger().Warn("dvr storage check failed", "error", err)
				}
			})
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(dvrTick)
	}
}

// startDue starts every pending or interrupted job whose padded window has
// begun, and finishes jobs a stopped node left recording.
func (d *dvrRuntime) startDue(ctx context.Context) {
	now := d.s.o.Now()
	jobs, err := d.store.DueJobs(ctx, now.Add(dvrStartEarly), 256)
	if err != nil {
		d.s.logger().Warn("dvr jobs unavailable", "error", err)
		return
	}
	for _, j := range jobs {
		start, _ := j.Window()
		if !start.After(now.Add(dvrStartEarly)) {
			d.startJob(ctx, j.ID)
		}
	}
}

// leaseJob reloads the job after claiming it so every scheduling decision
// uses the window that belongs to the current attempt.
func (d *dvrRuntime) leaseJob(ctx context.Context, id string) (dvr.Job, time.Time, time.Time, dvr.Lease, error) {
	lease, err := d.store.ClaimLease(ctx, id, d.holder, dvrLeaseFor)
	if err != nil {
		return dvr.Job{}, time.Time{}, time.Time{}, dvr.Lease{}, err
	}
	job, err := d.store.Job(ctx, id)
	if err != nil {
		_ = d.store.ReleaseClaim(context.WithoutCancel(ctx), lease)
		return dvr.Job{}, time.Time{}, time.Time{}, dvr.Lease{}, err
	}
	start, end := job.Window()
	return job, start, end, lease, nil
}

func (d *dvrRuntime) startJob(ctx context.Context, id string) {
	// Register before claiming so a concurrent local cancellation sees
	// the recorder while the job is being reloaded.
	d.mu.Lock()
	if d.active[id] != nil {
		d.mu.Unlock()
		return
	}
	rec := &dvrRecorder{d: d}
	d.active[id] = rec
	d.mu.Unlock()

	job, start, end, lease, err := d.leaseJob(ctx, id)
	done := func() {
		if lease.Generation != "" {
			_ = d.store.ReleaseClaim(context.WithoutCancel(ctx), lease)
		}
		d.mu.Lock()
		delete(d.active, id)
		d.mu.Unlock()
	}
	if err != nil || (!job.Status.Pending() && job.Status != dvr.JobRecording) {
		done()
		return
	}

	rec.job, rec.lease, rec.end = job, lease, end
	d.mu.Lock()
	rec.userID = job.UserID
	d.mu.Unlock()
	now := d.s.o.Now()
	switch {
	case rec.stopRequested():
		rec.cancelBeforeStart(context.WithoutCancel(ctx))
	case !end.After(now):
		rec.finishOrphan(ctx)
	case start.After(now.Add(dvrStartEarly)):
		// The window moved. A later scheduling pass will pick it up.
	default:
		if job.Status.Pending() && job.RuleID != "" {
			rule, err := d.store.Rule(ctx, job.RuleID)
			if err != nil || !rule.Enabled || !rule.Eligible(job.Programme, d.planner.Location) {
				break
			}
			if !rule.RecordAgain {
				recorded, err := d.store.HasProgrammeRecording(ctx, job.UserID, job.Programme)
				if err != nil {
					d.s.logger().Warn("dvr recording history unavailable", "error", err)
					break
				}
				if recorded {
					rec.job.Status, rec.job.Reason = dvr.JobSkipped, dvr.ReasonAlreadyRecorded
					if err := rec.updateJob(ctx); err != nil {
						d.s.logger().Warn("dvr job update failed", "error", err)
					}
					break
				}
			}
		}
		d.s.wg.Add(1)
		go func() {
			defer d.s.wg.Done()
			defer done()
			rec.run(ctx)
		}()
		return
	}
	done()
}

// finishOrphan closes an expired job, keeping any media already written.
func (r *dvrRecorder) finishOrphan(ctx context.Context) {
	r.finishOrFail(ctx, "the server was stopped when this recording was due")
}

// stop ends a running job early. It reports whether the job was recording
// on this node.
func (d *dvrRuntime) stop(id string) bool {
	d.mu.Lock()
	rec := d.active[id]
	d.mu.Unlock()
	if rec == nil {
		return false
	}
	rec.requestStop()
	return true
}

// dvrUser finds the account a job records for. Recording uses that
// user's channel access, parental rules and stream limit.
func (s *Service) dvrUser(ctx context.Context, id int64) (*core.User, error) {
	if s.o.InputUser != nil {
		u, err := s.o.InputUser(ctx)
		if err == nil && u != nil && u.ID == id {
			return u, nil
		}
		if err != nil && s.o.Users == nil {
			return nil, fmt.Errorf("could not look up the recording account: %w", err)
		}
	}
	if s.o.Users == nil {
		return nil, core.ErrNotFound
	}
	users, err := s.o.Users.Users(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list recording accounts: %w", err)
	}
	for _, u := range users {
		if u.ID == id {
			copy := u
			return &copy, nil
		}
	}
	return nil, core.ErrNotFound
}

// dvrOwner is the account the owner console schedules for.
func (s *Service) dvrOwner(ctx context.Context) (*core.User, error) {
	if s.o.InputUser == nil {
		return nil, core.ErrNotAvailable
	}
	u, err := s.o.InputUser(ctx)
	if err != nil {
		return nil, err
	}
	if u == nil || u.ID == 0 {
		return nil, core.ErrNotFound
	}
	return u, nil
}

// dvrGuide reads a user's guide for the planner.
type dvrGuide struct{ s *Service }

func (g dvrGuide) PlanMoves(id string) bool { return g.s.PlanMoves(id) }

func (g dvrGuide) MovedProgrammeID(id string) string { return g.s.MovedProgrammeID(id) }

func (g dvrGuide) DVRGuide(ctx context.Context, userID int64, from, until time.Time) ([]dvr.Programme, error) {
	return g.DVRGuideForChannels(ctx, userID, from, until, nil)
}

func (g dvrGuide) DVRGuideForChannels(ctx context.Context, userID int64, from, until time.Time, ids []string) ([]dvr.Programme, error) {
	u, err := g.s.dvrUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := g.s.DVRRecordAccess(ctx, u); err != nil {
		if errors.Is(err, ErrDVRNotAllowed) {
			return nil, nil
		}
		return nil, err
	}
	var channels []Channel
	if ids == nil {
		channels, err = g.s.AllowedChannels(ctx, u)
	} else {
		channels, err = g.s.AllowedChannelsForIDs(ctx, u, ids)
	}
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(channels))
	for _, c := range channels {
		names[c.ID] = c.Name
	}
	ps, err := g.s.GuideForChannels(ctx, u, from, until, ids)
	if err != nil {
		return nil, err
	}
	out := make([]dvr.Programme, 0, len(ps))
	for _, p := range ps {
		name, ok := names[p.ChannelID]
		if !ok || p.Item.Slate != "" {
			continue
		}
		out = append(out, dvrProgramme(p, name))
	}
	return out, nil
}

func dvrProgramme(p Programme, channelName string) dvr.Programme {
	it := p.Item
	return dvr.Programme{
		ID: p.ID, ChannelID: p.ChannelID, ChannelName: channelName, Start: p.Start, End: p.End,
		Title: it.Title, ShowTitle: it.ShowTitle, EpisodeTitle: it.EpisodeTitle, Summary: it.Summary,
		GUID: it.GUID, ShowGUID: it.ShowGUID, MediaType: it.MediaType, Thumb: it.Thumb, Rating: it.Rating,
		Genres: append([]string(nil), it.Genres...), Season: it.Season, Episode: it.Episode, Premiere: it.Premiere, ReleasedMS: it.ReleasedMS, ReleaseDateKnown: it.ReleaseDateDigits != 0,
	}
}

// errDVROff is returned by the owner API when the app supplies no settings.
var errDVROff = errors.New("recording is not available")

type dvrTuneKey struct{}
