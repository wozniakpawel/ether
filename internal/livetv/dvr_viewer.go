package livetv

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// Recording from a viewer's own apps. Non-owner viewers see and change only
// the jobs and rules they made; the owner sees and manages all. Jobs run as
// the viewer who scheduled them, so their channel access, parental rules and
// stream limit apply to the recording too (see dvrUser).

var (
	// ErrDVRNotAllowed means the viewer may not schedule recordings: the
	// owner has not turned on "Can record" for them, or Live TV is off
	// for them.
	ErrDVRNotAllowed = errors.New("this viewer may not record Live TV")
	// ErrDVROff means the server has no recorder.
	ErrDVROff = errDVROff
	// ErrDVRRecordingElsewhere means the recording runs on another server
	// in the cluster and cannot be stopped from this one.
	ErrDVRRecordingElsewhere = errors.New("this recording is running on another server")
	// ErrDVRInvalid marks a caller validation error (HTTP 400).
	ErrDVRInvalid = dvr.ErrInvalid
)

type dvrInvalidError string

func (e dvrInvalidError) Error() string        { return string(e) }
func (e dvrInvalidError) Is(target error) bool { return target == ErrDVRInvalid }

// dvrViewerWindow bounds a viewer's recordings read: the guide never asks
// for more than a week.
const dvrViewerWindow = 7 * 24 * time.Hour

// DVRRecordAccess reports whether u may record from their apps, and why not.
// The owner always may; another viewer needs the owner's per-viewer switch.
// Delegated (short-lived) credentials never may.
func (s *Service) DVRRecordAccess(ctx context.Context, u *core.User) error {
	if s == nil || s.recorder == nil {
		return ErrDVROff
	}
	if u == nil || u.ID <= 0 || u.Delegated {
		return ErrDVRNotAllowed
	}
	if u.IsOwner {
		return nil
	}
	p, err := s.Policy(ctx, u.ID)
	if err != nil {
		return err
	}
	if p.Disabled || !p.Record {
		return ErrDVRNotAllowed
	}
	return nil
}

// DVRViewerJobs lists jobs that overlap [from, until), leaving out airings
// that were cancelled or skipped. Viewers see only their own; the owner sees all.
func (s *Service) DVRViewerJobs(ctx context.Context, u *core.User, from, until time.Time) ([]dvr.Job, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return nil, err
	}
	if !until.After(from) || until.Sub(from) > dvrViewerWindow {
		return nil, dvrInvalidError("the window must be positive and at most 7 days")
	}
	userID := u.ID
	if u.IsOwner {
		userID = 0
	}
	jobs, err := s.recorder.store.Jobs(ctx, dvr.JobQuery{
		UserID: userID, From: from, Until: until, Limit: 2000,
		Statuses: []dvr.JobStatus{dvr.JobScheduled, dvr.JobConflict, dvr.JobRecording, dvr.JobCompleted, dvr.JobPartial, dvr.JobFailed},
	})
	return jobs, err
}

// DVRViewerRules lists recording rules. Viewers see only their own; the owner sees all.
func (s *Service) DVRViewerRules(ctx context.Context, u *core.User) ([]dvr.Rule, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return nil, err
	}
	userID := u.ID
	if u.IsOwner {
		userID = 0
	}
	return s.recorder.store.Rules(ctx, userID)
}

// DVRRecordProgramme schedules one guide airing for u.
func (s *Service) DVRRecordProgramme(ctx context.Context, u *core.User, programmeID string) (dvr.Job, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return dvr.Job{}, err
	}
	j, err := s.dvrScheduleOnce(ctx, u, dvrJobRequest{ProgrammeID: programmeID})
	if err == nil {
		s.recorder.Wake()
	}
	return j, err
}

// DVRRecordSeries makes a rule that records every airing of the show
// programmeID belongs to, on any channel u can watch, with the server's
// default padding and retention. A matching rule u already has is returned
// instead of a second one.
func (s *Service) DVRRecordSeries(ctx context.Context, u *core.User, programmeID string) (dvr.Rule, error) {
	rule, _, err := s.DVRCreateSeries(ctx, u, programmeID, frontend.LiveRecordingOptions{})
	return rule, err
}

func (s *Service) DVRCreateOnce(ctx context.Context, u *core.User, programmeID string, options frontend.LiveRecordingOptions) (dvr.Job, bool, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return dvr.Job{}, false, err
	}
	p, err := s.dvrFindProgramme(ctx, u, programmeID)
	if err != nil {
		return dvr.Job{}, false, err
	}
	d := s.recorder
	set := d.settings()
	pre, post := recordingPadding(set.PrePad, set.PostPad, options)
	j, created, err := d.store.ScheduleOnceResult(ctx, u.ID, p, pre, post, 100)
	if created && err == nil {
		d.Wake()
	}
	return j, created, err
}

func (s *Service) DVRCreateSeries(ctx context.Context, u *core.User, programmeID string, options frontend.LiveRecordingOptions) (dvr.Rule, bool, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return dvr.Rule{}, false, err
	}
	p, err := s.dvrFindProgramme(ctx, u, programmeID)
	if err != nil {
		return dvr.Rule{}, false, err
	}
	return s.dvrCreateSeries(ctx, u, p, options)
}

func (s *Service) dvrCreateSeries(ctx context.Context, u *core.User, p dvr.Programme, options frontend.LiveRecordingOptions) (dvr.Rule, bool, error) {
	if p.IsMovie() {
		return dvr.Rule{}, false, dvrInvalidError("a film has no series to record")
	}
	d := s.recorder
	set := d.settings()
	rule := dvr.Rule{
		UserID: u.ID, Kind: dvr.RuleSeries, Title: p.Show(), ShowGUID: p.ShowGUID,
		SlotMinute: -1, Enabled: true, PrePad: set.PrePad, PostPad: set.PostPad,
		ProgrammeID: p.ID, Image: p.Thumb,
	}
	if err := s.applyRecordingOptions(ctx, u, &rule, options); err != nil {
		return dvr.Rule{}, false, err
	}
	saved, created, err := d.store.FindOrCreateRule(ctx, rule, func(r dvr.Rule) bool {
		if r.Kind != rule.Kind || !r.Enabled || r.ChannelID != rule.ChannelID || r.Weekdays != 0 || r.SlotMinute != rule.SlotMinute || r.NewOnly != rule.NewOnly {
			return false
		}
		if p.ShowGUID != "" && r.ShowGUID != "" {
			return p.ShowGUID == r.ShowGUID
		}
		return dvr.NormTitle(r.Title) == dvr.NormTitle(rule.Title)
	})
	if created && err == nil {
		d.Replan()
	}
	return saved, created, err
}

// DVRCreateSeriesForAiring creates or reuses a series rule and reports the
// planner's persisted job for the exact selected airing, if it chose one.
func (s *Service) DVRCreateSeriesForAiring(ctx context.Context, u *core.User, programmeID string) (dvr.Rule, dvr.Job, string, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return dvr.Rule{}, dvr.Job{}, "", err
	}
	p, err := s.dvrFindProgramme(ctx, u, programmeID)
	if err != nil {
		return dvr.Rule{}, dvr.Job{}, "", err
	}
	if !p.End.After(s.o.Now()) {
		return dvr.Rule{}, dvr.Job{}, "", frontend.ErrLiveProgrammeEnded
	}
	rule, _, err := s.dvrCreateSeries(ctx, u, p, frontend.LiveRecordingOptions{})
	if err != nil {
		return dvr.Rule{}, dvr.Job{}, "", err
	}

	d := s.recorder
	if err := d.planner.RunViewer(ctx, u.ID); err != nil {
		return dvr.Rule{}, dvr.Job{}, "", err
	}
	d.Wake()
	jobs, err := d.store.Jobs(ctx, dvr.JobQuery{UserID: u.ID, RuleID: rule.ID, ChannelID: p.ChannelID, From: p.Start, Until: p.End})
	if err != nil {
		return dvr.Rule{}, dvr.Job{}, "", err
	}
	for _, job := range jobs {
		if job.Programme.ID == p.ID {
			switch {
			case job.Status != dvr.JobSkipped && job.Status != dvr.JobCancelled:
				return rule, job, "", nil
			case job.Reason == dvr.ReasonAlreadyRecorded:
				return rule, dvr.Job{}, "already_recorded", nil
			case job.Reason == dvr.ReasonCancelled || job.Status == dvr.JobCancelled:
				return rule, dvr.Job{}, "cancelled", nil
			}
		}
	}
	if !rule.RecordAgain {
		recorded, err := d.store.HasProgrammeRecording(ctx, u.ID, p)
		if err != nil {
			return dvr.Rule{}, dvr.Job{}, "", err
		}
		if recorded {
			return rule, dvr.Job{}, "already_recorded", nil
		}
	}
	return rule, dvr.Job{}, "not_selected", nil
}

func recordingPadding(pre, post time.Duration, opt frontend.LiveRecordingOptions) (time.Duration, time.Duration) {
	if opt.PrePad != nil {
		pre = *opt.PrePad
	}
	if opt.PostPad != nil {
		post = *opt.PostPad
	}
	return pre, post
}

func (s *Service) applyRecordingOptions(ctx context.Context, u *core.User, r *dvr.Rule, opt frontend.LiveRecordingOptions) error {
	r.PrePad, r.PostPad = recordingPadding(r.PrePad, r.PostPad, opt)
	if opt.ChannelID != nil {
		if *opt.ChannelID != "" {
			if _, err := s.AllowedChannel(ctx, u, *opt.ChannelID); err != nil {
				return err
			}
		}
		r.ChannelID = *opt.ChannelID
	}
	if opt.NewOnly != nil {
		r.NewOnly = *opt.NewOnly
	}
	if opt.SlotMinute != nil {
		r.SlotMinute = *opt.SlotMinute
	}
	switch {
	case opt.KeepMode == frontend.LiveRecordingUntilWatched:
		r.Keep = dvr.Keep{Mode: dvr.KeepUntilWatched}
	case opt.KeepMode == frontend.LiveRecordingUntilSpace:
		r.Keep = dvr.Keep{Mode: dvr.KeepUntilSpace}
	case opt.KeepLatest != nil:
		r.Keep = dvr.Keep{Mode: dvr.KeepAll}
		if *opt.KeepLatest > 0 {
			r.Keep = dvr.Keep{Mode: dvr.KeepLatest, N: *opt.KeepLatest}
		} else if *opt.KeepLatest < 0 {
			r.Keep = dvr.Keep{Mode: dvr.KeepDays, N: -*opt.KeepLatest}
		}
	}
	return nil
}

func (s *Service) DVRUpdateSubscription(ctx context.Context, u *core.User, id string, series bool, options frontend.LiveRecordingOptions) error {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return err
	}
	d := s.recorder
	if series {
		r, err := d.store.Rule(ctx, id)
		if err != nil {
			return err
		}
		if !u.IsOwner && r.UserID != u.ID {
			return core.ErrNotFound
		}
		target := u
		if u.IsOwner && r.UserID != u.ID {
			if found, err := s.dvrUser(ctx, r.UserID); err == nil && found != nil {
				target = found
			}
		}
		if err := s.applyRecordingOptions(ctx, target, &r, options); err != nil {
			return err
		}
		if err := d.store.SaveRule(ctx, &r); err != nil {
			return err
		}
	} else {
		j, err := d.store.Job(ctx, id)
		if err != nil {
			return err
		}
		if (!u.IsOwner && j.UserID != u.ID) || j.RuleID != "" {
			return core.ErrNotFound
		}
		j.PrePad, j.PostPad = recordingPadding(j.PrePad, j.PostPad, options)
		if err := d.store.SetOneOffPadding(ctx, j); err != nil {
			return err
		}
	}
	d.Replan()
	return nil
}

func (s *Service) DVRReplan(ctx context.Context, u *core.User) error {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return err
	}
	s.recorder.Replan()
	return nil
}

// DVRCancelJob cancels an airing, or stops it and keeps what was recorded when
// it is running. Non-owner viewers can only cancel their own; the owner can
// cancel any.
func (s *Service) DVRCancelJob(ctx context.Context, u *core.User, id string) (dvr.Job, error) {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return dvr.Job{}, err
	}
	d := s.recorder
	j, err := d.store.Job(ctx, id)
	if err != nil {
		return dvr.Job{}, dvrRemovedAccess(ctx, d.store, u, "job", id, err)
	}
	if !u.IsOwner && j.UserID != u.ID {
		return dvr.Job{}, core.ErrNotFound
	}
	j, err = d.store.CancelJob(ctx, id)
	if errors.Is(err, dvr.ErrRunning) {
		if d.stop(id) {
			return j, nil
		}
		return j, ErrDVRRecordingElsewhere
	}
	return j, dvrRemovedAccess(ctx, d.store, u, "job", id, err)
}

// DVRDeleteRule removes a rule and its airings that have not started. Finished
// recordings stay. Non-owner viewers can only delete their own; the owner can
// delete any.
func (s *Service) DVRDeleteRule(ctx context.Context, u *core.User, id string) error {
	if err := s.DVRRecordAccess(ctx, u); err != nil {
		return err
	}
	d := s.recorder
	r, err := d.store.Rule(ctx, id)
	if err != nil {
		return dvrRemovedAccess(ctx, d.store, u, "rule", id, err)
	}
	if !u.IsOwner && r.UserID != u.ID {
		return core.ErrNotFound
	}
	if err := d.store.DeleteRule(ctx, id); err != nil {
		return dvrRemovedAccess(ctx, d.store, u, "rule", id, err)
	}
	d.Replan()
	return nil
}

func dvrRemovedAccess(ctx context.Context, store *dvr.Store, u *core.User, kind, id string, err error) error {
	if !errors.Is(err, core.ErrNotFound) {
		return err
	}
	ownerID, err := store.RemovedOwner(ctx, kind, id)
	if err != nil {
		return err
	}
	if !u.IsOwner && u.ID != ownerID {
		return core.ErrNotFound
	}
	return nil
}
