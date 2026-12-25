package vela

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	directBufferingWindow = 15 * time.Second
	directStartupWindow   = 4 * time.Second
	directDeliveryGap     = 5 * time.Second
	directStallWindow     = 2 * time.Minute
	directSettleWindow    = 15 * time.Second // to fill up after a jump, a pause or a wait of ours
	directSettled         = 5 * time.Second  // played in a row: it has filled up
)

type directDeliveryWindow struct {
	source, seek              uint64
	buffering, previousBuffer time.Time
	bufferPosition            time.Duration
	stalls                    [3]time.Time
	played                    bool      // the player has shown something since the source, the seek or the session began
	carried                   bool      // stalls are from the session before (carryStalls)
	filled                    time.Time // the stall that was only the first filling
	settles                   time.Time // until then the player may still be filling up
	playing                   time.Time // since when it plays without a stop
	resumes                   bool      // paused after it had begun
	observed, attempted       time.Time
	first, last               time.Time
	bytes                     int64
	samples                   int
	clientBps                 float64
	clientAt                  time.Time
	playedBps                 float64 // measured by a player that had played for a while
	playedAt                  time.Time
	failed                    bool
	explained                 bool // the log says why the original stays in spite of its pauses
}

// Called only for accepted observations, with the plan locked.
func (s *playSession) observeDirectDelivery(now time.Time, state string, pos time.Duration, throughput float64) {
	d := &s.directDelivery
	if state != "buffering" && state != "playing" {
		*d = directDeliveryWindow{source: s.source, seek: s.seek, resumes: d.source == s.source && (d.resumes || !d.observed.IsZero())}
		return
	}
	resumes := d.resumes && d.source == s.source
	elapsed := now.Sub(d.observed)
	jumped := !d.observed.IsZero() && d.source == s.source && elapsed <= 2*directBufferingWindow &&
		(d.seek != s.seek || pos < s.position-2*time.Second || pos > s.position+elapsed+2*time.Second)
	if d.source != s.source || d.seek != s.seek || elapsed > 2*directBufferingWindow || jumped {
		*d = directDeliveryWindow{source: s.source, seek: s.seek}
	}
	d.observed = now
	waits := s.waitingReads.Load() > 0
	if jumped || waits || resumes {
		d.settles = now.Add(directSettleWindow)
	}
	if state != "playing" {
		d.playing = time.Time{}
	} else if d.playing.IsZero() {
		d.playing = now
	} else if !waits && now.Sub(d.playing) >= directSettled {
		d.settles = time.Time{}
	}
	if state == "buffering" && waits {
		// Ether holds the read back until the server answers again. That says
		// nothing about the line, and another path reads from the same server.
		d.buffering = time.Time{}
		return
	}
	if state == "buffering" && (d.buffering.IsZero() || pos > d.bufferPosition+time.Second) {
		if d.buffering.IsZero() && (d.played || !d.carried) && !d.settling(now) {
			copy(d.stalls[:], d.stalls[1:])
			d.stalls[len(d.stalls)-1] = now
			if !d.played {
				d.filled = now
			}
		}
		d.buffering, d.bufferPosition = now, pos
	} else if state == "playing" && !d.buffering.IsZero() {
		d.previousBuffer, d.buffering = d.buffering, time.Time{}
	}
	d.played = d.played || state == "playing"
	if throughput > 0 {
		d.clientBps, d.clientAt = throughput, now
		if state == "playing" && now.Sub(d.playing) >= directSettled {
			d.playedBps, d.playedAt = throughput, now
		}
	}
}

// stallKey is one film on one device.
type stallKey struct{ scope, device, title string }

func (s *playSession) stallKey() stallKey { return stallKey{s.scope, s.device, s.titleID} }

// noteStalls remembers the pauses of s, after an accepted observation. An app
// that gives a stalled session up and opens a new one goes on having pauses, and
// they count together, or nobody would ever step down.
func (i *instance) noteStalls(s *playSession, now time.Time) {
	d := &s.directDelivery
	if s.titleID == "" || !d.played || d.stalls[len(d.stalls)-1] != now {
		return
	}
	i.stallsMu.Lock()
	defer i.stallsMu.Unlock()
	if i.stalls == nil {
		i.stalls = map[stallKey][3]time.Time{}
	}
	for key, stalls := range i.stalls {
		if now.Sub(stalls[len(stalls)-1]) > directStallWindow {
			delete(i.stalls, key)
		}
	}
	var pauses [3]time.Time
	for n, at := len(pauses)-1, len(d.stalls)-1; at >= 0; at-- {
		if d.stalls[at] != d.filled {
			pauses[n] = d.stalls[at]
			n--
		}
	}
	i.stalls[s.stallKey()] = pauses
}

// forgetStalls is for a film that goes on along another path.
func (i *instance) forgetStalls(s *playSession) {
	i.stallsMu.Lock()
	defer i.stallsMu.Unlock()
	delete(i.stalls, s.stallKey())
}

// carryStalls gives a new session the pauses the same film had on this device a
// moment ago. Filling up at its start is not another one.
func (i *instance) carryStalls(s *playSession, now time.Time) {
	i.stallsMu.Lock()
	stalls, ok := i.stalls[s.stallKey()]
	i.stallsMu.Unlock()
	if ok && s.titleID != "" && now.Sub(stalls[len(stalls)-1]) <= directStallWindow {
		s.directDelivery = directDeliveryWindow{source: s.source, seek: s.seek, observed: now, stalls: stalls, carried: true}
	}
}

func (d *directDeliveryWindow) add(start, end time.Time, bytes int64) {
	since := d.buffering
	if end.Sub(d.previousBuffer) <= 2*directBufferingWindow {
		since = d.previousBuffer
	}
	if since.IsZero() || !end.After(since) || end.Before(d.last) {
		return
	}
	if d.first.IsZero() || start.Sub(d.last) > directDeliveryGap || start.Sub(d.first) >= 2*directBufferingWindow {
		d.first, d.bytes, d.samples = start, 0, 0
		if d.first.Before(since) {
			d.first = since
		}
	}
	d.bytes += bytes
	d.samples++
	d.last = end
}

// settling is the time right after a jump, a pause or a wait of ours. After a
// pause the film may go on elsewhere, or the player has dropped what he had. He
// has nothing in hand and the first bytes come on one connection, so it stops again
// and again until the others have caught up. Another quality reads from the same
// source and begins with nothing in hand as well.
func (d *directDeliveryWindow) settling(now time.Time) bool { return now.Before(d.settles) }

func (d *directDeliveryWindow) repeatedlyStalled(now time.Time) bool {
	return !d.buffering.IsZero() && !d.stalls[0].IsZero() && now.Sub(d.stalls[0]) <= directStallWindow
}

// An initial file can be decodable but arrive too slowly to keep the player
// fed. Require both buffering and measured throughput before handing it off
// ahead of the normal stall window.
func (d *directDeliveryWindow) startupRate(now time.Time) float64 {
	if d.buffering.IsZero() || (now.Sub(d.buffering) < directStartupWindow && now.Sub(d.stalls[1]) > directStallWindow) {
		return 0
	}
	// The line is at least as fast as either of them says.
	rate := d.servedRate(now)
	if now.Sub(d.clientAt) <= directDeliveryGap {
		rate = max(rate, d.clientBps)
	}
	return rate
}

// servedRate is what this server sent the player lately, 0 when too little.
func (d *directDeliveryWindow) servedRate(now time.Time) float64 {
	if span := d.last.Sub(d.first); d.samples >= 3 && now.Sub(d.last) <= directDeliveryGap && span >= directStartupWindow {
		return float64(d.bytes) * 8 / span.Seconds()
	}
	return 0
}

// lineRate is what the line can carry, 0 when nobody knows. What this server sent
// counts: some older apps report several times too much, and a player that waits
// measures next to nothing. A lower number of a player that was playing counts
// more, since a proxy takes the film faster than it passes it on.
func (d *directDeliveryWindow) lineRate(now time.Time) float64 {
	served := d.servedRate(now)
	switch {
	case served > 0 && d.playedBps > 0 && now.Sub(d.playedAt) <= directBufferingWindow:
		return min(served, d.playedBps)
	case served == 0 && now.Sub(d.clientAt) <= directBufferingWindow:
		return d.clientBps
	}
	return served
}

func (d *directDeliveryWindow) starved(now time.Time, mediaBps float64) bool {
	if d.buffering.IsZero() {
		return false
	}
	if d.repeatedlyStalled(now) {
		return true
	}
	if now.Sub(d.buffering) < directBufferingWindow && now.Sub(d.previousBuffer) > 2*directBufferingWindow {
		return false
	}
	var rate float64
	switch {
	case d.clientBps > 0 && now.Sub(d.clientAt) <= directBufferingWindow:
		rate = d.clientBps
	case d.samples >= 3 && d.last.Sub(d.first) >= directBufferingWindow && now.Sub(d.last) <= directDeliveryGap:
		rate = float64(d.bytes) * 8 / d.last.Sub(d.first).Seconds()
	}
	if rate > 0 {
		return rate < 0.9*mediaBps
	}
	return d.samples == 0 && now.Sub(d.buffering) >= directBufferingWindow
}

// lineTooSlow reports an original that its player does not get fast enough. early
// says that it shows from the first seconds of the film on.
func (s *playSession) lineTooSlow(now time.Time, mediaBps float64) (early, slow bool) {
	d := &s.directDelivery
	if d.settling(now) {
		return false, false
	}
	rate := d.startupRate(now)
	early = s.source == 1 && s.seek == 1 && rate > 0 && rate < 0.65*mediaBps
	if s.client.Features.AdaptiveHLS {
		return early, early || d.starved(now, mediaBps)
	}
	return early, early || d.repeatedlyStalled(now)
}

// handoffPath uses the adaptive master when negotiated. A player with
// single-rendition HLS can reopen on an already offered encoded quality.
func (s *playSession) handoffPath(budget, mediaBps float64, anyway bool) object {
	paths, _ := s.plan["paths"].([]object)
	selected := selectedPlaybackPath(s.plan, paths)
	if !s.canHandoff || s.channelID != "" || s.media.Video() == nil || selected["kind"] != "direct" || selected["transport"] != "file" {
		return nil
	}
	// The best fixed quality within the budget. If even the lowest exceeds it, that
	// one, but only for a film that cannot go on as it is: while a player waits he
	// can measure next to nothing, and he has no way back up.
	var fixed, lowest object
	var fixedRate, lowestRate int
	for _, path := range paths {
		if path["readiness"] == "unavailable" {
			continue
		}
		if s.client.Features.AdaptiveHLS {
			// The handoff re-encodes, so an offer without a switching set
			// still serves it.
			if path["id"] == adaptivePathID && (path["adaptive"] == true || path["readiness"] == "ready" || path["readiness"] == "on-demand") {
				return path
			}
			continue
		}
		quality, _ := path["quality"].(object)
		rate, _ := quality["bitrate"].(int)
		if s.rungFor(path) == "" || rate <= 0 {
			continue
		}
		if rate > fixedRate && float64(rate) <= budget {
			fixed, fixedRate = path, rate
		}
		if float64(rate) < mediaBps && (lowest == nil || rate < lowestRate) {
			lowest, lowestRate = path, rate
		}
	}
	if fixed == nil && anyway {
		return lowest
	}
	return fixed
}

// explainOriginal says once in the log why an original that keeps pausing is
// not replaced, or nobody can tell afterwards.
func (s *playSession) explainOriginal(now time.Time) {
	d := &s.directDelivery
	paths, _ := s.plan["paths"].([]object)
	if d.explained || !d.repeatedlyStalled(now) || selectedPlaybackPath(s.plan, paths)["transport"] != "file" {
		return
	}
	d.explained = true
	reason := "no lower quality is offered"
	switch {
	case s.channelID != "":
		reason = "it is a live channel"
	case !s.canHandoff:
		reason = "video conversion is off or not possible"
	case s.client.Features.AdaptiveHLS:
		reason = "no adaptive stream is offered"
	}
	slog.Info("vela original keeps pausing and is not stepped down", "session", s.id, "reason", reason, "position", s.position.Round(time.Millisecond))
}

func (s *playSession) updateServerHandoff() {
	switch {
	case s.plan["serverHandoff"] == "completed":
	case !s.client.Features.AdaptiveHLS || s.handoffPath(0, 0, false) == nil:
		delete(s.plan, "serverHandoff")
	case s.directDelivery.failed && s.directDelivery.source == s.source && s.directDelivery.seek == s.seek:
		s.plan["serverHandoff"] = "failed"
	default:
		s.plan["serverHandoff"] = "pending"
	}
}

// Adapt via the same generation-advancing handoff as an explicit switch.
func (i *instance) adaptDirectPlayback(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, s *playSession, playerFailed bool) (adapted, current bool) {
	if s.waitingReads.Load() > 0 {
		return false, true
	}
	if !playerFailed {
		if adapted, current := i.adaptHLSCopy(w, r, v, s); adapted || !current {
			return adapted, current
		}
	}
	d := &s.directDelivery
	now := time.Now()
	if d.buffering.IsZero() && !playerFailed || now.Sub(d.attempted) < 2*directBufferingWindow || s.commandActive {
		return false, true
	}
	mediaBps := float64(s.media.BitrateKbps) * 1000
	if mediaBps <= 0 && s.media.Size > 0 && s.media.Duration > 0 {
		mediaBps = float64(s.media.Size) * 8 / s.media.Duration.Seconds()
	}
	budget := mediaBps * 0.8
	if rate := d.lineRate(now); rate > 0 {
		budget = min(budget, rate*0.8)
	}
	early, slow := s.lineTooSlow(now, mediaBps)
	if early {
		budget = min(budget, d.startupRate(now)*0.8)
	}
	if !playerFailed && !slow {
		return false, true
	}
	path := s.handoffPath(budget, mediaBps, !playerFailed && d.repeatedlyStalled(now))
	if playerFailed && path == nil && s.canHandoff && s.channelID == "" && s.media.Video() != nil {
		// The first path may already use HLS or have no adaptive renditions.
		for _, candidate := range s.plan["paths"].([]object) {
			if candidate["transport"] == "hls" && (candidate["id"] == "primary" || candidate["id"] == "fallback-hls") && candidate["readiness"] != "unavailable" {
				path = candidate
				break
			}
		}
		if path == nil {
			path = s.handoffPath(budget, mediaBps, true)
		}
	}
	if path == nil {
		s.explainOriginal(now)
		return false, true
	}
	if !s.commandMu.TryLock() {
		return false, true
	}
	defer s.commandMu.Unlock()
	s.commandActive = true
	defer func() { s.commandActive = false }()
	d.attempted = now
	attrs := []any{"session", s.id, "path", path["id"], "position", s.position.Round(time.Millisecond), "budgetBps", int64(budget),
		"clientBps", int64(d.clientBps), "servedBps", int64(d.servedRate(now)), "playerFailed", playerFailed}
	ok, err := i.switchPlaybackPath(w, r, v, s, path, s.position, 0, true, playerFailed, nil)
	if err != nil {
		slog.Warn("vela original could not be stepped down", append(attrs, "err", err)...)
		d.failed = true
		return false, true
	}
	if ok {
		slog.Info("vela original stepped down", attrs...)
	}
	return ok, ok
}

// Meter only successful file bodies. Time between batches includes both
// blocked writes and gaps between a client's sequential range requests.
type directDeliveryWriter struct {
	http.ResponseWriter
	session      *playSession
	source, seek uint64
	start, last  time.Time
	bytes        int64
	media        bool
}

func (w *directDeliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *directDeliveryWriter) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *directDeliveryWriter) WriteHeader(status int) {
	length, _ := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
	w.media = (status == http.StatusOK || status == http.StatusPartialContent) && length >= 64<<10
	w.ResponseWriter.WriteHeader(status)
}

func (w *directDeliveryWriter) Write(p []byte) (int, error) {
	start := time.Now()
	n, err := w.ResponseWriter.Write(p)
	if w.media && n > 0 {
		if w.start.IsZero() {
			w.start = start
		}
		w.last = time.Now()
		w.bytes += int64(n)
		if w.last.Sub(w.start) >= time.Second {
			w.sample()
		}
	}
	return n, err
}

func (w *directDeliveryWriter) sample() {
	if w.bytes == 0 {
		return
	}
	s := w.session
	if !s.mu.TryLock() {
		return
	}
	if s.source == w.source && s.seek == w.seek {
		s.directDelivery.add(w.start, w.last, w.bytes)
	}
	s.mu.Unlock()
	w.start, w.bytes = time.Time{}, 0
}
