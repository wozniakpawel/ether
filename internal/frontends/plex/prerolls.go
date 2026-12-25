package plex

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Owner pre-rolls (#298) play like Cinema Trailers: they are extras in the
// play queue, direct-play MP4s that Ether converted itself, and they mask
// the feature's startup by pre-buffering it while they play. With no
// pre-roll configured, nothing here changes a response.

// prerollSource marks a frontend.ExtraClip built from a pre-roll.
const prerollSource = "preroll"

func (s *Server) prerollsActive(ctx context.Context) bool {
	return s.svc().prerolls != nil && s.svc().prerolls.Active(ctx)
}

func (s *Server) prerollsPick(ctx context.Context, req frontend.PrerollRequest) (frontend.PrerollClip, bool) {
	if s.svc().prerolls == nil {
		return frontend.PrerollClip{}, false
	}
	return s.svc().prerolls.Pick(ctx, req)
}

func (s *Server) prerollsClip(ctx context.Context, key frontend.RatingKey) (frontend.PrerollClip, bool) {
	if s.svc().prerolls == nil {
		return frontend.PrerollClip{}, false
	}
	return s.svc().prerolls.Clip(ctx, key)
}

func (s *Server) prerollsThumb(ctx context.Context, key frontend.RatingKey) (string, bool) {
	if s.svc().prerolls == nil {
		return "", false
	}
	return s.svc().prerolls.Thumb(ctx, key)
}

func (s *Server) prerollsRecordPlay(ctx context.Context, play frontend.PrerollPlay) {
	if s.svc().prerolls != nil {
		s.svc().prerolls.RecordPlay(ctx, play)
	}
}

// prerollExtra returns a ready pre-roll as an extra.
func (s *Server) prerollExtra(ctx context.Context, key frontend.RatingKey) (frontend.ExtraClip, frontend.PrerollClip, bool) {
	if s.svc().prerolls == nil || !key.IsPreroll() {
		return frontend.ExtraClip{}, frontend.PrerollClip{}, false
	}
	clip, ok := s.prerollsClip(ctx, key)
	if !ok {
		return frontend.ExtraClip{}, frontend.PrerollClip{}, false
	}
	return frontend.ExtraClip{
		Key: clip.PlaybackKey(), Title: clip.Name, Subtype: "trailer", ExtraType: 1,
		Duration: clip.Duration, Size: clip.Height, Source: prerollSource,
		Official: true, PublishedAt: clip.UpdatedAt,
	}, clip, true
}

func prerollStamp(clip frontend.PrerollClip) string {
	return strconv.FormatInt(clip.UpdatedAt.Unix(), 10)
}

// prerollMetadata renders a pre-roll as a trailer clip with its own
// thumbnail; it has no parent. With media it carries the analyzed
// Media/Part/Stream description PMS gives a local file: Plex apps refuse an
// item whose Part has no streams as one "the server hasn't analyzed" (#1691).
func (s *Server) prerollMetadata(pr *Request, e frontend.ExtraClip, clip frontend.PrerollClip, withMedia bool) model.Metadata {
	key := e.Key.String()
	thumb := "/library/metadata/" + key + "/thumb/" + prerollStamp(clip)
	md := model.Metadata{
		RatingKey: key,
		Key:       "/library/metadata/" + key,
		GUID:      guidFor(&frontend.Title{Key: e.Key}),
		Type:      "clip",
		Subtype:   e.Subtype,
		Title:     e.Title,
		Thumb:     thumb,
		Art:       thumb,
		Duration:  ms(e.Duration),
		Extra:     []model.Attr{model.A("extraType", e.ExtraType)},
	}
	if withMedia {
		syn := &frontend.Title{Key: e.Key, Type: frontend.TypeMovie, Title: e.Title, Runtime: e.Duration}
		info := frontend.PrerollMediaInfo(clip)
		file := displayPartFile(syn, "", frontend.ReleaseVariant{Info: info})
		media := buildFileMedia(syn, info, 1, file)
		var viewer *frontend.User
		if pr != nil {
			viewer = pr.User
		}
		media.Part[0].Stream = s.issuedStreams(e.Key, playIdentityKey{}, media.ID, info, selection{subtitle: -1}, viewer, pr)
		md.Media = []model.Media{media}
	}
	return md
}

// prerollPlayback serves the universal decision/start endpoints for a
// pre-roll key.
func (s *Server) prerollPlayback(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) {
	ctx := r.Context()
	pr := FromContext(ctx)
	e, _, ok := s.prerollExtra(ctx, key)
	if !ok || pr.User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	s.serveExtraPlayback(w, r, pr, key, e, &frontend.Title{Type: frontend.TypeMovie})
}

// prerollPart direct-plays the converted MP4 with byte ranges.
func (s *Server) prerollPart(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) {
	ctx := r.Context()
	pr := FromContext(ctx)
	e, clip, ok := s.prerollExtra(ctx, key)
	if !ok || pr.User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	f, err := frontend.KeepOpen(os.Open(clip.Path))
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	feature := s.featureForExtra(pr, e)
	s.rememberPlayingExtra(pr, feature, e.Key)
	s.prewarmFeature(ctx, pr, feature, s.clientCaps(pr))
	w = rangefile.OnMediaBytes(w, r, func() { s.prerollStarted(ctx, pr, e) })
	w.Header().Set("Content-Type", "video/mp4")
	rangefile.Serve(w, r, "", filepath.Base(clip.Path), st.Size(), st.ModTime(), f)
}

// prerollStarted records the play against the feature it precedes.
func (s *Server) prerollStarted(ctx context.Context, pr *Request, e frontend.ExtraClip) {
	if e.Source != prerollSource || s.svc().prerolls == nil || pr.User == nil {
		return
	}
	play := frontend.PrerollPlay{Viewer: pr.User, Key: e.Key, Client: pr.Product}
	if feature := s.featureForExtra(pr, e); feature != 0 && e.Key.PrerollAttemptID() == 0 {
		play.Feature = feature
		if t, err := s.metadataTitle(ctx, pr, feature); feature != 0 && err == nil && t != nil {
			play.FeatureTitle = prerollFeatureTitle(t)
		}
	}
	s.prerollsRecordPlay(context.WithoutCancel(ctx), play)
}

// prerollEncodedBytes records a selected pre-roll when the encoder
// delivers media. Manifests and init segments never pass through here.
func (s *Server) prerollEncodedBytes(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) http.ResponseWriter {
	if key.PrerollAttemptID() == 0 {
		return w
	}
	ctx := r.Context()
	return rangefile.OnMediaBytes(w, r, func() {
		s.prerollStarted(ctx, FromContext(ctx), frontend.ExtraClip{Key: key, Source: prerollSource})
	})
}

func prerollFeatureTitle(t *frontend.Title) string {
	if t.Type == frontend.TypeEpisode && t.ShowTitle != "" {
		return t.ShowTitle + " · S" + strconv.Itoa(t.Season) + "E" + strconv.Itoa(t.Episode) + " · " + t.Title
	}
	return t.Title
}

// prerollThumb serves a pre-roll's thumbnail for /library/metadata images.
func (s *Server) prerollThumb(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) bool {
	if s.svc().prerolls == nil || !key.IsPreroll() {
		return false
	}
	path, ok := s.prerollsThumb(r.Context(), key)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	width, height := photoDimensions(r)
	if width > 0 || height > 0 || androidPhotoOutputFormat(r) != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			writeHTTPError(w, http.StatusNotFound)
			return true
		}
		data, ct, err := s.transformPhoto(r, data, "image/jpeg")
		if err != nil {
			writeHTTPError(w, http.StatusBadGateway)
			return true
		}
		w.Header().Add("Vary", "X-Plex-Token")
		w.Header().Add("Vary", "X-Plex-Product")
		writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
		return true
	}
	f, err := frontend.KeepOpen(os.Open(path))
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	if err := rangefile.ServeFile(w, r, "", filepath.Base(path), time.Time{}, f); err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	return true
}

// prerollKey picks the pre-roll for a fresh movie or episode play, or 0.
// A client that asked for Cinema Trailers (extrasPrefixCount) declared a
// fresh play; otherwise a saved resume point means a resume.
func (s *Server) prerollKey(ctx context.Context, pr *Request, feature frontend.RatingKey, cinema bool) (frontend.RatingKey, string) {
	if s.svc().prerolls == nil || pr.User == nil || (feature.Kind() != frontend.KindMovie && feature.Kind() != frontend.KindEpisode) || !s.prerollsActive(ctx) {
		return 0, ""
	}
	t, err := s.metadataTitle(ctx, pr, feature)
	if err != nil || t == nil || !s.visibleTitle(ctx, pr.User, t) {
		return 0, ""
	}
	resume := false
	if !cinema && s.state() != nil {
		if st, err := s.state().Get(ctx, pr.User.ID, feature); err == nil && st.ViewOffset > 0 {
			resume = true
		}
	}
	clip, ok := s.prerollsPick(ctx, frontend.PrerollRequest{
		Viewer: pr.User, Device: frontend.ClassifyDevice(pr.Product, pr.Platform, pr.Device), Away: pr.Remote,
		Feature: t, Resume: resume, Client: pr.Product, At: s.now(),
	})
	if !ok {
		return 0, ""
	}
	return clip.PlaybackKey(), clip.Order
}
