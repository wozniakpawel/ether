package sessions

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// BindSurface prevents an adapter from submitting another surface's identity.
func BindSurface(b frontend.Sessions, protocol frontend.Protocol, policies ...core.SessionPolicy) frontend.Sessions {
	s := surface{broker: b, protocol: protocol}
	if len(policies) > 0 {
		s.options = &policies[0]
	}
	return s
}

type surface struct {
	options  *core.SessionPolicy
	broker   frontend.Sessions
	protocol frontend.Protocol
}

// BindEvents applies the originating surface filter to user-data events.
func BindEvents(events frontend.Subscriber, protocol frontend.Protocol) frontend.Subscriber {
	return surfaceEvents{events: events, protocol: protocol}
}

type surfaceEvents struct {
	events   frontend.Subscriber
	protocol frontend.Protocol
}

func (s surfaceEvents) Subscribe(ctx context.Context, scope frontend.EventScope) (<-chan frontend.Event, error) {
	scope.Protocol = s.protocol
	return s.events.Subscribe(ctx, scope)
}

func (s surface) HasBroker() bool {
	if rt := s.runtime(); rt != nil {
		return rt.HasBroker()
	}
	return s.broker != nil
}

func (s surface) SegmentedEncoder() frontend.SegmentedEncoder {
	if !s.policy().ExternalAdmission {
		return nil
	}
	if rt := s.runtime(); rt != nil && rt.SegmentedEncoder() != nil {
		return s
	}
	return nil
}

func (s surface) Plan(ctx context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	if r.Protocol != s.protocol {
		return frontend.PlayPlan{}, core.ErrUnauthorized
	}
	return s.broker.Plan(ctx, r)
}
func (s surface) DetailPlan(ctx context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	if r.Protocol != s.protocol {
		return frontend.PlayPlan{}, core.ErrUnauthorized
	}
	if planner, ok := s.broker.(frontend.DetailPlanner); ok {
		return planner.DetailPlan(ctx, r)
	}
	return frontend.PlayPlan{}, core.ErrNotAvailable
}
func (s surface) ResolveDetailSource(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.DetailSourceTarget, error) {
	if scope.Protocol != s.protocol {
		return frontend.DetailSourceTarget{}, core.ErrUnauthorized
	}
	if planner, ok := s.broker.(frontend.DetailPlanner); ok {
		return planner.ResolveDetailSource(ctx, scope, handle)
	}
	return frontend.DetailSourceTarget{}, core.ErrNotAvailable
}

// WarmDetail forwards a detail-page warm-up for this surface only.
func (s surface) WarmDetail(ctx context.Context, r frontend.PlanRequest) bool {
	if r.Protocol != s.protocol {
		return false
	}
	if warmer, ok := s.broker.(frontend.DetailWarmer); ok {
		return warmer.WarmDetail(ctx, r)
	}
	return false
}
func (s surface) MatchDetailSession(ctx context.Context, scope frontend.VersionScope, handle, sessionID string) error {
	if scope.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	if planner, ok := s.broker.(frontend.DetailPlanner); ok {
		return planner.MatchDetailSession(ctx, scope, handle, sessionID)
	}
	return core.ErrNotAvailable
}
func (s surface) ResolveStaleDetailParent(ctx context.Context, scope frontend.VersionScope, handle string) (core.RatingKey, error) {
	if scope.Protocol != s.protocol {
		return 0, core.ErrUnauthorized
	}
	if resolver, ok := s.broker.(frontend.StaleDetailResolver); ok {
		return resolver.ResolveStaleDetailParent(ctx, scope, handle)
	}
	return 0, core.ErrNotAvailable
}
func (s surface) Open(ctx context.Context, r frontend.OpenRequest) (frontend.Session, error) {
	if r.Protocol != s.protocol {
		return frontend.Session{}, core.ErrUnauthorized
	}
	return s.broker.Open(ctx, r)
}
func (s surface) StartStream(ctx context.Context, a frontend.SessionAccess, id string, r frontend.StreamRequest) (string, error) {
	if a.Protocol != s.protocol {
		return "", core.ErrUnauthorized
	}
	return s.broker.StartStream(ctx, a, id, r)
}

func (s surface) VelaDirectOpeningFits(ctx context.Context, a frontend.SessionAccess, id string, hint *frontend.VelaABRHint) (bool, frontend.VelaOpeningDecision) {
	if a.Protocol == s.protocol && s.protocol == "vela" {
		if admission, ok := s.broker.(frontend.VelaDirectOpeningAdmitter); ok {
			return admission.VelaDirectOpeningFits(ctx, a, id, hint)
		}
	}
	return false, frontend.VelaOpeningDecision{}
}

// SwitchVersion forwards a version switch on this surface's own session to
// the broker; without it every app's quality menu answered
// feature_unavailable.
func (s surface) SwitchVersion(ctx context.Context, a frontend.SessionAccess, sessionID, versionHandle string, position time.Duration) (frontend.PlayPlan, error) {
	if a.Protocol != s.protocol {
		return frontend.PlayPlan{}, core.ErrUnauthorized
	}
	if switcher, ok := s.broker.(frontend.VersionSwitcher); ok {
		return switcher.SwitchVersion(ctx, a, sessionID, versionHandle, position)
	}
	return frontend.PlayPlan{}, core.ErrNotAvailable
}

func (s surface) StreamDecision(ctx context.Context, a frontend.SessionAccess, id string) (core.Decision, error) {
	if a.Protocol != s.protocol {
		return core.Decision{}, core.ErrUnauthorized
	}
	if reader, ok := s.broker.(frontend.StreamDecisionReader); ok {
		return reader.StreamDecision(ctx, a, id)
	}
	return core.Decision{}, core.ErrNotAvailable
}

func (s surface) OriginalRange(ctx context.Context, a frontend.SessionAccess, id, release, revision string) core.OriginalRange {
	if a.Protocol == s.protocol {
		if reader, ok := s.broker.(frontend.OriginalRangeReader); ok {
			return reader.OriginalRange(ctx, a, id, release, revision)
		}
	}
	return core.OriginalRange{}
}

func (s surface) OriginalPlaybackState(ctx context.Context, a frontend.SessionAccess, id string) (frontend.OriginalPlaybackState, error) {
	if a.Protocol != s.protocol {
		return frontend.OriginalPlaybackState{}, core.ErrUnauthorized
	}
	if reader, ok := s.broker.(frontend.OriginalPlaybackReader); ok {
		return reader.OriginalPlaybackState(ctx, a, id)
	}
	return frontend.OriginalPlaybackState{}, core.ErrNotAvailable
}

func (s surface) PlayingRelease(ctx context.Context, a frontend.SessionAccess, id string) (frontend.PlayingReleaseState, error) {
	if a.Protocol != s.protocol {
		return frontend.PlayingReleaseState{}, core.ErrUnauthorized
	}
	if reader, ok := s.broker.(frontend.PlayingReleaseReader); ok {
		return reader.PlayingRelease(ctx, a, id)
	}
	return frontend.PlayingReleaseState{}, core.ErrNotAvailable
}

func (s surface) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	if a.Protocol == s.protocol {
		if reader, ok := s.broker.(frontend.StartupSubtitleReader); ok {
			return reader.PreferredSubtitleAtStart(ctx, a, id, revision)
		}
	}
	return core.StreamInfo{}, false
}

func (s surface) OfferedSubtitlesAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) []core.StreamInfo {
	if a.Protocol == s.protocol {
		if lister, ok := s.broker.(frontend.StartupSubtitleLister); ok {
			return lister.OfferedSubtitlesAtStart(ctx, a, id, revision)
		}
	}
	return nil
}

func (s surface) StartPreferredSubtitle(ctx context.Context, a frontend.SessionAccess, id, revision string, requested time.Time) bool {
	if a.Protocol == s.protocol {
		if starter, ok := s.broker.(frontend.StartupSubtitleStarter); ok {
			return starter.StartPreferredSubtitle(ctx, a, id, revision, requested)
		}
	}
	return false
}

func (s surface) SubtitleURL(ctx context.Context, a frontend.SessionAccess, id string, index int, format string) (string, error) {
	if a.Protocol != s.protocol {
		return "", core.ErrUnauthorized
	}
	return s.broker.SubtitleURL(ctx, a, id, index, format)
}
func (s surface) SubtitleURLs(ctx context.Context, a frontend.SessionAccess, id string, reqs []frontend.SubtitleURLRequest) ([]string, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	if batch, ok := s.broker.(frontend.SubtitleURLBatch); ok {
		return batch.SubtitleURLs(ctx, a, id, reqs)
	}
	out := make([]string, len(reqs))
	for i, req := range reqs {
		if url, err := s.broker.SubtitleURL(ctx, a, id, req.Index, req.Format); err == nil {
			out[i] = url
		}
	}
	return out, nil
}
func (s surface) HasAuthoredASSSubtitle(ctx context.Context, a frontend.SessionAccess, id string, index int) bool {
	if a.Protocol != s.protocol {
		return false
	}
	artifacts, ok := s.broker.(frontend.SessionSubtitleArtifacts)
	if !ok {
		return false
	}
	return artifacts.HasAuthoredASSSubtitle(ctx, a, id, index)
}
func (s surface) ServeASSSubtitle(ctx context.Context, a frontend.SessionAccess, id string, index int, syncMS int, requireAuthored bool) (frontend.SubtitleASSArtifact, error) {
	if a.Protocol != s.protocol {
		return frontend.SubtitleASSArtifact{}, core.ErrUnauthorized
	}
	artifacts, ok := s.broker.(frontend.SessionSubtitleArtifacts)
	if !ok {
		return frontend.SubtitleASSArtifact{}, core.ErrNotAvailable
	}
	return artifacts.ServeASSSubtitle(ctx, a, id, index, syncMS, requireAuthored)
}
func (s surface) SubtitleFontBundle(ctx context.Context, a frontend.SessionAccess, id string, index int) ([]frontend.SubtitleFontBundleItem, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	artifacts, ok := s.broker.(frontend.SessionSubtitleArtifacts)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return artifacts.SubtitleFontBundle(ctx, a, id, index)
}
func (s surface) SubtitleFontAttachment(ctx context.Context, a frontend.SessionAccess, id string, index int, fontIndex int) (frontend.SubtitleFontAttachment, error) {
	if a.Protocol != s.protocol {
		return frontend.SubtitleFontAttachment{}, core.ErrUnauthorized
	}
	artifacts, ok := s.broker.(frontend.SessionSubtitleArtifacts)
	if !ok {
		return frontend.SubtitleFontAttachment{}, core.ErrNotAvailable
	}
	return artifacts.SubtitleFontAttachment(ctx, a, id, index, fontIndex)
}
func (s surface) Markers(ctx context.Context, a frontend.SessionAccess, id string) (frontend.SessionMarkers, error) {
	if a.Protocol != s.protocol {
		return frontend.SessionMarkers{}, core.ErrUnauthorized
	}
	return s.broker.Markers(ctx, a, id)
}

// TellDevice reaches players of this surface only.
func (s surface) TellDevice(ctx context.Context, a frontend.SessionAccess, text string) {
	if broker, ok := s.broker.(interface {
		TellDevice(context.Context, frontend.SessionAccess, string)
	}); ok {
		a.Protocol = s.protocol
		broker.TellDevice(ctx, a, text)
	}
}

func (s surface) ServeMedia(w http.ResponseWriter, r *http.Request) {
	if scoped, ok := s.broker.(interface {
		ServeMediaFor(frontend.Protocol, http.ResponseWriter, *http.Request)
	}); ok {
		scoped.ServeMediaFor(s.protocol, w, r)
		return
	}
	http.NotFound(w, r)
}
func (s surface) ServeMediaAccess(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess) {
	if a.Protocol != s.protocol {
		http.NotFound(w, r)
		return
	}
	if scoped, ok := s.broker.(frontend.ScopedMedia); ok {
		scoped.ServeMediaAccess(w, r, a)
		return
	}
	http.NotFound(w, r)
}

func (s surface) ServeSessionMedia(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess, sessionID, resource string) {
	if a.Protocol != s.protocol {
		http.NotFound(w, r)
		return
	}
	media, ok := s.broker.(interface {
		ServeSessionMedia(http.ResponseWriter, *http.Request, frontend.SessionAccess, string, string)
	})
	if !ok {
		http.NotFound(w, r)
		return
	}
	media.ServeSessionMedia(w, r, a, sessionID, resource)
}
func (s surface) KeepAlive(ctx context.Context, a frontend.SessionAccess, id string) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	return s.broker.KeepAlive(ctx, a, id)
}

func (s surface) Report(ctx context.Context, a frontend.SessionAccess, id string, t frontend.Timeline) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	return s.broker.Report(ctx, a, id, t)
}

func (s surface) StopPlayback(ctx context.Context, playID string) bool {
	if rt := s.runtime(); rt != nil {
		return rt.StopPlayback(ctx, playID)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return false
	}
	return b.StopPlayback(ctx, playID)
}

func (s surface) ReportItemProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return core.ErrNotAvailable
	}
	return b.ReportItemProgress(ctx, a, item, t)
}

func (s surface) ReportProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	if rt := s.runtime(); rt != nil {
		return rt.ReportProgress(ctx, a, item, t)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return core.ErrNotAvailable
	}
	return b.ReportProgress(ctx, a, item, t)
}

func (s surface) Stop(ctx context.Context, a frontend.SessionAccess, id string) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	return s.broker.Stop(ctx, a, id)
}
func (s surface) Command(ctx context.Context, actor *core.Viewer, id string, cmd frontend.Command) error {
	return s.broker.Command(ctx, actor, id, cmd)
}
func (s surface) UpdateCapabilities(ctx context.Context, a frontend.SessionAccess, c frontend.SessionCapabilities) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	return s.broker.UpdateCapabilities(ctx, a, c)
}
func (s surface) Capabilities(ctx context.Context, a frontend.SessionAccess) (frontend.SessionCapabilities, error) {
	if a.Protocol != s.protocol {
		return frontend.SessionCapabilities{}, core.ErrUnauthorized
	}
	return s.broker.Capabilities(ctx, a)
}
func (s surface) Sessions(ctx context.Context, a frontend.SessionAccess) ([]frontend.Session, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	return s.broker.Sessions(ctx, a)
}
func (s surface) Recover(ctx context.Context, id, url string, at time.Duration) error {
	return s.broker.Recover(ctx, id, url, at)
}
func (s surface) TranscodeFor(ctx context.Context, id string) (core.HLSSession, bool) {
	return s.broker.TranscodeFor(ctx, id)
}
func (s surface) Events(ctx context.Context, scope frontend.EventScope) (<-chan frontend.Event, error) {
	scope.Protocol = s.protocol
	return s.broker.Events(ctx, scope)
}

func (s surface) TrickplayOffer(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) (frontend.TrickplayOffer, bool) {
	if a.Protocol != s.protocol {
		return frontend.TrickplayOffer{}, false
	}
	tiles, ok := s.broker.(frontend.TrickplayTiles)
	if !ok {
		return frontend.TrickplayOffer{}, false
	}
	return tiles.TrickplayOffer(ctx, a, item)
}

func (s surface) TrickplaySheet(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, index int) ([]byte, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	tiles, ok := s.broker.(frontend.TrickplayTiles)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return tiles.TrickplaySheet(ctx, a, item, index)
}

func (s surface) RunningFile(ctx context.Context, a frontend.SessionAccess, id string, item core.RatingKey, version string) (string, bool) {
	running, ok := s.broker.(interface {
		RunningFile(context.Context, frontend.SessionAccess, string, core.RatingKey, string) (string, bool)
	})
	if !ok || a.Protocol != s.protocol {
		return "", false
	}
	return running.RunningFile(ctx, a, id, item, version)
}

func (s surface) RunningPart(id, source string) *frontend.KeptAnswers {
	if parts, ok := s.broker.(frontend.RunningPartReader); ok {
		return parts.RunningPart(id, source)
	}
	return nil
}

func (s surface) KeepPart(id, source string, kept *frontend.KeptAnswers) {
	if parts, ok := s.broker.(frontend.RunningPartReader); ok {
		parts.KeepPart(id, source, kept)
	}
}

func (s surface) PartRefusal(ctx context.Context, viewer *core.Viewer, id, source string, remote bool) error {
	if parts, ok := s.broker.(frontend.RunningPartReader); ok {
		return parts.PartRefusal(ctx, viewer, id, source, remote)
	}
	return core.ErrNotFound
}

func (s surface) SessionTrickplayOffer(ctx context.Context, a frontend.SessionAccess, sessionID string) (frontend.TrickplayOffer, error) {
	if a.Protocol != s.protocol {
		return frontend.TrickplayOffer{}, core.ErrUnauthorized
	}
	tp, ok := s.broker.(frontend.SessionTrickplay)
	if !ok {
		return frontend.TrickplayOffer{}, core.ErrNotFound
	}
	return tp.SessionTrickplayOffer(ctx, a, sessionID)
}

func (s surface) SessionTrickplaySheet(ctx context.Context, a frontend.SessionAccess, sessionID string, width, index int, made bool, slot int, unchanged func(frontend.TrickplayOffer) bool) (frontend.TrickplaySheetResult, error) {
	if a.Protocol != s.protocol {
		return frontend.TrickplaySheetResult{}, core.ErrUnauthorized
	}
	tp, ok := s.broker.(frontend.SessionTrickplay)
	if !ok {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	return tp.SessionTrickplaySheet(ctx, a, sessionID, width, index, made, slot, unchanged)
}

func (s surface) TrickplayAvailable(id string) bool {
	if tp, ok := s.broker.(interface{ TrickplayAvailable(string) bool }); ok {
		return tp.TrickplayAvailable(id)
	}
	return false
}

func (s surface) TrickplayBIF(id string) ([]byte, bool) {
	if tp, ok := s.broker.(interface{ TrickplayBIF(string) ([]byte, bool) }); ok {
		return tp.TrickplayBIF(id)
	}
	return nil, false
}

func (s surface) TrickplayFrame(id string, at time.Duration) ([]byte, bool) {
	if tp, ok := s.broker.(interface {
		TrickplayFrame(string, time.Duration) ([]byte, bool)
	}); ok {
		return tp.TrickplayFrame(id, at)
	}
	return nil, false
}

func (s surface) CancelTrickplay(id string) {
	if canceler, ok := s.broker.(frontend.TrickplayCanceler); ok {
		canceler.CancelTrickplay(id)
	}
}

func (s surface) PlexSessionForPlayback(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playbackID, transcodeID string) (string, error) {
	if !s.policy().ExternalAdmission || a.Protocol != s.protocol {
		return "", core.ErrUnauthorized
	}
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionForPlayback(ctx, a, item, playbackID, transcodeID)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return "", core.ErrNotAvailable
	}
	return b.PlexSessionForPlayback(ctx, a, item, playbackID, transcodeID)
}

func (s surface) PlexSessionForSource(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playID string) (string, error) {
	if !s.policy().ExternalAdmission || a.Protocol != s.protocol {
		return "", core.ErrUnauthorized
	}
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionForSource(ctx, a, item, playID)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return "", core.ErrNotAvailable
	}
	return b.PlexSessionForSource(ctx, a, item, playID)
}

func (s surface) PlexSessionSource(id string) (string, bool) {
	if !s.policy().ExternalAdmission {
		return "", false
	}
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionSource(id)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return "", false
	}
	return b.PlexSessionSource(id)
}

func (s surface) NotePlexEncoder(id string, format frontend.StreamFormat, decision core.Decision, offset time.Duration) {
	if !s.policy().ExternalAdmission {
		return
	}
	if rt := s.runtime(); rt != nil {
		rt.NotePlexEncoder(id, format, decision, offset)
		return
	}
	if b, ok := s.broker.(*Broker); ok {
		b.NotePlexEncoder(id, format, decision, offset)
	}
}

func (s surface) StopProtocol(ctx context.Context, protocol frontend.Protocol) error {
	if protocol != s.protocol {
		return core.ErrUnauthorized
	}
	if rt := s.runtime(); rt != nil {
		return rt.StopProtocol(ctx, protocol)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return core.ErrNotAvailable
	}
	return b.StopProtocol(ctx, protocol)
}

func (s surface) BindStream(ctx context.Context, a frontend.SessionAccess, binding StreamBinding) (int64, error) {
	if a.Protocol != s.protocol {
		return 0, core.ErrUnauthorized
	}
	api, ok := s.broker.(interface {
		BindStream(context.Context, frontend.SessionAccess, StreamBinding) (int64, error)
	})
	if !ok {
		return 0, core.ErrNotAvailable
	}
	return api.BindStream(ctx, a, binding)
}

func (s surface) ResolveStream(ctx context.Context, a frontend.SessionAccess, wireID int64) (StreamBinding, error) {
	if a.Protocol != s.protocol {
		return StreamBinding{}, core.ErrUnauthorized
	}
	api, ok := s.broker.(interface {
		ResolveStream(context.Context, frontend.SessionAccess, int64) (StreamBinding, error)
	})
	if !ok {
		return StreamBinding{}, core.ErrNotAvailable
	}
	return api.ResolveStream(ctx, a, wireID)
}

func (s surface) OpenSidecar(ctx context.Context, a frontend.SessionAccess, receipt auth.Acceptance, wireID int64) (io.ReadCloser, core.StreamInfo, error) {
	if a.Protocol != s.protocol {
		return nil, core.StreamInfo{}, core.ErrUnauthorized
	}
	api, ok := s.broker.(interface {
		OpenSidecar(context.Context, frontend.SessionAccess, auth.Acceptance, int64) (io.ReadCloser, core.StreamInfo, error)
	})
	if !ok {
		return nil, core.StreamInfo{}, core.ErrNotAvailable
	}
	return api.OpenSidecar(ctx, a, receipt, wireID)
}

func (s surface) ReportSample(ctx context.Context, a frontend.SessionAccess, id string, sample frontend.ProgressSample) (frontend.ReportOutcome, error) {
	if a.Protocol != s.protocol {
		return "", core.ErrUnauthorized
	}
	reporter, ok := s.broker.(frontend.SampleReporter)
	if !ok {
		return "", core.ErrNotAvailable
	}
	return reporter.ReportSample(ctx, a, id, sample)
}

func (s surface) BeginAuthorizedSubtitleDownload(ctx context.Context, viewer int64, key core.RatingKey) (frontend.CommitSubtitleDownload, error) {
	if rt, ok := s.broker.(frontend.SubtitleDownloadIntent); ok {
		return rt.BeginAuthorizedSubtitleDownload(ctx, viewer, key)
	}
	return nil, core.ErrNotAvailable
}

// RecordAuthorizedSubtitleIntent forwards to the underlying broker.
func (s surface) RecordAuthorizedSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey, manual bool) error {
	if rt := s.runtime(); rt != nil {
		return rt.RecordAuthorizedSubtitleIntent(ctx, viewer, key, manual)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return core.ErrNotAvailable
	}
	return b.RecordAuthorizedSubtitleIntent(ctx, viewer, key, manual)
}

func (s surface) ConfirmAdmission(ctx context.Context, viewer *core.Viewer, remote bool) (*core.Viewer, error) {
	if !s.policy().ExternalAdmission {
		return nil, core.ErrUnauthorized
	}
	if rt := s.runtime(); rt != nil {
		return rt.ConfirmAdmission(ctx, viewer, remote)
	}
	b, ok := s.broker.(*Broker)
	if !ok {
		return viewer, nil
	}
	return b.ConfirmAdmission(ctx, viewer, remote)
}

func (s surface) runtime() frontend.SessionRuntime {
	rt, _ := s.broker.(frontend.SessionRuntime)
	return rt
}

func (s surface) Playback() frontend.Playback {
	if rt := s.runtime(); rt != nil {
		return rt.Playback()
	}
	return nil
}

func (s surface) Transcoder() frontend.Transcoder {
	if rt := s.runtime(); rt != nil {
		return rt.Transcoder()
	}
	return nil
}

func (s surface) Downloads() frontend.DownloadRemuxer {
	if rt := s.runtime(); rt != nil {
		return rt.Downloads()
	}
	return nil
}

func (s surface) SetDownloads(remuxer frontend.DownloadRemuxer) {
	if rt := s.runtime(); rt != nil {
		rt.SetDownloads(remuxer)
	}
}

func (s surface) LatestDecision(key core.RatingKey) (core.DecisionTrace, bool) {
	if rt := s.runtime(); rt != nil {
		return rt.LatestDecision(key)
	}
	return core.DecisionTrace{}, false
}

func (s surface) DB() *sql.DB {
	if rt := s.runtime(); rt != nil {
		return rt.DB()
	}
	return nil
}

func (s surface) Cluster() frontend.ClusterNode {
	if rt := s.runtime(); rt != nil {
		return rt.Cluster()
	}
	return nil
}

func (s surface) SessionHeartbeat() time.Duration {
	if rt := s.runtime(); rt != nil {
		return rt.SessionHeartbeat()
	}
	return 0
}

func (s surface) PlaybackOwners() frontend.PlaybackOwners {
	if rt := s.runtime(); rt != nil {
		return rt.PlaybackOwners()
	}
	return nil
}

func (s surface) LifecycleGates() frontend.Lifecycle {
	if rt := s.runtime(); rt != nil {
		return rt.LifecycleGates()
	}
	return nil
}

func (s surface) NewDecisionArms(ctx context.Context, db *sql.DB, now func() time.Time, node string, log *slog.Logger, wg *sync.WaitGroup) frontend.DecisionArms {
	if rt := s.runtime(); rt != nil {
		return rt.NewDecisionArms(ctx, db, now, node, log, wg)
	}
	return NewDecisionArms(ctx, db, now, node, log, wg)
}

func (s surface) NewStartGuard() frontend.StartGuard {
	if rt := s.runtime(); rt != nil {
		return rt.NewStartGuard()
	}
	return &StartGuard{}
}

func (s surface) NewPlayQueues() frontend.PlayQueues {
	if rt := s.runtime(); rt != nil {
		return rt.NewPlayQueues()
	}
	return NewPlayQueues()
}

func (s surface) NewVersionFlows(ctx context.Context, db *sql.DB) frontend.VersionFlows {
	if rt := s.runtime(); rt != nil {
		return rt.NewVersionFlows(ctx, db)
	}
	return NewVersionFlows(ctx, db)
}

func (s surface) NewDownloadQueueStore() frontend.DownloadQueueStore {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadQueueStore()
	}
	return NewDownloadQueueStore()
}

func (s surface) NewVariantIDs(db *sql.DB, now func() time.Time) frontend.VariantIDs {
	if rt := s.runtime(); rt != nil {
		return rt.NewVariantIDs(db, now)
	}
	return NewVariantIDs(db, now)
}

func (s surface) NewDownloadJob(playback frontend.Playback, remuxer frontend.DownloadRemuxer) frontend.DownloadJob {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadJob(playback, remuxer)
	}
	return DownloadJob{Playback: playback, Remuxer: remuxer}
}

func (s surface) NewDownloadQueuePersistence(queue frontend.DownloadQueueStore, db *sql.DB, artifacts frontend.DownloadRemuxer, log *slog.Logger, expiry func() time.Duration, storageID func() string, users func(context.Context) ([]core.User, error)) frontend.DownloadQueuePersistence {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadQueuePersistence(queue, db, artifacts, log, expiry, storageID, users)
	}
	q, _ := queue.(*DownloadQueueStore)
	if q == nil {
		return DownloadQueuePersistence{}
	}
	return DownloadQueuePersistence{Queue: q, DB: db, Artifacts: artifacts, Log: log, Expiry: expiry, StorageID: storageID, Users: users}
}

func (s surface) AwaitKindSource(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (context.Context, error) {
	if rt := s.runtime(); rt != nil {
		return rt.AwaitKindSource(core.WithLiveApp(ctx, string(s.protocol)), viewer, key)
	}
	return ctx, core.ErrNotAvailable
}

func (s surface) PrepareSource(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool, wait time.Duration) (*core.PlaySession, error) {
	if rt := s.runtime(); rt != nil {
		return rt.PrepareSource(core.WithLiveApp(ctx, string(s.protocol)), viewer, key, caps, release, exact, wait)
	}
	return nil, core.ErrNotAvailable
}

func (s surface) PartSource(viewer int64, client string, key core.RatingKey, release string) frontend.PartSource {
	if rt := s.runtime(); rt != nil {
		return rt.PartSource(viewer, client, key, release)
	}
	return frontend.PartSource{}
}

func (s surface) ServePartSource(w http.ResponseWriter, r *http.Request, sourceID string) {
	if rt := s.runtime(); rt != nil {
		rt.ServePartSource(w, r, sourceID)
		return
	}
	http.NotFound(w, r)
}

func (s surface) ObserveStart(ctx context.Context, source frontend.HLSSession, id string) (frontend.StartObservation, bool) {
	if rt := s.runtime(); rt != nil {
		return rt.ObserveStart(ctx, source, id)
	}
	return ObserveStart(ctx, source, id)
}

func (s surface) ActivityStore() frontend.PlaybackActivityStore {
	if rt := s.runtime(); rt != nil {
		return rt.ActivityStore()
	}
	return nil
}

func (s surface) StartSegmentedHLS(ctx context.Context, u *core.User, playID, id string, req core.HLSRequest) (core.HLSSession, error) {
	if !s.policy().ExternalAdmission {
		return nil, core.ErrUnauthorized
	}
	enc, ok := s.broker.(frontend.SegmentedEncoder)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return enc.StartSegmentedHLS(ctx, u, playID, id, req)
}

func (s surface) SegmentedHLSSession(id string) (core.HLSSession, bool) {
	if !s.policy().ExternalAdmission {
		return nil, false
	}
	enc, ok := s.broker.(frontend.SegmentedEncoder)
	if !ok {
		return nil, false
	}
	return enc.SegmentedHLSSession(id)
}

func (s surface) StopSegmentedHLS(id string) bool {
	if !s.policy().ExternalAdmission {
		return false
	}
	enc, ok := s.broker.(frontend.SegmentedEncoder)
	if !ok {
		return false
	}
	return enc.StopSegmentedHLS(id)
}

func (s surface) EndContinuousStream(ctx context.Context, id string) {
	if ender, ok := s.broker.(frontend.ContinuousStreamEnder); ok && s.policy().ExternalAdmission {
		ender.EndContinuousStream(ctx, id)
	}
}

func (s surface) ForwardEncodedMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	if !s.policy().ExternalAdmission {
		return false
	}
	fwd, ok := s.broker.(frontend.EncodedMediaForwarder)
	if !ok {
		return false
	}
	return fwd.ForwardEncodedMedia(w, r, id)
}

func (s surface) ForwardGrantMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	if !s.policy().ExternalAdmission {
		return false
	}
	fwd, ok := s.broker.(frontend.GrantMediaForwarder)
	if !ok {
		return false
	}
	return fwd.ForwardGrantMedia(w, r, id)
}

func (s surface) PlexHLSDistributed(id string) bool {
	if !s.policy().ExternalAdmission {
		return false
	}
	dist, ok := s.broker.(frontend.EncoderBindingStore)
	if !ok {
		return false
	}
	return dist.PlexHLSDistributed(id)
}

func (s surface) SavePlexBinding(ctx context.Context, id string, raw []byte) error {
	if !s.policy().ExternalAdmission {
		return core.ErrUnauthorized
	}
	store, ok := s.broker.(frontend.EncoderBindingStore)
	if !ok {
		return core.ErrNotAvailable
	}
	return store.SavePlexBinding(ctx, id, raw)
}

func (s surface) LoadPlexBinding(ctx context.Context, id string) ([]byte, error) {
	if !s.policy().ExternalAdmission {
		return nil, core.ErrUnauthorized
	}
	store, ok := s.broker.(frontend.EncoderBindingStore)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return store.LoadPlexBinding(ctx, id)
}

func (s surface) DeleteBinding(ctx context.Context, id string) error {
	if !s.policy().ExternalAdmission {
		return core.ErrUnauthorized
	}
	store, ok := s.broker.(frontend.EncoderBindingDeleter)
	if !ok {
		return core.ErrNotAvailable
	}
	return store.DeleteBinding(ctx, id)
}

func (s surface) policy() core.SessionPolicy {
	if s.options != nil {
		return *s.options
	}
	if b, ok := s.broker.(interface {
		policy(frontend.Protocol) core.SessionPolicy
	}); ok {
		return b.policy(s.protocol)
	}
	return core.SessionPolicy{}
}

func (s surface) AudioFallbackAvailable() bool {
	service, ok := s.broker.(frontend.AudioFallback)
	return s.protocol == "vela" && ok && service.AudioFallbackAvailable()
}
func (s surface) StartAudioFallback(ctx context.Context, a frontend.SessionAccess, id string, track int, pos time.Duration) (frontend.AudioFallbackResult, error) {
	service, ok := s.broker.(frontend.AudioFallback)
	if !ok || a.Protocol != s.protocol {
		return frontend.AudioFallbackResult{}, core.ErrUnauthorized
	}
	return service.StartAudioFallback(ctx, a, id, track, pos)
}
func (s surface) StopAudioFallback(ctx context.Context, a frontend.SessionAccess, id, audioID string) error {
	service, ok := s.broker.(frontend.AudioFallback)
	if !ok || a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	return service.StopAudioFallback(ctx, a, id, audioID)
}

func (s surface) ProactiveFallbackAvailable() bool {
	q, ok := s.broker.(frontend.QualitySessions)
	return s.protocol == "vela" && ok && q.ProactiveFallbackAvailable()
}
func (s surface) ProactiveFallbackAvailableFor(v *core.Viewer) bool {
	if s.protocol != "vela" {
		return false
	}
	if q, ok := s.broker.(interface{ ProactiveFallbackAvailableFor(*core.Viewer) bool }); ok {
		return q.ProactiveFallbackAvailableFor(v)
	}
	return s.ProactiveFallbackAvailable()
}
func (s surface) QualityRungs(ctx context.Context, a frontend.SessionAccess, id string) ([]core.HLSRung, error) {
	q, ok := s.broker.(frontend.QualitySessions)
	if !ok || a.Protocol != s.protocol {
		return nil, core.ErrNotAvailable
	}
	return q.QualityRungs(ctx, a, id)
}
func (s surface) PrepareQuality(ctx context.Context, a frontend.SessionAccess, id, rung string, pos time.Duration) (string, time.Duration, error) {
	q, ok := s.broker.(frontend.QualitySessions)
	if !ok || a.Protocol != s.protocol {
		return "", 0, core.ErrNotAvailable
	}
	return q.PrepareQuality(ctx, a, id, rung, pos)
}

func (s surface) QualityLimitations(ctx context.Context, a frontend.SessionAccess, id string) ([]core.QualityLimitation, error) {
	q, ok := s.broker.(interface {
		QualityLimitations(context.Context, frontend.SessionAccess, string) ([]core.QualityLimitation, error)
	})
	if !ok || a.Protocol != s.protocol {
		return nil, core.ErrNotAvailable
	}
	return q.QualityLimitations(ctx, a, id)
}

func (s surface) AdaptiveHLSUnavailable(ctx context.Context, a frontend.SessionAccess, id string) (string, error) {
	q, ok := s.broker.(interface {
		AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error)
	})
	if !ok || a.Protocol != s.protocol {
		return "", core.ErrNotAvailable
	}
	return q.AdaptiveHLSUnavailable(ctx, a, id)
}

func (s surface) LiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	if reader, ok := s.broker.(frontend.LiveWindowReader); ok {
		return reader.LiveWindow(ctx, id)
	}
	return frontend.LiveWindow{}, core.ErrNotAvailable
}

func (s surface) MultiviewAvailable() bool {
	mv, ok := s.broker.(frontend.MultiviewSessions)
	return ok && mv.MultiviewAvailable()
}

func (s surface) CreateMultiviewGroup(ctx context.Context, a frontend.SessionAccess) (frontend.MultiviewGroup, error) {
	if a.Protocol != s.protocol {
		return frontend.MultiviewGroup{}, core.ErrUnauthorized
	}
	mv, ok := s.broker.(frontend.MultiviewSessions)
	if !ok {
		return frontend.MultiviewGroup{}, core.ErrNotAvailable
	}
	return mv.CreateMultiviewGroup(ctx, a)
}

func (s surface) DeleteMultiviewGroup(ctx context.Context, a frontend.SessionAccess, groupID string) error {
	if a.Protocol != s.protocol {
		return core.ErrUnauthorized
	}
	mv, ok := s.broker.(frontend.MultiviewSessions)
	if !ok {
		return core.ErrNotAvailable
	}
	return mv.DeleteMultiviewGroup(ctx, a, groupID)
}

func (s surface) SourceTrickplay(ctx context.Context, ps *core.PlaySession, request bool, frame *time.Duration) bool {
	provider, ok := s.broker.(frontend.SourceTrickplay)
	return ok && provider.SourceTrickplay(ctx, ps, request, frame)
}

func (s surface) SourceStoredTrickplay(ps *core.PlaySession) (*os.File, error) {
	if provider, ok := s.broker.(frontend.SourceStoredTrickplay); ok {
		return provider.SourceStoredTrickplay(ps)
	}
	return nil, nil
}

func (s surface) ItemTrickplayBIF(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) ([]byte, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	if provider, ok := s.broker.(frontend.ItemTrickplayBIF); ok {
		return provider.ItemTrickplayBIF(ctx, a, item)
	}
	return nil, core.ErrNotFound
}

func (s surface) ItemTrickplayFrame(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, at time.Duration) ([]byte, error) {
	if a.Protocol != s.protocol {
		return nil, core.ErrUnauthorized
	}
	if provider, ok := s.broker.(frontend.ItemTrickplayBIF); ok {
		return provider.ItemTrickplayFrame(ctx, a, item, at)
	}
	return nil, core.ErrNotFound
}

func (s surface) CheckVersionDelivery(req frontend.PlanRequest, variant core.ReleaseVariant) (bool, *core.VersionIneligibleError) {
	if checker, ok := s.broker.(frontend.VersionDeliveryChecker); ok && req.Protocol == s.protocol {
		return checker.CheckVersionDelivery(req, variant)
	}
	return false, nil
}

func (s surface) VelaMasterRungs(id string, hs frontend.HLSSession, query url.Values) []frontend.HLSRung {
	if ladder, ok := s.broker.(frontend.VelaMasterLadder); s.protocol == "vela" && ok {
		return ladder.VelaMasterRungs(id, hs, query)
	}
	return nil
}

func (s surface) KeepPrerollAlive(a frontend.SessionAccess, item frontend.RatingKey, id string, opened bool) {
	if control, ok := s.broker.(frontend.PrerollSessionControl); ok && a.Protocol == s.protocol {
		control.KeepPrerollAlive(a, item, id, opened)
	}
}

func (s surface) PrerollSessionReady(a frontend.SessionAccess, item frontend.RatingKey, id string) bool {
	control, ok := s.broker.(frontend.PrerollSessionControl)
	return ok && a.Protocol == s.protocol && control.PrerollSessionReady(a, item, id)
}

func (s surface) NotePrerollHandoff(a frontend.SessionAccess, item frontend.RatingKey, id string, clipAt, featureAt time.Time) {
	if timing, ok := s.broker.(frontend.PrerollPlaybackTiming); ok && a.Protocol == s.protocol {
		timing.NotePrerollHandoff(a, item, id, clipAt, featureAt)
	}
}
