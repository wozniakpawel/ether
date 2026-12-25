package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

const (
	// pluginShelfReadHangGuard stops a shared read that never ends, such as
	// one stuck on a database call. Requests use their own deadlines. A read
	// that reaches the hang guard is a fault and is logged as one.
	pluginShelfReadHangGuard         = 2 * time.Minute
	pluginShelfLastGoodTTL           = time.Minute
	pluginShelfLastGoodMaxEntries    = 16
	pluginShelfLastGoodMaxEntryBytes = 512 << 10
	// A detached read stays available to the refresh of the screen which
	// left it out, even when other libraries finish first.
	pluginShelfLandingTTL = 15 * time.Second
	// Leave time for Plex to paint and write the ready rows.
	pluginShelfHomeWriteMargin = 100 * time.Millisecond
	pluginShelfHomeWait        = 3*time.Second - pluginShelfHomeWriteMargin
	// Saved rows are a bounded lookup inside the ordinary page allowance.
	pluginShelfRetainedLookupBudget = 100 * time.Millisecond
)

type pluginHomeDeadlineKey struct{}

type pluginShelfSnapshot struct {
	rows    []frontend.Row
	expires time.Time
	until   time.Time
	checks  responseexpiry.Checks
}

type pluginShelfSnapshots struct {
	mu      sync.Mutex
	entries map[string]pluginShelfSnapshot
}

func (c *pluginShelfSnapshots) store(key string, snapshot pluginShelfSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if snapshot.expires.IsZero() {
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]pluginShelfSnapshot)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= pluginShelfLastGoodMaxEntries {
		var oldest string
		for k, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = snapshot
}

type pluginShelfRead struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	epoch   uint64
	// A newer read replaced this one after Home work settled. Existing
	// waiters can finish, but the old read can no longer settle Home work.
	superseded bool
	// detached records that a Home screen did not wait and holds the read
	// until it finishes (finishPluginShelfReadDetached). settleHome asks
	// that read to settle Home work when it lands.
	detached, settleHome bool
	// finished reports a read that ran to its end, not one canceled.
	finished bool
	result   frontend.PluginShelfRows
	err      error
	until    time.Time
	checks   responseexpiry.Checks
	partial  bool
	retained []frontend.Row
}

type pluginShelfRowsWait func() (frontend.PluginShelfRows, bool, error)

// Share only source rows. Each response still applies its own page size,
// visibility and metadata rendering.
func (s *Server) readPluginShelfRows(ctx context.Context, pr *Request, sec Section, reader frontend.PluginLibraryRowsReader, candidates []string) (frontend.PluginShelfRows, bool, error) {
	wait, release := s.beginPluginShelfRows(ctx, pr, sec, reader, candidates)
	if release != nil {
		defer release()
	}
	return wait()
}

// Begin the ordinary read before the page needs the result. Waiting and any
// retained lookup use the shared grace period only when the page collects it.
func (s *Server) beginPluginShelfRows(ctx context.Context, pr *Request, sec Section, reader frontend.PluginLibraryRowsReader, candidates []string) (pluginShelfRowsWait, func()) {
	result := func(rows frontend.PluginShelfRows, stale bool, err error) (pluginShelfRowsWait, func()) {
		return func() (frontend.PluginShelfRows, bool, error) { return rows, stale, err }, nil
	}
	rev, known, err := s.homeRevision(ctx, pr.User)
	if err != nil {
		return result(frontend.PluginShelfRows{}, false, err)
	}
	dev := plexDevice(pr)
	dev.ID = ""
	dev.Language = rowtext.ContinueShelfLocale(dev.Language)
	deviceClass := frontend.NewHubContext(s.now(), dev.Product, dev.Platform, dev.DeviceName).Device
	hard, soft := s.homeStamps(ctx, pr, rev, "")
	// The library layout can curate Recently Added using the viewer's
	// recommendation model. Its revision can move independently of watch state.
	key := fmt.Sprintf("%d/%q/%q/%q/%d/%d/%q", sec.ID, deviceClass, dev.Language, hard.authorization, hard.kindSync, hard.recommendations, soft)
	var snapshot pluginShelfSnapshot
	if known {
		s.pluginShelfLastGood.mu.Lock()
		snapshot = s.pluginShelfLastGood.entries[key]
		s.pluginShelfLastGood.mu.Unlock()
	}
	valid := func() bool {
		now := s.now()
		return now.Before(snapshot.expires) && responseexpiry.Valid(snapshot.until, now) && snapshot.checks.Valid(ctx)
	}
	useSnapshot := func() frontend.PluginShelfRows {
		responseexpiry.Note(ctx, snapshot.until)
		responseexpiry.From(ctx).Depend(snapshot.checks)
		return frontend.PluginShelfRows{Rows: snapshot.rows}
	}
	// Screen variants differ in paging and metadata. They can share the same
	// complete plugin rows under the screen's viewer and publication stamp.
	// A library visit must still reach the owner-open hook while the home
	// screen is assembling the same section's rows.
	ownerOpen := frontend.IsPluginLibraryOpen(ctx) && pr.User != nil && pr.User.IsOwner
	if len(candidates) == 0 && s.getHost().PageFreshness != nil && !ownerOpen && valid() {
		return func() (frontend.PluginShelfRows, bool, error) {
			if valid() {
				return useSnapshot(), false, nil
			}
			return s.readPluginShelfRows(ctx, pr, sec, reader, candidates)
		}, nil
	}
	canFallback := slices.ContainsFunc(snapshot.rows, func(row frontend.Row) bool { return matchHubID(row.ID, candidates) }) && valid()
	readKey := key
	if !known {
		// Without a source revision we can only establish a shared scope
		// within this request. A device ID says nothing about source freshness.
		readKey += fmt.Sprintf("/request:%p", pr)
	}
	if ownerOpen {
		readKey += "/open"
	}
	// The next Home build can reuse a detached read's rows or error.
	if known && buildingHomeScreen(ctx) {
		if landed := s.landedPluginShelfRead(readKey); landed != nil &&
			responseexpiry.Valid(landed.until, s.now()) && landed.checks.Valid(ctx) {
			return func() (frontend.PluginShelfRows, bool, error) {
				if (landed.err == nil || landed.epoch == frontend.HomeWorkEpoch()) &&
					responseexpiry.Valid(landed.until, s.now()) && landed.checks.Valid(ctx) {
					return finishedPluginShelfRows(ctx, landed)
				}
				return s.readPluginShelfRows(ctx, pr, sec, reader, candidates)
			}, nil
		}
	}
	read, err := s.startPluginShelfRead(ctx, readKey, func(work context.Context, read *pluginShelfRead) {
		work, expiry, _ := responseexpiry.Fork(work)
		var pending atomic.Bool
		pendingCtx := work
		work = frontend.WithHomeWorkPending(work, func() {
			pending.Store(true)
			s.logHomePending(pendingCtx, sec.ID)
		})
		result, err := reader.PluginLibraryRows(s.exp().NoProviderWait(work), pr.User, dev, sec.IDString(), "")
		if err == nil {
			err = work.Err()
		}
		read.result, read.err = result, err
		read.until, read.checks = expiry.Until(), expiry.Checks()
		read.partial = result.Pending || pending.Load() || expiry.Partial()
		if known && err == nil && !read.partial && !result.ScanTruncated {
			read.retained = retainPluginShelfRows(result.Rows)
		}
	}, func(read *pluginShelfRead) {
		if known {
			switch {
			case read.err == nil && !read.partial && !read.result.ScanTruncated:
				if read.retained != nil {
					s.pluginShelfLastGood.store(key, pluginShelfSnapshot{
						rows: read.retained, expires: s.now().Add(pluginShelfLastGoodTTL), until: read.until, checks: read.checks,
					})
				} else {
					s.pluginShelfLastGood.store(key, pluginShelfSnapshot{})
				}
			case read.err != nil && pluginShelfErrorStatus(read.err) != http.StatusServiceUnavailable:
				s.pluginShelfLastGood.store(key, pluginShelfSnapshot{})
			}
		}
	})
	wait := func() (frontend.PluginShelfRows, bool, error) {
		if ctx.Err() != nil {
			return frontend.PluginShelfRows{}, false, ctx.Err()
		}
		if err != nil {
			if errors.Is(err, frontend.ErrNotAvailable) && canFallback && valid() {
				return useSnapshot(), true, nil
			}
			return frontend.PluginShelfRows{}, false, err
		}
		finish := func() (frontend.PluginShelfRows, bool, error) {
			if err := ctx.Err(); err != nil {
				return frontend.PluginShelfRows{}, false, err
			}
			if read.err != nil && canFallback && valid() &&
				pluginShelfErrorStatus(read.err) == http.StatusServiceUnavailable {
				s.log.Warn("using last plugin shelf rows", "section", sec.ID, "err", read.err)
				return useSnapshot(), true, nil
			}
			return finishedPluginShelfRows(ctx, read)
		}
		// The page goes out without the read's rows, and nobody waits for them: a read
		// that is stuck must not keep the other rows.
		deferToNextPage := func() {
			if deferred, ok := ctx.Value(homeShelfDeferredKey{}).(*atomic.Bool); ok {
				deferred.Store(true)
			} else {
				frontend.ReportHomeWorkPending(ctx)
			}
		}
		var retained *pluginShelfRead
		if known && clientHomeBuild(ctx) && !ownerOpen && len(candidates) == 0 && !valid() {
			// A ready complete result or an authorization error takes precedence
			// over the retained copy, even when collected in the same request.
			preferOrdinary := func() bool {
				return read.err != nil && pluginShelfErrorStatus(read.err) != http.StatusServiceUnavailable ||
					read.err == nil && !read.partial && !read.result.ScanTruncated
			}
			if saved, ok := reader.(frontend.PluginLibraryRetainedRowsReader); ok {
				select {
				case <-read.done:
					if preferOrdinary() {
						return finish()
					}
				default:
				}
				retained = s.readRetainedPluginHomeRows(ctx, pr.User, dev, sec, saved)
				if retained != nil {
					select {
					case <-read.done:
						if preferOrdinary() {
							return finish()
						}
					default:
						s.finishPluginShelfReadDetached(readKey, read, true)
					}
					responseexpiry.Note(ctx, retained.until)
					responseexpiry.From(ctx).Depend(retained.checks)
					deferToNextPage()
					return retained.result, true, nil
				}
			}
		}
		deferForHome := func() (frontend.PluginShelfRows, bool, error) {
			s.finishPluginShelfReadDetached(readKey, read, true)
			deferToNextPage()
			s.log.DebugContext(ctx, "Plex Home deferred plugin shelves", "section", sec.ID, "reason", "shelf read deadline")
			return frontend.PluginShelfRows{}, false, nil
		}
		var cutoff <-chan time.Time
		if known && clientHomeBuild(ctx) {
			select {
			case <-read.done:
			default:
				if valid() {
					// The published rows are current. The read still runs to
					// its end (an owner's visit reaches the library's open
					// hook) and publishes its rows for the next screen.
					s.finishPluginShelfReadDetached(readKey, read, false)
					return useSnapshot(), false, nil
				}
				wait := time.Until(pluginHomeReadDeadline(ctx))
				if wait <= 0 {
					select {
					case <-read.done:
						return finish()
					default:
						return deferForHome()
					}
				}
				timer := time.NewTimer(wait)
				defer timer.Stop()
				cutoff = timer.C
			}
		}
		// A request for a shelf the published rows still hold is answered from
		// them at once, as Home is: the read runs on behind it and publishes its
		// rows for the next request. The answer is not remembered as the shelf's
		// current cut, since the read may yet replace it.
		if canFallback && valid() {
			select {
			case <-read.done:
			default:
				s.finishPluginShelfReadDetached(readKey, read, false)
				return useSnapshot(), true, nil
			}
		}
		select {
		case <-ctx.Done():
			return frontend.PluginShelfRows{}, false, ctx.Err()
		case <-cutoff:
			select {
			case <-read.done:
				return finish()
			default:
				return deferForHome()
			}
		case <-read.done:
			return finish()
		}
	}
	if read == nil {
		return wait, nil
	}
	return wait, func() { s.releasePluginShelfRead(readKey, read) }
}

func pluginHomeReadDeadline(ctx context.Context) time.Time {
	deadline, ok := ctx.Value(pluginHomeDeadlineKey{}).(time.Time)
	if !ok {
		deadline, _ = reqmemo.Do(ctx, "plex:plugin-home-deadline", func() (time.Time, error) {
			return time.Now().Add(pluginShelfHomeWait), nil
		})
	}
	if requestDeadline, ok := ctx.Deadline(); ok {
		requestDeadline = requestDeadline.Add(-pluginShelfHomeWriteMargin)
		if requestDeadline.Before(deadline) {
			return requestDeadline
		}
	}
	return deadline
}

func (s *Server) readRetainedPluginHomeRows(ctx context.Context, user *frontend.User, dev frontend.Device, sec Section, reader frontend.PluginLibraryRetainedRowsReader) *pluginShelfRead {
	retainedDeadline, _ := reqmemo.Do(ctx, "plex:plugin-home-retained-deadline", func() (time.Time, error) {
		return time.Now().Add(pluginShelfRetainedLookupBudget), nil
	})
	deadline := pluginHomeReadDeadline(ctx)
	if retainedDeadline.Before(deadline) {
		deadline = retainedDeadline
	}
	if !time.Now().Before(deadline) {
		return nil
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	readCtx, expiry, _ := responseexpiry.Fork(s.exp().NoProviderWait(bounded))
	result, err := reader.PluginLibraryRetainedRows(readCtx, user, dev, sec.IDString(), "")
	if err != nil || bounded.Err() != nil || !result.Retained || len(result.Rows) == 0 {
		return nil
	}
	expiry.MarkPartial()
	until, checks := expiry.Until(), expiry.Checks()
	if !responseexpiry.Valid(until, s.now()) || !checks.Valid(readCtx) || bounded.Err() != nil {
		return nil
	}
	return &pluginShelfRead{result: result, until: until, checks: checks, partial: true}
}

// finishedPluginShelfRows answers from a read that has finished.
func finishedPluginShelfRows(ctx context.Context, read *pluginShelfRead) (frontend.PluginShelfRows, bool, error) {
	if read.err != nil {
		return frontend.PluginShelfRows{}, false, read.err
	}
	responseexpiry.Note(ctx, read.until)
	responseexpiry.From(ctx).Depend(read.checks)
	if read.partial {
		frontend.ReportHomeWorkPending(ctx)
	}
	return read.result, read.partial, nil
}

// Share one bounded read for each key. Distinct libraries can read their
// shelves independently.
func (s *Server) startPluginShelfRead(ctx context.Context, key string, load func(context.Context, *pluginShelfRead), publish func(*pluginShelfRead)) (*pluginShelfRead, error) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.pluginShelvesClosed {
		return nil, context.Canceled
	}
	epoch := frontend.HomeWorkEpoch()
	older := s.pluginShelfReads[key]
	if older != nil {
		if older.epoch == epoch {
			older.waiters++
			return older, nil
		}
		// The worker may hold a catalogue snapshot from before the settled
		// work was visible. A new request must start from the current inputs.
		older.superseded = true
		if older.detached && older.waiters == 1 {
			older.cancel()
		}
	}
	work, cancel := context.WithTimeout(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pluginShelfReadHangGuard)
	read := &pluginShelfRead{done: make(chan struct{}), cancel: cancel, waiters: 1, epoch: epoch}
	if s.pluginShelfReads == nil {
		s.pluginShelfReads = make(map[string]*pluginShelfRead)
	}
	s.pluginShelfReads[key] = read
	s.wg.Add(1)
	s.pluginShelfWork.Add()
	go func() {
		defer s.wg.Done()
		defer s.pluginShelfWork.Done()
		defer cancel()
		if s.ctx != nil {
			stop := context.AfterFunc(s.ctx, cancel)
			defer stop()
		}
		started := time.Now()
		load(reqmemo.With(frontend.WithFreshRequestMemo(work)), read)
		if errors.Is(work.Err(), context.DeadlineExceeded) {
			s.log.Error("plugin shelf read did not finish", "key", key, "elapsed", time.Since(started).Round(time.Millisecond))
		}

		s.pluginShelfReadsMu.Lock()
		if s.pluginShelfReads[key] == read {
			if work.Err() == nil {
				read.finished = true
				publish(read)
				if read.settleHome && !read.partial {
					s.landPluginShelfRead(key, read)
				}
			}
			delete(s.pluginShelfReads, key)
		}
		close(read.done)
		s.pluginShelfReadsMu.Unlock()
	}()
	return read, nil
}

// finishPluginShelfReadDetached keeps a timed-out read alive for Home's
// background refresh. Each read can land independently. Only a genuine
// upstream publication advances the shared Home work epoch.
func (s *Server) finishPluginShelfReadDetached(key string, read *pluginShelfRead, settle bool) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	if s.pluginShelvesClosed {
		return
	}
	read.settleHome = read.settleHome || settle
	if read.detached {
		return
	}
	read.detached = true
	held := s.pluginShelfReads[key] == read
	if held {
		read.waiters++
	} else if read.settleHome && read.finished && !read.partial {
		// The worker finished between the foreground timeout and detaching.
		s.landPluginShelfRead(key, read)
	}
	s.wg.Add(1)
	s.pluginShelfWork.Add()
	go func() {
		defer s.wg.Done()
		defer s.pluginShelfWork.Done()
		<-read.done
		if held {
			s.releasePluginShelfRead(key, read)
		}
	}()
}

type pluginShelfLanding struct {
	read    *pluginShelfRead
	expires time.Time
}

// landPluginShelfRead holds a bounded set of finished reads for Home builds.
// Each key scopes the result to its library, permissions and catalogue
// revisions. Unrelated Home work can settle while those inputs stay current.
// The caller holds pluginShelfReadsMu.
func (s *Server) landPluginShelfRead(key string, read *pluginShelfRead) {
	if read.superseded || read.result.ScanTruncated || read.err != nil && read.epoch != frontend.HomeWorkEpoch() {
		return
	}
	now := s.now()
	var oldest string
	for k, landed := range s.pluginShelfLanded {
		if !now.Before(landed.expires) {
			delete(s.pluginShelfLanded, k)
		} else if oldest == "" || landed.expires.Before(s.pluginShelfLanded[oldest].expires) {
			oldest = k
		}
	}
	if _, exists := s.pluginShelfLanded[key]; !exists && len(s.pluginShelfLanded) >= pluginShelfLastGoodMaxEntries {
		delete(s.pluginShelfLanded, oldest)
	}
	if s.pluginShelfLanded == nil {
		s.pluginShelfLanded = make(map[string]pluginShelfLanding)
	}
	s.pluginShelfLanded[key] = pluginShelfLanding{read: read, expires: now.Add(pluginShelfLandingTTL)}
}

func (s *Server) landedPluginShelfRead(key string) *pluginShelfRead {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	landed, ok := s.pluginShelfLanded[key]
	if !ok {
		return nil
	}
	if !s.now().Before(landed.expires) || landed.read.err != nil && landed.read.epoch != frontend.HomeWorkEpoch() {
		delete(s.pluginShelfLanded, key)
		return nil
	}
	if landed.read.err != nil {
		// A failure is reported once, as the read reported it; the next
		// request tries again.
		delete(s.pluginShelfLanded, key)
	}
	return landed.read
}

func (s *Server) releasePluginShelfRead(key string, read *pluginShelfRead) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	read.waiters--
	if read.waiters == 0 {
		if s.pluginShelfReads[key] == read {
			delete(s.pluginShelfReads, key)
		}
		read.cancel()
	}
}

func retainPluginShelfRows(rows []frontend.Row) []frontend.Row {
	retained := []frontend.Row{}
	budget := pluginShelfLastGoodMaxEntryBytes
	for _, row := range rows {
		if row.ScanTruncated {
			return nil
		}
		items := pluginShelfTitles(row)
		if len(items) == 0 {
			continue
		}
		// Allow for spare capacity in the retained row slice. Copy the item
		// slice so a short shelf cannot hold a larger producer buffer alive.
		budget -= 2*int(reflect.TypeFor[frontend.Row]().Size()) + len(row.ID) + len(row.Title)
		budget -= len(items) * int(reflect.TypeFor[frontend.Title]().Size())
		chargeShelfFields(reflect.ValueOf(row.Layout.Present), &budget)
		for i := 0; i < len(items) && budget >= 0; i++ {
			chargeShelfFields(reflect.ValueOf(&items[i]).Elem(), &budget)
		}
		if budget < 0 {
			return nil
		}
		kept := frontend.Row{ID: row.ID, Title: row.Title, TitleMessage: row.TitleMessage, Items: slices.Clone(items)}
		kept.Layout.Present = row.Layout.Present
		retained = append(retained, kept)
	}
	return retained
}

// Charge the referenced fields in the title, including metadata omitted by
// its JSON representation. Inline storage is charged by the parent.
func chargeShelfFields(v reflect.Value, budget *int) {
	switch v.Kind() {
	case reflect.String:
		*budget -= v.Len()
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return // time values share their location data
		}
		for i := 0; i < v.NumField() && *budget >= 0; i++ {
			chargeShelfFields(v.Field(i), budget)
		}
	case reflect.Slice:
		*budget -= v.Cap() * int(v.Type().Elem().Size())
		v = v.Slice(0, v.Cap())
		for i := 0; i < v.Len() && *budget >= 0; i++ {
			chargeShelfFields(v.Index(i), budget)
		}
	case reflect.Map:
		// Allow for bucket overhead as well as the inline keys and values.
		*budget -= v.Len() * (int(v.Type().Key().Size()+v.Type().Elem().Size()) + 32)
		for it := v.MapRange(); *budget >= 0 && it.Next(); {
			chargeShelfFields(it.Key(), budget)
			chargeShelfFields(it.Value(), budget)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			*budget -= int(v.Type().Elem().Size())
			chargeShelfFields(v.Elem(), budget)
		}
	}
}

// Surface rows have a dedicated renderer and never become shelf item hubs.
func pluginShelfTitles(row frontend.Row) []frontend.Title {
	if row.Layout.Present.Surface != nil {
		return nil
	}
	if len(row.Items) > 0 {
		return row.Items
	}
	var items []frontend.Title
	for _, entry := range row.Entries {
		if entry.Title != nil {
			items = append(items, *entry.Title)
		}
	}
	return items
}
