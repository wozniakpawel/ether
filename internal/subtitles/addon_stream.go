package subtitles

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const addonSubtitlePrefix = "addon-stream-"

// pluginSubtitleOwner marks a sealed payload whose file a plugin listed. Its
// URL is authorized against that plugin's network grants when fetched.
const pluginSubtitleOwner = "plugin:"

// PluginURLAuthorizer checks a URL against a plugin's network grants and
// returns the context to fetch it with.
type PluginURLAuthorizer func(ctx context.Context, pluginID string, u *url.URL) (context.Context, error)

// PluginSubtitlePayload is the plain text sealed (with
// core.AddonSubtitleSealContext) as the reference of a subtitle file a
// plugin's source lists.
func PluginSubtitlePayload(pluginID, lang, link string) string {
	return pluginSubtitleOwner + pluginID + "\n" + lang + "\n" + link
}

// SetPluginURLAuthorizer installs the check for plugin subtitle files. Without
// one they are not fetched.
func (s *Service) SetPluginURLAuthorizer(fn PluginURLAuthorizer) {
	if s == nil {
		return
	}
	if fn == nil {
		s.pluginURLs.Store(nil)
		return
	}
	s.pluginURLs.Store(&fn)
}

var addonSubtitleClient = (&safefetch.Guard{}).Client(egress.Client(egress.CapStremio, 5*time.Second))

// pluginSubtitleClient reads plugin subtitle files as kind sources read media:
// on the plugins egress route, with the destination policy each request's
// context carries.
var pluginSubtitleClient = (&safefetch.Guard{}).Client(egress.Client(egress.CapPlugins, 5*time.Second))

func addonSidecarCandidates(tracks []core.AddonSubtitle) []core.StreamInfo {
	var out []core.StreamInfo
	for _, track := range tracks {
		if !config.IsSealed(track.Reference) {
			continue
		}
		id := addonSubtitlePrefix + base64.RawURLEncoding.EncodeToString([]byte(track.Reference))
		codec := track.Codec
		if codec == "" {
			codec = "srt"
		}
		out = append(out, core.StreamInfo{
			Type: "subtitle", Codec: codec, Language: track.Language, Title: track.Label,
			Forced: track.Forced, External: true, ExternalURL: URLPrefix + id,
		})
	}
	return out
}

// Listing a source's sidecars does not fetch their files. Resolve the sealed
// link when the player requests the track or the encoder needs to stage it.
func (s *Service) cacheAddonSubtitle(id string) (string, error) {
	if s.addonSubtitleSealer == nil || len(id) > 8192 {
		return "", core.ErrNotFound
	}
	ref, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, addonSubtitlePrefix))
	if err != nil || !config.IsSealed(string(ref)) {
		return "", core.ErrNotFound
	}
	plain, _, err := s.addonSubtitleSealer.OpenField(string(ref), core.AddonSubtitleSealContext)
	if err != nil {
		return "", core.ErrNotFound
	}
	parts := strings.SplitN(plain, "\n", 3)
	if len(parts) != 3 || parts[0] == "" {
		return "", core.ErrNotFound
	}
	origin, lang, link := parts[0], parts[1], parts[2]
	c := Candidate{Language: lang, DownloadURL: link, addonOrigin: origin}
	if plugin, ok := strings.CutPrefix(origin, pluginSubtitleOwner); ok {
		if plugin == "" {
			return "", core.ErrNotFound
		}
		c.addonOrigin, c.addonPlugin = "", plugin
	}
	digest := sha256.Sum256([]byte(plain))
	cacheID := addonSubtitlePrefix + hex.EncodeToString(digest[:])
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.fetchAndCache(ctx, cacheID, c, 0)
}

// fetchPluginSubtitle reads a subtitle file a plugin listed. The URL and every
// redirect hop must pass the plugin's network grants now, and each request
// uses the context the check returns, so only a host the owner granted that
// plugin may resolve to a private address.
func (s *Service) fetchPluginSubtitle(ctx context.Context, pluginID, link string) ([]byte, error) {
	authorize := s.pluginURLs.Load()
	u, err := url.Parse(link)
	if authorize == nil || err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, core.ErrNotFound
	}
	authCtx, err := (*authorize)(ctx, pluginID, u)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	release, err := acquireDownloadHost(ctx, strings.ToLower(u.Host))
	if err != nil {
		return nil, err
	}
	defer release()
	base := s.addonClient
	if base == nil {
		base = pluginSubtitleClient
	}
	client := *base
	guard := base.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return core.ErrNotAvailable
		}
		hopCtx, err := (*authorize)(next.Context(), pluginID, next.URL)
		if err != nil {
			return err
		}
		*next = *next.WithContext(hopCtx)
		if guard != nil {
			return guard(next, via)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(authCtx, http.MethodGet, link, nil)
	if err != nil {
		return nil, core.ErrNotFound
	}
	return readAddonSubtitle(&client, req)
}

func fetchAddonSubtitle(ctx context.Context, client *http.Client, origin, link string) ([]byte, error) {
	u, err := url.Parse(link)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, core.ErrNotFound
	}
	release, err := acquireDownloadHost(ctx, strings.ToLower(u.Host))
	if err != nil {
		return nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(safefetch.WithTrustedOriginFor(ctx, origin, link), http.MethodGet, link, nil)
	if err != nil {
		return nil, core.ErrNotFound
	}
	return readAddonSubtitle(client, req)
}

func readAddonSubtitle(client *http.Client, req *http.Request) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, refusedResponse(core.ErrNotAvailable, resp, time.Now())
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil || len(data) > maxSubtitleBytes {
		return nil, core.ErrNotAvailable
	}
	return data, nil
}
