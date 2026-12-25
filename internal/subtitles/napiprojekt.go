package subtitles

// NapiProjekt (napiprojekt.pl) subtitle provider, Polish only.
//
// NapiProjekt has no published API. Its clients (subliminal, Bazarr, QNapi)
// look a file up by its NapiProjekt hash, the MD5 of the first 10 MiB:
//
//	GET https://napiprojekt.pl/unit_napisy/dl.php
//	  ?l=PL&f=<md5>&t=<check value>&v=dreambox&kolejka=false&nick=&pass=&napios=Linux
//
// The answer is the subtitle itself (sometimes gzipped), usually MicroDVD
// or MPL2 in Windows-1250, or "NPc0" when there is none. No account is
// needed. The site's catalogue search is an HTML page behind a bot check,
// so there is no title search.
//
// Local library files are hashed during preparation (EnrichWithLocal). For
// a stream, the automatic worker hashes the playing file with one 10 MiB
// read of its start through the playback reader, whose block cache usually
// holds those bytes already (automaticNapiHash); the hash is cached per
// title and release, so each file is read once.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const (
	napiprojektBaseURL = "https://napiprojekt.pl"
	napiprojektPath    = "/unit_napisy/dl.php"
	napiHashBytes      = 10 << 20
	napiNotFound       = "NPc0"
)

func (s *Service) napiprojektEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.napiprojekt.Enabled && s.dir != ""
}

// NapiProjektEnabled reports whether local enrichment should compute the
// NapiProjekt hash.
func (s *Service) NapiProjektEnabled() bool { return s != nil && s.napiprojektEnabled() }

// UpdateNapiProjekt swaps the NapiProjekt settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateNapiProjekt(cfg config.NapiProjekt) {
	s.mu.Lock()
	s.napiprojekt = cfg
	s.mu.Unlock()
}

// NapiHash is the NapiProjekt hash: the MD5 of the first 10 MiB (or of the
// whole file when smaller), as 32 lowercase hex digits.
func NapiHash(r io.ReaderAt, size int64) (string, error) {
	if size < 1<<20 {
		return "", errors.New("napiprojekt hash requires at least 1 MiB")
	}
	// One ranged read, so a remote source fetches the range in one run.
	return napiHashOf(r, min(size, napiHashBytes))
}

// RememberNapiHash records a local file's NapiProjekt hash for later searches.
func (s *Service) RememberNapiHash(key core.RatingKey, releaseName, hash string) {
	if key == 0 || !isHex(hash, 32) {
		return
	}
	s.mu.Lock()
	if s.napiHashes == nil || len(s.napiHashes) >= 4096 {
		s.napiHashes = map[videoHashKey]string{}
	}
	s.napiHashes[videoHashKey{key, strings.ToLower(releaseName)}] = hash
	s.mu.Unlock()
}

func (s *Service) lookupNapiHash(title *core.Title, releaseName string) string {
	if title == nil || title.Key == 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.napiHashes[videoHashKey{title.Key, strings.ToLower(releaseName)}]
}

// napiToken is the check value NapiProjekt wants beside the hash, as its
// reference client computes it.
func napiToken(hash string) string {
	idx := []int{0xe, 0x3, 0x6, 0x8, 0x2}
	mul := []int64{2, 2, 5, 4, 3}
	add := []int{0, 0xd, 0x10, 0xb, 0x5}
	var out strings.Builder
	for i := range idx {
		d, _ := strconv.ParseInt(hash[idx[i]:idx[i]+1], 16, 64)
		t := add[i] + int(d)
		// The reference client slices past the end without complaint,
		// which leaves one digit; do the same.
		v, _ := strconv.ParseInt(hash[t:min(t+2, len(hash))], 16, 64)
		s := strconv.FormatInt(v*mul[i], 16)
		out.WriteByte(s[len(s)-1])
	}
	return out.String()
}

func napiprojektRequest(ctx context.Context, base, agent, hash string) (*http.Request, error) {
	v := url.Values{}
	v.Set("l", "PL")
	v.Set("f", hash)
	v.Set("t", napiToken(hash))
	v.Set("v", "dreambox")
	v.Set("kolejka", "false")
	v.Set("nick", "")
	v.Set("pass", "")
	v.Set("napios", "Linux")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+napiprojektPath+"?"+v.Encode(), nil)
	if err != nil {
		return nil, logredact.TransportError(err, "napiprojekt", nil)
	}
	req.Header.Set("User-Agent", agent)
	return req, nil
}

// readNapiProjekt returns the raw subtitle, or nil when there is none.
func readNapiProjekt(resp *http.Response) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, refusedResponse(fmt.Errorf("napiprojekt: HTTP %d", resp.StatusCode), resp, time.Now())
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil {
		return nil, logredact.TransportError(err, "napiprojekt", nil)
	}
	if len(body) > maxSubtitleBytes {
		return nil, fmt.Errorf("napiprojekt: answer too large")
	}
	if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("napiprojekt: unreadable answer")
		}
		body, err = io.ReadAll(io.LimitReader(zr, maxSubtitleBytes+1))
		if err != nil || len(body) > maxSubtitleBytes {
			return nil, fmt.Errorf("napiprojekt: unreadable answer")
		}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte(napiNotFound)) {
		return nil, nil
	}
	return body, nil
}

// askNapiProjekt looks the hash up and returns the subtitle as SubRip, or nil
// when NapiProjekt has none Ether can time.
func (s *Service) askNapiProjekt(ctx context.Context, hash string) ([]byte, error) {
	s.mu.Lock()
	base := s.napiprojektBase
	s.mu.Unlock()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		return napiprojektRequest(ctx, base, s.agent, hash)
	})
	if err != nil {
		return nil, logredact.TransportError(err, "napiprojekt", nil)
	}
	defer resp.Body.Close()
	raw, err := readNapiProjekt(resp)
	if err != nil || raw == nil {
		return nil, err
	}
	// NapiProjekt sends no frame rate. Its answer is for this exact file, so
	// the automatic worker's probed frame rate times an untimed MicroDVD
	// file; without one (and without a "{1}{1}fps" line) it is skipped.
	srt, ok := legacySubtitleSRT(toUTF8Lang(raw, "pl"), automaticFPS(ctx))
	if !ok {
		return nil, nil
	}
	return []byte(srt), nil
}

const napiprojektTitle = "NapiProjekt"

func napiprojektKey(hash string) string { return config.SubtitleProviderNapiProjekt + ":" + hash }

func (s *Service) searchNapiProjekt(ctx context.Context, title *core.Title, lang, releaseName string) ([]Candidate, error) {
	if title == nil || !matchesSearchLanguages(lang, "pl") {
		return nil, nil
	}
	hash := s.lookupNapiHash(title, releaseName)
	searchOnly := ctx.Value(subtitleSearchOnlyKey{}) == true
	if hash == "" && !searchOnly {
		hash = s.automaticNapiHash(ctx, title, releaseName)
	}
	if hash == "" {
		return nil, nil
	}
	key := napiprojektKey(hash)
	if s.negativeHit(key) {
		return nil, nil
	}
	srt := s.keptProviderSubtitle(key)
	if srt == nil {
		if searchOnly {
			return nil, nil
		}
		var err error
		if srt, err = s.askNapiProjekt(ctx, hash); err != nil {
			return nil, err
		}
		if srt == nil {
			s.recordNegative(ctx, key)
			return nil, nil
		}
		s.keepProviderSubtitle(key, srt)
	}
	return []Candidate{{
		FileID:   providerKeyFileID(key),
		FileName: napiprojektFileName(releaseName),
		Language: "pl",
		// The hash matches the playing file, so the subtitle is for this release.
		Release:     releaseName,
		HashMatch:   true,
		Provider:    napiprojektTitle,
		ProviderID:  config.SubtitleProviderNapiProjekt,
		providerKey: key,
	}}, nil
}

func (s *Service) downloadNapiProjekt(ctx context.Context, c Candidate) ([]byte, error) {
	if srt := s.keptProviderSubtitle(c.providerKey); srt != nil {
		return srt, nil
	}
	hash, ok := strings.CutPrefix(c.providerKey, config.SubtitleProviderNapiProjekt+":")
	if !ok || !isHex(hash, 32) {
		return nil, fmt.Errorf("napiprojekt: candidate has no file hash")
	}
	srt, err := s.askNapiProjekt(ctx, hash)
	if err != nil {
		return nil, err
	}
	if srt == nil {
		return nil, core.ErrNotFound
	}
	s.keepProviderSubtitle(c.providerKey, srt)
	return srt, nil
}

// TestNapiProjekt checks that NapiProjekt answers, with one lookup of a file
// no one has.
func TestNapiProjekt(ctx context.Context) error {
	return testNapiProjekt(ctx, egress.Client(egress.CapMetadata, 10*time.Second), napiprojektBaseURL)
}

func testNapiProjekt(ctx context.Context, hc *http.Client, base string) error {
	req, err := napiprojektRequest(ctx, base, "Ether v1", strings.Repeat("0", 32))
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return logredact.TransportError(err, "napiprojekt", nil)
	}
	defer resp.Body.Close()
	_, err = readNapiProjekt(resp)
	return err
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func napiprojektFileName(releaseName string) string {
	name := filepath.Base(strings.TrimSpace(releaseName))
	if name == "" || name == "." || name == "/" {
		return "video.mkv"
	}
	return name
}

// NapiProjekt returns the subtitle in the lookup response and rejects an
// immediate repeat. Keep the converted result briefly for a subsequent pick.
const (
	providerKeepMax = 32
	providerKeepFor = time.Hour
	// providerKeepBytes caps the memory all kept subtitles may use, and
	// providerKeepItemMax a single one; a larger subtitle is not kept and a
	// pick asks again.
	providerKeepBytes   = 32 << 20
	providerKeepItemMax = 4 << 20
)

type keptSubtitle struct {
	srt []byte
	at  time.Time
}

func (s *Service) keepProviderSubtitle(key string, srt []byte) {
	if len(srt) > providerKeepItemMax {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.providerKept == nil {
		s.providerKept = map[string]keptSubtitle{}
	}
	now := s.now()
	delete(s.providerKept, key)
	total := 0
	for k, v := range s.providerKept {
		if now.Sub(v.at) > providerKeepFor {
			delete(s.providerKept, k)
			continue
		}
		total += len(v.srt)
	}
	for len(s.providerKept) > 0 && (len(s.providerKept) >= providerKeepMax || total+len(srt) > providerKeepBytes) {
		var oldest string
		for k, v := range s.providerKept {
			if oldest == "" || v.at.Before(s.providerKept[oldest].at) {
				oldest = k
			}
		}
		total -= len(s.providerKept[oldest].srt)
		delete(s.providerKept, oldest)
	}
	s.providerKept[key] = keptSubtitle{srt: srt, at: now}
}

func (s *Service) keptProviderSubtitle(key string) []byte {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.providerKept[key]
	if !ok || s.now().Sub(v.at) > providerKeepFor {
		return nil
	}
	return v.srt
}
