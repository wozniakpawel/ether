package app

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// velaAttachedSubtitles reads the live source so an attachment that finishes
// during or after the opening response is visible on the next plan refresh.
func (a *App) velaAttachedSubtitles(b *sessions.Broker) vela.AttachedSubtitleReader {
	return func(ctx context.Context, access frontend.SessionAccess, id string, item core.RatingKey, revision string, known []core.StreamInfo, publish func(string, []core.StreamInfo)) {
		if b == nil || a.playback == nil || access.Protocol != "vela" || access.Viewer == nil || access.Owner || revision == "" {
			return
		}
		// The usual refresh has nothing to offer. Only acquire the owner gate
		// and check media policy when the local source has a candidate.
		ps, ok := a.playback.Session(b.PlayIDFor(id))
		if !ok || ps == nil || ps.UserID != access.Viewer.ID || ps.Key != item || frontend.PlaybackSourceRevision(ps) != revision || len(unlistedSidecars(ps.Info, known)) == 0 {
			return
		}
		_ = b.WithManualSubtitleSource(ctx, access, item, frontend.SubtitlePlaybackTarget{SessionID: id}, func(_ string, current *core.PlaySession) error {
			if current == nil || current.ID != ps.ID || frontend.PlaybackSourceRevision(current) != revision {
				return core.ErrSourceChanged
			}
			return a.playback.WithSourceSelection(ctx, current.ID, core.SourceRevision(current), func(info core.MediaInfo) error {
				if tracks := unlistedSidecars(info, known); len(tracks) > 0 {
					publish(revision, tracks)
				}
				return nil
			})
		})
	}
}

func unlistedSidecars(info core.MediaInfo, known []core.StreamInfo) []core.StreamInfo {
	var tracks []core.StreamInfo
	for _, track := range info.Streams {
		if track.Index < 0 || track.Type != "subtitle" || !track.External || !strings.HasPrefix(track.ExternalURL, "ether-subtitle:") || !frontend.IsTextSubtitle(track.Codec) {
			continue
		}
		if !slices.ContainsFunc(known, func(st core.StreamInfo) bool { return st.Index == track.Index }) {
			track.ExternalURL = ""
			track.Default = false
			tracks = append(tracks, track)
		}
	}
	return tracks
}

// automaticSubtitleWork runs in the shared broker's bounded playback worker.
func (a *App) automaticSubtitleWork(ctx context.Context, b *sessions.Broker, start sessions.PlayingSubtitleSession) {
	if a.subtitles == nil || a.playback == nil || a.trackprefs == nil || a.db == nil || a.cfg == nil {
		return
	}
	cfg := a.cfg.Read()
	lookup := cfg.OpenSubtitles.AutomaticPreferred
	atStart := start.OnStartTrack != nil
	// The startup worker only looks for an existing subtitle. Accepted playing
	// telemetry can translate after reusing the recorded, release-specific miss.
	translate := !atStart && cfg.Subtitles.TranslateMissing && a.lang != nil
	if !lookup && !translate && !atStart {
		return
	}
	leaseSource := a.playback.LeaseSubtitleSource
	if atStart {
		leaseSource = a.playback.LeaseStartingSubtitleSource
	}
	lease, err := leaseSource(ctx, start.SourceID, start.SourceRevision)
	if err != nil {
		return
	}
	defer lease.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lease.Context, cancel)
	defer stop()
	intents := sessions.NewSubtitleIntents(a.db)
	intent, err := intents.Snapshot(ctx, start.Access.Viewer.ID, start.Item)
	if err != nil {
		return
	}
	// A manual choice keeps the viewer's track. The start still lists the missing
	// languages beside it, except where the server selects what it attaches.
	manual := intent.Manual || start.ManualSubtitle
	if manual && (!atStart || frontendHostPolicy(start.Access.Protocol).AutomaticSubtitleSelection) {
		a.log.Info("automatic subtitle skipped", "viewer", start.Access.Viewer.ID, "key", start.Item, "protocol", start.Access.Protocol, "reason", "manual_selection")
		return
	}
	current := func(ctx context.Context) (subtitles.AutomaticPlayback, error) {
		if cfg := a.cfg.Read(); !atStart && !cfg.OpenSubtitles.AutomaticPreferred && !cfg.Subtitles.TranslateMissing {
			return subtitles.AutomaticPlayback{}, core.ErrNotAvailable
		}
		live, err := b.RevalidateSubtitleSession(ctx, start)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		if live.SourceID != start.SourceID || live.SourceRevision != start.SourceRevision || live.ManualSubtitle != start.ManualSubtitle {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		now, err := intents.Snapshot(ctx, start.Access.Viewer.ID, start.Item)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		if now != intent {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		title, err := a.catalog.Get(ctx, start.Item)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		scope := subtitleTrackScope(title, start.Access.Device.ID)
		rules, understood, remembered, err := a.trackprefs.AutomaticSubtitleRules(ctx, start.Access.Viewer.ID, start.Item, title.Language, scope)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		source, ok := a.playback.Session(start.SourceID)
		if !ok || core.SourceRevision(source) != start.SourceRevision {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		release := ""
		if source.Resolution != nil {
			release = source.Resolution.Release.Name
		} else if translate && source.Source != nil {
			release = source.Source.Name()
		}
		audio := ""
		for _, stream := range source.Info.Streams {
			if stream.Type == "audio" && stream.Index == live.Options.AudioStream {
				audio = stream.Language
				break
			}
		}
		return subtitles.AutomaticPlayback{Title: title, Viewer: start.Access.Viewer.ID, Playing: true, AtStart: atStart, Remembered: remembered, Languages: rules.SubtitleLanguages, UnderstoodAudio: understood, SelectedAudio: audio, Preferences: subtitles.Preferences{Mode: rules.SubtitleMode, Style: rules.SubtitleStyle}, Streams: source.Info.Streams, Release: release}, nil
	}
	selectionUnavailable := "server_selection_unsupported"
	var selectTrack func(core.StreamInfo) error
	var publishTranslation func(core.StreamInfo)
	if frontendHostPolicy(start.Access.Protocol).AutomaticSubtitleSelection && a.frontends != nil {
		if inst, ok := a.frontends.registry.Instance(start.Access.Protocol); ok {
			if publisher, ok := inst.Handler().(interface {
				PublishPlayingTranslation(frontend.SessionAccess, core.RatingKey, string, core.StreamInfo)
			}); ok {
				publishTranslation = func(track core.StreamInfo) {
					publisher.PublishPlayingTranslation(start.Access, start.Item, start.SourceID, track)
				}
			}
			if selector, ok := inst.Handler().(interface {
				SelectAutomaticSubtitle(frontend.SessionAccess, core.RatingKey, core.StreamInfo) error
			}); ok {
				selectTrack = func(track core.StreamInfo) error {
					return selector.SelectAutomaticSubtitle(start.Access, start.Item, track)
				}
			} else {
				selectionUnavailable = "frontend_selection_handler_unavailable"
			}
		} else {
			selectionUnavailable = "frontend_not_mounted"
		}
	}
	// listed marks a track in another language than the one the start looks
	// for: it is added to the list, and is never the start's track.
	attachTrack := func(ctx context.Context, expected subtitles.AutomaticPlayback, track core.StreamInfo, listed bool) error {
		// A worker begun at Open holds a found track until the stream has
		// started; every check below then runs as if it had started here.
		if atStart && start.AwaitPublication != nil {
			if err := start.AwaitPublication(ctx); err != nil {
				return err
			}
		}
		cfg := a.cfg.Read()
		isTranslation := strings.Contains(track.Title, langfeat.TranslatedSubtitleLabel)
		prepared := subtitles.IsPreparedTrack(track.ExternalURL)
		if (isTranslation && !cfg.Subtitles.TranslateMissing) || (!isTranslation && !prepared && !cfg.OpenSubtitles.AutomaticPreferred) {
			return core.ErrNotAvailable
		}
		latest, err := current(ctx)
		if err != nil {
			return err
		}
		if listed {
			latest = everyStartLanguage(latest)
		}
		if latest.Release != expected.Release || latest.Preferences != expected.Preferences || !slices.Equal(latest.Languages, expected.Languages) || !slices.Contains(subtitles.NeededAutomaticLanguages(latest), track.Language) {
			return core.ErrSourceChanged
		}
		// Listing additional languages must not replace the viewer's primary
		// subtitle choice, including an embedded track in that language.
		primary := ""
		if latest.Remembered != nil {
			primary = langtag.Normalize(latest.Remembered.Language)
		} else {
			for _, lang := range latest.Languages {
				if primary = langtag.Normalize(lang); primary != "" {
					break
				}
			}
		}
		if isTranslation && preferredTranslationLanguage(latest) != track.Language {
			return core.ErrSourceChanged
		}
		selection := selectionUnavailable
		if track.Language != primary {
			selection = "additional_language"
		}
		publish := intents.Publish
		if manual {
			publish = intents.PublishListed
		}
		err = lease.WithPublication(ctx, func(attach func(core.StreamInfo) (core.StreamInfo, error)) error {
			return publish(ctx, start.Access.Viewer.ID, start.Item, intent, func() error {
				return b.WithSubtitlePublication(start.Access.Viewer.ID, start.Item, func() error {
					var err error
					track, err = attach(track)
					if err != nil {
						return err
					}
					if isTranslation && publishTranslation != nil {
						publishTranslation(track)
					} else if selectTrack != nil && track.Language == primary && (!prepared || track.Default) {
						if err = selectTrack(track); err != nil {
							selection = "server_selection_failed"
						} else {
							selection = "server_selected"
						}
					}
					return nil
				})
			})
		})
		if err != nil {
			return err
		}
		if atStart && !listed {
			start.OnStartTrack(track)
		}
		if !isTranslation && !prepared {
			a.subtitles.StartCorrection(lease.Context, latest.Title, track.ExternalURL, a.subtitleLeaseAccess(lease, latest.Release))
		}
		a.log.Info("automatic subtitle attached", "viewer", start.Access.Viewer.ID, "key", start.Item, "protocol", start.Access.Protocol, "stream", track.Index, "selection", selection)
		return nil
	}
	target := subtitles.AutomaticTarget{Current: current, Attach: func(ctx context.Context, expected subtitles.AutomaticPlayback, track core.StreamInfo) error {
		return attachTrack(ctx, expected, track, false)
	}, Source: automaticSubtitleSource(lease),
		PreparedSource: subtitles.PreparedTrackSource{ReleaseID: lease.Session.Source.ReleaseID(), Revision: start.SourceRevision, Size: lease.Session.Source.Size()},
	}
	budget := subtitles.NewAutomaticBudget(a.db)
	target.UsePrepared = func(ctx context.Context, p subtitles.AutomaticPlayback, track core.StreamInfo) error {
		if !a.subtitles.CanSelectPreparedTrack(ctx, budget, p.Viewer, p.Title.Key, start.SourceID, target.PreparedSource, track.ExternalURL) {
			return nil
		}
		if start.Access.Protocol == "plex" {
			track.ExternalURL = core.PreparedSubtitleWireKey(track.ExternalURL)
			track.Default = selectTrack != nil
		}
		if err := target.Attach(ctx, p, track); err != nil {
			return err
		}
		if track.Default {
			a.subtitles.StartPreparedTrack(ctx, a.preparedSubtitleWorker(lease.Context), budget, p.Viewer, p.Title.Key, start.SourceID, target.PreparedSource, track.ExternalURL)
		} else if start.Access.Protocol != "plex" && !isPrimarySubtitleLanguage(p, track.Language) {
			// The app read its track list when the play started, so nobody
			// opens this offer. Fetch the file: the next play lists it.
			b.StartListedSubtitle(start, track.ExternalURL, false)
		}
		return nil
	}
	if atStart {
		p, err := current(ctx)
		if err != nil || lease.Session.Info.Estimated || lease.Session.Info.StreamListIncomplete {
			return
		}
		p.Searching = start.OnStartSearch
		// Beside a choice made by hand a file is stored only where it cannot
		// take the chosen track's place on a later play.
		stores := func(lang string) bool {
			return lookup && (!manual || ranksBelowChosenSubtitle(p, start.Options.SubtitleStream, lang))
		}
		a.subtitlesAtStart(ctx, b, budget, start, p, manual, stores, target, attachTrack, func(p subtitles.AutomaticPlayback, lang string) <-chan core.StreamInfo {
			if !stores(lang) || !a.subtitles.SearchNeedsFile(p) {
				return nil
			}
			return a.matchSubtitleFile(lease, budget, p, target.Source, lang)
		})
		return
	}
	var missing []string
	if lookup && a.subtitles.Enabled() {
		if translate {
			target.NoMatch = func(lang string) { missing = append(missing, lang) }
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		err = a.subtitles.RunAutomatic(lookupCtx, budget, target)
		cancel()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("automatic subtitle unavailable", "viewer", start.Access.Viewer.ID, "key", start.Item, "status", "error")
		}
	}
	if !translate || !a.cfg.Read().Subtitles.TranslateMissing {
		return
	}
	p, err := current(ctx)
	if err != nil {
		return
	}
	// A cached manual/provider pick may be absent from older clients' session
	// snapshots. It still satisfies the normal lookup before we spend on AI.
	p.Streams = append(slices.Clone(p.Streams), a.subtitles.ManualSidecars(p.Title, p.Streams)...)
	lang := preferredTranslationLanguage(p)
	if lang == "" || (lookup && a.subtitles.Enabled() && !slices.Contains(missing, lang)) {
		return
	}
	st, err := a.lang.TranslateForPlay(ctx, p.Title, lang, start.SourceRevision, p.Preferences.Style, func(ctx context.Context) (string, string, error) {
		if !a.cfg.Read().Subtitles.TranslateMissing {
			return "", "", core.ErrNotAvailable
		}
		latest, err := current(ctx)
		if err != nil {
			return "", "", err
		}
		latest.Streams = append(slices.Clone(latest.Streams), a.subtitles.ManualSidecars(latest.Title, latest.Streams)...)
		if preferredTranslationLanguage(latest) != lang {
			return "", "", core.ErrSourceChanged
		}
		return a.playingSubtitleText(ctx, latest.Title, lease, latest.Streams, lang, latest.Preferences.Style)
	})
	if err == nil && a.cfg.Read().Subtitles.TranslateMissing {
		_ = target.Attach(ctx, p, st)
	}
}

// everyStartLanguage lifts the start's limit to the viewer's first language.
// Only the mode in which the start looks for subtitles at all has more.
func everyStartLanguage(p subtitles.AutomaticPlayback) subtitles.AutomaticPlayback {
	p.AtStart = p.Preferences.Mode != "always"
	p.Searching = nil
	return p
}

// subtitlesAtStart looks for the subtitles of a play answer. The answer waits
// for the viewer's first language only, as it always did: it leaves when that
// look-up is done, and at once when there is nothing to look up for it. The
// other wanted languages are searched beside it, because the app reads its
// tracks from the answer. Those that are found by the time the answer asks are
// listed in it. The others are fetched once the play has begun, and the next
// play lists them.
//
// NapiProjekt matches the opened file, so no search finds its subtitle. It is
// asked beside the searches and takes no time of the answer: its subtitle is in
// the answer when it is there by the answer's own moment, and is stored for the
// next play when it comes later. Where a search has an offer as well, the
// owner's order of the providers decides between the two.
//
// Beside a choice the viewer made by hand, every missing language is one of the
// others: it is listed, and nothing found here is the default or the start's
// track. stores says for which languages a file is fetched without being asked
// for; the others are fetched when the viewer picks them.
func (a *App) subtitlesAtStart(ctx context.Context, b *sessions.Broker, budget *subtitles.AutomaticBudget, start sessions.PlayingSubtitleSession, p subtitles.AutomaticPlayback, manual bool, stores func(string) bool, target subtitles.AutomaticTarget, attach func(context.Context, subtitles.AutomaticPlayback, core.StreamInfo, bool) error, matchFile func(subtitles.AutomaticPlayback, string) <-chan core.StreamInfo) {
	src := target.PreparedSource
	offers := func(p subtitles.AutomaticPlayback, until time.Time) []core.StreamInfo {
		return a.subtitles.PrepareTracks(ctx, a.background.Start, budget, p, src, until)
	}
	every := everyStartLanguage(p)
	first := subtitles.NeededAutomaticLanguages(p)
	if manual {
		first = nil
	}
	var others []string
	for _, lang := range subtitles.NeededAutomaticLanguages(every) {
		if !slices.Contains(first, lang) {
			others = append(others, lang)
		}
	}
	// Begin every search in the viewer's order: the slots are few.
	if len(others) != 0 {
		offers(every, time.Time{})
	}
	type found struct {
		lang   string
		tracks []core.StreamInfo
	}
	results := make(chan found, 1+len(others))
	only := func(lang string) subtitles.AutomaticPlayback {
		one := every
		one.Languages = []string{lang}
		return one
	}
	// The file's own subtitle is asked for from now on, for each language that
	// has one. files[lang] delivers it, or is closed without one.
	files := map[string]<-chan core.StreamInfo{}
	for _, lang := range slices.Concat(first, others) {
		files[lang] = matchFile(only(lang), lang)
	}
	// choose is the track to use at this moment: the file's own subtitle when
	// it is there and the owner's order puts it before the search's offer.
	choose := func(lang string, tracks []core.StreamInfo) []core.StreamInfo {
		if len(tracks) != 0 && !a.subtitles.CanSelectPreparedTrack(ctx, budget, p.Viewer, p.Title.Key, start.SourceID, src, tracks[0].ExternalURL) {
			tracks = nil
		}
		select {
		case file, ok := <-files[lang]:
			if files[lang] = nil; ok && (len(tracks) == 0 || a.subtitles.FileMatchBeforeOffer(tracks[0].ExternalURL)) {
				return []core.StreamInfo{file}
			}
		default:
		}
		return tracks
	}
	// list adds another language's subtitle to the source, once. It returns
	// why the language is not listed, or "".
	listed := map[string]bool{}
	list := func(lang string, tracks []core.StreamInfo) string {
		if listed[lang] {
			return ""
		}
		offered := len(tracks) != 0
		switch tracks = choose(lang, tracks); {
		case len(tracks) == 0 && offered:
			return "download_used_or_backoff"
		case len(tracks) == 0:
			return a.subtitles.PreparedSearchOutcome(p, src, lang)
		}
		track := tracks[0]
		track.Default = false
		if err := attach(ctx, p, track, true); err != nil {
			return "play_changed"
		}
		listed[lang] = true
		if stores(lang) && a.cfg.Read().OpenSubtitles.AutomaticPreferred {
			// Fetched now, so the next play lists the file without a provider.
			b.StartListedSubtitle(start, track.ExternalURL, manual)
		}
		return ""
	}
	if len(first) != 0 {
		go func() { results <- found{first[0], offers(p, time.Now().Add(45*time.Second))} }()
		for _, lang := range others {
			go func() { results <- found{lang, offers(only(lang), time.Now().Add(45*time.Second))} }()
		}
	}
	var tracks []core.StreamInfo
	for settled := len(first) == 0; !settled; {
		select {
		case result := <-results:
			if settled = result.lang == first[0]; settled {
				tracks = result.tracks
			} else {
				// Found while the first language is still searched: the
				// answer lists it also when that search outlasts its wait.
				list(result.lang, result.tracks)
			}
		case <-ctx.Done():
			return
		}
	}
	// The first language is settled, so the answer leaves as soon as it asks.
	// While the stream is still starting it does not, and what is found in that
	// time costs the answer nothing.
	expected := func(lang string) bool {
		return files[lang] != nil || !listed[lang] && a.subtitles.PreparedSearchOutcome(p, src, lang) == "search_still_running"
	}
	if start.AwaitAnswer != nil && (slices.ContainsFunc(others, expected) || len(first) != 0 && files[first[0]] != nil) {
		if err := start.AwaitAnswer(ctx); err != nil {
			return
		}
	}
	// Now it lists the other languages that are there. No search is waited for.
	for _, lang := range others {
		if reason := list(lang, offers(only(lang), time.Time{})); reason != "" {
			a.subtitles.LogAutomaticSkip(p, lang, reason)
		}
	}
	if len(first) != 0 {
		tracks = choose(first[0], tracks)
	}
	if len(tracks) != 0 {
		tracks[0].Default = a.cfg.Read().OpenSubtitles.AutomaticPreferred
		_ = target.Attach(ctx, p, tracks[0])
	}
}

// fileMatchLimit bounds the look-up of the opened file's own subtitle: the
// read of its start, NapiProjekt's answer and the write of the file.
const fileMatchLimit = 30 * time.Second

// matchSubtitleFile asks NapiProjekt for the leased file's subtitle and stores
// it. It outlives the start worker, but not the source.
func (a *App) matchSubtitleFile(lease *playback.SubtitleSource, budget *subtitles.AutomaticBudget, p subtitles.AutomaticPlayback, source *subtitles.AutomaticSource, lang string) <-chan core.StreamInfo {
	_, _, release, ok := lease.Hold()
	if !ok {
		return nil
	}
	found := make(chan core.StreamInfo, 1)
	if !a.background.Start(func(ctx context.Context) {
		defer release()
		defer close(found)
		ctx, cancel := context.WithTimeout(ctx, fileMatchLimit)
		defer cancel()
		defer context.AfterFunc(lease.Context, cancel)()
		if track, ok := a.subtitles.FileMatchTrack(ctx, budget, p, source, lang); ok {
			found <- track
			a.log.Info("automatic subtitle matched by file", "viewer", p.Viewer, "key", p.Title.Key, "language", lang)
		}
	}) {
		release()
		return nil
	}
	return found
}

// ranksBelowChosenSubtitle reports whether the viewer ranks lang below the
// language of the subtitle track that is on in this play. A stored file in such
// a language cannot become the default before that track. With subtitles off,
// or a track in a language the viewer does not list, no language ranks below.
func ranksBelowChosenSubtitle(p subtitles.AutomaticPlayback, chosen int, lang string) bool {
	rank := func(lang string) int {
		return slices.IndexFunc(p.Languages, func(wanted string) bool { return langtag.MatchTier(wanted, lang) > 0 })
	}
	i := slices.IndexFunc(p.Streams, func(st core.StreamInfo) bool { return st.Type == "subtitle" && st.Index == chosen })
	if chosen < 0 || i < 0 {
		return false
	}
	own, other := rank(p.Streams[i].Language), rank(lang)
	return own >= 0 && other > own
}

// isPrimarySubtitleLanguage reports whether lang is the language the viewer's
// track is chosen in. The other preferred languages are only listed.
func isPrimarySubtitleLanguage(p subtitles.AutomaticPlayback, lang string) bool {
	primary := ""
	if p.Remembered != nil {
		primary = p.Remembered.Language
	} else if i := slices.IndexFunc(p.Languages, func(lang string) bool { return langtag.Normalize(lang) != "" }); i >= 0 {
		primary = p.Languages[i]
	}
	return langtag.MatchTier(primary, lang) > 0
}

// automaticSubtitleSource lets NapiProjekt read the leased file's
// hash ranges through the playback reader (background priority, shared block
// cache, no read-ahead). Nothing is read unless such a provider asks.
func automaticSubtitleSource(lease *playback.SubtitleSource) *subtitles.AutomaticSource {
	if lease == nil || lease.Session == nil {
		return nil
	}
	_, size := lease.SearchFile()
	if size <= 0 {
		return nil
	}
	fps := 0.0
	for _, stream := range lease.Session.Info.Streams {
		if stream.Type == "video" && stream.FrameRate > 0 {
			fps = stream.FrameRate
			break
		}
	}
	return &subtitles.AutomaticSource{Revision: core.SourceRevision(lease.Session), Size: size, FPS: fps, ReadAt: lease.ReadSearchAt}
}

func (a *App) subtitleLeaseAccess(lease *playback.SubtitleSource, release string) subtitles.ReleaseAccess {
	info := core.CloneMediaInfo(lease.Session.Info)
	source := lease.Session.Source.ReleaseID()
	access := subtitles.ReleaseAccess{
		URL: lease.InputURL, Duration: info.Duration, Info: &info, Release: release,
		Source: source, EmbeddedCues: a.cachedEmbeddedCues(source, &info), Hold: lease.Hold,
	}
	if a.transcoder != nil {
		access.FFmpeg = a.transcoder.FFmpegPath()
	}
	return access
}

func preferredTranslationLanguage(p subtitles.AutomaticPlayback) string {
	wanted := p.Languages
	if p.Remembered != nil {
		wanted = []string{p.Remembered.Language}
	}
	needed := subtitles.NeededAutomaticLanguages(p)
	for _, raw := range wanted {
		lang := subtitles.SupportedLanguage(raw)
		if lang == "" {
			continue
		}
		if slices.Contains(needed, lang) {
			return lang
		}
		break
	}
	return ""
}
