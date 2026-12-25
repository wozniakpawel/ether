package subtitles

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// AutomaticSource is the playing file as the automatic worker may read it:
// only the ranges a hash needs, at background priority, through the same
// reader (and block cache) playback uses. NapiProjekt needs it on
// streams, where Ether has no hash until a viewer opens Search.
type AutomaticSource struct {
	// Revision is the playing source revision, the key Search caches under.
	Revision string
	Size     int64
	// FPS is the probed frame rate of the playing file (0 when unknown).
	// A hash match is a subtitle for this very file, so its frame rate
	// times an untimed MicroDVD answer.
	FPS    float64
	ReadAt func(context.Context, []byte, int64) (int, error)
}

// One 10 MiB range from the start, which playback reads first.
var automaticNapiHashTimeout = 20 * time.Second

// automaticFileMatchKey marks FileMatchTrack, which runs beside the play. A
// file whose start it cannot read is left alone by later look-ups for a while.
type automaticFileMatchKey struct{}

// automaticUnreadableFor is how long a file whose start could not be read is
// left alone.
const automaticUnreadableFor = 10 * time.Minute

// fileMatchSlots is how many FileMatchTrack run at once. Each holds its source.
const fileMatchSlots = 4

type automaticSourceKey struct{}

func withAutomaticSource(ctx context.Context, src *AutomaticSource) context.Context {
	if src == nil || src.ReadAt == nil || src.Size <= 0 {
		return ctx
	}
	return context.WithValue(ctx, automaticSourceKey{}, src)
}

func automaticSourceFrom(ctx context.Context) *AutomaticSource {
	src, _ := ctx.Value(automaticSourceKey{}).(*AutomaticSource)
	return src
}

func automaticFPS(ctx context.Context) float64 {
	if src := automaticSourceFrom(ctx); src != nil && src.FPS >= 10 && src.FPS <= 120 {
		return src.FPS
	}
	return 0
}

type sourceReader struct {
	ctx  context.Context
	read func(context.Context, []byte, int64) (int, error)
}

func (r sourceReader) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		m, err := r.read(r.ctx, p[n:], off+int64(n))
		n += m
		if err != nil {
			if errors.Is(err, io.EOF) && n == len(p) {
				return n, nil
			}
			return n, err
		}
		if m == 0 {
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, nil
}

// automaticNapiHash returns the cached NapiProjekt hash of the playing file,
// computing it with one read of the first 10 MiB. Playback reads the start
// first, so those blocks are usually already in the source's cache.
func (s *Service) automaticNapiHash(ctx context.Context, title *core.Title, release string) string {
	src := automaticSourceFrom(ctx)
	if title == nil || src == nil {
		return ""
	}
	if src.Revision != "" {
		if hash := s.lookupNapiHash(title, src.Revision); hash != "" {
			s.RememberNapiHash(title.Key, release, hash)
			return hash
		}
	}
	key := "autohash:napi:" + strconv.FormatInt(int64(title.Key), 10) + ":" + strings.ToLower(release) + ":" + strconv.FormatInt(src.Size, 10)
	if s.negativeHit(key) {
		return ""
	}
	hash, err := s.flights.Do(ctx, key, func(ctx context.Context) (string, error) {
		if hash := s.lookupNapiHash(title, release); hash != "" {
			return hash, nil
		}
		ctx, cancel := context.WithTimeout(core.WithSubtitleRead(ctx), automaticNapiHashTimeout)
		defer cancel()
		hash, err := NapiHash(sourceReader{ctx: ctx, read: src.ReadAt}, src.Size)
		if err != nil {
			return "", err
		}
		s.RememberNapiHash(title.Key, release, hash)
		if src.Revision != "" {
			s.RememberNapiHash(title.Key, src.Revision, hash)
		}
		return hash, nil
	})
	if err != nil {
		if ctx.Value(automaticFileMatchKey{}) != nil {
			// Not for a play that stopped: that says nothing about the file.
			s.recordNegativeFor(ctx, key, automaticUnreadableFor)
		}
		s.log.Info("automatic napiprojekt hash unavailable", "key", title.Key, "error", logredact.SourceError(err))
		return ""
	}
	return hash
}

// napiHashOf hashes the first n bytes with a single ranged read.
func napiHashOf(r io.ReaderAt, n int64) (string, error) {
	buf := make([]byte, n)
	if _, err := r.ReadAt(buf, 0); err != nil {
		return "", err
	}
	sum := md5.Sum(buf)
	return hex.EncodeToString(sum[:]), nil
}

// FileMatchTrack asks NapiProjekt for the opened file's own subtitle and stores
// it. The answer is the text itself and costs no quota, so it needs no
// reservation. The hash, a miss and an unreadable file are remembered. Give it a
// context that outlives the play answer: a read cut short is lost.
func (s *Service) FileMatchTrack(ctx context.Context, budget *AutomaticBudget, p AutomaticPlayback, source *AutomaticSource, lang string) (core.StreamInfo, bool) {
	if s == nil || p.Title == nil || !s.searchNeedsFile(lang) {
		return core.StreamInfo{}, false
	}
	s.mu.Lock()
	if s.fileMatches >= fileMatchSlots {
		s.mu.Unlock()
		s.LogAutomaticSkip(p, lang, "file_match_slots_full")
		return core.StreamInfo{}, false
	}
	s.fileMatches++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.fileMatches--
		s.mu.Unlock()
	}()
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
		s.log.Warn("subtitle for the opened file not stored", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "error", logredact.SourceError(err))
		return core.StreamInfo{}, false
	}
	hash, _ := s.lookupVideoHash(p.Title, p.Release)
	cacheRelease := subtitleCacheRelease(p.Release, hash)
	sel := selection{ProviderTitle: chosen.Provider, ID: id, FileID: chosen.FileID, Language: chosen.languageMatch.actual, LookupLanguage: lang, Release: chosen.Release, Forced: chosen.Forced, SDH: chosen.HearingImp}
	// The file of a provider the owner lists before NapiProjekt stays the title's
	// subtitle. This one is stored all the same, and this play may list it.
	if stored, ok := s.loadSelection(p.Title, lang, cacheRelease, p.Preferences); !ok || !s.offerBeforeFileMatch(p.Title.Key, lang, stored) {
		if sel, err = s.recordAutomaticSelection(p.Title, lang, cacheRelease, p.Preferences, *chosen, id); err != nil {
			s.log.Warn("subtitle for the opened file not stored", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "error", logredact.SourceError(err))
			return core.StreamInfo{}, false
		}
	}
	return sidecarStream(0, sel.languageOr(lang), sel), true
}
