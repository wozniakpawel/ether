package subtitles

// Napisy24 public title search.
//
// The site answers subtitle clients (the Napisy24 Stremio add-ons) without a
// login at
//
//	GET https://napisy24.pl/libs/webapi.php?imdb=<tt id>   (or ?title=<title>)
//
// with an XML declaration followed by <subtitle> elements and no root
// element, or the text "brak wynikow" when there are none. Each subtitle
// names its releases, the release's running time and frame rate, the
// translator and, for episodes, the season and episode. A pick downloads
//
//	GET https://napisy24.pl/run/pages/download.php?napisId=<id>&typ=sr
//
// a zip holding the subtitle. The site's rules forbid bulk automated
// downloading: Ether downloads one subtitle per pick and caches it.
//
// These listings have no file hash. The picker judges them by release name.
// The stated frame
// rate is kept with the candidate for timing correction (FitFrameRateHeuristic).

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const (
	napisy24SearchPath   = "/libs/webapi.php"
	napisy24DownloadPath = "/run/pages/download.php"
	napisy24NoResults    = "brak wynikow"
	// One title rarely has more; the picker needs only the best few.
	napisy24MaxTitleResults = 40
)

type napisy24Listing struct {
	ID       string `xml:"id"`
	Title    string `xml:"title"`
	IMDB     string `xml:"imdb"`
	Year     string `xml:"year"`
	Release  string `xml:"release"`
	Language string `xml:"language"`
	CD       string `xml:"cd"`
	FPS      string `xml:"fps"`
	Author   string `xml:"author"`
	Season   string `xml:"season"`
	Episode  string `xml:"episode"`
}

// napisy24TitleQuery is the one search Ether sends for a title: by IMDb id
// when known (the episode's own id for an episode), else by title ("Show
// 2x01" for an episode, as Napisy24 names them).
func napisy24TitleQuery(title *core.Title) (url.Values, bool) {
	q := url.Values{}
	if title.Type == core.TypeEpisode {
		season, episode := title.Season, title.Episode
		if season == 0 && title.Key.Kind() == core.KindEpisode {
			season, episode = title.Key.Season(), title.Key.Episode()
		}
		if season <= 0 || episode <= 0 {
			return nil, false
		}
		// Napisy24 files an episode under the episode's own IMDb id; the
		// show's id finds nothing ("brak wynikow", checked live).
		if imdb := normalizedIMDB(title.IDs.IMDB); imdb != "" && imdb != normalizedIMDB(title.ShowIDs.IMDB) {
			q.Set("imdb", imdb)
			return q, true
		}
		name := strings.TrimSpace(title.ShowOriginalTitle)
		if name == "" {
			name = strings.TrimSpace(title.ShowTitle)
		}
		if name == "" {
			return nil, false
		}
		q.Set("title", fmt.Sprintf("%s %dx%02d", name, season, episode))
		return q, true
	}
	if imdb := normalizedIMDB(title.IDs.IMDB); imdb != "" {
		q.Set("imdb", imdb)
		return q, true
	}
	name := strings.TrimSpace(title.OriginalTitle)
	if name == "" {
		name = strings.TrimSpace(title.Title)
	}
	if name == "" || title.Year == 0 {
		return nil, false
	}
	q.Set("title", name)
	return q, true
}

var imdbID = regexp.MustCompile(`^tt\d{5,10}$`)

func normalizedIMDB(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if !strings.HasPrefix(id, "tt") {
		id = "tt" + id
	}
	if !imdbID.MatchString(id) {
		return ""
	}
	return id
}

var napisy24Break = regexp.MustCompile(`(?i)<br\s*/?>`)

// parseNapisy24Listings reads webapi.php's root-less XML.
func parseNapisy24Listings(body []byte) ([]napisy24Listing, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || strings.EqualFold(string(trimmed), napisy24NoResults) {
		return nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("<?xml")) {
		if end := bytes.Index(trimmed, []byte("?>")); end >= 0 {
			trimmed = trimmed[end+2:]
		}
	}
	if !bytes.HasPrefix(bytes.TrimSpace(trimmed), []byte("<subtitle")) {
		return nil, fmt.Errorf("napisy24: unreadable search answer")
	}
	wrapped := append(append([]byte("<subtitles>"), napisy24Break.ReplaceAll(trimmed, nil)...), []byte("</subtitles>")...)
	d := xml.NewDecoder(bytes.NewReader(wrapped))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	var doc struct {
		Subtitles []napisy24Listing `xml:"subtitle"`
	}
	if err := d.Decode(&doc); err != nil {
		return nil, fmt.Errorf("napisy24: unreadable search answer")
	}
	return doc.Subtitles, nil
}

func napisy24ListingCandidates(title *core.Title, query url.Values, listings []napisy24Listing) []Candidate {
	var out []Candidate
	season, episode := title.Season, title.Episode
	if season == 0 && title.Key.Kind() == core.KindEpisode {
		season, episode = title.Key.Season(), title.Key.Episode()
	}
	for _, l := range listings {
		id := strings.TrimSpace(l.ID)
		if n, err := strconv.ParseUint(id, 10, 63); err != nil || n == 0 {
			continue
		}
		if lang := strings.TrimSpace(l.Language); lang != "" && !strings.EqualFold(lang, "pl") {
			continue
		}
		// A subtitle split over several CDs does not fit one file.
		if cd := strings.TrimSpace(l.CD); cd != "" && cd != "1" {
			continue
		}
		if imdb := query.Get("imdb"); imdb != "" && normalizedIMDB(l.IMDB) != "" && normalizedIMDB(l.IMDB) != imdb {
			continue
		}
		if title.Type == core.TypeEpisode {
			// An episode must name its own season and episode.
			s, errS := strconv.Atoi(strings.TrimSpace(l.Season))
			e, errE := strconv.Atoi(strings.TrimSpace(l.Episode))
			if errS != nil || errE != nil || s != season || e != episode {
				continue
			}
		} else if query.Get("imdb") == "" {
			// A title search matches by name: keep the title's year (±1).
			y, err := strconv.Atoi(strings.TrimSpace(l.Year))
			if err != nil || y < title.Year-1 || y > title.Year+1 {
				continue
			}
		}
		var releases []string
		for _, r := range strings.Split(l.Release, ";") {
			if r = strings.TrimSpace(r); r != "" {
				releases = append(releases, r)
			}
		}
		release := ""
		if len(releases) > 0 {
			release = releases[0]
		}
		fps, _ := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(l.FPS), ",", "."), 64)
		author := strings.TrimSpace(l.Author)
		if strings.EqualFold(author, "N/A") {
			author = ""
		}
		key := config.SubtitleProviderNapisy24 + ":id:" + id
		out = append(out, Candidate{
			FileID:      providerKeyFileID(key),
			FileName:    release,
			Language:    "pl",
			Release:     release,
			Releases:    releases,
			FPS:         fps,
			Uploader:    author,
			Provider:    "Napisy24",
			ProviderID:  config.SubtitleProviderNapisy24,
			providerKey: key,
		})
		if len(out) == napisy24MaxTitleResults {
			break
		}
	}
	return out
}

func napisy24SearchRequest(ctx context.Context, base, agent string, query url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+napisy24SearchPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	req.Header.Set("User-Agent", agent)
	return req, nil
}

func readNapisy24Listings(resp *http.Response) ([]napisy24Listing, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("napisy24: search HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	if len(body) > maxSubtitleBytes {
		return nil, fmt.Errorf("napisy24: search answer too large")
	}
	return parseNapisy24Listings(body)
}

// searchNapisy24Title lists Napisy24's Polish subtitles for the title.
func (s *Service) searchNapisy24Title(ctx context.Context, title *core.Title) ([]Candidate, error) {
	query, ok := napisy24TitleQuery(title)
	if !ok {
		return nil, nil
	}
	key := config.SubtitleProviderNapisy24 + ":search:" + query.Encode()
	if s.negativeHit(key) {
		return nil, nil
	}
	s.mu.Lock()
	base := s.napisy24Base
	s.mu.Unlock()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		return napisy24SearchRequest(ctx, base, s.agent, query)
	})
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	defer resp.Body.Close()
	listings, err := readNapisy24Listings(resp)
	if err != nil {
		return nil, err
	}
	cands := napisy24ListingCandidates(title, query, listings)
	if len(cands) == 0 {
		s.recordNegative(ctx, key)
	}
	return cands, nil
}

func napisy24ListingID(key string) (string, bool) {
	id, ok := strings.CutPrefix(key, config.SubtitleProviderNapisy24+":id:")
	if !ok {
		return "", false
	}
	if n, err := strconv.ParseUint(id, 10, 63); err != nil || n == 0 {
		return "", false
	}
	return id, true
}

// downloadNapisy24Listing fetches a title-search pick. The listing's frame
// rate times a MicroDVD file.
func (s *Service) downloadNapisy24Listing(ctx context.Context, c Candidate, id string) ([]byte, error) {
	s.mu.Lock()
	base := s.napisy24Base
	s.mu.Unlock()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		v := url.Values{}
		v.Set("napisId", id)
		v.Set("typ", "sr")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+napisy24DownloadPath+"?"+v.Encode(), nil)
		if err != nil {
			return nil, logredact.TransportError(err, "napisy24", nil)
		}
		req.Header.Set("User-Agent", s.agent)
		req.Header.Set("Referer", strings.TrimRight(base, "/")+"/")
		return req, nil
	})
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, refusedResponse(fmt.Errorf("napisy24: download HTTP %d", resp.StatusCode), resp, s.now())
	}
	zipped, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	if len(zipped) > maxSubtitleBytes || len(zipped) < 4 || zipped[0] != 'P' || zipped[1] != 'K' {
		return nil, fmt.Errorf("napisy24: download is not a zip")
	}
	srt, ok := napisy24SRT(zipped, c.FPS)
	if !ok {
		return nil, fmt.Errorf("napisy24: subtitle in a format Ether cannot read")
	}
	return srt, nil
}
