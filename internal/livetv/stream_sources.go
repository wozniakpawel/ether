package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// StreamSource is one independently replaceable input to a channel. EPG,
// numbering, favourites and viewer policy belong to Channel, never to an input.
type StreamSource struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Enabled     bool   `json:"enabled"`
	Priority    int    `json:"priority"` // smaller first; equal priorities retain list order
	ArchiveDays int    `json:"archiveDays,omitempty"`
	archive     *streamArchive
	// AuthSourceID names the source whose provider credentials this input
	// uses; empty means the channel's own source.
	AuthSourceID string `json:"authSourceId,omitempty"`
	// MergedFrom names the imported channel ID whose stream was attached by
	// channel input merge rules; empty on the channel's own or manual inputs.
	MergedFrom string `json:"mergedFrom,omitempty"`
	// MergedName is the owner's name for an attached input, when set.
	MergedName string `json:"mergedName,omitempty"`
	// AutoFrom names the duplicate channel ID whose primary stream was
	// attached automatically as a backup; AutoNumber records its channel number.
	AutoFrom   string `json:"autoFrom,omitempty"`
	AutoNumber string `json:"autoNumber,omitempty"`
	// Headers are request headers this input needs (a Stremio stream's
	// proxy headers), sent after the source's own.
	Headers map[string]string `json:"headers,omitempty"`
	// PlaylistHeaderOverrides records which playlist headers the owner set or removed.
	PlaylistHeaderOverrides []string `json:"playlistHeaderOverrides,omitempty"`

	// The policy carries the resolved input's owner into playback. Its
	// authorizer still checks current grants for each URL.
	resolvedPolicy *streamURLPolicy
	streamOpenURL  string    // original plugin reference, even after URL is replaced
	streamRenewAt  time.Time // re-open while the current session is still valid
}

// OpenedStream is a plugin's playable URL and its optional expiry.
type OpenedStream struct {
	URL       string
	Headers   http.Header
	ExpiresAt time.Time
}

const streamRenewRetry = 5 * time.Second

func (src StreamSource) streamRenewalDue(now time.Time) bool {
	return !src.streamRenewAt.IsZero() && !now.Before(src.streamRenewAt)
}

// MaxChannelInputs bounds one channel's stream inputs.
const MaxChannelInputs = 16

// maxInputHeaders bounds one input's request headers.
const maxInputHeaders = 16

// CleanInputHeaders keeps the request headers an input may carry, with
// canonical names: no headers the HTTP stack or the proxy manages, no line
// breaks, at most 16. It returns nil when none remain.
func CleanInputHeaders(in map[string]string) map[string]string {
	var out map[string]string
	for k, v := range in {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if !validInputHeader(name, v) || len(out) == maxInputHeaders {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = v
	}
	return out
}

func validInputHeader(name, value string) bool {
	return name != "" && len(name) <= 128 && len(value) <= 4096 &&
		!strings.ContainsAny(name, " :\r\n") && !strings.ContainsAny(value, "\r\n") && !forbiddenHeaders[name]
}

type StreamSourceStatus struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	Failures    int       `json:"failures"`
	LastChecked time.Time `json:"lastChecked,omitempty"`
	LastPlayed  time.Time `json:"lastPlayed,omitempty"`
	RetryAfter  time.Time `json:"retryAfter,omitempty"`
	LastError   string    `json:"lastError,omitempty"`
	// Learned is what the source's history says about its media.
	Learned *LearnedSourceHealth `json:"learned,omitempty"`
}

type streamSourceHealth struct {
	StreamSourceStatus
	gone bool // the provider's last answer (streamGone)
}

func validStreamURL(raw string) bool {
	if validHTTP(raw) {
		return true
	}
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "plugin" && u.Host != "" && strings.Trim(u.Path, "/") != ""
}

func normalizeStreamSources(c *Channel) error {
	if len(c.StreamSources) == 0 {
		if !validStreamURL(c.StreamURL) {
			return fmt.Errorf("IPTV needs an HTTP(S) stream source")
		}
		id := stableID(c.ID, "primary")
		if c.SourceID != "" {
			id = stableID(c.ID, "playlist")
		}
		c.StreamSources = []StreamSource{{ID: id, Name: "Primary stream", URL: c.StreamURL, Enabled: true}}
	}
	if len(c.StreamSources) > MaxChannelInputs {
		return fmt.Errorf("a channel supports at most %d stream sources", MaxChannelInputs)
	}
	c.StreamSources = append([]StreamSource(nil), c.StreamSources...)
	ids, urls := map[string]bool{}, map[string]bool{}
	for i := range c.StreamSources {
		src := &c.StreamSources[i]
		src.URL = strings.TrimSpace(src.URL)
		src.Name = strings.TrimSpace(src.Name)
		if !validStreamURL(src.URL) {
			return fmt.Errorf("stream source %d must use HTTP(S)", i+1)
		}
		if src.ID == "" {
			src.ID = stableID(c.ID, src.URL)
		}
		if len(src.ID) > 200 || len(src.Name) > 200 || src.Priority < 0 || ids[src.ID] || urls[src.URL] {
			return fmt.Errorf("stream sources need unique IDs and URLs, valid names and nonnegative priorities")
		}
		if src.Name == "" {
			src.Name = fmt.Sprintf("Stream %d", i+1)
		}
		if len(src.Headers) > maxInputHeaders {
			return fmt.Errorf("stream source %d has more than %d headers", i+1, maxInputHeaders)
		}
		for k, v := range src.Headers {
			if !validInputHeader(http.CanonicalHeaderKey(strings.TrimSpace(k)), v) {
				return fmt.Errorf("stream source %d: header %q can't be set", i+1, k)
			}
		}
		ids[src.ID], urls[src.URL] = true, true
	}
	sort.SliceStable(c.StreamSources, func(i, j int) bool { return c.StreamSources[i].Priority < c.StreamSources[j].Priority })
	c.StreamURL = ""
	for i := range c.StreamSources {
		c.StreamSources[i].Priority = i
		if c.StreamURL == "" && c.StreamSources[i].Enabled {
			c.StreamURL = c.StreamSources[i].URL
		}
	}
	if c.Enabled && c.StreamURL == "" {
		return fmt.Errorf("an enabled IPTV channel needs an enabled stream source")
	}
	return nil
}

// importedInput is one input a source supplied at an import. URL is a
// fingerprint of the address, never the address: it can carry credentials.
type importedInput struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}

func importedURLKey(raw string) string { return stableID("input-url", strings.TrimSpace(raw)) }

// recordImportedInputs is what c's import supplied, kept for the next
// refresh. A lone playlist entry needs no record: its stable ID says it all.
func recordImportedInputs(c Channel) []importedInput {
	if len(c.StreamSources) == 0 || len(c.StreamSources) == 1 && c.StreamSources[0].ID == stableID(c.ID, "playlist") {
		return nil
	}
	out := make([]importedInput, len(c.StreamSources))
	for i, src := range c.StreamSources {
		out[i] = importedInput{ID: src.ID, URL: importedURLKey(src.URL), Name: strings.TrimSpace(src.Name)}
	}
	return out
}

// importedInputKind says how a source names its inputs, which is how inputs
// stored before ImportedInputs was recorded are recognised as the source's.
type importedInputKind int

const (
	// importedPlaylist sources (M3U, Xtream) supply one playlist entry.
	importedPlaylist importedInputKind = iota
	// importedPluginStreams sources (native plugins) supply a playlist entry
	// and backups whose IDs come from their addresses.
	importedPluginStreams
	// importedAddonInputs sources (add-ons) supply AddonInputPrefix inputs.
	importedAddonInputs
)

// defaultInputName reports a name Ether gave an input, not one the owner chose.
func defaultInputName(name string) bool {
	name = strings.TrimSpace(name)
	if n, ok := strings.CutPrefix(name, "Stream "); ok {
		_, err := strconv.Atoi(n)
		return err == nil
	}
	return name == "" || name == "Imported stream" || name == "Primary stream"
}

// mergeImportedInputs refreshes the inputs a source supplies to one channel
// and keeps the owner's state:
//
//   - the source's inputs follow the import: new ones are added, the rest take
//     the new address, headers and name, and ones it stopped listing go;
//   - the owner's enabled flags, names and order of those inputs stay, and
//     an input the owner removed stays removed while the source lists it;
//   - inputs the owner added, automatic backups and merged inputs stay where
//     they are. When the source now lists an address the owner added, the
//     owner's input is kept and the source's copy is left out.
//
// An input is followed by its address, so its state moves with it when the
// source moves it to another slot; one whose address changed (a rotated
// token) is followed by its ID.
func mergeImportedInputs(imported, previous Channel, kind importedInputKind) []StreamSource {
	fresh := imported.StreamSources
	if len(fresh) == 0 && strings.TrimSpace(imported.StreamURL) != "" {
		fresh = []StreamSource{{ID: stableID(imported.ID, "playlist"), Name: "Imported stream", URL: imported.StreamURL, Enabled: true}}
	}
	if len(previous.StreamSources) == 0 {
		return slices.Clone(fresh)
	}
	address := func(src StreamSource) string { return strings.TrimSpace(src.URL) }
	prevPlaylist, freshPlaylist := stableID(previous.ID, "playlist"), stableID(imported.ID, "playlist")
	record := previous.ImportedInputs
	recorded := make(map[string]importedInput, len(record)+2)
	recordedURL := make(map[string]string, len(record))
	recordPos := make(map[string]int, len(record))
	for i, in := range record {
		recorded[in.ID], recordedURL[in.URL], recordPos[in.ID] = in, in.ID, i
	}
	freshIDs := make(map[string]bool, len(fresh))
	for _, f := range fresh {
		freshIDs[f.ID] = true
	}
	if record == nil {
		// Without a record only the playlist entry is known to be the
		// source's own; removing it is an explicit owner override.
		recorded[prevPlaylist] = importedInput{ID: prevPlaylist}
		recorded[freshPlaylist] = importedInput{ID: freshPlaylist}
	}
	owned := func(p StreamSource) bool {
		if p.AutoFrom != "" || p.MergedFrom != "" {
			return false
		}
		if record != nil {
			_, ok := recorded[p.ID]
			return ok
		}
		switch {
		case p.ID == prevPlaylist || freshIDs[p.ID]:
			return true
		case kind == importedAddonInputs:
			return isAddonInput(p.ID)
		case kind == importedPluginStreams:
			return p.ID == stableID(previous.ID, address(p))
		}
		return false
	}

	prev := previous.StreamSources
	storedOwned := make(map[string]bool, len(prev))
	for _, p := range prev {
		if owned(p) {
			storedOwned[p.ID] = true
		}
	}
	// The owner removed an input the source supplied last time when no stored
	// input carries the ID it had then.
	removed := func(f StreamSource) bool {
		if _, ok := recorded[f.ID]; ok && !storedOwned[f.ID] {
			return true
		}
		id, ok := recordedURL[importedURLKey(f.URL)]
		return ok && !storedOwned[id]
	}
	matched := make([]int, len(fresh))
	used := make([]bool, len(prev))
	for i := range matched {
		matched[i] = -1
	}
	for i, f := range fresh {
		for j, p := range prev {
			if !used[j] && owned(p) && address(p) == address(f) {
				matched[i], used[j] = j, true
				break
			}
		}
	}
	for i, f := range fresh {
		if matched[i] >= 0 {
			continue
		}
		for j, p := range prev {
			if !used[j] && owned(p) && (p.ID == f.ID || p.ID == prevPlaylist && f.ID == freshPlaylist) {
				matched[i], used[j] = j, true
				break
			}
		}
	}

	// The owner reordered the source's inputs when they are stored out of
	// the order the source last gave them.
	reordered, last := false, -1
	for _, p := range prev {
		if pos, ok := recordPos[p.ID]; ok && owned(p) {
			reordered = reordered || pos < last
			last = pos
		}
	}

	ownerURL, keptID := map[string]bool{}, map[string]bool{}
	for _, p := range prev {
		if owned(p) || p.AutoFrom != "" {
			continue
		}
		keptID[p.ID] = true
		if p.MergedFrom == "" {
			ownerURL[address(p)] = true
		}
	}
	type entry struct {
		src  StreamSource
		from int // stored position; -1 when new
	}
	var seq []entry
	outURL, outID := map[string]bool{}, map[string]bool{}
	for i, f := range fresh {
		u := address(f)
		if u == "" || ownerURL[u] || keptID[f.ID] || outURL[u] || outID[f.ID] {
			continue
		}
		var e StreamSource
		if j := matched[i]; j >= 0 {
			p := prev[j]
			e = p
			e.ID, e.URL = f.ID, u
			e.setArchive(f.archive)
			if e.AuthSourceID == "" {
				e.AuthSourceID = f.AuthSourceID
			}
			if imported.PlaylistIdentity != nil {
				e.Headers = refreshPlaylistHeaders(p, f.Headers)
			} else {
				e.Headers = CleanInputHeaders(f.Headers)
			}
			renamed := !defaultInputName(p.Name) && kind != importedAddonInputs
			if rec, ok := recorded[p.ID]; ok && record != nil {
				renamed = strings.TrimSpace(p.Name) != rec.Name
			}
			if !renamed {
				e.Name = f.Name
			}
		} else if removed(f) {
			continue
		} else {
			e = f
			e.URL, e.Headers = u, CleanInputHeaders(f.Headers)
		}
		outURL[u], outID[e.ID] = true, true
		seq = append(seq, entry{src: e, from: matched[i]})
	}
	if reordered {
		// Keep the owner's order; the source's new inputs follow it.
		sort.SliceStable(seq, func(a, b int) bool {
			if (seq[a].from < 0) != (seq[b].from < 0) {
				return seq[b].from < 0
			}
			return seq[a].from < seq[b].from
		})
	}

	// The source's inputs fill the slots its inputs held, so the owner's
	// inputs keep their places; extra ones go after the last such slot.
	out := make([]StreamSource, 0, len(prev)+len(seq))
	next, after := 0, -1
	for _, p := range prev {
		if owned(p) {
			if next < len(seq) {
				out = append(out, seq[next].src)
				next++
			}
			after = len(out)
			continue
		}
		if p.AutoFrom != "" && outURL[address(p)] {
			continue // the source lists this backup's stream itself now
		}
		out = append(out, p)
	}
	if next < len(seq) {
		if after < 0 {
			after = len(out)
		}
		rest := make([]StreamSource, 0, len(seq)-next)
		for _, e := range seq[next:] {
			rest = append(rest, e.src)
		}
		out = slices.Insert(out, after, rest...)
	}
	for i := range out {
		out[i].Priority = i
	}
	return out
}

func sourceHealthKey(channelID string, src StreamSource) string {
	// A replacement URL starts with fresh health even when its entry ID survives.
	return stableID(channelID, src.ID, src.URL)
}

func (s *Service) sourceStatus(channelID string, src StreamSource) StreamSourceStatus {
	s.sourceMu.Lock()
	h := s.sourceHealth[sourceHealthKey(channelID, src)]
	s.sourceMu.Unlock()
	h.ID = src.ID
	switch {
	case !src.Enabled:
		h.State = "disabled"
	case h.RetryAfter.After(s.o.Now()):
		h.State = "cooling_down"
	case h.LastChecked.IsZero():
		h.State = "unchecked"
	case h.LastError != "":
		h.State = "retry_ready"
	default:
		h.State = "available"
	}
	return h.StreamSourceStatus
}

func (s *Service) autoDonorActive(donorID string) bool {
	if donorID == "" || s == nil {
		return true
	}
	if donor, ok := s.cachedChannelByID(donorID); ok {
		return donor.Enabled && donor.MergedInto == ""
	}
	return true
}

// sourceFailureCounts is how long a failure holds an input back from the place
// the owner gave it. Nothing checks the inputs of a provider with a stream limit
// in the background, so without an end the input would never get its turn again.
const sourceFailureCounts = 10 * time.Minute

// orderedSourceCandidates lists a channel's enabled inputs, best first. Health
// only orders them: a cooling-down source still appears, after every source
// that is not, so recovery never waits out a cooldown while any input remains.
// An order the owner gave counts: only an input that is failing now steps back
// from its place. Otherwise the channel's own healthy or unchecked primary inputs
// always precede automatic duplicate backups, and automatic backups rank by
// measured stall history, resolution closeness and source affinity. exclude skips source IDs (typically the one that just failed).
func (s *Service) orderedSourceCandidates(c Channel, exclude ...string) []StreamSource {
	if err := normalizeStreamSources(&c); err != nil {
		return nil
	}
	type ranked struct {
		src    StreamSource
		band   int
		retry  time.Time
		played time.Time
	}
	var out []ranked
	for _, src := range c.StreamSources {
		if !src.Enabled || slices.Contains(exclude, src.ID) || !s.autoDonorActive(src.AutoFrom) {
			continue
		}
		st := s.sourceStatus(c.ID, src)
		band := 1
		switch st.State {
		case "available":
			band = 0
			if !c.OwnerStreamSources && src.AutoFrom != "" {
				band = 2
			}
		case "unchecked":
			band = 1
			if !c.OwnerStreamSources && src.AutoFrom != "" {
				band = 2
			}
		case "retry_ready":
			band = 3
		case "cooling_down":
			band = 4
		}
		if c.OwnerStreamSources && (band < 3 || band == 3 && s.o.Now().Sub(st.LastChecked) >= sourceFailureCounts) {
			band = 0
		}
		out = append(out, ranked{src: src, band: band, retry: st.RetryAfter, played: st.LastPlayed})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].band != out[j].band {
			return out[i].band < out[j].band
		}
		if !c.OwnerStreamSources && out[i].band == 3 && (out[i].src.AutoFrom == "") != (out[j].src.AutoFrom == "") {
			return out[i].src.AutoFrom == ""
		}
		if !c.OwnerStreamSources && out[i].band < 4 && out[i].src.AutoFrom != "" && out[j].src.AutoFrom != "" {
			if cmp := s.compareRuntimeAutoBackups(c, out[i].src, out[j].src); cmp != 0 {
				return cmp < 0
			}
		}
		if !c.OwnerStreamSources && out[i].band == 0 && !out[i].played.Equal(out[j].played) {
			return out[i].played.After(out[j].played)
		}
		return out[i].band == 4 && out[i].retry.Before(out[j].retry)
	})
	list := make([]StreamSource, len(out))
	for i, r := range out {
		list[i] = r.src
	}
	return list
}

// StreamSourceStatuses is owner-only health, without source URLs or upstream
// errors that might contain credentials. Transient failures never ban a source.
func (s *Service) StreamSourceStatuses(ctx context.Context, channelID string) ([]StreamSourceStatus, error) {
	c, err := s.Channel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if c.Kind != "iptv" {
		return []StreamSourceStatus{}, nil
	}
	if err := normalizeStreamSources(&c); err != nil {
		return nil, err
	}
	out := make([]StreamSourceStatus, 0, len(c.StreamSources))
	for _, src := range c.StreamSources {
		st := s.sourceStatus(c.ID, src)
		st.Learned = s.learnedHealth(c.ID, src)
		out = append(out, st)
	}
	return out, nil
}

func (s *Service) recordSourceHealth(channelID string, src StreamSource, err error, played bool) {
	if src.ID == "" || strings.HasPrefix(channelID, directChannelPrefix) || errors.Is(err, context.Canceled) ||
		errors.Is(err, core.ErrStreamLimit) || errors.Is(err, transcode.ErrTooManyTranscodes) ||
		errors.Is(err, ErrProviderPaced) || errors.Is(err, ErrProviderAccountInactive) || errors.Is(err, errStreamDestination) {
		return
	}
	s.sourceMu.Lock()
	if s.sourceHealth == nil {
		s.sourceHealth = map[string]streamSourceHealth{}
	}
	key := sourceHealthKey(channelID, src)
	h := s.sourceHealth[key]
	h.ID, h.LastChecked = src.ID, s.o.Now()
	h.gone = streamGone(err)
	if err != nil {
		h.Failures++
		cooldown := 15 * time.Second
		for i := 1; i < h.Failures && cooldown < 2*time.Minute; i++ {
			cooldown *= 2
		}
		if cooldown > 2*time.Minute {
			cooldown = 2 * time.Minute
		}
		h.RetryAfter = s.o.Now().Add(cooldown)
		h.LastError = "source unavailable"
		if errors.Is(err, context.DeadlineExceeded) {
			h.LastError = "source timed out"
		}
	} else {
		h.Failures, h.LastError, h.RetryAfter = 0, "", time.Time{}
		if played {
			h.LastPlayed = s.o.Now()
		}
	}
	if len(s.sourceHealth) >= 4096 {
		// Bound stale entries left by edited/deleted channel URLs.
		for k, v := range s.sourceHealth {
			if v.LastChecked.Before(s.o.Now().Add(-10 * time.Minute)) {
				delete(s.sourceHealth, k)
			}
		}
		if len(s.sourceHealth) >= 4096 {
			var oldest string
			var at time.Time
			for k, v := range s.sourceHealth {
				if oldest == "" || v.LastChecked.Before(at) {
					oldest, at = k, v.LastChecked
				}
			}
			delete(s.sourceHealth, oldest)
		}
	}
	s.sourceHealth[key] = h
	s.noteSourceOpen(channelID, src, err, played, h.RetryAfter)
	failures, retryAfter, checkedAt := h.Failures, h.RetryAfter, h.LastChecked
	s.sourceMu.Unlock()
	s.bumpHealthRevision()
	s.noteChannelHealth(channelID, err)
	if err != nil {
		expiry := retryAfter
		if failures >= watchConsecutiveOpenFailures {
			if winEnd := checkedAt.Add(watchRecentFailureWindow); winEnd.After(expiry) {
				expiry = winEnd
			}
		}
		s.noteHealthExpiry(expiry)
		s.emitSourceCooldown(channelID, src.ID, failures, historyErrorClass(err), retryAfter)
	}
}

func isPluginStreamURL(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "plugin://")
}

// expandChannelForTune expands any lazy multi-candidate plugin:// inputs
// (such as event-based add-on channels) into ordered HTTP(S) StreamSources
// on this tune's local Channel copy, leaving the stored channel untouched.
func (s *Service) expandChannelForTune(ctx context.Context, c Channel) (Channel, *Programme, map[string]Programme, error) {
	r := s.kindRegistry()
	r.mu.RLock()
	expander := r.streamExpander
	r.mu.RUnlock()
	if expander == nil {
		return c, nil, nil, nil
	}
	if err := normalizeStreamSources(&c); err != nil {
		return c, nil, nil, nil
	}
	hasPlugin := false
	for _, src := range c.StreamSources {
		if src.Enabled && isPluginStreamURL(src.URL) {
			hasPlugin = true
			break
		}
	}
	if !hasPlugin {
		return c, nil, nil, nil
	}
	expanded := make([]StreamSource, 0, len(c.StreamSources))
	seenURL := map[string]bool{}
	var progByInput map[string]Programme
	var activeProg *Programme
	var lastErr error
	anyExpanded := false
	for _, src := range c.StreamSources {
		if !src.Enabled {
			expanded = append(expanded, src)
			continue
		}
		if !isPluginStreamURL(src.URL) {
			if !seenURL[src.URL] {
				seenURL[src.URL] = true
				expanded = append(expanded, src)
			}
			continue
		}
		subs, byID, prog, handled, err := expander(ctx, s, c, src)
		if !handled {
			expanded = append(expanded, src)
			continue
		}
		anyExpanded = true
		if err != nil {
			lastErr = err
			continue
		}
		if activeProg == nil && prog != nil {
			activeProg = prog
		}
		for _, sub := range subs {
			if len(expanded) >= MaxChannelInputs {
				break
			}
			if !sub.Enabled || sub.URL == "" || seenURL[sub.URL] {
				continue
			}
			seenURL[sub.URL] = true
			sub.Priority = len(expanded)
			expanded = append(expanded, sub)
			if byID != nil {
				if p, ok := byID[sub.ID]; ok {
					if progByInput == nil {
						progByInput = map[string]Programme{}
					}
					progByInput[sub.ID] = p
				}
			}
		}
	}
	if !anyExpanded {
		return c, nil, nil, nil
	}
	firstURL := ""
	for _, src := range expanded {
		if src.Enabled {
			firstURL = src.URL
			break
		}
	}
	if firstURL == "" {
		if lastErr != nil {
			return c, nil, nil, lastErr
		}
		return c, nil, nil, core.ErrNotAvailable
	}
	c.StreamSources = expanded
	c.StreamURL = firstURL
	return c, activeProg, progByInput, nil
}

// ResolveStreamSource resolves a channel's stream input at tune time. HTTP(S)
// URLs return directly; plugin:// inputs delegate to the installed stream
// opener under its Open deadline.
func (s *Service) ResolveStreamSource(ctx context.Context, c Channel, src StreamSource) (string, http.Header, error) {
	return s.resolveStreamSource(ctx, c, &src)
}

func (s *Service) resolveStreamSource(ctx context.Context, c Channel, src *StreamSource) (string, http.Header, error) {
	request := *src
	if src.streamOpenURL != "" {
		request.URL = src.streamOpenURL
	}
	// Check availability and identify the owner from the same source row.
	policy, err := s.loadStreamPolicy(ctx, c, request, true)
	if err != nil {
		return "", nil, err
	}
	headers, err := s.upstreamHeaders(ctx, c, *src)
	if err != nil {
		return "", nil, err
	}
	if !isPluginStreamURL(request.URL) {
		if err := policy.checkRaw(ctx, src.URL); err != nil {
			return "", nil, err
		}
		src.resolvedPolicy = &policy
		return src.URL, headers, nil
	}
	r := s.kindRegistry()
	r.mu.RLock()
	opener := r.streamOpener
	r.mu.RUnlock()
	if opener == nil {
		return "", nil, core.ErrNotAvailable
	}
	// The same provider session can feed several output paths. A concurrent
	// open for the same channel input can invalidate the first replacement.
	key := c.ID + "\x00" + providerSourceID(c, request) + "\x00" + request.ID + "\x00" + request.URL
	value, err, _ := s.pluginStreamOpen.Do(key, func() (any, error) {
		return opener(ctx, c, request)
	})
	if err != nil {
		return "", nil, err
	}
	opened := value.(OpenedStream)
	if !validHTTP(opened.URL) {
		return "", nil, core.ErrNotAvailable
	}
	if err := policy.checkRaw(ctx, opened.URL); err != nil {
		return "", nil, err
	}
	var renewAt time.Time
	if !opened.ExpiresAt.IsZero() {
		remaining := opened.ExpiresAt.Sub(s.clockNow())
		if remaining <= 0 {
			return "", nil, core.ErrNotAvailable
		}
		// Allow ordinary long sessions time to open the replacement while
		// leaving most of a short-lived URL's useful time for playback.
		renewAt = opened.ExpiresAt.Add(-min(30*time.Second, remaining/5))
	}
	for k, vals := range opened.Headers {
		for _, v := range vals {
			headers.Add(k, v)
		}
	}
	src.resolvedPolicy = &policy
	src.streamOpenURL, src.streamRenewAt = request.URL, renewAt
	return opened.URL, headers, nil
}

var errStreamDestination = fmt.Errorf("%w: stream destination is outside the plugin's network grants", core.ErrNotAvailable)

// streamURLPolicy is carried into playback so redirects and playlist
// resources use the same plugin identity as the initial stream URL.
type streamURLAuthorizer func(context.Context, string, *url.URL, func() bool) (context.Context, bool, error)

type streamURLPolicy struct {
	pluginID  string
	authorize streamURLAuthorizer
	allowCDN  func(context.Context, string) bool
}

func (p streamURLPolicy) authorizeURL(ctx context.Context, u *url.URL) (context.Context, bool, error) {
	if p.pluginID == "" {
		return ctx, false, nil
	}
	if p.authorize == nil || u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ctx, false, errStreamDestination
	}
	authorized, guarded, err := p.authorize(ctx, p.pluginID, u, func() bool {
		// The owner's Playback CDN domains cover http:// and https:// alike;
		// the grant only lifts the plugin's host list, never the public-only
		// transport (private, LAN and loopback stay blocked).
		return p.allowCDN != nil && p.allowCDN(ctx, u.Hostname())
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctx, false, err
		}
		var blocked interface{ BlockedHost() string }
		var grantable interface{ PlaybackCDNGrantable() bool }
		detail := Diagnose("stream_destination", errStreamDestination)
		if errors.As(err, &blocked) {
			detail.BlockedHost = blocked.BlockedHost()
		}
		detail.PlaybackCDN = errors.As(err, &grantable) && grantable.PlaybackCDNGrantable()
		return ctx, false, detail
	}
	return authorized, guarded, nil
}

func (p streamURLPolicy) checkRaw(ctx context.Context, raw string) error {
	if p.pluginID == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errStreamDestination
	}
	_, _, err = p.authorizeURL(ctx, u)
	return err
}

type streamURLTransport struct {
	policy        streamURLPolicy
	base, guarded http.RoundTripper
}

func (t streamURLTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, guarded, err := t.policy.authorizeURL(req.Context(), req.URL)
	if err != nil {
		return nil, err
	}
	if guarded {
		res, err := t.guarded.RoundTrip(req.WithContext(ctx))
		if errors.Is(err, safefetch.ErrBlocked) {
			detail := Diagnose("stream_destination", errStreamDestination)
			detail.BlockedHost = req.URL.Hostname()
			return res, detail
		}
		return res, err
	}
	return t.base.RoundTrip(req)
}

func (s *Service) applyStreamURLPolicy(client *http.Client, policy streamURLPolicy) {
	if policy.pluginID != "" {
		client.Transport = streamURLTransport{policy: policy, base: client.Transport, guarded: sourceUserAgentTransport{base: s.pluginStreamClient.Transport}}
	}
}

func livePluginID(raw string) string {
	if path, ok := strings.CutPrefix(strings.TrimSpace(raw), "plugin:"); ok {
		id, _, _ := strings.Cut(strings.TrimPrefix(path, "//"), "/")
		return id
	}
	return ""
}

func streamSourceOwner(c Channel, input StreamSource) string {
	if input.AuthSourceID != "" {
		return input.AuthSourceID
	}
	return c.SourceID
}

func (s *Service) streamPolicy(ctx context.Context, c Channel, input StreamSource) (streamURLPolicy, error) {
	if input.resolvedPolicy != nil {
		return *input.resolvedPolicy, nil
	}
	return s.loadStreamPolicy(ctx, c, input, false)
}

func (s *Service) loadStreamPolicy(ctx context.Context, c Channel, input StreamSource, requireOwner bool) (streamURLPolicy, error) {
	var pluginID string
	var allowCDN func(context.Context, string) bool
	if sourceID := streamSourceOwner(c, input); sourceID != "" {
		src, err := s.storedSourceByID(ctx, sourceID)
		if err != nil {
			if requireOwner {
				return streamURLPolicy{}, core.ErrNotAvailable
			}
			if !errors.Is(err, core.ErrNotFound) {
				return streamURLPolicy{}, err
			}
		}
		if src.Disabled {
			return streamURLPolicy{}, core.ErrNotAvailable
		}
		pluginID = sourcePluginID(src)
		if inputPlugin := livePluginID(input.URL); pluginID != "" && (inputPlugin == "" || inputPlugin == pluginID) {
			allowCDN = func(ctx context.Context, host string) bool {
				return s.sourceAllowsPlaybackHost(ctx, sourceID, pluginID, host)
			}
		}
	}
	if pluginID == "" {
		pluginID = livePluginID(input.URL)
		for _, original := range c.StreamSources {
			if pluginID == "" && original.ID == input.ID {
				pluginID = livePluginID(original.URL)
			}
		}
	}
	if pluginID == "" {
		return streamURLPolicy{}, nil
	}
	r := s.kindRegistry()
	r.mu.RLock()
	authorize := r.streamAuthorize
	r.mu.RUnlock()
	return streamURLPolicy{pluginID: pluginID, authorize: authorize, allowCDN: allowCDN}, nil
}

var errSilentInput = errors.New("live input has no audio")

func liveInputHasAudio(info *core.MediaInfo) bool {
	if info != nil {
		for _, st := range info.Streams {
			if st.Type == "audio" {
				return true
			}
		}
	}
	return false
}

// startIPTV selects one input per viewing session. Probing stays bounded so a
// dead primary fails fast enough to leave budget for backups; once an input
// answers its probe, post-probe stream startup receives its own bounded
// budget. It never substitutes another provider's bytes, keys or media
// sequence into the active HLS resource map.
func (s *Service) startIPTV(ctx context.Context, ss *session, relaySeed *steadyLink) error {
	c := ss.info.Channel
	if !ss.ephemeral {
		if err := normalizeStreamSources(&c); err != nil {
			return err
		}
	}
	var candidates []StreamSource
	var earliestRetry time.Time
	for _, src := range c.StreamSources {
		if !src.Enabled || !s.autoDonorActive(src.AutoFrom) {
			continue
		}
		retry := s.sourceStatus(c.ID, src).RetryAfter
		if retry.After(s.o.Now()) {
			if earliestRetry.IsZero() || retry.Before(earliestRetry) {
				earliestRetry = retry
			}
			continue
		}
		candidates = append(candidates, src)
	}
	// Fresh tunes retry the configured primary once its cooldown expires.
	// Only automatic backups without an owner-defined order are ranked by
	// learned health.
	if !ss.ephemeral && !c.OwnerStreamSources {
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if a.AutoFrom == "" || b.AutoFrom == "" {
				return a.AutoFrom == "" && b.AutoFrom != ""
			}
			return s.compareRuntimeAutoBackups(c, a, b) < 0
		})
	}
	var last error = core.ErrNotAvailable
	var firstOpeningError error
	var failures []TuneInputFailure
	if len(candidates) == 0 && !earliestRetry.IsZero() {
		return &TuneError{Code: "source_cooldown", Stage: "source_selection", RetryAfter: earliestRetry.Sub(s.o.Now()), cause: core.ErrNotAvailable}
	}
	remaining := iptvProbeBudget
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(remaining, max(time.Until(deadline), 0))
	}
	primaryCount := len(candidates)
	for index := 0; index < len(candidates); index++ {
		src := candidates[index]
		if relaySeed != nil && (index > 0 || src.ID != relaySeed.src.ID) {
			// Give different candidates the full provider capacity.
			relaySeed.close(s)
			relaySeed = nil
		}
		started := time.Now()
		log := s.sessionLog(ss).With("input", src.ID, "attempt", index+1, "candidates", len(candidates))
		log.Debug("live source attempt started")
		if err := ctx.Err(); err != nil {
			return err
		}
		// Share the remaining connect/sniff budget among untried inputs. Fast
		// failures leave their unused time for the next candidate.
		connectBudget := remaining / time.Duration(len(candidates)-index)
		resolveCtx, stopResolve := context.WithTimeout(ctx, connectBudget)
		resolveStarted := time.Now()
		resolvedURL, resolvedRawHdrs, headers, err := s.resolveSessionSource(resolveCtx, ss, c, &src)
		resolveElapsed := time.Since(resolveStarted)
		stopResolve()
		if err != nil {
			remaining = max(remaining-min(resolveElapsed, connectBudget), 0)
			last = Diagnose("source_resolve", err)
			failures = append(failures, inputFailure(src.ID, last))
			log.Warn("live source resolve failed", append(Diagnose("source_resolve", err).LogAttrs(), "elapsed", time.Since(started))...)
			if !errors.Is(ctx.Err(), context.Canceled) {
				s.recordSourceHealth(c.ID, src, err, false)
			}
			continue
		}
		sniffBudget := max(connectBudget-resolveElapsed, 0)
		probeBudget := max(remaining-resolveElapsed, 0)
		if len(candidates) > 1 {
			probeBudget = min(max(sniffBudget, steadyProbeBudget-resolveElapsed), max(iptvProbeBudget-resolveElapsed, 0))
			if deadline, ok := ctx.Deadline(); ok {
				probeBudget = min(probeBudget, max(time.Until(deadline), 0))
			}
		}
		grantSrc := src
		grantSrc.URL = resolvedURL
		grantSrc.Headers = resolvedRawHdrs
		if relaySeed != nil && (relaySeed.ss.inputURL != resolvedURL || !reflect.DeepEqual(relaySeed.ss.inputHeaders, headers)) {
			relaySeed.close(s)
			relaySeed = nil
		}
		ss.inputURL, ss.inputSource = resolvedURL, grantSrc
		ss.inputHeaders = headers.Clone()
		ss.setSniffedManifest(nil)
		ss.info.MediaInfo, ss.relayInfo = nil, nil
		ss.startDeadline = time.Time{}
		// ffmpeg and ffprobe read this input through a loopback grant, never
		// with the provider URL or headers on their command line.
		var spent, openingWait time.Duration
		admissionStarted := time.Now()
		err = s.withProviderCapacity(ctx, c, src, func(admitCtx context.Context) error {
			return s.grantInputForContext(admitCtx, ss, grantSrc, headers, true, s.latencyPolicy().TargetLatency())
		})
		// Provider pacing and slot contention have their own budgets.
		if err == nil {
			_, err = s.paceSessionInput(ctx, ss)
		}
		admissionElapsed := time.Since(admissionStarted)
		if err == nil {
			probeStarted := time.Now()
			err = s.startIPTVSource(ctx, ss, sniffBudget, probeBudget, primaryCount > 1 && index < primaryCount, primaryCount == 1)
			spent = time.Since(probeStarted)
			if err == nil {
				openingStarted := time.Now()
				err = s.awaitOwnedStart(ctx, ss)
				openingWait = time.Since(openingStarted)
			}
		}
		relaySeed.close(s)
		relaySeed = nil
		remaining = max(remaining-min(resolveElapsed+spent, connectBudget), 0)
		if err == nil {
			if ss.owned != nil && ss.owned.relay == nil {
				// The passthrough producer owns the input now. A viewer's
				// original probe must not pin it after producer failover.
				s.revokeInput(ss)
			}
			ss.info.ActiveSourceID = src.ID
			if serving := ss.servingProviderLocked(); serving != nil && serving.active.sourceID != "" {
				ss.info.ActiveSourceID = serving.active.sourceID
			}
			if ss.info.ActiveSourceID == src.ID {
				s.recordSourceHealth(c.ID, src, nil, false)
				s.rememberTuneFacts(ss)
			}
			readyAttrs := []any{"elapsed", time.Since(started), "resolve", resolveElapsed, "admission_and_pacing", admissionElapsed, "prepare_input_and_output", spent, "opening_window_wait", openingWait}
			if index > 0 {
				readyAttrs = append(readyAttrs, "from", candidates[0].ID, "to", src.ID)
				readyAttrs = append(readyAttrs, s.duplicateFailoverLogAttrs(c, candidates[0], src)...)
			}
			log.Info("live source ready", readyAttrs...)
			return nil
		}
		ss.owned.close()
		ss.owned = nil
		s.revokeInput(ss)
		if errors.Is(err, errSilentInput) {
			// Retry silent inputs only after every original candidate. No health
			// penalty: they remain usable when all audible inputs are down.
			candidates = append(candidates, src)
			log.Info("live silent source deferred", "reason", "trying other candidates before silent fallback")
			continue
		}
		attempt := Diagnose("source_start", err)
		if firstOpeningError == nil {
			firstOpeningError = attempt.ownerCause
		}
		last = attempt
		failures = append(failures, inputFailure(src.ID, last))
		if !errors.Is(ctx.Err(), context.Canceled) {
			s.recordSourceHealth(c.ID, src, err, false)
		}
		health := s.sourceStatus(c.ID, src)
		attrs := append(Diagnose("source_start", err).LogAttrs(), "elapsed", time.Since(started), "next_candidate", index+1 < len(candidates), "cooldown_until", health.RetryAfter)
		if errors.Is(err, context.Canceled) {
			log.Debug("live source attempt cancelled", attrs...)
		} else {
			log.Warn("live source attempt failed", attrs...)
		}
	}
	detail := *Diagnose("source_start", last)
	if firstOpeningError != nil {
		detail.ownerCause = firstOpeningError
	}
	detail.Inputs = failures
	return &detail
}

func (s *Service) channelSourceEnabled(ctx context.Context, id string) bool {
	if id == "" {
		return true
	}
	if sources, ok := ctx.Value(exportSourcesKey{}).(map[string]authEntry); ok {
		entry, exists := sources[id]
		return exists && !entry.disabled
	}
	src, err := s.storedSourceByID(ctx, id)
	return err == nil && !src.Disabled
}
