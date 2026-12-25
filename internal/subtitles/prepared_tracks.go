package subtitles

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type subtitleSearchOnlyKey struct{}
type preparedSourceLifetimeKey struct{}

const preparedTrackRetryDelay = 15 * time.Second
const preparedTrackFetchTimeout = 15 * time.Second

// PreparedTrackSource identifies a concrete copy, including the file revision
// when it has already opened. Neither field is a client-supplied URL.
type PreparedTrackSource struct {
	ReleaseID, Revision string
	Size                int64
}

type preparedTrackLookupKey struct {
	title               core.RatingKey
	copy, release, lang string
	prefs               Preferences
	size                int64
	providerGeneration  uint64
}

type preparedTrackLookup struct {
	done      chan struct{}
	began     time.Time
	until     time.Time
	waitUntil time.Time // the first play response's deadline
	candidate *Candidate
	offered   *Candidate  // the match an offer's ID names, when candidate replaced it
	others    []Candidate // the next matches, in order
	settled   bool
}

type preparedTrackOffer struct {
	key    preparedTrackLookupKey
	viewer int64
	source PreparedTrackSource
	match  Candidate
	others []Candidate
	title  core.Title
	until  time.Time
}

type preparedTrackAttempt struct {
	playID, offerID string
}

type preparedTrackFetch struct {
	viewer int64
	fileID string
}

type preparedTrackRead struct {
	done  chan struct{}
	until time.Time
}

type preparedTracks struct {
	mu       sync.Mutex
	lookups  map[preparedTrackLookupKey]*preparedTrackLookup
	offers   map[string]preparedTrackOffer
	attempts map[preparedTrackAttempt]*preparedTrackRead
	fetches  map[preparedTrackFetch]*preparedTrackRead
	workers  int
}

// IsPreparedTrack identifies a provider offer whose bytes are obtained only
// by the authenticated subtitle stream request.
func IsPreparedTrack(id string) bool { return core.IsPreparedSourceTrack(id) }

// WithPreparedSourceLifetime authorizes a fetch to spend only while its
// original source is live. Once spent, the bounded worker can finish caching
// the file for another authorized request.
func WithPreparedSourceLifetime(ctx, source context.Context) context.Context {
	return context.WithValue(ctx, preparedSourceLifetimeKey{}, source)
}

// PrepareTracks searches for missing preferred languages without fetching a
// subtitle file or reserving any download quota. A zero deadline makes the
// caller a cache reader after it has started or joined the bounded search.
func (s *Service) PrepareTracks(ctx context.Context, start func(func(context.Context)) bool, budget *AutomaticBudget, p AutomaticPlayback, src PreparedTrackSource, deadline time.Time) []core.StreamInfo {
	if s == nil || s.dir == "" || ctx.Err() != nil || p.Title == nil || !s.Enabled() || start == nil {
		return nil
	}
	if src.ReleaseID == "" && src.Revision == "" {
		return nil
	}
	langs := NeededAutomaticLanguages(p)
	if len(langs) == 0 {
		return nil
	}
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, StartupSearchDeadline(deadline, p.RequestedAt, time.Now()))
		defer cancel()
	}
	var tracks []core.StreamInfo
	for _, lang := range langs {
		key := s.preparedLookupKey(p, src, lang)
		lookup := s.prepareTrackLookup(start, budget, p, key)
		if lookup == nil {
			continue
		}
		if p.Searching != nil {
			p.Searching(lookup.began)
		}
		if deadline.IsZero() {
			select {
			case <-lookup.done:
			default:
				continue
			}
		} else {
			wait := ctx
			if p.Foreground {
				var cancel context.CancelFunc
				wait, cancel = context.WithDeadline(ctx, s.prepared.responseDeadline(lookup, StartupSearchDeadline(deadline, p.RequestedAt, lookup.began)))
				defer cancel()
			}
			select {
			case <-lookup.done:
			default:
				select {
				case <-lookup.done:
				case <-wait.Done():
					return tracks
				}
			}
		}
		if lookup.candidate != nil && ctx.Err() == nil {
			if track, ok := s.preparedTrack(key, lookup, p.Title, p.Viewer, src); ok {
				tracks = append(tracks, track)
			}
		}
	}
	return tracks
}

// PreparedSearchOutcome says why PrepareTracks has no offer in lang.
func (s *Service) PreparedSearchOutcome(p AutomaticPlayback, src PreparedTrackSource, lang string) string {
	key := s.preparedLookupKey(p, src, lang)
	t := &s.prepared
	t.mu.Lock()
	defer t.mu.Unlock()
	switch lookup := t.lookups[key]; {
	case lookup == nil:
		return "search_slots_full"
	case lookup.until.IsZero():
		return "search_still_running"
	case !lookup.settled:
		return "search_failed"
	}
	return "no_match_at_start"
}

const (
	startupSearchTime  = 2 * time.Second
	startupLongestWait = 5500 * time.Millisecond
)

// StartupSearchDeadline gives a subtitle search that began late in a Play its
// time to answer, but never holds the Play for longer than startupLongestWait.
func StartupSearchDeadline(deadline, requested, began time.Time) time.Time {
	if requested.IsZero() || began.IsZero() {
		return deadline
	}
	answer, last := began.Add(startupSearchTime), requested.Add(startupLongestWait)
	if answer.After(last) {
		answer = last
	}
	if answer.After(deadline) {
		return answer
	}
	return deadline
}

// responseDeadline keeps a slow search from delaying one Play twice, once in
// its queue request and again in its decision.
func (t *preparedTracks) responseDeadline(lookup *preparedTrackLookup, deadline time.Time) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if lookup.waitUntil.IsZero() {
		lookup.waitUntil = deadline
	}
	if lookup.waitUntil.Before(deadline) {
		return lookup.waitUntil
	}
	return deadline
}

func (s *Service) preparedLookupKey(p AutomaticPlayback, src PreparedTrackSource, lang string) preparedTrackLookupKey {
	copyID := src.ReleaseID
	if copyID == "" {
		copyID = src.Revision
	}
	return preparedTrackLookupKey{title: p.Title.Key, copy: copyID, release: p.Release, lang: lang,
		prefs: p.Preferences, size: src.Size, providerGeneration: s.preparedProviderGeneration()}
}

// SearchNeedsFile reports whether a needed language has a provider that
// PrepareTracks does not ask: NapiProjekt matches a hash of the opened file and
// answers with the subtitle itself.
func (s *Service) SearchNeedsFile(p AutomaticPlayback) bool {
	return slices.ContainsFunc(NeededAutomaticLanguages(p), s.searchNeedsFile)
}

// searchNeedsFile follows the owner's provider list, as searchProviders does.
func (s *Service) searchNeedsFile(lang string) bool {
	return s.NapiProjektEnabled() && matchesSearchLanguages(lang, "pl") &&
		slices.ContainsFunc(s.providerList(), func(p config.SubtitleProvider) bool { return p.Kind == config.SubtitleProviderNapiProjekt })
}

func (s *Service) preparedTrackMiss(p AutomaticPlayback, src PreparedTrackSource, lang string) bool {
	if src.ReleaseID == "" && src.Revision == "" || s.searchNeedsFile(lang) {
		return false
	}
	key := s.preparedLookupKey(p, src, lang)
	t := &s.prepared
	t.mu.Lock()
	defer t.mu.Unlock()
	lookup := t.lookups[key]
	return lookup != nil && lookup.settled && lookup.candidate == nil && s.now().Before(lookup.until)
}

func (s *Service) preparedAutomaticTrack(ctx context.Context, p AutomaticPlayback, src PreparedTrackSource, lang string) (core.StreamInfo, bool) {
	if src.ReleaseID == "" && src.Revision == "" {
		return core.StreamInfo{}, false
	}
	key := s.preparedLookupKey(p, src, lang)
	t := &s.prepared
	t.mu.Lock()
	lookup := t.lookups[key]
	valid := lookup != nil && (lookup.until.IsZero() || s.now().Before(lookup.until))
	t.mu.Unlock()
	if !valid {
		return core.StreamInfo{}, false
	}
	select {
	case <-lookup.done:
	case <-ctx.Done():
		return core.StreamInfo{}, false
	}
	if lookup.candidate == nil || s.preparedProviderGeneration() != key.providerGeneration {
		return core.StreamInfo{}, false
	}
	return s.preparedTrack(key, lookup, p.Title, p.Viewer, src)
}

func (s *Service) preparedProviderGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configGeneration
}

// WithoutMaterializedPreparedTracks prevents a lazy match from returning as a
// second track under its cache file's ID after the first fetch has completed.
func (s *Service) WithoutMaterializedPreparedTracks(p AutomaticPlayback, src PreparedTrackSource) []core.StreamInfo {
	if p.Title == nil {
		return p.Streams
	}
	known := p.Streams
	p.Streams = nil
	t := &s.prepared
	var duplicates map[string]bool
	for _, lang := range NeededAutomaticLanguages(p) {
		key := s.preparedLookupKey(p, src, lang)
		t.mu.Lock()
		if lookup := t.lookups[key]; lookup != nil && lookup.candidate != nil && s.now().Before(lookup.until) {
			if duplicates == nil {
				duplicates = make(map[string]bool)
			}
			duplicates[URLPrefix+cacheID(p.Title, lookup.candidate.languageMatch.actual, lookup.candidate.FileID)] = true
		}
		t.mu.Unlock()
	}
	filtered := make([]core.StreamInfo, 0, len(known))
	for _, st := range known {
		if !IsPreparedTrack(st.ExternalURL) && !duplicates[st.ExternalURL] {
			filtered = append(filtered, st)
		}
	}
	return filtered
}

func (s *Service) prepareTrackLookup(start func(func(context.Context)) bool, budget *AutomaticBudget, p AutomaticPlayback, key preparedTrackLookupKey) *preparedTrackLookup {
	t := &s.prepared
	now := s.now()
	t.mu.Lock()
	if lookup := t.lookups[key]; lookup != nil && (lookup.until.IsZero() || now.Before(lookup.until)) {
		t.mu.Unlock()
		return lookup
	}
	if t.workers >= 4 {
		t.mu.Unlock()
		return nil
	}
	if t.lookups == nil {
		t.lookups = make(map[preparedTrackLookupKey]*preparedTrackLookup)
	}
	if len(t.lookups) >= maxOffers {
		for k, lookup := range t.lookups {
			if !lookup.until.IsZero() && !now.Before(lookup.until) {
				delete(t.lookups, k)
			}
		}
		if len(t.lookups) >= maxOffers {
			t.mu.Unlock()
			return nil
		}
	}
	lookup := &preparedTrackLookup{done: make(chan struct{}), began: time.Now()}
	t.lookups[key] = lookup
	t.workers++
	t.mu.Unlock()
	title := *p.Title
	if !start(func(parent context.Context) {
		var candidate *Candidate
		var others []Candidate
		ttl := preparedTrackRetryDelay
		settled := false
		defer func() {
			t.mu.Lock()
			t.workers--
			if lookup.until.IsZero() {
				lookup.candidate, lookup.others, lookup.until = candidate, others, s.now().Add(ttl)
				lookup.settled = settled
				close(lookup.done)
			}
			t.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.WithValue(parent, automaticHTTPKey{}, budget), 15*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, subtitleSearchOnlyKey{}, true)
		ctx = context.WithValue(ctx, automaticTerminalPauseKey{}, func() {
			// A lone provider's 429 leaves no possible match. The worker
			// still holds its slot while the durable pause is written.
			t.mu.Lock()
			lookup.until = s.now().Add(preparedTrackRetryDelay)
			close(lookup.done)
			t.mu.Unlock()
		})
		hash, size := s.lookupVideoHash(&title, p.Release)
		candidates, err := s.searchProviders(ctx, &title, key.lang, p.Release, hash, size)
		if err == nil && ctx.Err() == nil && s.preparedProviderGeneration() == key.providerGeneration {
			candidate, _ = automaticCandidate(p.Release, key.lang, p.Preferences, candidates)
			for last := candidate; last != nil && len(others) < maxAutomaticFiles-1; {
				candidates = withoutFailedCandidate(candidates, *last)
				if last, _ = automaticCandidate(p.Release, key.lang, p.Preferences, candidates); last != nil {
					others = append(others, *last)
				}
			}
			ttl = offerTTL
			settled = true
		}
	}) {
		t.mu.Lock()
		delete(t.lookups, key)
		t.workers--
		close(lookup.done)
		t.mu.Unlock()
	}
	return lookup
}

func (s *Service) preparedTrack(key preparedTrackLookupKey, lookup *preparedTrackLookup, title *core.Title, viewer int64, src PreparedTrackSource) (core.StreamInfo, bool) {
	match, named := *lookup.candidate, lookup.candidate
	if lookup.offered != nil {
		named = lookup.offered
	}
	raw, _ := json.Marshal([]any{key.title, viewer, key.copy, key.release, key.lang, named.FileID, named.ProviderID})
	wire := fmt.Sprintf("%s%x", core.PreparedSubtitleURLPrefix, sha256.Sum256(raw))
	id := preparedOfferID(wire, src.Revision, key.providerGeneration)
	t := &s.prepared
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.offers == nil {
		t.offers = make(map[string]preparedTrackOffer)
	}
	if len(t.offers)+2 > maxOffers {
		for id, offer := range t.offers {
			if !s.now().Before(offer.until) {
				delete(t.offers, id)
			}
		}
		needed := len(t.offers)
		for _, ref := range []string{wire, id} {
			if _, exists := t.offers[ref]; !exists {
				needed++
			}
		}
		if needed > maxOffers {
			return core.StreamInfo{}, false
		}
	}
	offer := preparedTrackOffer{key: key, viewer: viewer, source: src, match: match, others: lookup.others, title: *title, until: lookup.until}
	t.offers[id] = offer
	if prior := t.offers[wire]; src.Revision != "" || prior.source.Revision == "" ||
		prior.key.providerGeneration != key.providerGeneration || !s.now().Before(prior.until) {
		t.offers[wire] = offer
	}
	st := sidecarStream(0, match.languageMatch.actual, selection{ProviderTitle: match.Provider, ID: strings.TrimPrefix(id, URLPrefix), Release: match.Release, Forced: match.Forced, SDH: match.HearingImp})
	st.PreparedSubtitleCacheURL = URLPrefix + cacheID(title, match.languageMatch.actual, match.FileID)
	return st, true
}

func preparedOfferID(wire, revision string, generation uint64) string {
	raw, _ := json.Marshal([]any{revision, generation})
	return fmt.Sprintf("%s.%x", wire, sha256.Sum256(raw))
}

// OpenPreparedTrack may be called only for a currently authorized playback.
// Join an already selected track's fetch, or start the same fetch on demand.
func (s *Service) OpenPreparedTrack(ctx context.Context, start func(func(context.Context)) bool, budget *AutomaticBudget, viewer int64, title core.RatingKey, playID string, src PreparedTrackSource, id, format string) (io.ReadCloser, string, error) {
	if format != "vtt" && format != "srt" {
		return nil, "", core.ErrNotFound
	}
	fileID, ready, gen, err := s.beginPreparedTrackFetch(ctx, start, budget, viewer, title, playID, src, id)
	if err != nil {
		return nil, "", err
	}
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return emptyPreparedTrack(format)
		}
		// Another match may have replaced the file that failed.
		s.prepared.mu.Lock()
		if entry, ok := s.prepared.matchOffer(viewer, title, src, id, gen, s.now()); ok {
			fileID = entry.fileID()
		}
		s.prepared.mu.Unlock()
	}
	if ctx.Err() == nil && s.preparedProviderGeneration() == gen && s.cached(fileID, "srt") && s.cached(fileID, "vtt") {
		return s.OpenFormatAtStart(fileID, format, src.ReleaseID)
	}
	return emptyPreparedTrack(format)
}

// StartPreparedTrack begins the optional fetch for a track selected by a
// currently authorized Play. It uses the same attempt as a later stream GET.
func (s *Service) StartPreparedTrack(ctx context.Context, start func(func(context.Context)) bool, budget *AutomaticBudget, viewer int64, title core.RatingKey, playID string, src PreparedTrackSource, id string) {
	_, _, _, _ = s.beginPreparedTrackFetch(ctx, start, budget, viewer, title, playID, src, id)
}

func (s *Service) beginPreparedTrackFetch(ctx context.Context, start func(func(context.Context)) bool, budget *AutomaticBudget, viewer int64, title core.RatingKey, playID string, src PreparedTrackSource, id string) (string, <-chan struct{}, uint64, error) {
	if playID == "" || !IsPreparedTrack(id) {
		return "", nil, 0, core.ErrNotFound
	}
	t := &s.prepared
	now := s.now()
	gen := s.preparedProviderGeneration()
	t.mu.Lock()
	wire := core.PreparedSubtitleWireKey(id)
	entry, ok := t.matchOffer(viewer, title, src, id, gen, now)
	if !ok {
		t.mu.Unlock()
		return "", nil, 0, core.ErrNotFound
	}
	fileID := entry.fileID()
	fetch := preparedTrackFetch{viewer, fileID}
	attempt := preparedTrackAttempt{playID, preparedOfferID(wire, src.Revision, gen)}
	read := t.fetches[fetch]
	if read == nil {
		read = t.attempts[attempt]
	}
	var leader bool
	if read == nil && start != nil && ctx.Err() == nil {
		if t.attempts == nil {
			t.attempts = make(map[preparedTrackAttempt]*preparedTrackRead)
		}
		if len(t.attempts) >= maxOffers {
			for k, prior := range t.attempts {
				if !now.Before(prior.until) {
					select {
					case <-prior.done:
						delete(t.attempts, k)
					default:
					}
				}
			}
		}
		if len(t.attempts) < maxOffers {
			read = &preparedTrackRead{done: make(chan struct{}), until: entry.until}
			t.attempts[attempt] = read
			if t.fetches == nil {
				t.fetches = make(map[preparedTrackFetch]*preparedTrackRead)
			}
			t.fetches[fetch] = read
			leader = true
		}
	}
	t.mu.Unlock()
	finish := func() {
		t.mu.Lock()
		delete(t.fetches, fetch)
		close(read.done)
		t.mu.Unlock()
	}
	if s.cached(fileID, "srt") && s.cached(fileID, "vtt") {
		if leader {
			s.recordPreparedSelection(entry, fileID)
			finish()
		}
		return fileID, nil, gen, nil
	}
	if leader {
		if !start(func(parent context.Context) {
			defer finish()
			fetchCtx, cancel := context.WithTimeout(context.WithValue(parent, automaticHTTPKey{}, budget), preparedTrackFetchTimeout)
			defer cancel()
			if fetchCtx.Err() == nil && s.preparedProviderGeneration() == gen {
				s.fetchPreparedTrack(fetchCtx, budget, entry, fileID)
			}
		}) {
			finish()
		}
	}
	if read != nil {
		return fileID, read.done, gen, nil
	}
	return fileID, nil, gen, nil
}

func (s *Service) MatchesPreparedTrack(viewer int64, title core.RatingKey, src PreparedTrackSource, id string) bool {
	gen := s.preparedProviderGeneration()
	t := &s.prepared
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.matchOffer(viewer, title, src, id, gen, s.now())
	return ok
}

// CanSelectPreparedTrack checks that the offered cues are cached, already
// being fetched for this play, or still eligible for their one download.
func (s *Service) CanSelectPreparedTrack(ctx context.Context, budget *AutomaticBudget, viewer int64, title core.RatingKey, playID string, src PreparedTrackSource, id string) bool {
	gen := s.preparedProviderGeneration()
	now := s.now()
	t := &s.prepared
	t.mu.Lock()
	entry, ok := t.matchOffer(viewer, title, src, id, gen, now)
	if !ok {
		t.mu.Unlock()
		return false
	}
	fileID := entry.fileID()
	attempt := t.fetches[preparedTrackFetch{viewer, fileID}]
	if attempt == nil {
		attempt = t.attempts[preparedTrackAttempt{playID, preparedOfferID(core.PreparedSubtitleWireKey(id), src.Revision, gen)}]
	}
	t.mu.Unlock()
	if s.cached(fileID, "srt") && s.cached(fileID, "vtt") {
		return true
	}
	if attempt != nil {
		select {
		case <-attempt.done:
			// A successful worker can finish between the first cache
			// check and observing its completion.
			return s.cached(fileID, "srt") && s.cached(fileID, "vtt")
		default:
			return true
		}
	}
	return budget.canStartPreparedDownload(ctx, viewer, title, entry.key.lang, now, entry.match.ProviderID == "opensubtitles")
}

func (t *preparedTracks) matchOffer(viewer int64, title core.RatingKey, src PreparedTrackSource, id string, gen uint64, now time.Time) (preparedTrackOffer, bool) {
	entry, ok := t.offers[id]
	if core.PreparedSubtitleWireKey(id) == id && src.Revision != "" {
		if exact, found := t.offers[preparedOfferID(id, src.Revision, gen)]; found {
			entry, ok = exact, true
		}
	}
	matches := src.ReleaseID != "" && src.ReleaseID == entry.source.ReleaseID &&
		(entry.source.Size == 0 || src.Size == entry.source.Size)
	if entry.source.Revision != "" {
		matches = src.Revision == entry.source.Revision
	}
	return entry, ok && entry.viewer == viewer && entry.key.title == title && matches &&
		entry.key.providerGeneration == gen
}

func (o preparedTrackOffer) fileID() string {
	return cacheID(&o.title, o.match.languageMatch.actual, o.match.FileID)
}

// replaceMatch points an offer whose file failed at the match fetched instead.
// The app keeps the offer's address.
func (t *preparedTracks) replaceMatch(failed preparedTrackOffer, match Candidate) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, offer := range t.offers {
		if offer.key == failed.key && offer.match.FileID == failed.match.FileID && offer.match.ProviderID == failed.match.ProviderID {
			offer.match, offer.others = match, nil
			t.offers[id] = offer
		}
	}
	// Readers hold the old lookup without the lock, so it is replaced whole.
	if old := t.lookups[failed.key]; old != nil && old.candidate != nil && old.candidate.FileID == failed.match.FileID {
		named := old.offered
		if named == nil {
			named = old.candidate
		}
		t.lookups[failed.key] = &preparedTrackLookup{done: old.done, began: old.began, until: old.until, waitUntil: old.waitUntil, candidate: &match, offered: named, settled: old.settled}
	}
}

func (s *Service) recordPreparedSelection(entry preparedTrackOffer, fileID string) {
	hash, _ := s.lookupVideoHash(&entry.title, entry.key.release)
	// NapiProjekt's subtitle for this very file may have arrived meanwhile.
	if sel, ok := s.loadSelection(&entry.title, entry.key.lang, subtitleCacheRelease(entry.key.release, hash), entry.key.prefs); ok && sel.ProviderTitle == napiprojektTitle {
		return
	}
	if _, err := s.recordAutomaticSelection(&entry.title, entry.key.lang, subtitleCacheRelease(entry.key.release, hash), entry.key.prefs, entry.match, fileID); err != nil {
		s.log.Warn("subtitle selection not stored", "key", entry.key.title, "error", err)
	}
}

func (s *Service) fetchPreparedTrack(ctx context.Context, budget *AutomaticBudget, entry preparedTrackOffer, fileID string) {
	if s.cached(fileID, "srt") && s.cached(fileID, "vtt") {
		s.recordPreparedSelection(entry, fileID)
		return
	}
	spendCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if source, _ := ctx.Value(preparedSourceLifetimeKey{}).(context.Context); source != nil {
		defer context.AfterFunc(source, cancel)()
		if source.Err() != nil {
			return
		}
	}
	a, ok, err := budget.Begin(spendCtx, entry.viewer, entry.key.title, entry.key.lang, s.now())
	if err != nil || !ok {
		s.log.Info("automatic subtitle", "viewer", entry.viewer, "key", entry.key.title, "language", entry.key.lang, "status", "reservation_or_backoff")
		return
	}
	spent, err := budget.Spend(spendCtx, a, s.now(), entry.match.ProviderID == "opensubtitles")
	if err != nil || !spent {
		s.log.Info("automatic subtitle", "viewer", entry.viewer, "key", entry.key.title, "language", entry.key.lang, "status", "error")
		_ = budget.Finish(ctx, a, "error")
		return
	}
	var failed []error
	for i, match := range append([]Candidate{entry.match}, entry.others...) {
		if i > 0 {
			if budget.fallbackPaused(ctx, match, s.now()) {
				continue
			}
			fileID = cacheID(&entry.title, match.languageMatch.actual, match.FileID)
		}
		work, err := s.pickPluginSubtitle(ctx, &entry.title, match)
		if err == nil {
			_, err = s.fetchAndCache(work, fileID, match, entry.key.title)
		}
		if err == nil {
			if i > 0 {
				s.prepared.replaceMatch(entry, match)
			}
			entry.match = match
			s.recordPreparedSelection(entry, fileID)
			s.log.Info("automatic subtitle", "viewer", entry.viewer, "key", entry.key.title, "language", entry.key.lang, "status", "attached")
			_ = budget.Finish(ctx, a, "attached")
			return
		}
		s.warnAutomaticFailure(entry.viewer, entry.key.title, entry.key.lang, &match, err)
		failed = append(failed, err)
		if ctx.Err() != nil {
			break
		}
	}
	s.settleAutomaticDownload(ctx, budget, a, settledFailure(failed))
}

func emptyPreparedTrack(format string) (io.ReadCloser, string, error) {
	if format == "vtt" {
		return io.NopCloser(strings.NewReader("WEBVTT\n\n")), format, nil
	}
	return io.NopCloser(strings.NewReader("")), format, nil
}
