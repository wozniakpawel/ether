package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/go-chi/chi/v5"
)

// dvrJobRequest schedules one airing: a guide programme by ID, or "record
// this channel now" for Minutes.
type dvrJobRequest struct {
	ProgrammeID    string `json:"programmeId"`
	ChannelID      string `json:"channelId"`
	Minutes        int    `json:"minutes"`
	PrePadSeconds  *int   `json:"prePadSeconds"`
	PostPadSeconds *int   `json:"postPadSeconds"`
}

type dvrStatus struct {
	Available      bool   `json:"available"`
	Dir            string `json:"dir,omitempty"`
	Active         int    `json:"active"`
	PrePadSeconds  int    `json:"prePadSeconds"`
	PostPadSeconds int    `json:"postPadSeconds"`
}

func decodeOwnerJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	return nil
}

// dvrRoutes is the owner API for recordings: /dvr/jobs (Timers), /dvr/rules
// (SeriesTimers) and /dvr/recordings.
func (s *Service) dvrRoutes(r chi.Router) {
	d := s.recorder
	on := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if d == nil {
				ownerResult(w, nil, errDVROff)
				return
			}
			h(w, r)
		}
	}
	r.Get("/dvr", func(w http.ResponseWriter, r *http.Request) {
		if d == nil {
			ownerResult(w, dvrStatus{}, nil)
			return
		}
		d.mu.Lock()
		active := len(d.active)
		d.mu.Unlock()
		settings := d.settings()
		ownerResult(w, dvrStatus{Available: true, Dir: settings.Dir, Active: active,
			PrePadSeconds: int(settings.PrePad.Seconds()), PostPadSeconds: int(settings.PostPad.Seconds())}, nil)
	})
	r.Get("/dvr/jobs", on(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 200
		}
		q := dvr.JobQuery{Limit: limit, RuleID: r.URL.Query().Get("ruleId"), ChannelID: r.URL.Query().Get("channelId")}
		for _, st := range strings.Split(r.URL.Query().Get("status"), ",") {
			if st = strings.TrimSpace(st); st != "" {
				q.Statuses = append(q.Statuses, dvr.JobStatus(st))
			}
		}
		if r.URL.Query().Get("upcoming") == "1" {
			q.From = s.o.Now()
		}
		if after := r.URL.Query().Get("after"); after != "" {
			job, err := d.store.Job(r.Context(), after)
			if err != nil {
				ownerResult(w, nil, err)
				return
			}
			q.After = &job
		}
		jobs, err := d.store.Jobs(r.Context(), q)
		ownerResult(w, jobs, err)
	}))
	r.Get("/dvr/jobs/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		j, err := d.store.Job(r.Context(), chi.URLParam(r, "id"))
		ownerResult(w, j, err)
	}))
	r.Post("/dvr/jobs", on(func(w http.ResponseWriter, r *http.Request) {
		var req dvrJobRequest
		if err := decodeOwnerJSON(r, &req); err != nil {
			ownerResult(w, nil, err)
			return
		}
		owner, err := s.dvrOwner(r.Context())
		if err != nil {
			ownerResult(w, nil, err)
			return
		}
		j, err := s.dvrScheduleOnce(r.Context(), owner, req)
		if err == nil {
			d.Wake()
		}
		ownerResult(w, j, err)
	}))
	r.Delete("/dvr/jobs/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		j, err := d.cancel(r, chi.URLParam(r, "id"))
		ownerResult(w, j, err)
	}))
	r.Get("/dvr/rules", on(func(w http.ResponseWriter, r *http.Request) {
		rules, err := d.store.Rules(r.Context(), 0)
		ownerResult(w, rules, err)
	}))
	r.Post("/dvr/rules", on(func(w http.ResponseWriter, r *http.Request) {
		rule := dvr.Rule{SlotMinute: -1, Enabled: true, PrePad: d.settings().PrePad, PostPad: d.settings().PostPad}
		if err := decodeOwnerJSON(r, &rule); err != nil {
			ownerResult(w, nil, err)
			return
		}
		owner, err := s.dvrOwner(r.Context())
		if err != nil {
			ownerResult(w, nil, err)
			return
		}
		rule.ID, rule.UserID = "", owner.ID
		err = d.store.SaveRule(r.Context(), &rule)
		if err == nil {
			d.Replan()
		}
		ownerResult(w, rule, err)
	}))
	r.Put("/dvr/rules/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		old, err := d.store.Rule(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			ownerResult(w, nil, err)
			return
		}
		rule := dvr.Rule{SlotMinute: -1}
		if err := decodeOwnerJSON(r, &rule); err != nil {
			ownerResult(w, nil, err)
			return
		}
		rule.ID, rule.UserID = old.ID, old.UserID
		err = d.store.SaveRule(r.Context(), &rule)
		if err == nil {
			d.Replan()
			// A lower keep count or day limit applies at once, to this rule.
			if err := d.applyRuleRetention(r.Context(), rule); err != nil {
				s.logger().Warn("dvr retention failed", "rule", rule.ID, "error", err)
			}
		}
		ownerResult(w, rule, err)
	}))
	r.Delete("/dvr/rules/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		err := d.store.DeleteRule(r.Context(), chi.URLParam(r, "id"))
		if err == nil {
			d.Replan()
		}
		ownerResult(w, map[string]bool{"ok": err == nil}, err)
	}))
	// Recordings come a page at a time: ?limit= (at most 200) and
	// ?cursor= from the previous page's next.
	r.Get("/dvr/recordings", on(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		page, err := d.store.RecordingsPage(r.Context(), 0, limit, r.URL.Query().Get("cursor"))
		ownerResult(w, page, err)
	}))
	r.Delete("/dvr/recordings/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		// The store transaction coordinates with protection and other
		// deletions, including those on other nodes.
		rec, err := d.store.Recording(r.Context(), chi.URLParam(r, "id"))
		if err == nil && rec.Status == dvr.JobRecording {
			err = fmt.Errorf("stop the recording before deleting it")
		}
		if err == nil {
			err = d.removeRecording(r.Context(), d.settings().Dir, rec, "deleted by the owner", true, nil)
			if errors.Is(err, os.ErrPermission) {
				err = fmt.Errorf("the file is outside the recordings folder")
			}
		}
		ownerResult(w, map[string]bool{"ok": err == nil}, err)
	}))
	r.Patch("/dvr/recordings/{id}", on(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Protect *bool `json:"protect"`
		}
		if err := decodeOwnerJSON(r, &req); err != nil {
			ownerResult(w, nil, err)
			return
		}
		rec, err := d.store.Recording(r.Context(), chi.URLParam(r, "id"))
		if err == nil && req.Protect != nil {
			rec, err = d.store.ProtectRecording(r.Context(), rec.ID, *req.Protect)
		}
		ownerResult(w, rec, err)
	}))
	r.Get("/dvr/storage", on(func(w http.ResponseWriter, r *http.Request) {
		totals, err := d.store.Totals(r.Context(), 0)
		if err != nil {
			ownerResult(w, nil, err)
			return
		}
		sp := d.diskSpace(d.settings(), totals.Bytes)
		sp.Recordings = totals.Count
		ownerResult(w, sp, nil)
	}))
	r.Post("/dvr/plan", on(func(w http.ResponseWriter, r *http.Request) {
		d.Replan()
		ownerResult(w, map[string]bool{"ok": true}, nil)
	}))
}

const dvrMaxInstantMinutes = 12 * 60

func (s *Service) dvrScheduleOnce(ctx context.Context, owner *core.User, req dvrJobRequest) (dvr.Job, error) {
	set := s.recorder.settings()
	pre, post := set.PrePad, set.PostPad
	if req.PrePadSeconds != nil && (*req.PrePadSeconds < 0 || *req.PrePadSeconds > 10800) ||
		req.PostPadSeconds != nil && (*req.PostPadSeconds < 0 || *req.PostPadSeconds > 10800) {
		return dvr.Job{}, fmt.Errorf("recording padding must be between 0 and 10800 seconds")
	}
	if req.PrePadSeconds != nil {
		pre = time.Duration(*req.PrePadSeconds) * time.Second
	}
	if req.PostPadSeconds != nil {
		post = time.Duration(*req.PostPadSeconds) * time.Second
	}
	now := s.o.Now()
	var p dvr.Programme
	switch {
	case req.ProgrammeID != "":
		found, err := s.dvrFindProgramme(ctx, owner, req.ProgrammeID)
		if err != nil {
			return dvr.Job{}, err
		}
		p = found
	case req.ChannelID != "" && req.Minutes > 0:
		if req.Minutes > dvrMaxInstantMinutes {
			return dvr.Job{}, fmt.Errorf("record at most %d minutes at once", dvrMaxInstantMinutes)
		}
		c, err := s.AllowedChannel(ctx, owner, req.ChannelID)
		if err != nil {
			return dvr.Job{}, err
		}
		p = dvr.Programme{ID: "now-" + randomID()[:12], ChannelID: c.ID, ChannelName: c.Name, Start: now, End: now.Add(time.Duration(req.Minutes) * time.Minute), Title: c.Name}
		if ps, err := s.GuideForChannels(ctx, owner, now, now.Add(time.Minute), []string{c.ID}); err == nil {
			for _, g := range ps {
				if g.ChannelID == c.ID && !g.Start.After(now) && g.End.After(now) && g.Item.Title != "" {
					cur := dvrProgramme(g, c.Name)
					cur.ID, cur.Start, cur.End = p.ID, p.Start, p.End
					p = cur
					break
				}
			}
		}
		if req.PrePadSeconds == nil {
			pre = 0
		}
		if req.PostPadSeconds == nil {
			post = 0
		}
	default:
		return dvr.Job{}, fmt.Errorf("give a programmeId, or a channelId and minutes")
	}
	return s.recorder.store.ScheduleOnce(ctx, owner.ID, p, pre, post, 100)
}

// dvrFindProgramme looks a guide programme up by ID in the planner's window.
func (s *Service) dvrFindProgramme(ctx context.Context, u *core.User, id string) (dvr.Programme, error) {
	id = s.MovedProgrammeID(id)
	cut := strings.LastIndexByte(id, '-')
	if cut <= 0 {
		return dvr.Programme{}, core.ErrNotFound
	}
	ms, err := strconv.ParseInt(id[cut+1:], 10, 64)
	if err != nil {
		return dvr.Programme{}, core.ErrNotFound
	}
	start, now := time.UnixMilli(ms), s.o.Now()
	if start.Before(now.Add(-12*time.Hour)) || !start.Before(now.Add(dvr.Horizon)) {
		return dvr.Programme{}, core.ErrNotFound
	}
	channel, err := s.AllowedChannel(ctx, u, id[:cut])
	if err != nil {
		return dvr.Programme{}, err
	}
	ps, err := s.GuideForChannels(ctx, u, start, start.Add(time.Second), []string{channel.ID})
	if err != nil {
		return dvr.Programme{}, err
	}
	for _, p := range ps {
		if p.ID == id && p.Item.Slate == "" {
			return dvrProgramme(p, channel.Name), nil
		}
	}
	return dvr.Programme{}, core.ErrNotFound
}

// cancel stops a job. A job recording on this node stops and keeps what it
// recorded; one recording elsewhere cannot be stopped from here.
func (d *dvrRuntime) cancel(r *http.Request, id string) (dvr.Job, error) {
	j, err := d.store.CancelJob(r.Context(), id)
	if errors.Is(err, dvr.ErrRunning) {
		if d.stop(id) {
			return j, nil
		}
		return j, fmt.Errorf("this recording is running on another server")
	}
	return j, err
}
