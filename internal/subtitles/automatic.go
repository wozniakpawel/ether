package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// AutomaticPlayback is a detached, effective preference snapshot supplied by
// the authenticated session coordinator. SelectedAudio must be the language of
// the stream actually selected, never inferred from the title's language.
type AutomaticPlayback struct {
	Title                      *core.Title
	Viewer                     int64
	Playing, Manual, AtStart   bool
	Remembered                 *trackprefs.Choice
	Languages, UnderstoodAudio []string
	SelectedAudio              string
	Preferences                Preferences
	Streams                    []core.StreamInfo
	Release                    string
	// Foreground marks a play response that waits for the lookup. The queue
	// and the decision of one Play share a single allowance per lookup.
	Foreground  bool
	RequestedAt time.Time // when that Play arrived
	// Searching reports when the search that a Play waits for has begun.
	Searching func(began time.Time)
}

// NeededAutomaticLanguages is conservative when playback or language evidence is
// unknown. A remembered language takes precedence over
// configured preferences. Suitable embedded tracks cover their language
// without consuming quota.
func NeededAutomaticLanguages(p AutomaticPlayback) []string {
	languages, _ := automaticLanguages(p)
	return languages
}

func automaticLanguages(p AutomaticPlayback) ([]string, string) {
	switch {
	case p.Manual:
		return nil, "manual_selection"
	case p.Remembered != nil && p.Remembered.Off:
		return nil, "remembered_off"
	case !p.Playing:
		return nil, "not_playing"
	case p.Title == nil:
		return nil, "missing_title"
	case p.Viewer <= 0:
		return nil, "invalid_viewer"
	case p.AtStart && p.Preferences.Mode != "always":
		return nil, "startup_mode_not_always"
	case p.Release == "":
		return nil, "unknown_release"
	case p.Remembered == nil && len(p.Languages) == 0:
		return nil, "no_preferred_languages"
	}
	switch p.Preferences.Mode {
	case "always":
	case "foreign-only":
		if langtag.Normalize(p.SelectedAudio) == "" {
			return nil, "unknown_selected_audio_language"
		}
		if len(p.UnderstoodAudio) == 0 {
			return nil, "no_understood_audio_languages"
		}
		for _, lang := range p.UnderstoodAudio {
			if langtag.MatchTier(lang, p.SelectedAudio) > 0 {
				return nil, "selected_audio_language_understood"
			}
		}
	case "off":
		return nil, "subtitle_mode_off"
	case "forced-only":
		return nil, "subtitle_mode_forced_only"
	default:
		return nil, "unsupported_subtitle_mode"
	}
	if p.Preferences.Style == "forced" {
		return nil, "forced_subtitle_style"
	}
	wanted := p.Languages
	if p.Remembered != nil {
		language := langtag.Normalize(p.Remembered.Language)
		if language == "" {
			return nil, "remembered_language_unknown"
		}
		wanted = []string{language}
	}
	first := slices.IndexFunc(wanted, func(language string) bool { return langtag.Normalize(language) != "" })
	if first < 0 {
		return nil, "no_valid_preferred_language"
	}
	if p.AtStart {
		wanted = wanted[first : first+1]
	}
	var text []core.StreamInfo
	for _, stream := range p.Streams {
		if stream.Type != "subtitle" {
			continue
		}
		switch strings.ToLower(stream.Codec) {
		case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "microdvd", "subviewer", "jacosub", "sami", "realtext", "stl", "ttml":
			text = append(text, stream)
		}
	}
	missing := missingForPreferences(&core.User{SubtitleLanguages: wanted}, text, p.Preferences)
	if len(missing) == 0 {
		return nil, "preferred_language_covered"
	}
	return missing, ""
}

// AutomaticTarget supplies the live session fence. Current must freshly check
// viewer authorization, effective rules, source revision and manual choices.
// Attach must atomically repeat those checks while publishing the actual track;
// a check-then-write implementation is not sufficient. The caller runs this
// worker with the exact source's cancellation context.
type AutomaticTarget struct {
	Current func(context.Context) (AutomaticPlayback, error)
	Attach  func(context.Context, AutomaticPlayback, core.StreamInfo) error
	// NoMatch reports an affirmative lookup miss, including one still in backoff.
	NoMatch func(string)
	// Source lets NapiProjekt read the playing file's hash
	// ranges. Without it only cached hashes are used.
	Source         *AutomaticSource
	PreparedSource PreparedTrackSource
	UsePrepared    func(context.Context, AutomaticPlayback, core.StreamInfo) error
}

// ErrPreparedUnavailable is UsePrepared's answer for an offer it does not attach.
// The usual look-up then reads the cache, fetches the file or logs why not.
var ErrPreparedUnavailable = errors.New("offered subtitle is not used")

var errAutomaticProviderPaused = errors.New("automatic subtitle provider paused")

// RunAutomatic handles one eligible playback attempt. It is intentionally not
// wired to Enrich: preparation and metadata must remain cache-only. The worker
// can attach tracks to the server session; clients may need to reopen playback.
func (s *Service) RunAutomatic(ctx context.Context, budget *AutomaticBudget, target AutomaticTarget) error {
	if s == nil || target.Current == nil || target.Attach == nil || !s.Enabled() {
		return nil
	}
	p, err := target.Current(ctx)
	if err != nil {
		return err
	}
	languages, skipReason := automaticLanguages(p)
	if !p.AtStart && (len(languages) != 0 || skipReason == "preferred_language_covered") {
		for _, raw := range p.Languages {
			lang := langtag.Normalize(raw)
			switch {
			case lang == "" || slices.Contains(languages, lang):
			case p.Remembered != nil && lang != langtag.Normalize(p.Remembered.Language):
				s.LogAutomaticSkip(p, lang, "remembered_other_language")
			default:
				s.LogAutomaticSkip(p, lang, "already_listed")
			}
		}
	}
	if len(languages) == 0 {
		s.log.Info("automatic subtitle skipped", "viewer", p.Viewer, "reason", skipReason, "manual", p.Manual, "mode", p.Preferences.Mode)
		return nil
	}
	var attemptErr error
	for i, lang := range languages {
		if i > 0 {
			current, err := target.Current(ctx)
			if err != nil {
				return errors.Join(attemptErr, err)
			}
			if !sameAutomaticPlayback(p, current) {
				return errors.Join(attemptErr, core.ErrSourceChanged)
			}
			if !slices.Contains(NeededAutomaticLanguages(current), lang) {
				s.LogAutomaticSkip(p, lang, "already_listed")
				continue
			}
		}
		err := s.runAutomaticLanguage(ctx, budget, target, p, lang)
		attemptErr = errors.Join(attemptErr, err)
		if ctx.Err() != nil || errors.Is(err, core.ErrSourceChanged) || errors.Is(err, core.ErrUnauthorized) {
			break
		}
	}
	return attemptErr
}

// LogAutomaticSkip says why a language the viewer wants is not looked up.
func (s *Service) LogAutomaticSkip(p AutomaticPlayback, lang, reason string) {
	s.log.Info("automatic subtitle skipped", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "reason", reason)
}

func sameAutomaticPlayback(expected, current AutomaticPlayback) bool {
	return current.Viewer == expected.Viewer && current.Title != nil && current.Title.Key == expected.Title.Key &&
		current.Release == expected.Release && current.Preferences == expected.Preferences &&
		slices.Equal(current.Languages, expected.Languages)
}

func (s *Service) runAutomaticLanguage(ctx context.Context, budget *AutomaticBudget, target AutomaticTarget, p AutomaticPlayback, lang string) error {
	if target.UsePrepared != nil {
		if track, ok := s.preparedAutomaticTrack(ctx, p, target.PreparedSource, lang); ok {
			if err := target.UsePrepared(ctx, p, track); !errors.Is(err, ErrPreparedUnavailable) {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	attach := func(st core.StreamInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return target.Attach(ctx, p, st)
	}
	// Only a source-compatible cache entry is automatically selected.
	hash, size := s.lookupVideoHash(p.Title, p.Release)
	cacheRelease := subtitleCacheRelease(p.Release, hash)
	sel, found := s.loadSelection(p.Title, lang, cacheRelease, p.Preferences)
	if !found && hash != "" {
		// Older automatic selections were indexed by release name alone.
		sel, found = s.loadSelection(p.Title, lang, p.Release, p.Preferences)
	}
	if found && selectionSatisfies(sel, p.Preferences) {
		return attach(sidecarStream(0, sel.languageOr(lang), sel))
	}
	if sel, found = s.storedForRelease(p.Title, lang, p.Release, cacheRelease, p.Preferences); found {
		return attach(sidecarStream(0, sel.languageOr(lang), sel))
	}
	lookupKey := automaticLookupKey(cacheRelease, p.Preferences)
	attempt, ok, err := budget.Begin(ctx, p.Viewer, p.Title.Key, lang, automaticReleaseOf(p.Release, hash), s.now())
	if err != nil || !ok {
		if err == nil && target.NoMatch != nil && budget.recentLookupMiss(ctx, p.Viewer, p.Title.Key, lang, lookupKey, s.now()) {
			target.NoMatch(lang)
		}
		s.log.Info("automatic subtitle", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "status", "reservation_or_backoff")
		return err
	}
	finish := func(status string) {
		// Context cancellation must not prevent recording an outcome. The spent
		// bit already persisted; this short write is diagnostic, never a refund.
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automaticStatusTimeout)
		defer cancel()
		_ = budget.finish(finishCtx, attempt, status, lookupKey)
		s.log.Info("automatic subtitle", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "status", status)
	}
	fail := func(c *Candidate, err error) {
		s.warnAutomaticFailure(p.Viewer, p.Title.Key, lang, c, err)
		finish("error")
	}
	if s.preparedTrackMiss(p, target.PreparedSource, lang) {
		finish("no_match")
		if target.NoMatch != nil {
			target.NoMatch(lang)
		}
		return nil
	}
	ctx = context.WithValue(ctx, automaticHTTPKey{}, budget)
	ctx = withAutomaticSource(ctx, target.Source)
	candidates, err := s.searchProviders(ctx, p.Title, lang, p.Release, hash, size)
	if errors.Is(err, errAutomaticProviderPaused) {
		finish("paused")
		return nil
	}
	if err != nil {
		fail(nil, err)
		return err
	}
	var spent bool
	var failed error
	// One reservation covers the attempt. A file that cannot be fetched or read
	// gives way to the next match, so one bad file does not leave the viewer
	// without a subtitle that another provider has.
	for range maxAutomaticFiles {
		chosen, fallback := automaticCandidate(p.Release, lang, p.Preferences, candidates)
		if chosen == nil {
			break
		}
		if fallback {
			s.log.Info("automatic subtitle nearest release", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "release", chosen.Release)
		}
		current, err := target.Current(ctx)
		if err == nil && (!sameAutomaticPlayback(p, current) || !slices.Contains(NeededAutomaticLanguages(current), lang)) {
			err = core.ErrSourceChanged
		}
		if err != nil {
			// A play that ends after a failed file is settled by that failure.
			if failed != nil {
				s.settleAutomaticDownload(ctx, budget, attempt, failed)
			} else {
				finish("cancelled")
			}
			return err
		}
		id := cacheID(p.Title, chosen.languageMatch.actual, chosen.FileID)
		if !s.cached(id, "srt") || !s.cached(id, "vtt") {
			if spent && budget.fallbackPaused(ctx, *chosen, s.now()) {
				candidates = withoutFailedCandidate(candidates, *chosen)
				continue
			}
			if !spent {
				spent, err = budget.Spend(ctx, attempt, s.now(), chosen.ProviderID == "opensubtitles")
				if err != nil || !spent {
					finish("cancelled")
					return err
				}
			}
			downloadCtx, err := s.pickPluginSubtitle(ctx, p.Title, *chosen)
			if err == nil {
				_, err = s.fetchAndCache(downloadCtx, id, *chosen, p.Title.Key)
			}
			if err != nil {
				s.warnAutomaticFailure(p.Viewer, p.Title.Key, lang, chosen, err)
				failed = settlingFailure(failed, err)
				if ctx.Err() != nil {
					break
				}
				candidates = withoutFailedCandidate(candidates, *chosen)
				continue
			}
		}
		sel, err = s.recordAutomaticSelection(p.Title, lang, cacheRelease, p.Preferences, *chosen, id)
		if err != nil {
			fail(chosen, err)
			return err
		}
		if err = attach(sidecarStream(0, sel.languageOr(lang), sel)); err != nil {
			if spent {
				finish("cached") // stored for the release's next play
			} else {
				finish("cancelled")
			}
			return err
		}
		finish("attached")
		return nil
	}
	if failed == nil {
		finish("no_match")
		if target.NoMatch != nil {
			target.NoMatch(lang)
		}
		return nil
	}
	s.settleAutomaticDownload(ctx, budget, attempt, failed)
	return failed
}

// maxAutomaticFiles bounds the files one attempt asks for.
const maxAutomaticFiles = 3

// withoutFailedCandidate drops the file that failed. OpenSubtitles counts every
// download against a small daily quota, so one attempt asks it only once.
func withoutFailedCandidate(candidates []Candidate, failed Candidate) []Candidate {
	return slices.DeleteFunc(slices.Clone(candidates), func(c Candidate) bool {
		return c.ProviderID == failed.ProviderID && (c.FileID == failed.FileID || c.ProviderID == "opensubtitles")
	})
}

// settlingFailure picks the failure that settles an attempt in which no file
// worked, from the one picked so far and the next: a refusal, which is the one
// to count, before a file that could not be read, and that before a service
// that was not asked. Of two alike, the first.
func settlingFailure(failed, err error) error {
	weight := func(err error) int {
		var refused *refusedError
		switch {
		case err == nil:
			return 0
		case !errors.As(err, &refused):
			return 2
		case refused.unasked:
			return 1
		}
		return 3
	}
	if weight(err) > weight(failed) {
		return err
	}
	return failed
}

// settleAutomaticDownload records why a download brought no file. The request is
// counted already (Spend), so a refusal that can't be stored costs a try, never
// allows one.
func (s *Service) settleAutomaticDownload(ctx context.Context, budget *AutomaticBudget, a AutomaticAttempt, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automaticStatusTimeout)
	defer cancel()
	var refused *refusedError
	if errors.As(err, &refused) {
		_ = budget.refused(ctx, a, refused, s.now())
		return
	}
	_ = budget.Finish(ctx, a, "error")
}

// warnAutomaticFailure logs why an automatic subtitle ended in an error. c is
// nil when the search itself failed. A failed request quotes its URL, and a
// download link is a credential, so URLs are removed.
func (s *Service) warnAutomaticFailure(viewer int64, key core.RatingKey, lang string, c *Candidate, err error) {
	attrs := []any{"viewer", viewer, "key", key, "language", lang}
	if c != nil {
		attrs = append(attrs, "provider", c.ProviderID, "file", c.FileID)
	}
	s.log.Warn("automatic subtitle failed", append(attrs, "error", logredact.SourceError(err))...)
}

// FileMatchTrack asks NapiProjekt for the opened file's own subtitle and stores
// it. The answer is the text itself and costs no quota, so it needs no
// reservation. The hash, a miss and an unreadable file are remembered. Give it a
// context that outlives the play answer: a read cut short is lost.
func (s *Service) FileMatchTrack(ctx context.Context, budget *AutomaticBudget, p AutomaticPlayback, source *AutomaticSource, lang string) (core.StreamInfo, bool) {
	if s == nil || p.Title == nil || !s.searchNeedsFile(lang) {
		return core.StreamInfo{}, false
	}
	ctx = withAutomaticSource(context.WithValue(ctx, automaticHTTPKey{}, budget), source)
	ctx = context.WithValue(ctx, automaticFileMatchKey{}, true)
	searched := time.Now()
	// The read may take a while. Do not ask a provider switched off meanwhile.
	generation := s.preparedProviderGeneration()
	s.automaticNapiHash(ctx, p.Title, p.Release)
	if ctx.Err() != nil || !s.searchNeedsFile(lang) || s.preparedProviderGeneration() != generation {
		return core.StreamInfo{}, false
	}
	candidates, err := s.searchNapiProjekt(ctx, p.Title, lang, p.Release)
	s.log.Info("automatic subtitle searched by file", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "matches", len(candidates), "duration_ms", time.Since(searched).Milliseconds(), "error", logredact.SourceError(err))
	chosen, _ := automaticCandidate(p.Release, lang, p.Preferences, candidates)
	if err != nil || chosen == nil {
		return core.StreamInfo{}, false
	}
	id := cacheID(p.Title, chosen.languageMatch.actual, chosen.FileID)
	if _, err = s.fetchAndCache(ctx, id, *chosen, p.Title.Key); err != nil {
		s.warnAutomaticFailure(p.Viewer, p.Title.Key, lang, chosen, err)
		return core.StreamInfo{}, false
	}
	hash, _ := s.lookupVideoHash(p.Title, p.Release)
	sel, err := s.recordAutomaticSelection(p.Title, lang, subtitleCacheRelease(p.Release, hash), p.Preferences, *chosen, id)
	if err != nil {
		s.warnAutomaticFailure(p.Viewer, p.Title.Key, lang, chosen, err)
		return core.StreamInfo{}, false
	}
	return sidecarStream(0, sel.languageOr(lang), sel), true
}

// recordAutomaticSelection indexes a cached automatic match for the release it
// was chosen for, so later plays list the file without asking a provider.
func (s *Service) recordAutomaticSelection(title *core.Title, lang, cacheRelease string, prefs Preferences, c Candidate, id string) (selection, error) {
	sel := selection{ProviderTitle: c.Provider, ID: id, FileID: c.FileID, Language: c.languageMatch.actual, LookupLanguage: lang, Release: c.Release, At: s.now().UTC(), Forced: c.Forced, SDH: c.HearingImp, Preference: prefSig(prefs)}
	return sel, s.storeSelection(s.indexPath(title, lang, cacheRelease, prefs), sel)
}

func (s *Service) storeSelection(path string, sel selection) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	raw, _ := json.Marshal(sel)
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	return s.writeIndexFile(path, raw)
}

// storedForRelease finds a file with this release's own name that was fetched for
// another release of the title, as its nearest match. It is on disk already, so it
// needs no reservation. It is indexed for this release too.
func (s *Service) storedForRelease(title *core.Title, lang, release, cacheRelease string, prefs Preferences) (selection, bool) {
	sig := releaseSig(cleanReleaseName(release))
	if sig == "any" {
		return selection{}, false
	}
	for _, e := range s.titleSelections(title.Key) {
		if e.lang != lang || e.sig == manualSig || e.sig == uploadSig || releaseSig(cleanReleaseName(e.sel.Release)) != sig || !selectionSatisfies(e.sel, prefs) {
			continue
		}
		sel := e.sel
		sel.Preference, sel.At = prefSig(prefs), s.now().UTC()
		if err := s.storeSelection(s.indexPath(title, lang, cacheRelease, prefs), sel); err != nil {
			s.log.Warn("subtitle selection not stored", "key", title.Key, "error", err)
		}
		return sel, true
	}
	return selection{}, false
}

func (s *Service) automaticRelease(title *core.Title, name string) automaticRelease {
	hash, _ := s.lookupVideoHash(title, name)
	return automaticReleaseOf(name, hash)
}

// Search ranks the list by hash, release and language. Keep its first
// eligible fallback while looking for a matching hash or exact release.
func automaticCandidate(release, lang string, prefs Preferences, candidates []Candidate) (*Candidate, bool) {
	var nearest, exact *Candidate
	clean := cleanReleaseName(release)
	words := tokens(clean)
	for i := range candidates {
		c := &candidates[i]
		if c.languageMatch.tier == 0 {
			c.languageMatch = matchProviderLanguage(searchLanguages(lang), c.Language)
		}
		if c.Machine() || c.languageMatch.tier == 0 || !selectionSatisfies(selection{Forced: c.Forced, SDH: c.HearingImp}, prefs) {
			continue
		}
		if c.HashMatch {
			return c, false
		}
		names := append([]string{c.Release, c.FileName}, c.Releases...)
		if slices.ContainsFunc(names, func(name string) bool {
			name = cleanReleaseName(name)
			return name == clean || (len(words) > 0 && maps.Equal(words, tokens(name)))
		}) {
			if exact == nil || c.languageMatch.compare(exact.languageMatch) < 0 {
				exact = c
			}
		} else if nearest == nil && sameEdition(release, *c) {
			nearest = c
		}
	}
	if exact != nil {
		return exact, false
	}
	return nearest, nearest != nil
}

// Match whole labels after normalizing release separators and apostrophes.
var editionLabel = regexp.MustCompile(`\b(extended|unrated|uncut|director(?:s| s)? cut|ultimate|redux|imax|theatrical|final cut|special edition|remastered)\b`)

func editions(names ...string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		normalized := tokenSplit.ReplaceAllString(strings.ToLower(name), " ")
		for _, label := range editionLabel.FindAllString(normalized, -1) {
			if strings.HasPrefix(label, "director") {
				label = "directors cut"
			}
			out[label] = true
		}
	}
	return out
}

// sameEdition requires matching labels, including when neither side has one.
func sameEdition(release string, c Candidate) bool {
	want := editions(release)
	have := editions(append([]string{c.Release, c.FileName}, c.Releases...)...)
	return maps.Equal(want, have)
}
