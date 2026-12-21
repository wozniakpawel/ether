package watchlist

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func init() {
	store.Register("watchlist", 12, `ALTER TABLE watchlist_availability_jobs ADD COLUMN claim_id TEXT NOT NULL DEFAULT '';`)
	store.Register("watchlist", 6, `CREATE TABLE watchlist_availability_jobs(user_id INTEGER PRIMARY KEY,state TEXT NOT NULL,done INTEGER NOT NULL DEFAULT 0,total INTEGER NOT NULL DEFAULT 0,touched INTEGER NOT NULL);`)
}

type availabilityJob struct {
	State     string    `json:"state"`
	Done      int       `json:"done"`
	Total     int       `json:"total"`
	Enabled   bool      `json:"enabled"`
	NextCheck time.Time `json:"nextCheck"`
	// TraktFull is set while the viewer's Trakt watchlist is at its limit:
	// their changes are kept in Ether and not sent to Trakt.
	TraktFull bool `json:"traktFull,omitempty"`
	// TraktWriteError is the last Trakt watchlist write that failed, kept
	// until a later write succeeds.
	TraktWriteError   string     `json:"traktWriteError,omitempty"`
	TraktWriteErrorAt *time.Time `json:"traktWriteErrorAt,omitempty"`
}

func (s *Service) availabilityStatus(ctx context.Context, uid int64) (availabilityJob, error) {
	j := availabilityJob{State: "idle"}
	cfg, err := s.settings(ctx)
	if err != nil {
		return j, err
	}
	j.Enabled = cfg.Enabled && s.o.Resolver != nil
	// The UI needs the persisted schedule even when ResumeSchedule is false.
	ms, err := s.lastPassMillis(ctx)
	if err != nil {
		return j, err
	}
	j.NextCheck = time.UnixMilli(ms).Add(s.o.SyncInterval)
	if j.NextCheck.Before(s.o.Now()) {
		j.NextCheck = s.o.Now()
	}
	err = s.db.QueryRowContext(ctx, `SELECT CASE WHEN state='running' AND touched<? THEN 'interrupted' ELSE state END,
		done,total FROM watchlist_availability_jobs WHERE user_id=?`, s.o.Now().Add(-5*time.Minute).Unix(), uid).Scan(&j.State, &j.Done, &j.Total)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return j, err
	}
	trakt, err := s.traktStatus(ctx, uid)
	j.TraktFull, j.TraktWriteError = trakt.Full, trakt.WriteError
	if !trakt.WriteErrorAt.IsZero() {
		j.TraktWriteErrorAt = &trakt.WriteErrorAt
	}
	return j, err
}

func (s *Service) availabilityRoutes(r chi.Router) {
	r.Get("/check", func(w http.ResponseWriter, r *http.Request) {
		j, err := s.availabilityStatus(r.Context(), viewer(r).ID)
		if err != nil {
			http.Error(w, "Availability check incomplete", 500)
			return
		}
		replyJSON(w, j)
	})
	r.Post("/check", func(w http.ResponseWriter, r *http.Request) {
		u := viewer(r)
		j, err := s.availabilityStatus(r.Context(), u.ID)
		if err != nil {
			http.Error(w, "Availability check incomplete", 500)
			return
		}
		if !j.Enabled {
			http.Error(w, "Watchlist monitoring is off", 409)
			return
		}
		now := s.o.Now()
		claim := uuid.NewString()
		res, err := s.db.ExecContext(r.Context(), `INSERT INTO watchlist_availability_jobs(user_id,state,touched,claim_id) VALUES(?,'running',?,?)
			ON CONFLICT(user_id) DO UPDATE SET state='running',done=0,total=0,touched=excluded.touched,claim_id=excluded.claim_id
			WHERE watchlist_availability_jobs.state!='running' OR watchlist_availability_jobs.touched<?`, u.ID, now.Unix(), claim, now.Add(-5*time.Minute).Unix())
		if err != nil {
			http.Error(w, "Availability check incomplete", 500)
			return
		}
		if availabilityClaimUpdated(res, nil) {
			go s.runAvailabilityJob(u.ID, claim)
		}
		j, _ = s.availabilityStatus(r.Context(), u.ID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		replyJSON(w, j)
	})
}

func (s *Service) runAvailabilityJob(uid int64, claim string) {
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	// Keep the lease alive even while a scheduled pass owns the resolver mutex.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				res, err := s.db.ExecContext(ctx, `UPDATE watchlist_availability_jobs SET touched=? WHERE user_id=? AND claim_id=? AND state='running'`, s.o.Now().Unix(), uid, claim)
				if err == nil && !availabilityClaimUpdated(res, nil) {
					cancel()
					return
				}
			}
		}
	}()
	state := "failed"
	defer func() {
		finish, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, _ = s.db.ExecContext(finish, `UPDATE watchlist_availability_jobs SET state=?,touched=? WHERE user_id=? AND claim_id=? AND state='running'`, state, s.o.Now().Unix(), uid, claim)
	}()
	u, err := s.user(ctx, uid)
	if err != nil {
		return
	}
	items, err := s.Items(ctx, u)
	if err != nil {
		return
	}
	orderChecks(items)
	res, err := s.db.ExecContext(ctx, `UPDATE watchlist_availability_jobs SET total=? WHERE user_id=? AND claim_id=? AND state='running'`, len(items), uid, claim)
	if !availabilityClaimUpdated(res, err) {
		return
	}
	incomplete := false
	for i, it := range items {
		if ctx.Err() != nil {
			return
		}
		cfg, e := s.settings(ctx)
		if e == nil && cfg.Enabled && s.o.Resolver != nil {
			cfg.CheckHours = 0 // explicit owner check bypasses the per-title freshness interval
			job, stop := context.WithTimeout(ctx, time.Minute)
			e = s.checkSet(job, cfg, uid, u, u, []Item{it})
			stop()
		} else if e == nil {
			e = errors.New("monitoring disabled")
		}
		if e != nil {
			incomplete = true
		}
		res, err := s.db.ExecContext(ctx, `UPDATE watchlist_availability_jobs SET done=?,touched=? WHERE user_id=? AND claim_id=? AND state='running'`, i+1, s.o.Now().Unix(), uid, claim)
		if !availabilityClaimUpdated(res, err) {
			return
		}
	}
	if !incomplete {
		state = "completed"
	}
}

func availabilityClaimUpdated(res sql.Result, err error) bool {
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}
