package plex

// Live TV wire shapes and route names follow Plex's official PMS OpenAPI 1.2.3
// (DVR, Devices, EPG and Live TV groups). In particular the grid attaches
// broadcast times to Media, not the Video item.

import (
	"context"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/go-chi/chi/v5"
)

const liveProviderPath = "/" + frontend.LiveTVProvider

type liveChannel struct {
	Favorite        bool             `plex:"favorite,omitempty"`
	Availability    string           `plex:"availability,omitempty"`
	ID              string           `plex:"id"`
	GridKey         string           `plex:"gridKey"`
	VCN             string           `plex:"vcn"`
	IsHD            bool             `plex:"isHd"`
	Thumb           string           `plex:"thumb"`
	Art             string           `plex:"art"`
	Image           []model.Image    `plex:"Image"`
	Title           string           `plex:"title"`
	CallSign        string           `plex:"callSign"`
	Language        string           `plex:"language"`
	GenreRatingKeys model.StringList `plex:"genreRatingKeys,omitempty"`
}
type liveMapping struct {
	ChannelKey       string `plex:"channelKey"`
	DeviceIdentifier string `plex:"deviceIdentifier"`
	Enabled          string `plex:"enabled"`
	LineupIdentifier string `plex:"lineupIdentifier"`
}
type liveDevice struct {
	Key            string        `plex:"key"`
	Make           string        `plex:"make"`
	Model          string        `plex:"model"`
	Protocol       string        `plex:"protocol"`
	Sources        string        `plex:"sources"`
	State          string        `plex:"state"`
	Status         string        `plex:"status"`
	Tuners         string        `plex:"tuners"`
	URI            string        `plex:"uri"`
	UUID           string        `plex:"uuid"`
	ChannelMapping []liveMapping `plex:"ChannelMapping"`
}
type liveDVR struct {
	EPGIdentifier string          `plex:"epgIdentifier"`
	Key           string          `plex:"key"`
	Language      string          `plex:"language"`
	Lineup        string          `plex:"lineup"`
	LineupTitle   string          `plex:"lineupTitle,omitempty"`
	Country       string          `plex:"country,omitempty"`
	UUID          string          `plex:"uuid"`
	RefreshedAt   int64           `plex:"refreshedAt"`
	Device        []liveDevice    `plex:"Device"`
	Setting       []model.Setting `plex:"Setting,omitempty"`
}
type liveGrabber struct {
	Title      string `plex:"title"`
	Identifier string `plex:"identifier"`
	Protocol   string `plex:"protocol"`
}
type liveContainer struct {
	Size           int           `plex:"size"`
	Identifier     string        `plex:"identifier"`
	DVR            []liveDVR     `plex:"Dvr"`
	Device         []liveDevice  `plex:"Device"`
	Channel        []liveChannel `plex:"Channel"`
	ChannelMapping []liveMapping `plex:"ChannelMapping"`
	MediaGrabber   []liveGrabber `plex:"MediaGrabber"`
}

func (s *Server) liveTVEnabled() bool {
	return s.svc().liveTV != nil && s.svc().liveTV.Enabled() && s.identity().MyPlexSubscription
}

// liveTVProvider advertises one Live TV MediaProvider: Plex Web labels every
// owned-server Live TV source with serverFriendlyName and repeats What's On
// and Featured per source, so owner groups are published as guide tabs on the
// single provider rather than separate sources.
func (s *Server) liveTVProvider(ctx context.Context, u *frontend.User) *model.MediaProvider {
	if !s.liveTVEnabled() || !s.svc().liveTV.VisibleTo(ctx, u) {
		return nil
	}
	filters := s.liveGuideFilters(ctx, u)
	provider := &model.MediaProvider{Extra: []model.Attr{model.A("id", 1), model.A("parentID", 1), model.A("providerIdentifier", "tv.plex.providers.epg.xmltv"), model.A("epgSource", "XMLTV")}, Identifier: frontend.LiveTVProvider, Title: "Live TV", Types: "video", Protocols: "livetv", Feature: []model.Feature{
		{
			Type: "content",
			Key:  liveProviderPath + "/sections",
			// Android uses the DVR provider shape for What's On and Guide
			// pivots. Other clients retain their single directory below.
			Directory: []model.ProviderDirectory{
				{
					ID:     frontend.LiveTVProvider,
					HubKey: liveProviderPath + "/hubs/discover",
					Title:  "Live TV & DVR",
					Pivot: []model.Pivot{
						{ID: "dvr.whatson", Key: liveProviderPath + "/hubs/discover", Type: "hub", Title: "What's On", Context: "content.dvr.discover", Symbol: "star"},
						{ID: "dvr.guide", Key: "view://dvr/guide", Type: "view", Title: "Guide", Context: "content.dvr.guide", Symbol: "guide"},
					},
				},
				{
					Icon:  "/:/resources/dvr/dvr-watchnow-icon.png",
					Key:   liveProviderPath + "/watchnow",
					Title: "Guide",
					Type:  "mixed",
				},
			},
		},
		{Type: "search", Key: liveProviderPath + "/hubs/search"},
		{Type: "universalsearch", Key: liveProviderPath + "/library/search"},
		{Type: "grid", Key: liveProviderPath + "/grid", PromotedGridChannelFilter: []model.GridChannelFilter{{Identifier: "featured", Key: liveProviderPath + "/lineups/dvr/channels/featured", Title: "Featured"}}, GridChannelFilter: filters},
		{Type: "metadata", Key: liveProviderPath + "/metadata"},
		{Type: "livetv", Key: "/livetv/dvrs"},
		{Type: "promoted", Key: liveProviderPath + "/hubs/discover?promoted=1&includeTypeFirst=1"},
	}}
	// PMS advertises this provider feature to enable Record in the guide.
	if recorder, ok := s.svc().liveTV.(frontend.LiveDVR); ok && recorder.LiveRecordAccess(ctx, u) == nil {
		provider.Feature = append(provider.Feature, model.Feature{Type: "subscribe", Flavor: "record"})
	}
	// Native Android needs the DVR directory shape to expose its pivots.
	// Other clients retain the single keyed entry, avoiding duplicate Live TV.
	pr := FromContext(ctx)
	if pr == nil || !strings.EqualFold(pr.Platform, "Android") {
		entry := &provider.Feature[0].Directory[0]
		entry.ID = "livetv"
		entry.Key = liveProviderPath + "/lineups/dvr/channels"
		entry.Type = "livetv"
		provider.Feature[0].Directory = provider.Feature[0].Directory[:1]
	}
	return provider
}

func (s *Server) registerLiveTVRoutes(r chi.Router) {
	guardWithFallback := func(h, unavailable http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			pr := FromContext(r.Context())
			if !(s.liveTVEnabled() || s.isCatchUpMediaRequest(r, pr)) || !s.svc().liveTV.VisibleTo(r.Context(), pr.User) {
				unavailable(w, r)
				return
			}
			if c := chi.URLParam(r, "consumer"); c != "" && c != "0" {
				writeHTTPError(w, 404)
				return
			}
			if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
				writeHTTPError(w, 403)
				return
			}
			h(w, r)
		}
	}
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return guardWithFallback(h, func(w http.ResponseWriter, _ *http.Request) {
			writeHTTPError(w, http.StatusNotFound)
		})
	}
	get := func(path string, h http.HandlerFunc) { r.Get(path, guard(h)); r.Head(path, guard(h)) }
	get("/media/subscriptions", s.handleLiveSubscriptions)
	r.Post("/media/subscriptions", guard(s.handleDVRCreate))
	get("/media/subscriptions/template", s.handleDVRTemplate)
	get("/media/subscriptions/scheduled", s.handleDVRScheduled)
	r.Post("/media/subscriptions/process", guard(s.handleDVRProcess))
	r.Put("/media/subscriptions/{subscription}", guard(s.handleDVRSubscription))
	get("/livetv/dvrs/{dvr}/prefs", s.handleDVRPrefs)
	r.Put("/livetv/dvrs/{dvr}/prefs", guard(s.handleDVRPrefs))
	get("/media/subscriptions/{subscription}", s.handleLiveSubscription)
	r.Delete("/media/subscriptions/{subscription}", guard(s.handleLiveSubscriptionStop))
	get("/media/grabbers/operations/{operation}", s.handleLiveOperation)
	r.Delete("/media/grabbers/operations/{operation}", guard(s.handleLiveOperationStop))
	listDVRs := func(w http.ResponseWriter, r *http.Request) {
		if live := s.svc().liveTV; live == nil || !live.Enabled() ||
			(s.identity().MyPlexSubscription && !live.VisibleTo(r.Context(), FromContext(r.Context()).User)) {
			s.write(w, r, &liveContainer{Size: 0, Identifier: frontend.LiveTVProvider, DVR: []liveDVR{}})
			return
		}
		guard(s.handleLiveDVRs)(w, r)
	}
	r.Get("/livetv/dvrs", listDVRs)
	r.Head("/livetv/dvrs", listDVRs)
	get("/livetv/dvrs/{dvr}", s.handleLiveDVRs)
	r.Post("/livetv/dvrs/{dvr}/channels/{channel}/tune", guard(s.handleLiveTune))
	get("/media/grabbers", s.handleLiveGrabbers)
	get("/media/grabbers/devices", s.handleLiveDevices)
	get("/media/grabbers/devices/{device}", s.handleLiveDevices)
	get("/media/grabbers/devices/{device}/channels", s.handleLiveChannels)
	get("/media/grabbers/devices/{device}/channelmap", s.handleLiveChannels)
	for _, path := range []string{"/livetv/epg/channels", "/livetv/epg/lineupchannels", "/livetv/epg/channelmap", liveProviderPath + "/lineups/dvr/channels"} {
		get(path, s.handleLiveChannels)
	}
	get(liveProviderPath, s.handleLiveRoot)
	get(liveProviderPath+"/sections", s.handleLiveRoot)
	get(liveProviderPath+"/lineups/dvr/channels/featured", s.handleLiveChannels)
	get(liveProviderPath+"/guides/{guide}/channels", s.handleLiveChannels)
	get(liveProviderPath+"/categories/{category}/channels", s.handleLiveChannels)
	get(liveProviderPath+"/grid", s.handleLiveGuide)
	get(liveProviderPath+"/metadata/{programme}", s.handleLiveGuide)
	get(liveProviderPath+"/channels/{channel}", s.handleLiveChannel)
	get(liveProviderPath+"/hubs", s.handleLiveHubs)
	get(liveProviderPath+"/hubs/sections/home", s.handleLiveHubs)
	get(liveProviderPath+"/hubs/discover", s.handleLiveHubs)
	get(liveProviderPath+"/hubs/promoted", s.handleLiveHubs)
	search := guardWithFallback(s.handleLiveChannelSearch, func(w http.ResponseWriter, r *http.Request) {
		s.write(w, r, &model.MediaContainer{Identifier: frontend.LiveTVProvider})
	})
	for _, path := range []string{liveProviderPath + "/library/search", liveProviderPath + "/hubs/search"} {
		r.Get(path, search)
		r.Head(path, search)
	}
	r.Get(liveProgrammeArtPrefix+"{programme}/{kind}", s.handleLiveProgrammeArt)
	r.Head(liveProgrammeArtPrefix+"{programme}/{kind}", s.handleLiveProgrammeArt)
	get(liveProviderPath+"/home/{row}", s.handleLiveHomeRow)
	get(liveProviderPath+"/watchnow", s.handleLiveWatchNow)
	get(liveProviderPath+"/watchnow/all", s.handleLiveGuide)
	get(liveProviderPath+"/watchnow/tonight", s.handleLiveGuide)
	get(liveProviderPath+"/watchnow/categories/{category}", s.handleLiveGuide)
	get(liveProviderPath+"/watchnow/categories/{category}/channels", s.handleLiveChannels)
	get(liveProviderPath+"/sections/{section}/all", s.handleLiveGuide)
	r.Get("/library/catchup/art/{key}/{kind}", s.catchUpArt)
	r.Head("/library/catchup/art/{key}/{kind}", s.catchUpArt)
	get("/livetv/guide.xml", func(w http.ResponseWriter, r *http.Request) {
		s.svc().liveTV.ServeXMLTV(w, r, FromContext(r.Context()).User)
	})
	get("/livetv/channels/{channel}/logo.svg", s.handleLiveLogo)
	get("/livetv/channels/{channel}/logo.png", s.handleLiveRasterLogo)
	// No viewer guard: Plex's cloud fetches it without credentials; the
	// signature is the authorization.
	r.Get(signedLogoPrefix+"{channel}/{signature}", s.handleSignedLiveLogo)
	r.Head(signedLogoPrefix+"{channel}/{signature}", s.handleSignedLiveLogo)
	get("/livetv/sessions", s.handleLiveSessions)
	get("/livetv/sessions/{session}", s.handleLiveSession)
	r.Delete("/livetv/sessions/{session}", guard(func(w http.ResponseWriter, r *http.Request) {
		err := s.stopLiveSession(r.Context(), chi.URLParam(r, "session"), FromContext(r.Context()))
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.writeEmpty(w, r)
	}))
	get("/livetv/sessions/{session}/{consumer}/dash/{rep}/{part}", func(w http.ResponseWriter, r *http.Request) {
		rep, err := strconv.Atoi(chi.URLParam(r, "rep"))
		part := chi.URLParam(r, "part")
		init := part == "header"
		n, e := strconv.Atoi(strings.TrimSuffix(part, ".m4s"))
		if err != nil || rep < 0 || (!init && (e != nil || n < 0 || !strings.HasSuffix(part, ".m4s"))) {
			writeHTTPError(w, 404)
			return
		}
		s.svc().liveTV.ServeDASHPart(w, r, chi.URLParam(r, "session"), FromContext(r.Context()).User, rep, n, init)
	})
	get("/livetv/sessions/{session}/{consumer}/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		if chi.URLParam(r, "consumer") != "0" {
			writeHTTPError(w, 404)
			return
		}
		s.svc().liveTV.ServePlaylist(w, r, chi.URLParam(r, "session"), FromContext(r.Context()).User)
	})
	get("/livetv/sessions/{session}/{consumer}/relay/{segment}", func(w http.ResponseWriter, r *http.Request) {
		n, ok := frontend.ParseSegmentName(chi.URLParam(r, "segment"))
		if !ok {
			writeHTTPError(w, 404)
			return
		}
		cw := s.newCountWriter(w, r)
		s.svc().liveTV.ServeRelaySegment(cw, r, chi.URLParam(r, "session"), n, FromContext(r.Context()).User)
		cw.finish()
	})

	get("/livetv/sessions/{session}/{consumer}/resource/{resource}", func(w http.ResponseWriter, r *http.Request) {
		s.svc().liveTV.ServeResource(w, r, chi.URLParam(r, "session"), chi.URLParam(r, "resource"), FromContext(r.Context()).User)
	})

}
func (s *Server) liveDevices(r *http.Request) ([]liveDevice, error) {
	cs, err := s.svc().liveTV.AllowedChannels(r.Context(), FromContext(r.Context()).User)
	if err != nil {
		return nil, err
	}
	maps := []liveMapping{}
	for _, c := range cs {
		maps = append(maps, liveMapping{c.ID, c.Number, "1", c.GuideID})
	}
	return []liveDevice{{Key: "1", Make: "Ether", Model: "Owner channels", Protocol: "livetv", Sources: "IPTV,Virtual", State: "1", Status: "1", Tuners: "4", URI: "device://tv.plex.grabbers.ether/1", UUID: s.identity().MachineIdentifier + "-livetv", ChannelMapping: maps}}, nil
}
func (s *Server) handleLiveDVRs(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "dvr"); id != "" && id != "1" {
		writeHTTPError(w, 404)
		return
	}
	devices, err := s.liveDevices(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var settings []model.Setting
	if rec, ok := s.svc().liveTV.(frontend.LiveDVR); ok {
		if opts, err := rec.LiveDVRDefaults(r.Context(), FromContext(r.Context()).User, nil); err == nil {
			settings = dvrPaddingSettings(recordingLabels(r), opts)
			w.Header().Set("Cache-Control", "private, no-store")
		}
	}
	s.write(w, r, &liveContainer{Size: 1, Identifier: frontend.LiveTVProvider, DVR: []liveDVR{{EPGIdentifier: frontend.LiveTVProvider, Key: "1", Language: "eng", Lineup: "lineup://" + frontend.LiveTVProvider + "/dvr", LineupTitle: "Ether Live TV", Country: "USA", UUID: s.identity().MachineIdentifier + "-livetv", RefreshedAt: s.liveLineupRefreshedAtFor(FromContext(r.Context()).User), Device: devices, Setting: settings}}})
}

func (s *Server) liveLineupRefreshedAtFor(u *frontend.User) int64 {
	if s.svc().liveTV != nil {
		if at := s.svc().liveTV.LineupChangedFor(u); !at.IsZero() {
			return at.Unix()
		}
	}
	return s.now().Unix()
}

// NotifyLiveLineup tells connected Plex clients to reload the DVR lineup and
// guide. Channel create and delete call it through LiveTV.SetOnChange.
func (s *Server) NotifyLiveLineup() {
	s.NotifyLiveLineupFor(0)
}

// NotifyLiveLineupFor confines personal guide invalidation to its viewer.
func (s *Server) NotifyLiveLineupFor(viewer int64) {
	now := s.liveLineupRefreshedAtFor(&frontend.User{ID: viewer})
	s.publishNotification(model.NotificationContainer{
		Type: "activity",
		Size: 1,
		ActivityNotification: []model.ActivityNotification{{
			Event: "ended",
			UUID:  "ether-livetv-lineup",
			Activity: &model.Activity{
				UUID:     "ether-livetv-lineup",
				Type:     "livetv.guide",
				Title:    "Live TV lineup",
				Progress: 100,
			},
		}},
	}, viewer)
	s.publishNotification(model.NotificationContainer{
		Type: "timeline",
		Size: 1,
		TimelineEntry: []model.TimelineEntry{{
			Identifier: frontend.LiveTVProvider,
			SectionID:  "1",
			ItemID:     "1",
			Type:       1,
			Title:      "Live TV",
			State:      5,
			UpdatedAt:  now,
		}},
	}, viewer)
}
func (s *Server) handleLiveGrabbers(w http.ResponseWriter, r *http.Request) {
	s.write(w, r, &liveContainer{Size: 1, Identifier: frontend.LiveTVProvider, MediaGrabber: []liveGrabber{{Title: "Ether owner channels", Identifier: "tv.plex.grabbers.ether", Protocol: "livetv"}}})
}
func (s *Server) handleLiveDevices(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "device"); id != "" && id != "1" {
		writeHTTPError(w, 404)
		return
	}
	devices, err := s.liveDevices(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.write(w, r, &liveContainer{Size: len(devices), Identifier: frontend.LiveTVProvider, Device: devices})
}
func liveLogo(c frontend.LiveTVChannel) string {
	return "/livetv/channels/" + url.PathEscape(c.ID) + "/logo.png"
}

func isStandaloneGuideLogoClient(pr *Request) bool {
	return pr != nil && (cloudGuideLogoClient(pr) || strings.EqualFold(pr.Product, "Plex Web"))
}

func (s *Server) liveGuideLogo(r *http.Request, c frontend.LiveTVChannel) string {
	if c.ID == "" {
		return ""
	}
	path := liveLogo(c)
	pr := FromContext(r.Context())
	if !isStandaloneGuideLogoClient(pr) || r.Host == "" {
		return path
	}
	scheme, host := s.requestOrigin(r)
	if cloudGuideLogoClient(pr) {
		return s.cloudGuideLogo(r.Context(), c, scheme+"://"+host)
	}
	// These clients load guide thumbnails as standalone URLs without auth headers.
	u := url.URL{Scheme: scheme, Host: host, Path: "/livetv/channels/" + c.ID + "/logo.png", RawPath: path}
	if pr.Token != "" {
		u.RawQuery = url.Values{"X-Plex-Token": {pr.Token}}.Encode()
	}
	return u.String()
}

// requestOrigin is the scheme and host this request reached the server at,
// honouring forwarding headers only from trusted proxies.
func (s *Server) requestOrigin(r *http.Request) (string, string) {
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if clientnet.TrustedPeer(r, clientnet.ProxyPrefixes(s.cfg().Server.EffectiveTrustedProxyCIDRs())...) {
		if proto := r.Header.Get("X-Forwarded-Proto"); proto == "http" || proto == "https" {
			scheme = proto
		}
		if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" && !strings.ContainsAny(forwarded, "/@?#, ") {
			host = forwarded
		}
	}
	return scheme, host
}

func (s *Server) handleLiveChannels(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "device"); id != "" && id != "1" {
		writeHTTPError(w, 404)
		return
	}
	var cs []frontend.LiveTVChannel
	var err error
	if id := chi.URLParam(r, "guide"); id != "" {
		if g, ok := s.svc().liveTV.(frontend.LiveTVGroups); ok {
			cs, err = g.GroupChannels(r.Context(), FromContext(r.Context()).User, id)
		} else {
			err = frontend.ErrNotFound
		}
	} else {
		cs, err = s.svc().liveTV.AllowedChannels(r.Context(), FromContext(r.Context()).User)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	category := chi.URLParam(r, "category")
	if category == "" {
		category = strings.TrimSpace(r.URL.Query().Get("genre"))
	}
	day := s.liveGuideDaySnapshot(r.Context(), FromContext(r.Context()).User)
	genreKeys := map[string]model.StringList{}
	if day != nil {
		genreKeys = day.channelGenres
	}
	if category != "" {
		canonical, ok := normalizeLiveCategory(category)
		if !ok {
			s.writeErr(w, r, frontend.ErrNotFound)
			return
		}
		if day == nil {
			w.Header().Set("Cache-Control", "private, no-store")
			s.write(w, r, &liveContainer{Identifier: frontend.LiveTVProvider})
			return
		}
		filtered := make([]frontend.LiveTVChannel, 0)
		for _, c := range cs {
			for _, key := range genreKeys[c.ID] {
				if key == "ether.category."+canonical {
					filtered = append(filtered, c)
					break
				}
			}
		}
		cs = filtered
	}
	s.refreshLiveFavorites(r)
	var favorites map[string]bool
	if service, ok := s.svc().liveTV.(frontend.ChannelFavorites); ok {
		favorites, _ = service.ChannelFavorites(r.Context(), FromContext(r.Context()).User)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	r = s.withGuideLogos(r, cs)
	out := []liveChannel{}
	maps := []liveMapping{}
	for _, c := range cs {
		var availability string
		if c.Health == "unavailable" {
			availability = c.Health
		}
		logo := s.liveGuideLogo(r, c)
		out = append(out, liveChannel{Favorite: favorites[c.ID], Availability: availability, ID: c.ID, GridKey: c.ID, VCN: c.Number, Thumb: logo, Art: logo, Image: liveChannelImages(c, logo), Title: c.Name, CallSign: c.Name, Language: "eng", GenreRatingKeys: genreKeys[c.ID]})
		maps = append(maps, liveMapping{c.ID, c.Number, "1", c.GuideID})
	}
	s.write(w, r, &liveContainer{Size: len(out), Identifier: frontend.LiveTVProvider, Channel: out, ChannelMapping: maps})
}

const liveProgrammeArtPrefix = liveProviderPath + "/artwork/"

func (s *Server) liveProgrammeArtwork(p frontend.LiveTVProgramme, key frontend.RatingKey, kind, path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") || key == 0 && frontend.ValidArtworkPath(path) {
		return liveProgrammeArtPrefix + url.PathEscape(p.ID) + "/" + kind
	}
	if key == 0 {
		return ""
	}
	if kind == frontend.ImageStill {
		return s.thumbURL(&frontend.Title{Key: key, PosterPath: path})
	}
	return "/library/metadata/" + key.String() + "/art/" + imageStamp(&frontend.Title{Key: key, BackdropPath: path})
}

func (s *Server) handleLiveProgrammeArt(w http.ResponseWriter, r *http.Request) {
	s.serveLiveProgrammeArt(w, r, chi.URLParam(r, "programme"), chi.URLParam(r, "kind"))
}

func (s *Server) serveLiveProgrammeArt(w http.ResponseWriter, r *http.Request, id, kind string) {
	artwork := s.getHost().Artwork
	pr := FromContext(r.Context())
	dash := strings.LastIndexByte(id, '-')
	if artwork == nil || dash <= 0 || (kind != frontend.ImageStill && kind != frontend.ImageBackdrop) ||
		!s.liveTVEnabled() || !s.svc().liveTV.VisibleTo(r.Context(), pr.User) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	ctx := kitimages.TrackCachePolicy(r.Context())
	req := frontend.ArtworkRequest{Viewer: pr.User, Channel: id[:dash], Programme: id}
	images, _, err := artwork.List(frontend.WithoutArtworkMetadata(ctx), req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	for _, img := range images {
		if img.Kind != kind {
			continue
		}
		data, ct, err := artwork.Read(ctx, req, img, frontend.ArtworkTransform{})
		switch {
		case errors.Is(err, frontend.ErrNotFound), errors.Is(err, frontend.ErrUnauthorized):
			writeHTTPError(w, http.StatusNotFound)
			return
		case err != nil:
			// Upstream failures can contain credentials from the stored image URL.
			writeHTTPError(w, http.StatusBadGateway)
			return
		}
		data, ct, err = s.transformPhoto(r, data, ct)
		if err != nil {
			writeHTTPError(w, http.StatusBadGateway)
			return
		}
		w.Header().Add("Vary", "X-Plex-Token")
		w.Header().Add("Vary", "X-Plex-Product")
		writeArtworkBytes(w, r.WithContext(ctx), data, ct, kitimages.Revalidate)
		return
	}
	writeHTTPError(w, http.StatusNotFound)
}

func (s *Server) liveProgrammeMetadata(c frontend.LiveTVChannel, p frontend.LiveTVProgramme, onAir bool, logo string) model.Metadata {
	dur := p.End.Sub(p.Start).Milliseconds()
	rating := p.Item.Rating
	if rating == "" {
		rating = c.Rating
	}
	// A film is a movie only when the guide identifies it as one. XMLTV
	// often omits category and episode numbers for news, sports and shows.
	mediaType := p.Item.MediaType
	if mediaType != "movie" {
		mediaType = "episode"
	}
	md := model.Metadata{
		RatingKey: p.ID, Key: liveProviderPath + "/metadata/" + url.PathEscape(p.ID),
		GUID: "ether://livetv/" + p.ID, Type: mediaType, Title: p.Item.Title,
		Summary: p.Item.Summary, ContentRating: rating, Duration: dur,
		Thumb: s.liveProgrammeArtwork(p, p.Item.Key, frontend.ImageStill, p.Item.Thumb),
		Media: []model.Media{{
			ID: tagID("live-airing", p.ID), Duration: dur, Protocol: "livetv",
			Extra: []model.Attr{
				model.A("beginsAt", p.Start.Unix()),
				model.A("endsAt", p.End.Unix()),
				model.A("channelIdentifier", c.ID),
				model.A("channelID", tagID("live-channel", c.ID)),
				model.A("channelTitle", c.Name),
				model.A("channelCallSign", c.Name),
				model.A("channelVcn", c.Number),
				model.A("channelThumb", logo),
				model.A("channelArt", logo),
				model.A("gridKey", c.ID),
			},
		}},
	}
	md.Art = s.liveProgrammeArtwork(p, p.Item.Key, frontend.ImageBackdrop, p.Item.Art)
	if onAir {
		md.Extra = append(md.Extra, model.A("onAir", true))
		md.Media[0].Extra = append(md.Media[0].Extra, model.A("onAir", true))
	}
	for _, g := range p.Item.Genres {
		md.Genre = append(md.Genre, model.Tag{Tag: g})
	}
	if p.Lens != "" {
		md.Summary = p.Lens + "\n\n" + md.Summary
	}
	if mediaType == "episode" {
		md.Extra = append(md.Extra, model.A("skipParent", true))
		md.GrandparentTitle = p.Item.ShowTitle
		if md.GrandparentTitle == "" {
			md.GrandparentTitle = p.Item.Title
		}
		if p.Item.EpisodeTitle != "" {
			md.Title = p.Item.EpisodeTitle
		}
		if p.Item.Season > 0 {
			md.ParentIndex = model.Ptr(p.Item.Season)
		}
		if p.Item.Episode > 0 {
			md.Index = model.Ptr(p.Item.Episode)
		}
	}
	if p.Item.ReleasedMS > 0 {
		md.OriginallyAvailableAt = time.UnixMilli(p.Item.ReleasedMS).UTC().Format("2006-01-02")
	}
	if s != nil && (strings.HasPrefix(p.Item.GUID, "plex://") || strings.HasPrefix(p.Item.ShowGUID, "plex://")) {
		s.liveGUIDHints.note(p)
	}
	if strings.HasPrefix(p.Item.GUID, "plex://") {
		md.GUID = p.Item.GUID
		if mediaType == "episode" {
			md.GrandparentGUID = p.Item.ShowGUID
			grandparentKey := p.Item.ShowKey
			if grandparentKey == 0 {
				grandparentKey = p.Item.Key
			}
			md.GrandparentThumb = s.liveProgrammeArtwork(p, grandparentKey, frontend.ImageStill, p.Item.Thumb)
			md.GrandparentArt = s.liveProgrammeArtwork(p, grandparentKey, frontend.ImageBackdrop, p.Item.Art)
		}
		md.Media[0].Extra = append(md.Media[0].Extra, model.A("premiere", p.Item.Premiere), model.A("live", p.Item.Live))
	}
	applyLiveArtworkFallback(&md, logo)
	return md
}

// errLiveBadRequest marks a guide query the client got wrong (400, not 500).
var errLiveBadRequest = errors.New("invalid guide request")

func (s *Server) liveGuideMetadata(r *http.Request) ([]model.Metadata, error) {
	return s.liveGuideMetadataCapture(r, nil)
}

func (s *Server) liveGuideMetadataCapture(r *http.Request, captured *[]frontend.LiveTVProgramme) ([]model.Metadata, error) {
	if strings.Contains(r.URL.Path, "/watchnow/") {
		return s.liveDiscoveryMetadata(r, captured)
	}
	from := s.now()
	until := from.Add(time.Second)
	q := r.URL.Query()
	if date := q.Get("date"); date != "" {
		var err error
		from, err = time.Parse("2006-01-02", date)
		if err != nil {
			return nil, fmt.Errorf("%w: date", errLiveBadRequest)
		}
		until = from.Add(24 * time.Hour)
	}
	if raw := firstLiveQuery(q, "beginsAt", "beginsAt>"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: beginsAt", errLiveBadRequest)
		}
		from = time.Unix(n, 0)
		until = from.Add(24 * time.Hour)
	}
	if raw := firstLiveQuery(q, "endsAt", "endsAt<"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: endsAt", errLiveBadRequest)
		}
		until = time.Unix(n, 0)
	}
	gridKey := strings.Join(q["channelGridKey"], ",")
	programmeID := s.movedProgrammeID(chi.URLParam(r, "programme"))
	detailID, noGuideDetail := strings.CutPrefix(programmeID, noGuideProgrammePrefix)
	if id := detailID; id != "" {
		dash := strings.LastIndexByte(id, '-')
		if dash <= 0 {
			return nil, frontend.ErrNotFound
		}
		ms, err := strconv.ParseInt(id[dash+1:], 10, 64)
		if err != nil {
			return nil, frontend.ErrNotFound
		}
		// Programme keys are channelID-startMS. Detail requests must stay
		// channel-scoped too, even when a client omits channelGridKey.
		gridKey = id[:dash]
		from = time.UnixMilli(ms)
		until = from.Add(time.Second)
		if noGuideDetail {
			if !from.Equal(from.UTC().Truncate(24 * time.Hour)) {
				return nil, frontend.ErrNotFound
			}
			until = from.Add(24 * time.Hour)
		}
	}
	if !until.After(from) || until.Sub(from) > 7*24*time.Hour {
		return nil, fmt.Errorf("%w: window", errLiveBadRequest)
	}
	// Read only the requested channels. Plex can send comma-separated or
	// repeated grid keys; treating the list as one ID produces an empty guide.
	var ps []frontend.LiveTVProgramme
	var err error
	if gridKey != "" {
		ps, err = s.svc().liveTV.GuideForChannels(r.Context(), FromContext(r.Context()).User, from, until, strings.Split(gridKey, ","))
	} else {
		ps, err = s.svc().liveTV.GuideWindow(r.Context(), FromContext(r.Context()).User, from, until)
	}
	if err != nil {
		return nil, err
	}
	byID := map[string]frontend.LiveTVChannel{}
	if gridKey != "" {
		for _, id := range strings.Split(gridKey, ",") {
			c, err := s.svc().liveTV.ChannelForViewer(r.Context(), FromContext(r.Context()).User, id)
			if errors.Is(err, frontend.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			byID[c.ID] = c
		}
	} else {
		cs, err := s.svc().liveTV.AllChannels(r.Context())
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.Personal {
				c, err = s.svc().liveTV.ChannelForViewer(r.Context(), FromContext(r.Context()).User, c.ID)
				if err != nil {
					continue
				}
			}
			byID[c.ID] = c
		}
	}
	// Native clients need an on-air metadata item to offer playback controls
	// even when an IPTV channel has no listings. Keep these guide entries out
	// of the programme capture used for real-airing operations.
	if programmeID == "" || noGuideDetail {
		fallback, err := s.liveNoGuideProgrammes(r, ps, byID, from, until)
		if err != nil {
			return nil, err
		}
		ps = append(slices.Clone(ps), fallback...)
	}
	r = s.withProgrammeGuideLogos(r, ps, byID)
	out := []model.Metadata{}
	now := s.now()
	for _, p := range ps {
		if programmeID != "" && p.ID != programmeID {
			continue
		}
		c := byID[p.ChannelID]
		md := s.liveProgrammeMetadata(c, p, liveProgrammeOnAir(p, now), s.liveGuideLogo(r, c))
		out = append(out, md)
		if captured != nil && !strings.HasPrefix(p.ID, noGuideProgrammePrefix) {
			*captured = append(*captured, p)
		}
	}
	return out, nil
}

// movedProgrammeID is the ID now of a programme that an app knows from a guide it
// fetched earlier.
func (s *Server) movedProgrammeID(id string) string {
	if live, ok := s.svc().liveTV.(frontend.LiveTVProgrammeMover); ok && id != "" {
		return live.MovedProgrammeID(id)
	}
	return id
}

const noGuideProgrammePrefix = "no-guide-"

func (s *Server) liveNoGuideProgrammes(r *http.Request, programmes []frontend.LiveTVProgramme, channels map[string]frontend.LiveTVChannel, from, until time.Time) ([]frontend.LiveTVProgramme, error) {
	withGuide := make(map[string]bool, len(channels))
	for _, programme := range programmes {
		withGuide[programme.ChannelID] = true
	}
	ids := make([]string, 0, len(channels))
	for id, channel := range channels {
		if channel.Kind == "iptv" && channel.Enabled && !withGuide[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	pr := FromContext(r.Context())
	permitted, err := s.svc().liveTV.PermittedChannels(r.Context(), pr.User, ids)
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)
	label := frontend.LiveTVNoGuideMessage(pr.Language)
	out := make([]frontend.LiveTVProgramme, 0, len(permitted))
	for _, id := range ids {
		channel, ok := permitted[id]
		if !ok {
			continue
		}
		for day := from.UTC().Truncate(24 * time.Hour); day.Before(until); day = day.Add(24 * time.Hour) {
			out = append(out, frontend.LiveTVProgramme{
				ID:        fmt.Sprintf("%s%s-%d", noGuideProgrammePrefix, id, day.UnixMilli()),
				ChannelID: id, Start: day, End: day.Add(24 * time.Hour),
				Item: frontend.LiveTVItem{Title: label, ShowTitle: channel.Name},
			})
		}
	}
	return out, nil
}

func (s *Server) handleLiveGuide(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	md, err := s.liveGuideMetadata(r)
	pr := FromContext(r.Context())
	attrs := []any{"client", pr.ClientID, "product", pr.Product, "detail", chi.URLParam(r, "programme") != "", "items", len(md), "elapsed", time.Since(started)}
	for _, name := range []string{"beginsAt", "beginsAt>", "endsAt", "endsAt<", "type", "includeDetails"} {
		if raw := r.URL.Query().Get(name); raw != "" {
			if n, e := strconv.ParseInt(raw, 10, 64); e == nil {
				attrs = append(attrs, name, n)
			} else {
				attrs = append(attrs, name, "invalid")
			}
		}
	}
	// Only allowlisted, bounded query values: never log tokens or arbitrary URLs.
	for _, name := range []string{"date", "channelGridKey"} {
		if raw := strings.Join(r.URL.Query()[name], ","); raw != "" {
			if len(raw) > 512 {
				raw = textclip.Bytes(raw, 512)
			}
			attrs = append(attrs, name, raw)
		}
	}
	summaries, clips, episodes, movies := 0, 0, 0, 0
	for _, m := range md {
		switch m.Type {
		case "clip":
			clips++
		case "episode":
			episodes++
		case "movie":
			movies++
		}
		if m.Summary != "" {
			summaries++
		}
	}
	attrs = append(attrs, "with_summary", summaries, "clips", clips, "episodes", episodes, "movies", movies, "format", int(pr.Format))
	if err != nil {
		s.log.Warn("live guide request failed", append(attrs, "failure_code", frontend.DiagnoseLiveTV("guide", err).Code)...)
	} else if chi.URLParam(r, "programme") != "" && len(md) == 0 {
		s.log.Warn("live guide detail missing", attrs...)
	} else {
		s.log.Debug("live guide response", attrs...)
	}
	if strings.HasPrefix(r.URL.Path, liveProviderPath+"/watchnow/") && errors.Is(err, frontend.ErrNotAvailable) {
		w.Header().Set("Cache-Control", "private, no-store")
		err = nil
	}
	if errors.Is(err, frontend.ErrNotAvailable) {
		w.Header().Set("Retry-After", "1")
		writeHTTPError(w, 503)
		return
	}
	if errors.Is(err, errLiveBadRequest) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if chi.URLParam(r, "programme") != "" && len(md) == 0 {
		writeHTTPError(w, 404)
		return
	}
	mc := &model.MediaContainer{Size: len(md), Identifier: frontend.LiveTVProvider, Metadata: md}
	if strings.Contains(r.URL.Path, "/watchnow/") {
		total := len(md)
		lo, hi := 0, total
		if pr.HasPage {
			lo, hi = pr.window(total)
		} else {
			if raw := r.URL.Query().Get("offset"); raw != "" {
				if n, parseErr := strconv.Atoi(raw); parseErr == nil && n > 0 {
					lo = min(n, total)
				}
			}
			if raw := r.URL.Query().Get("limit"); raw != "" {
				if n, parseErr := strconv.Atoi(raw); parseErr == nil && n >= 0 {
					hi = lo + min(n, total-lo)
				}
			}
		}
		md = md[lo:hi]
		mc.Metadata = md
		mc.Size = len(md)
		mc.SetPage(lo, total)
	}
	s.write(w, r, mc)
}
func (s *Server) handleLiveRoot(w http.ResponseWriter, r *http.Request) {
	s.write(w, r, &model.MediaContainer{Size: 2, Identifier: frontend.LiveTVProvider, Directory: []model.Directory{{Key: liveProviderPath + "/lineups/dvr/channels", Title: "Guide", Type: "livetv"}, {Key: liveProviderPath + "/watchnow/all", Title: "On Now", Type: "mixed"}}})
}
func (s *Server) handleLiveWatchNow(w http.ResponseWriter, r *http.Request) {
	types := []model.MetaType{{Active: true, Key: liveProviderPath + "/watchnow/all", Title: "All Channels", Type: "mixed"}}
	dirs := []model.Directory{{Key: liveProviderPath + "/watchnow/all", Title: "All Channels", Type: "mixed"}}
	for _, c := range []struct{ id, title string }{{"movie", "Movies"}, {"sports", "Sports"}, {"news", "News"}, {"kids", "Kids"}, {"series", "TV Shows"}} {
		k := liveProviderPath + "/watchnow/categories/" + c.id
		types = append(types, model.MetaType{Key: k, Title: c.title, Type: "mixed"})
		dirs = append(dirs, model.Directory{Key: k, Title: c.title, Type: "mixed"})
	}
	s.write(w, r, &model.MediaContainer{Size: len(types), Identifier: frontend.LiveTVProvider, Type: types, Directory: dirs})
}

// liveHomeHubID is the Home row of the one Live source ("live"), the same
// id every app serves; the Live TV provider's own hub list keeps
// livetv.onnow. Both carry Plex's hub.livetv.onnow context.
const liveHomeHubID = "live"

// liveTVHub is the Live TV provider's On Now hub.
func (s *Server) liveTVHub(r *http.Request) *model.Hub {
	var h *model.Hub
	if gate, ok := s.recommender().(frontend.LiveDiscoveryGate); ok {
		pr := FromContext(r.Context())
		if gate.LiveDiscoveryEnabled(withStoredPolicy(r.Context()), pr.User, s.hubContext(pr, 0)) {
			h, _ = s.liveOnNowProjection(r)
		}
	} else {
		h, _ = s.liveTVHubProjection(r)
	}
	if h != nil {
		h.HubIdentifier = "livetv.onnow"
	}
	return h
}

// liveTVHubProjection is the Home row of the Live source.
func (s *Server) liveTVHubProjection(r *http.Request) (*model.Hub, frontend.Row) {
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	switch layout := s.recommender().(type) {
	case frontend.LegacyLiveHomeGate:
		if !layout.LegacyLiveHomeEnabled(ctx, pr.User, s.hubContext(pr, 0)) {
			return nil, frontend.Row{}
		}
	case frontend.HomeRowLayoutGate:
		if !layout.HomeRowEnabled(ctx, pr.User, s.hubContext(pr, 0), liveHomeHubID) {
			return nil, frontend.Row{}
		}
	}
	return s.liveOnNowProjection(r)
}

func (s *Server) liveOnNowProjection(r *http.Request) (*model.Hub, frontend.Row) {
	items, channels, err := s.liveDiscoveryItems(r, "all", 96)
	if err != nil || len(items) == 0 {
		return nil, frontend.Row{}
	}
	items, md := s.liveDiscoveryHubCards(r, items, channels)
	if len(md) == 0 {
		return nil, frontend.Row{}
	}
	h := &model.Hub{Key: liveProviderPath + "/watchnow/all", Title: rowtext.Label("On Now").Render(FromContext(r.Context()).RowLocale, "On Now"), Type: "mixed", HubIdentifier: liveHomeHubID, Context: "hub.livetv.onnow", Size: len(md), Style: "shelf", Promoted: model.Ptr(true), Metadata: md}
	row := frontend.Row{ID: liveHomeHubID, Title: "On Now", Purpose: frontend.RowLive, Style: "shelf", Promoted: true}
	for _, item := range items {
		c := channels[item.ChannelID]
		entry := &frontend.RowLiveChannel{ID: c.ID, Number: c.Number, Name: c.Name, Logo: liveLogo(c), GuideReference: c.GuideID}
		if item.ID != "" {
			entry.Current = &frontend.RowProgramme{ID: item.ID, Title: item.Item.Title, Start: item.Start, End: item.End, Item: item.Item.Key}
		}
		row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryLiveChannel, LiveChannel: entry})
	}
	return h, row
}
func (s *Server) liveChannelMetadata(r *http.Request, c frontend.LiveTVChannel) model.Metadata {
	now := s.now().Unix()
	logo := s.liveGuideLogo(r, c)
	return model.Metadata{
		RatingKey:     "channel-" + c.ID,
		Key:           liveProviderPath + "/channels/" + url.PathEscape(c.ID),
		GUID:          "ether://livetv/channel/" + c.ID,
		Type:          "clip",
		Title:         c.Name,
		Summary:       "Live channel. No programme guide supplied.",
		Thumb:         logo,
		Art:           logo,
		Image:         liveChannelImages(c, logo),
		ContentRating: c.Rating,
		Extra: []model.Attr{
			model.A("live", true),
			model.A("dvrChannel", true),
			model.A("skipDetails", true),
			model.A("channelIdentifier", c.ID),
			model.A("vcn", c.Number),
		},
		Media: []model.Media{{
			ID:       tagID("live-channel", c.ID),
			Protocol: "livetv",
			Extra: []model.Attr{
				model.A("origin", "livetv"),
				model.A("beginsAt", now-1800),
				model.A("endsAt", now+5400),
				model.A("channelIdentifier", c.ID),
				model.A("channelID", tagID("live-channel", c.ID)),
				model.A("gridKey", c.ID),
				model.A("channelTitle", c.Name),
				model.A("channelCallSign", c.Name),
				model.A("channelVcn", c.Number),
				model.A("channelThumb", logo),
				model.A("channelArt", logo),
				model.A("onAir", true),
			},
		}},
	}
}
func (s *Server) handleLiveChannel(w http.ResponseWriter, r *http.Request) {
	c, err := s.svc().liveTV.AllowedChannel(r.Context(), FromContext(r.Context()).User, chi.URLParam(r, "channel"))
	if errors.Is(err, frontend.ErrNotFound) {
		writeHTTPError(w, 404)
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.write(w, r, &model.MediaContainer{Size: 1, Identifier: frontend.LiveTVProvider, Metadata: []model.Metadata{s.liveChannelMetadata(r, c)}})
}

func (s *Server) handleLiveHubs(w http.ResponseWriter, r *http.Request) {
	mc := &model.MediaContainer{Identifier: frontend.LiveTVProvider}
	hubs := []model.Hub{}
	if h := s.liveTVHub(r); h != nil {
		hubs = append(hubs, *h)
	}
	if r.URL.Query().Get("promoted") != "1" {
		hubs = append(hubs, s.liveCategoryHubs(r)...)
	}
	if len(hubs) > 0 {
		mc.Hub = hubs
		mc.Size = len(hubs)
	}
	s.write(w, r, mc)
}

// Natural digit runs preserve channel subnumbers (4.2 precedes 4.10) and
// give a total order even for provider strings such as NaN or 12 HD.
func compareChannelNum(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	for len(a) > 0 && len(b) > 0 {
		ai, bi := 0, 0
		for ai < len(a) && a[ai] >= '0' && a[ai] <= '9' {
			ai++
		}
		for bi < len(b) && b[bi] >= '0' && b[bi] <= '9' {
			bi++
		}
		if ai > 0 && bi > 0 {
			an, bn := strings.TrimLeft(a[:ai], "0"), strings.TrimLeft(b[:bi], "0")
			if len(an) != len(bn) {
				return len(an) < len(bn)
			}
			if an != bn {
				return an < bn
			}
			a, b = a[ai:], b[bi:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func (s *Server) liveCategoryHubs(r *http.Request) []model.Hub {
	snapshot := s.liveDiscoverySnapshot(r.Context(), FromContext(r.Context()).User)
	if snapshot == nil {
		return nil
	}
	out := []model.Hub{}
	for _, b := range snapshot.buckets {
		if b.id == "all" {
			continue
		}
		items, channels, err := s.liveDiscoveryBucketItems(r, snapshot, b.id, 96)
		if err != nil || len(items) == 0 {
			continue
		}
		_, md := s.liveDiscoveryHubCards(r, items, channels)
		if len(md) == 0 {
			continue
		}
		out = append(out, model.Hub{Key: b.key, Title: b.title, Type: "mixed", HubIdentifier: "livetv." + b.id, Context: "hub.livetv." + b.id, Size: len(md), Style: "shelf", Metadata: md})
	}
	return out
}
func (s *Server) liveSessionMetadata(r *http.Request, info frontend.LiveTVSessionInfo) model.Metadata {
	return s.liveSessionMetadataWithLogo(info, s.liveGuideLogo(r, info.Channel), true)
}

func (s *Server) liveSessionMetadataWithLogo(info frontend.LiveTVSessionInfo, logo string, bindStreams bool) model.Metadata {
	md := model.Metadata{RatingKey: info.ID, Key: "/livetv/sessions/" + info.ID, GUID: "plex://livetv/session/" + info.ID, Type: "clip", Title: info.Channel.Name, Summary: "", Extra: []model.Attr{model.A("live", true), model.A("genuineMediaAnalysis", false)}}
	if info.Programme != nil {
		md.Title = info.Programme.Item.Title
		md.Summary = info.Programme.Item.Summary
		md.Thumb = s.liveProgrammeArtwork(*info.Programme, info.Programme.Item.Key, frontend.ImageStill, info.Programme.Item.Thumb)
		md.Art = s.liveProgrammeArtwork(*info.Programme, info.Programme.Item.Key, frontend.ImageBackdrop, info.Programme.Item.Art)
	}
	applyLiveArtworkFallback(&md, logo)
	md.Media = []model.Media{{Protocol: "hls", Container: "mpegts", Extra: []model.Attr{model.A("uuid", info.ID), model.A("origin", "livetv"), model.A("beginsAt", info.StartedAt.Unix()), model.A("channelIdentifier", info.Channel.ID), model.A("channelTitle", info.Channel.Name), model.A("channelCallSign", info.Channel.Name), model.A("channelVcn", info.Channel.Number), model.A("channelThumb", logo), model.A("channelArt", logo), model.A("onAir", true)}, Part: []model.Part{{Key: "/livetv/sessions/" + info.ID + "/0/index.m3u8", Container: "mpegts", Protocol: "hls", Decision: "directplay"}}}}
	if info.MediaInfo != nil && info.MediaInfo.Video() != nil {
		md.Extra = []model.Attr{model.A("live", true), model.A("genuineMediaAnalysis", true)}
		live := md.Media[0]
		m := buildMedia(&frontend.Title{Title: info.Channel.Name}, *info.MediaInfo, info.StartedAt.Unix())
		m.Extra = live.Extra
		m.Protocol = "hls"
		m.Container = "mpegts"
		m.ID = tagID("live", info.ID) + 1
		m.Duration = 0
		m.Part[0] = live.Part[0]
		m.Part[0].ID = m.ID
		if bindStreams {
			m.Part[0].Stream = s.buildStreams(0, *info.MediaInfo, selection{}, nil)
		}
		md.Media = []model.Media{m}
	}
	return md
}
func (s *Server) handleLiveTune(w http.ResponseWriter, r *http.Request) {
	if chi.URLParam(r, "dvr") != "1" {
		writeHTTPError(w, 404)
		return
	}
	pr := FromContext(r.Context())
	c, err := s.svc().liveTV.AllowedChannel(r.Context(), pr.User, chi.URLParam(r, "channel"))
	if errors.Is(err, frontend.ErrNotFound) {
		writeHTTPError(w, 404)
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	id := c.ID
	info, err := s.svc().liveTV.TuneWithSession(r.Context(), pr.User, id, liveTuneCaps(s.clientCaps(pr)), pr.SessionID)
	if err != nil {
		s.log.Warn("live tune response failed", append([]any{"channel", id, "client", pr.ClientID, "product", pr.Product}, frontend.DiagnoseLiveTV("tune", err).LogAttrs...)...)
		s.writeLiveTuneError(w, r, err)
		return
	}
	s.log.Info("live tune ready", "channel", info.Channel.Name, "session", info.ID, "client", pr.ClientID, "product", pr.Product, "analyzed", info.MediaInfo != nil)
	s.noteLiveTimeline(info.ID, pr, "buffering", 0)
	s.writeLiveSubscription(w, r, info)
}
func (s *Server) handleLiveSessions(w http.ResponseWriter, r *http.Request) {
	infos := s.svc().liveTV.Sessions(r.Context(), FromContext(r.Context()).User)
	md := []model.Metadata{}
	for _, info := range infos {
		md = append(md, s.liveSessionMetadata(r, info))
	}
	s.write(w, r, &model.MediaContainer{Size: len(md), Identifier: frontend.LiveTVProvider, Metadata: md})
}
func (s *Server) handleLiveSession(w http.ResponseWriter, r *http.Request) {
	info, err := s.svc().liveTV.Session(r.Context(), chi.URLParam(r, "session"), FromContext(r.Context()).User)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.write(w, r, &model.MediaContainer{Size: 1, Identifier: frontend.LiveTVProvider, Metadata: []model.Metadata{s.liveSessionMetadata(r, info)}})
}

// livePlaybackQuality reads the request's output ceilings independently of
// decoder limits and device defaults already used on tune.
func livePlaybackQuality(q url.Values) frontend.LiveTVPlaybackQuality {
	var requested frontend.ClientCaps
	applyDecisionQuery(&requested, q)
	width, _, _ := parseResolutionDimensions(strings.TrimSpace(q.Get("videoResolution")))
	return frontend.LiveTVPlaybackQuality{MaxWidth: width, MaxHeight: requested.MaxHeight, MaxBitrateKbps: requested.MaxBitrateKbps}
}

// handleLiveTVPlayback hooks the universal decision/start endpoints before the
// catalogue parser. Plex passes the tune response's /livetv/sessions key here.
func (s *Server) handleLiveTVPlayback(w http.ResponseWriter, r *http.Request) bool {
	if s.handleCatchUpPlayback(w, r) {
		return true
	}
	if s.refuseCapability(w, r) {
		return true
	}
	q := r.URL.Query()
	path := q.Get("path")
	if !strings.HasPrefix(path, "/livetv/sessions/") {
		return false
	}
	if !s.liveTVEnabled() {
		writeHTTPError(w, 404)
		return true
	}
	pr := FromContext(r.Context())
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, 403)
		return true
	}
	id := strings.TrimPrefix(path, "/livetv/sessions/")
	if strings.Contains(id, "/") {
		writeHTTPError(w, 404)
		return true
	}
	live := s.svc().liveTV
	quality := livePlaybackQuality(q)
	var info frontend.LiveTVSessionInfo
	var err error
	if negotiate, ok := live.(frontend.LiveTVQualityNegotiator); ok && r.Method == http.MethodGet && quality != (frontend.LiveTVPlaybackQuality{}) {
		info, err = negotiate.SessionWithQuality(r.Context(), id, pr.User, quality)
	} else {
		info, err = live.Session(r.Context(), id, pr.User)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	if strings.HasSuffix(r.URL.Path, "/decision") {
		s.noteLiveSessionAlias(r, id, pr)
		s.write(w, r, &model.MediaContainer{Size: 1, Identifier: frontend.LiveTVProvider, Extra: []model.Attr{model.A("generalDecisionCode", 1001), model.A("generalDecisionText", "Live TV stream available."), model.A("transcodeDecisionCode", 1001), model.A("transcodeDecisionText", "Live TV HLS streaming.")}, Metadata: []model.Metadata{s.liveSessionMetadata(r, info)}})
		return true
	}
	if strings.HasSuffix(r.URL.Path, "/start.mpd") {
		s.noteLiveSessionAlias(r, id, pr)
		if err := live.ServeDASH(w, r, id, pr.User); err != nil {
			s.writeLiveDASHError(w, r, info, err)
		}
		return true
	}
	if strings.HasSuffix(r.URL.Path, "/start") && q.Get("protocol") == frontend.ProtocolHTTP {
		s.noteLiveSessionAlias(r, id, pr)
		if err := live.ServeHTTP(w, r, id, pr.User); err != nil {
			s.writeErr(w, r, err)
		}
		return true
	}
	// Native players can retry this endpoint without following a redirect.
	// The Live TV playlist already uses rooted, authenticated child URLs.
	s.noteLiveManifestServed(r, id, pr)
	live.ServePlaylist(w, r, id, pr.User)
	return true
}

// writeLiveDASHError is the Plex decision document for a virtual channel that
// cannot produce DASH. Plex Web treats a bare 503 as s1001 (Network) and never
// shows the reason. Decision codes at or above 2000 are the message it displays.
func (s *Server) writeLiveDASHError(w http.ResponseWriter, r *http.Request, info frontend.LiveTVSessionInfo, err error) {
	dashMsg, dashCause, ok := frontend.VirtualDASHError(err)
	if !ok {
		s.writeErr(w, r, err)
		return
	}
	msg := "This live channel cannot be played as DASH."
	if dashMsg != "" {
		msg = dashMsg
	} else if dashCause != nil && !errors.Is(dashCause, frontend.ErrNotAvailable) {
		msg = playbackMessage(dashCause)
	}
	s.write(w, r, &model.MediaContainer{
		Size: 1, Identifier: frontend.LiveTVProvider,
		Extra: []model.Attr{
			model.A("directPlayDecisionCode", codeDirectPlayError),
			model.A("directPlayDecisionText", msg),
			model.A("generalDecisionCode", codeGeneralError),
			model.A("generalDecisionText", msg),
			model.A("transcodeDecisionCode", codeTranscodeError),
			model.A("transcodeDecisionText", msg),
		},
		Metadata: []model.Metadata{s.liveSessionMetadata(r, info)},
	})
}
func (s *Server) handleLiveLogo(w http.ResponseWriter, r *http.Request) {
	s.serveLiveLogo(w, r, chi.URLParam(r, "channel"), false)
}

func (s *Server) handleLiveRasterLogo(w http.ResponseWriter, r *http.Request) {
	s.serveLiveLogo(w, r, chi.URLParam(r, "channel"), true)
}

func (s *Server) serveLiveLogo(w http.ResponseWriter, r *http.Request, id string, raster bool) {
	pr := FromContext(r.Context())
	if !s.liveTVEnabled() || !s.svc().liveTV.VisibleTo(r.Context(), pr.User) {
		writeHTTPError(w, 404)
		return
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, 403)
		return
	}
	c, err := s.svc().liveTV.AllowedChannel(r.Context(), pr.User, id)
	if errors.Is(err, frontend.ErrNotFound) {
		writeHTTPError(w, 404)
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writeChannelLogo(w, r, c, raster, "private, max-age=300")
}

// writeChannelLogo writes channel c's logo: its source image (or matched
// guide logo), rasterized when asked, else a generated card.
func (s *Server) writeChannelLogo(w http.ResponseWriter, r *http.Request, c frontend.LiveTVChannel, raster bool, cacheControl string) {
	r = r.WithContext(kitimages.TrackCachePolicy(r.Context()))
	width, height := photoDimensions(r)
	raster = raster || width > 0 || height > 0
	var err error
	format := androidPhotoOutputFormat(r)
	rasterFormat := format
	if rasterFormat == "" || rasterFormat == "webp" {
		rasterFormat = "png"
	}
	write := func(data []byte, ct string) {
		data, ct, err := s.transformPhoto(r, data, ct)
		if err != nil {
			writeHTTPError(w, http.StatusBadGateway)
			return
		}
		w.Header().Add("Vary", "X-Plex-Token")
		w.Header().Add("Vary", "X-Plex-Product")
		writeArtworkBytes(w, r, data, ct, cacheControl)
	}
	src := c.Logo
	var (
		data []byte
		ct   string
	)
	if src != "" && s.channelLogos != nil {
		fetchCtx := r.Context()
		if trust, ok := s.svc().liveTV.(frontend.LiveTVLogoContext); ok {
			fetchCtx = trust.ChannelLogoContext(fetchCtx, c, src, false)
		}
		data, ct, err = s.channelLogos.GetUntrustedURL(fetchCtx, src)
	}
	if (src == "" || err != nil || len(data) == 0) && s.svc().liveTV != nil && s.channelLogos != nil && c.GuideID != "" {
		if guideLogo := s.guideChannelLogo(r.Context(), c); guideLogo != "" && guideLogo != c.Logo {
			src = guideLogo
			fetchCtx := r.Context()
			if trust, ok := s.svc().liveTV.(frontend.LiveTVLogoContext); ok {
				fetchCtx = trust.ChannelLogoContext(fetchCtx, c, src, true)
			}
			data, ct, err = s.channelLogos.GetUntrustedURL(fetchCtx, src)
		}
	}
	if err == nil && len(data) > 0 {
		if raster && strings.HasPrefix(ct, "image/svg+xml") {
			data, ct, err = s.channelRaster.Rasterize(r.Context(), src, data, frontend.RasterOptions{Format: rasterFormat})
		}
		if err == nil && len(data) > 0 {
			write(data, ct)
			return
		}
	}
	if _, shipped, ok := frontend.ShowcaseLogo(c); ok {
		// A shipped channel's own artwork, the same file Apple TV fetches
		// from Ether's public repository.
		write(shipped, "image/png")
		return
	}
	if raster {
		data, ct, err := s.channelRaster.ChannelLogo(r.Context(), c.ID, c.Number, c.Name, frontend.RasterOptions{Format: rasterFormat})
		if err != nil {
			writeHTTPError(w, 404)
			return
		}
		write(data, ct)
		return
	}
	setArtworkHeaders(w.Header(), "image/svg+xml")
	w.Header().Set("Cache-Control", cacheControl)
	if r.Method != "HEAD" {
		fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 360"><rect width="640" height="360" rx="24" fill="#182d45"/><text x="40" y="125" fill="#64dfc7" font-size="68" font-family="sans-serif">%s</text><text x="40" y="220" fill="white" font-size="30" font-family="sans-serif">%s</text></svg>`, html.EscapeString(c.Number), html.EscapeString(c.Name))
	}
}

// Plex Web 4.160's LiveTVSessionModel consumes the active subscription and
// grab operation in addition to the OpenAPI's top-level Metadata sample. The
// activity ID is the real Ether live session's identity, not a Plex entitlement.
type liveOperation struct {
	Key          string         `plex:"key"`
	ID           string         `plex:"id"`
	Subscription string         `plex:"mediaSubscriptionID"`
	Provider     string         `plex:"provider"`
	MediaIndex   int            `plex:"mediaIndex"`
	Status       string         `plex:"status"`
	Rolling      bool           `plex:"rolling"`
	Metadata     model.Metadata `plex:"Metadata,object"`
}
type liveTimeline struct {
	Metadata []model.Metadata `plex:"Metadata"`
}
type liveSubscription struct {
	Key       string         `plex:"key"`
	Type      int            `plex:"type"`
	Title     string         `plex:"title"`
	Operation *liveOperation `plex:"MediaGrabOperation,object"`
	Timeline  *liveTimeline  `plex:"Timeline,object"`
	dvrSubscriptionFields
}
type liveSubscriptionContainer struct {
	Size         int                `plex:"size"`
	Identifier   string             `plex:"identifier"`
	Metadata     []model.Metadata   `plex:"Metadata"`
	Subscription []liveSubscription `plex:"MediaSubscription"`
	Operation    *liveOperation     `plex:"MediaGrabOperation,object"`
	Extra        []model.Attr
}

func (s *Server) liveSubscriptionFor(r *http.Request, info frontend.LiveTVSessionInfo) liveSubscription {
	logo := s.liveGuideLogo(r, info.Channel)
	md := s.liveSessionMetadataWithLogo(info, logo, true)
	timeline := md
	if info.Programme != nil {
		timeline = s.liveProgrammeMetadata(info.Channel, *info.Programme, true, logo)
	} else if info.Channel.Kind == "iptv" {
		timeline.Summary = frontend.LiveTVNoGuideMessage(FromContext(r.Context()).Language)
	}
	op := liveOperation{Key: "/media/grabbers/operations/" + info.ID, ID: info.ID, Subscription: info.ID, Provider: frontend.LiveTVProvider, Status: "inprogress", Rolling: true, Metadata: md}
	return liveSubscription{Key: info.ID, Type: 12, Title: info.Channel.Name, Operation: &op, Timeline: &liveTimeline{Metadata: []model.Metadata{timeline}}}
}

func (s *Server) writeLiveSubscription(w http.ResponseWriter, r *http.Request, info frontend.LiveTVSessionInfo) {
	if nativeLiveRequest(r) {
		s.writeNativeLiveTune(w, r, info)
		return
	}
	w.Header().Set("X-Plex-Activity", "livetv-"+info.ID)
	sub := s.liveSubscriptionFor(r, info)
	s.write(w, r, &liveSubscriptionContainer{Size: 1, Identifier: frontend.LiveTVProvider, Metadata: []model.Metadata{sub.Operation.Metadata}, Subscription: []liveSubscription{sub}})
}
func (s *Server) handleLiveSubscriptions(w http.ResponseWriter, r *http.Request) {
	infos := s.svc().liveTV.Sessions(r.Context(), FromContext(r.Context()).User)
	recorded := s.dvrList(w, r)
	if nativeLiveRequest(r) {
		out := []nativeLiveSubscription{}
		for _, info := range infos {
			out = append(out, s.nativeLiveSubscriptionFor(r, info))
		}
		for _, sub := range recorded {
			out = append(out, nativeLiveSubscription{Key: sub.Key, Type: sub.Type, Title: sub.Title, dvrSubscriptionFields: sub.dvrSubscriptionFields})
		}
		s.write(w, r, &nativeLiveContainer{Size: len(out), Subscriptions: out})
		return
	}
	out := []liveSubscription{}
	for _, info := range infos {
		out = append(out, s.liveSubscriptionFor(r, info))
	}
	for _, sub := range recorded {
		out = append(out, liveSubscription{Key: sub.Key, Type: sub.Type, Title: sub.Title, dvrSubscriptionFields: sub.dvrSubscriptionFields})
	}
	s.write(w, r, &liveSubscriptionContainer{Size: len(out), Identifier: frontend.LiveTVProvider, Subscription: out})
}
func (s *Server) handleLiveSubscription(w http.ResponseWriter, r *http.Request) {
	if isDVRSubscriptionKey(chi.URLParam(r, "subscription")) {
		s.handleDVRSubscription(w, r)
		return
	}
	info, err := s.liveSubscriptionSession(r, chi.URLParam(r, "subscription"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writeLiveSubscription(w, r, info)
}
func (s *Server) handleLiveSubscriptionStop(w http.ResponseWriter, r *http.Request) {
	if isDVRSubscriptionKey(chi.URLParam(r, "subscription")) {
		s.handleDVRSubscription(w, r)
		return
	}
	info, err := s.liveSubscriptionSession(r, chi.URLParam(r, "subscription"))
	if err == nil {
		err = s.stopLiveSession(r.Context(), info.ID, FromContext(r.Context()))
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writeEmpty(w, r)
}
func (s *Server) handleLiveOperation(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(chi.URLParam(r, "operation"), "dvr-") {
		s.handleDVROperation(w, r)
		return
	}
	info, err := s.svc().liveTV.Session(r.Context(), chi.URLParam(r, "operation"), FromContext(r.Context()).User)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if nativeLiveRequest(r) {
		s.write(w, r, &nativeLiveContainer{Size: 1, Grabs: s.nativeLiveSubscriptionFor(r, info).Grab})
		return
	}
	op := s.liveSubscriptionFor(r, info).Operation
	s.write(w, r, &liveSubscriptionContainer{Size: 1, Identifier: frontend.LiveTVProvider, Operation: op})
}
func (s *Server) handleLiveOperationStop(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(chi.URLParam(r, "operation"), "dvr-") {
		s.handleDVROperation(w, r)
		return
	}
	err := s.stopLiveSession(r.Context(), chi.URLParam(r, "operation"), FromContext(r.Context()))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writeEmpty(w, r)
}

func liveTuneCaps(caps frontend.ClientCaps) frontend.ClientCaps {
	// Live TV is unaffected by the per-viewer "no video transcoding" switch.
	caps.NoVideoTranscode = false
	caps.ProbeLiveWithoutCodecs = caps.ProbeLiveWithoutCodecs || frontend.HasQuirk(caps.Product, caps.Platform, caps.Device, "", caps.Version, "probe-hls-without-codecs")
	// Plex Web plays Live TV via DASH (fMP4), not MPEG-TS HLS. Declaring fMP4
	// at tune time lets direct IPTV copy into fMP4 once and serve start.mpd
	// directly from that timeline without spawning a second ffmpeg process.
	if len(caps.HLSContainers) == 0 && strings.EqualFold(caps.Product, "Plex Web") {
		caps.HLSContainers = []string{"fmp4"}
	}
	// Plex for Android's Live TV player expects MPEG-TS HLS segments matching
	// the mpegts container advertised in liveSessionMetadata. Without an
	// explicit TS target, HEVC channels fall into Apple's fMP4 default and
	// stall in ExoPlayer without starting playback.
	if len(caps.HLSContainers) == 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(caps.Product)), "plex for android") {
		caps.HLSContainers = []string{"mpegts"}
	}
	return caps
}

// Plex comparison filters encode >= and <= as query keys ending in > and <.
func firstLiveQuery(q url.Values, names ...string) string {
	for _, name := range names {
		if v := q.Get(name); v != "" {
			return v
		}
	}
	return ""
}
