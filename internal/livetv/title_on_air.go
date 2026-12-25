package livetv

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// So many titles of a channel may give way to the next one in an hour, whoever
	// watches. When no more can be opened, something else is wrong, and the plan
	// must not run through.
	mostSkipped  = 3
	skippedCount = time.Hour
	// Titles of several channels that can't be opened within this time mean that
	// a line or a provider is down.
	linesDown = 2 * time.Minute
)

// titlesOnAir knows, for all pictures of the channels on this node, which files
// they show and which titles could not be shown.
type titlesOnAir struct {
	mu      sync.Mutex
	files   map[string]map[*fileOnAir]bool
	skipped map[string][]skippedTitle // by plan
	shown   map[string]time.Time      // when a plan last had a picture, by plan
	failed  map[string]skippedTitle   // by plan
}

type skippedTitle struct {
	title string
	key   core.RatingKey
	at    time.Time
}

// fileOnAir is a title's file in one picture of a channel.
type fileOnAir struct {
	planner *scheduleBroadcastPlanner
	ends    time.Time // zero when nobody knows
}

// planKey names the channel's plan, of which a personal channel has one for each viewer.
func (p *scheduleBroadcastPlanner) planKey() string {
	if p.channel.Personal != nil {
		return fmt.Sprintf("%s/%d", p.channel.ID, p.user.ID)
	}
	return p.channel.ID
}

func (p *scheduleBroadcastPlanner) airingKey(airing Programme) string {
	return fmt.Sprintf("%s/%d/%d", p.planKey(), airing.Item.Key, airing.Start.UnixMilli())
}

// fileOpened notes a file for as long as it is open.
func (p *scheduleBroadcastPlanner) fileOpened(airing Programme, ends time.Time) (closed func()) {
	t, key, file := &p.s.onAirTitles, p.airingKey(airing), &fileOnAir{p, ends}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = map[string]map[*fileOnAir]bool{}
	}
	if t.files[key] == nil {
		t.files[key] = map[*fileOnAir]bool{}
	}
	t.files[key][file] = true
	if t.shown == nil {
		t.shown = map[string]time.Time{}
	}
	t.shown[p.planKey()] = p.s.o.Now()
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if delete(t.files[key], file); len(t.files[key]) == 0 {
			delete(t.files, key)
		}
	}
}

// shownLonger reports another picture of the channel that shows the title beyond
// this moment. Its copy is longer, and the plan waits for it.
func (p *scheduleBroadcastPlanner) shownLonger(airing Programme, end time.Time) bool {
	t := &p.s.onAirTitles
	t.mu.Lock()
	defer t.mu.Unlock()
	for file := range t.files[p.airingKey(airing)] {
		if file.planner != p && (file.ends.IsZero() || file.ends.After(end.Add(lengthTolerance))) {
			return true
		}
	}
	return false
}

// titleFailed notes that nothing of a title could be opened.
func (p *scheduleBroadcastPlanner) titleFailed(airing Programme) {
	t, now, title := &p.s.onAirTitles, p.s.o.Now(), p.airingKey(airing)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failed == nil {
		t.failed = map[string]skippedTitle{}
	}
	for plan, one := range t.failed {
		if now.Sub(one.at) >= linesDown && one.title != title {
			delete(t.failed, plan)
		}
	}
	// Once for each title: two that wait for each other would never give way.
	if t.failed[p.planKey()].title != title {
		t.failed[p.planKey()] = skippedTitle{title, airing.Item.Key, now}
	}
}

// maySkip reports whether a title that can't be shown may give way to the next
// one. With take it does, once for all pictures of the channel.
func (p *scheduleBroadcastPlanner) maySkip(airing Programme, take bool) bool {
	t, now, plan := &p.s.onAirTitles, p.s.o.Now(), p.planKey()
	t.mu.Lock()
	defer t.mu.Unlock()
	for other, one := range t.failed {
		if other != plan && now.Sub(one.at) < linesDown {
			return false
		}
	}
	var recent []skippedTitle
	for _, skipped := range t.skipped[plan] {
		if skipped.title == p.airingKey(airing) {
			return true
		}
		if skipped.key == airing.Item.Key && t.shown[plan].After(skipped.at) {
			continue // it has come round again, and others were on
		}
		if now.Sub(skipped.at) < skippedCount {
			recent = append(recent, skipped)
		}
	}
	if len(recent) >= mostSkipped {
		return false
	}
	if take {
		if t.skipped == nil {
			t.skipped = map[string][]skippedTitle{}
		}
		t.skipped[plan] = append(recent, skippedTitle{p.airingKey(airing), airing.Item.Key, now})
	}
	return true
}

// On a cluster each node keeps for the others how long the files run that it
// opened for a programme, in the rows of the title's key with a minus.

func (s *Service) clustered() bool { return s.o.Clustered != nil && s.o.Clustered() }

func (s *Service) noteOpened(ctx context.Context, channel string, airing Programme, length time.Duration) error {
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms) VALUES(?,?,?,?)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=excluded.length_ms WHERE excluded.length_ms>livetv_title_lengths.length_ms`,
		channel, -int64(airing.Item.Key), airing.Start.UnixMilli(), length.Milliseconds())
	return err
}

func (s *Service) openedLength(ctx context.Context, channel string, key core.RatingKey, start time.Time) (length time.Duration, err error) {
	var ms int64
	err = s.o.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(length_ms),0) FROM livetv_title_lengths WHERE channel_id=? AND title_key=? AND from_ms=?`, channel, -int64(key), start.UnixMilli()).Scan(&ms)
	return time.Duration(ms) * time.Millisecond, err
}
