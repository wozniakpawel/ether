//go:build scorecard && !plexparity

package app

import (
	"context"
	"database/sql"
	"errors"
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

type embeddedScorecardSessions interface{ frontend.Sessions }
type scorecardSessionWrapper struct {
	embeddedScorecardSessions
	app *App
}

var _ frontend.SessionRuntime = scorecardSessionWrapper{}

func scorecardSessions(a *App, s frontend.Sessions) frontend.Sessions {
	return scorecardSessionWrapper{embeddedScorecardSessions: s, app: a}
}

func (s scorecardSessionWrapper) VelaDirectOpeningFits(ctx context.Context, a frontend.SessionAccess, id string, hint *frontend.VelaABRHint) (bool, frontend.VelaOpeningDecision) {
	if admission, ok := s.embeddedScorecardSessions.(frontend.VelaDirectOpeningAdmitter); ok {
		return admission.VelaDirectOpeningFits(ctx, a, id, hint)
	}
	return false, frontend.VelaOpeningDecision{}
}
func scorecardErrorCategory(err error) string {
	for _, entry := range []struct {
		err  error
		name string
	}{{core.ErrNotAvailable, "not_available"}, {core.ErrNotFound, "not_found"}, {core.ErrUnauthorized, "unauthorized"}, {core.ErrStreamLimit, "stream_limit"}, {frontend.ErrTranscodeCapacity, "transcode_capacity"}, {context.DeadlineExceeded, "deadline"}, {context.Canceled, "canceled"}} {
		if errors.Is(err, entry.err) {
			return entry.name
		}
	}
	return "other"
}
func (s scorecardSessionWrapper) failure(stage string, err error) {
	if err != nil {
		s.app.log.Info("scorecard session stage failure", "stage", stage, "category", scorecardErrorCategory(err))
	}
}
func (s scorecardSessionWrapper) HasBroker() bool {
	if rt := s.runtime(); rt != nil {
		return rt.HasBroker()
	}
	return s.embeddedScorecardSessions != nil
}
func (s scorecardSessionWrapper) SegmentedEncoder() frontend.SegmentedEncoder {
	if rt := s.runtime(); rt != nil && rt.SegmentedEncoder() != nil {
		return s
	}
	return nil
}
func (s scorecardSessionWrapper) Plan(ctx context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	v, e := s.embeddedScorecardSessions.Plan(ctx, r)
	s.failure("plan", e)
	return v, e
}
func (s scorecardSessionWrapper) DetailPlan(ctx context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	if planner, ok := s.embeddedScorecardSessions.(frontend.DetailPlanner); ok {
		v, e := planner.DetailPlan(ctx, r)
		s.failure("detail_plan", e)
		return v, e
	}
	return frontend.PlayPlan{}, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) ResolveDetailSource(ctx context.Context, scope frontend.VersionScope, handle string) (frontend.DetailSourceTarget, error) {
	if planner, ok := s.embeddedScorecardSessions.(frontend.DetailPlanner); ok {
		return planner.ResolveDetailSource(ctx, scope, handle)
	}
	return frontend.DetailSourceTarget{}, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) MatchDetailSession(ctx context.Context, scope frontend.VersionScope, handle, sessionID string) error {
	if planner, ok := s.embeddedScorecardSessions.(frontend.DetailPlanner); ok {
		return planner.MatchDetailSession(ctx, scope, handle, sessionID)
	}
	return core.ErrNotAvailable
}
func (s scorecardSessionWrapper) WarmDetail(ctx context.Context, r frontend.PlanRequest) bool {
	if warmer, ok := s.embeddedScorecardSessions.(frontend.DetailWarmer); ok {
		return warmer.WarmDetail(ctx, r)
	}
	return false
}
func (s scorecardSessionWrapper) Open(ctx context.Context, r frontend.OpenRequest) (frontend.Session, error) {
	v, e := s.embeddedScorecardSessions.Open(ctx, r)
	s.failure("open", e)
	return v, e
}
func (s scorecardSessionWrapper) ServeSessionMedia(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess, sessionID, resource string) {
	media, ok := s.embeddedScorecardSessions.(interface {
		ServeSessionMedia(http.ResponseWriter, *http.Request, frontend.SessionAccess, string, string)
	})
	if !ok {
		http.NotFound(w, r)
		return
	}
	media.ServeSessionMedia(w, r, a, sessionID, resource)
}
func (s scorecardSessionWrapper) StartStream(ctx context.Context, a frontend.SessionAccess, id string, r frontend.StreamRequest) (string, error) {
	v, e := s.embeddedScorecardSessions.StartStream(ctx, a, id, r)
	s.failure("start_stream", e)
	return v, e
}
func (s scorecardSessionWrapper) PublishedOutput(ctx context.Context, a frontend.SessionAccess, req frontend.PublishedOutputRequest) []frontend.PublishedRange {
	if port, ok := s.embeddedScorecardSessions.(frontend.VelaPublishedOutput); ok {
		return port.PublishedOutput(ctx, a, req)
	}
	return nil
}
func (s scorecardSessionWrapper) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	if reader, ok := s.embeddedScorecardSessions.(frontend.StartupSubtitleReader); ok {
		return reader.PreferredSubtitleAtStart(ctx, a, id, revision)
	}
	return core.StreamInfo{}, false
}
func (s scorecardSessionWrapper) OfferedSubtitlesAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) []core.StreamInfo {
	if lister, ok := s.embeddedScorecardSessions.(frontend.StartupSubtitleLister); ok {
		return lister.OfferedSubtitlesAtStart(ctx, a, id, revision)
	}
	return nil
}
func (s scorecardSessionWrapper) StartPreferredSubtitle(ctx context.Context, a frontend.SessionAccess, id, revision string, requested time.Time) bool {
	if starter, ok := s.embeddedScorecardSessions.(frontend.StartupSubtitleStarter); ok {
		return starter.StartPreferredSubtitle(ctx, a, id, revision, requested)
	}
	return false
}

func (s scorecardSessionWrapper) TrickplayOffer(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) (frontend.TrickplayOffer, bool) {
	tiles, ok := s.embeddedScorecardSessions.(frontend.TrickplayTiles)
	if !ok {
		return frontend.TrickplayOffer{}, false
	}
	return tiles.TrickplayOffer(ctx, a, item)
}
func (s scorecardSessionWrapper) TrickplaySheet(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, index int) ([]byte, error) {
	tiles, ok := s.embeddedScorecardSessions.(frontend.TrickplayTiles)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return tiles.TrickplaySheet(ctx, a, item, index)
}
func (s scorecardSessionWrapper) SessionTrickplayOffer(ctx context.Context, a frontend.SessionAccess, sessionID string) (frontend.TrickplayOffer, error) {
	tp, ok := s.embeddedScorecardSessions.(frontend.SessionTrickplay)
	if !ok {
		return frontend.TrickplayOffer{}, core.ErrNotFound
	}
	return tp.SessionTrickplayOffer(ctx, a, sessionID)
}
func (s scorecardSessionWrapper) SessionTrickplaySheet(ctx context.Context, a frontend.SessionAccess, sessionID string, width, index int, made bool, slot int, unchanged func(frontend.TrickplayOffer) bool) (frontend.TrickplaySheetResult, error) {
	tp, ok := s.embeddedScorecardSessions.(frontend.SessionTrickplay)
	if !ok {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	return tp.SessionTrickplaySheet(ctx, a, sessionID, width, index, made, slot, unchanged)
}
func (s scorecardSessionWrapper) TrickplayAvailable(id string) bool {
	if tp, ok := s.embeddedScorecardSessions.(interface{ TrickplayAvailable(string) bool }); ok {
		return tp.TrickplayAvailable(id)
	}
	return false
}
func (s scorecardSessionWrapper) TrickplayBIF(id string) ([]byte, bool) {
	if tp, ok := s.embeddedScorecardSessions.(interface{ TrickplayBIF(string) ([]byte, bool) }); ok {
		return tp.TrickplayBIF(id)
	}
	return nil, false
}
func (s scorecardSessionWrapper) TrickplayFrame(id string, at time.Duration) ([]byte, bool) {
	if tp, ok := s.embeddedScorecardSessions.(interface {
		TrickplayFrame(string, time.Duration) ([]byte, bool)
	}); ok {
		return tp.TrickplayFrame(id, at)
	}
	return nil, false
}
func (s scorecardSessionWrapper) CancelTrickplay(id string) {
	if canceler, ok := s.embeddedScorecardSessions.(frontend.TrickplayCanceler); ok {
		canceler.CancelTrickplay(id)
	}
}
func (s scorecardSessionWrapper) PlexSessionForPlayback(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playbackID, transcodeID string) (string, error) {
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionForPlayback(ctx, a, item, playbackID, transcodeID)
	}
	return "", core.ErrNotAvailable
}
func (s scorecardSessionWrapper) PlexSessionForSource(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playID string) (string, error) {
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionForSource(ctx, a, item, playID)
	}
	return "", core.ErrNotAvailable
}
func (s scorecardSessionWrapper) PlexSessionSource(id string) (string, bool) {
	if rt := s.runtime(); rt != nil {
		return rt.PlexSessionSource(id)
	}
	return "", false
}
func (s scorecardSessionWrapper) NotePlexEncoder(id string, format frontend.StreamFormat, decision core.Decision, offset time.Duration) {
	if rt := s.runtime(); rt != nil {
		rt.NotePlexEncoder(id, format, decision, offset)
	}
}
func (s scorecardSessionWrapper) ReportItemProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	progress, ok := s.embeddedScorecardSessions.(frontend.ItemProgress)
	if !ok {
		return core.ErrNotAvailable
	}
	err := progress.ReportItemProgress(ctx, a, item, t)
	s.failure("item_progress", err)
	return err
}
func (s scorecardSessionWrapper) ReportProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	if rt := s.runtime(); rt != nil {
		err := rt.ReportProgress(ctx, a, item, t)
		s.failure("report_progress", err)
		return err
	}
	return core.ErrNotAvailable
}
func (s scorecardSessionWrapper) RetireProfilePlayback(ctx context.Context, access frontend.SessionAccess, id string) error {
	if retire, ok := s.embeddedScorecardSessions.(frontend.ProfilePlaybackRetirer); ok {
		return retire.RetireProfilePlayback(ctx, access, id)
	}
	return core.ErrNotAvailable
}

func (s scorecardSessionWrapper) StopPlayback(ctx context.Context, playID string) bool {
	if rt := s.runtime(); rt != nil {
		return rt.StopPlayback(ctx, playID)
	}
	return false
}
func (s scorecardSessionWrapper) StopProtocol(ctx context.Context, protocol frontend.Protocol) error {
	if rt := s.runtime(); rt != nil {
		err := rt.StopProtocol(ctx, protocol)
		s.failure("stop_protocol", err)
		return err
	}
	return core.ErrNotAvailable
}
func (s scorecardSessionWrapper) BeginAuthorizedSubtitleDownload(ctx context.Context, viewer int64, key core.RatingKey) (frontend.CommitSubtitleDownload, error) {
	if rt, ok := s.embeddedScorecardSessions.(frontend.SubtitleDownloadIntent); ok {
		return rt.BeginAuthorizedSubtitleDownload(ctx, viewer, key)
	}
	return nil, core.ErrNotAvailable
}

func (s scorecardSessionWrapper) RecordAuthorizedSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey, manual bool) error {
	if rt := s.runtime(); rt != nil {
		return rt.RecordAuthorizedSubtitleIntent(ctx, viewer, key, manual)
	}
	return core.ErrNotAvailable
}
func (s scorecardSessionWrapper) ConfirmAdmission(ctx context.Context, viewer *core.Viewer, remote bool) (*core.Viewer, error) {
	if rt := s.runtime(); rt != nil {
		return rt.ConfirmAdmission(ctx, viewer, remote)
	}
	return viewer, nil
}
func (s scorecardSessionWrapper) runtime() frontend.SessionRuntime {
	rt, _ := s.embeddedScorecardSessions.(frontend.SessionRuntime)
	return rt
}
func (s scorecardSessionWrapper) Playback() frontend.Playback {
	if rt := s.runtime(); rt != nil {
		return rt.Playback()
	}
	return nil
}
func (s scorecardSessionWrapper) Transcoder() frontend.Transcoder {
	if rt := s.runtime(); rt != nil {
		return rt.Transcoder()
	}
	return nil
}
func (s scorecardSessionWrapper) Downloads() frontend.DownloadRemuxer {
	if rt := s.runtime(); rt != nil {
		return rt.Downloads()
	}
	return nil
}
func (s scorecardSessionWrapper) SetDownloads(remuxer frontend.DownloadRemuxer) {
	if rt := s.runtime(); rt != nil {
		rt.SetDownloads(remuxer)
	}
}
func (s scorecardSessionWrapper) LatestDecision(key core.RatingKey) (core.DecisionTrace, bool) {
	if rt := s.runtime(); rt != nil {
		return rt.LatestDecision(key)
	}
	return core.DecisionTrace{}, false
}
func (s scorecardSessionWrapper) DB() *sql.DB {
	if rt := s.runtime(); rt != nil {
		return rt.DB()
	}
	return nil
}
func (s scorecardSessionWrapper) Cluster() frontend.ClusterNode {
	if rt := s.runtime(); rt != nil {
		return rt.Cluster()
	}
	return nil
}
func (s scorecardSessionWrapper) SessionHeartbeat() time.Duration {
	if rt := s.runtime(); rt != nil {
		return rt.SessionHeartbeat()
	}
	return 0
}
func (s scorecardSessionWrapper) PlaybackOwners() frontend.PlaybackOwners {
	if rt := s.runtime(); rt != nil {
		return rt.PlaybackOwners()
	}
	return nil
}
func (s scorecardSessionWrapper) LifecycleGates() frontend.Lifecycle {
	if rt := s.runtime(); rt != nil {
		return rt.LifecycleGates()
	}
	return nil
}
func (s scorecardSessionWrapper) NewDecisionArms(ctx context.Context, db *sql.DB, now func() time.Time, node string, log *slog.Logger, wg *sync.WaitGroup) frontend.DecisionArms {
	if rt := s.runtime(); rt != nil {
		return rt.NewDecisionArms(ctx, db, now, node, log, wg)
	}
	return nil
}
func (s scorecardSessionWrapper) NewStartGuard() frontend.StartGuard {
	if rt := s.runtime(); rt != nil {
		return rt.NewStartGuard()
	}
	return nil
}
func (s scorecardSessionWrapper) NewPlayQueues() frontend.PlayQueues {
	if rt := s.runtime(); rt != nil {
		return rt.NewPlayQueues()
	}
	return nil
}
func (s scorecardSessionWrapper) NewVersionFlows(ctx context.Context, db *sql.DB) frontend.VersionFlows {
	if rt := s.runtime(); rt != nil {
		return rt.NewVersionFlows(ctx, db)
	}
	return nil
}
func (s scorecardSessionWrapper) NewDownloadQueueStore() frontend.DownloadQueueStore {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadQueueStore()
	}
	return nil
}
func (s scorecardSessionWrapper) NewVariantIDs(db *sql.DB, now func() time.Time) frontend.VariantIDs {
	if rt := s.runtime(); rt != nil {
		return rt.NewVariantIDs(db, now)
	}
	return nil
}
func (s scorecardSessionWrapper) NewDownloadJob(playback frontend.Playback, remuxer frontend.DownloadRemuxer) frontend.DownloadJob {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadJob(playback, remuxer)
	}
	return nil
}
func (s scorecardSessionWrapper) NewDownloadQueuePersistence(queue frontend.DownloadQueueStore, db *sql.DB, artifacts frontend.DownloadRemuxer, log *slog.Logger, expiry func() time.Duration, storageID func() string, users func(context.Context) ([]core.User, error)) frontend.DownloadQueuePersistence {
	if rt := s.runtime(); rt != nil {
		return rt.NewDownloadQueuePersistence(queue, db, artifacts, log, expiry, storageID, users)
	}
	return nil
}
func (s scorecardSessionWrapper) AwaitKindSource(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (context.Context, error) {
	if rt := s.runtime(); rt != nil {
		return rt.AwaitKindSource(ctx, viewer, key)
	}
	return ctx, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) PrepareSource(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool, wait time.Duration) (*core.PlaySession, error) {
	if rt := s.runtime(); rt != nil {
		return rt.PrepareSource(ctx, viewer, key, caps, release, exact, wait)
	}
	return nil, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) PartSource(viewer int64, client string, key core.RatingKey, release string) frontend.PartSource {
	if rt := s.runtime(); rt != nil {
		return rt.PartSource(viewer, client, key, release)
	}
	return frontend.PartSource{}
}
func (s scorecardSessionWrapper) ServePartSource(w http.ResponseWriter, r *http.Request, sourceID string) {
	if rt := s.runtime(); rt != nil {
		rt.ServePartSource(w, r, sourceID)
		return
	}
	http.NotFound(w, r)
}
func (s scorecardSessionWrapper) ObserveStart(ctx context.Context, source frontend.HLSSession, id string) (frontend.StartObservation, bool) {
	if rt := s.runtime(); rt != nil {
		return rt.ObserveStart(ctx, source, id)
	}
	return nil, false
}
func (s scorecardSessionWrapper) ActivityStore() frontend.PlaybackActivityStore {
	if rt := s.runtime(); rt != nil {
		return rt.ActivityStore()
	}
	return nil
}
func (s scorecardSessionWrapper) BindStream(ctx context.Context, a frontend.SessionAccess, binding frontend.StreamBinding) (int64, error) {
	if rt := s.runtime(); rt != nil {
		return rt.BindStream(ctx, a, binding)
	}
	return 0, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) ResolveStream(ctx context.Context, a frontend.SessionAccess, wireID int64) (frontend.StreamBinding, error) {
	if rt := s.runtime(); rt != nil {
		return rt.ResolveStream(ctx, a, wireID)
	}
	return frontend.StreamBinding{}, core.ErrNotFound
}
func (s scorecardSessionWrapper) OpenSidecar(ctx context.Context, a frontend.SessionAccess, receipt auth.Acceptance, wireID int64) (io.ReadCloser, core.StreamInfo, error) {
	if rt := s.runtime(); rt != nil {
		return rt.OpenSidecar(ctx, a, receipt, wireID)
	}
	return nil, core.StreamInfo{}, core.ErrNotAvailable
}
func (s scorecardSessionWrapper) StartSegmentedHLS(ctx context.Context, u *core.User, playID, id string, req core.HLSRequest) (core.HLSSession, error) {
	enc, ok := s.embeddedScorecardSessions.(frontend.SegmentedEncoder)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return enc.StartSegmentedHLS(ctx, u, playID, id, req)
}
func (s scorecardSessionWrapper) SegmentedHLSSession(id string) (core.HLSSession, bool) {
	enc, ok := s.embeddedScorecardSessions.(frontend.SegmentedEncoder)
	if !ok {
		return nil, false
	}
	return enc.SegmentedHLSSession(id)
}
func (s scorecardSessionWrapper) StopSegmentedHLS(id string) bool {
	enc, ok := s.embeddedScorecardSessions.(frontend.SegmentedEncoder)
	if !ok {
		return false
	}
	return enc.StopSegmentedHLS(id)
}
func (s scorecardSessionWrapper) EndContinuousStream(ctx context.Context, id string) {
	if ender, ok := s.embeddedScorecardSessions.(frontend.ContinuousStreamEnder); ok {
		ender.EndContinuousStream(ctx, id)
	}
}
func (s scorecardSessionWrapper) ForwardEncodedMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	fwd, ok := s.embeddedScorecardSessions.(frontend.EncodedMediaForwarder)
	if !ok {
		return false
	}
	return fwd.ForwardEncodedMedia(w, r, id)
}
func (s scorecardSessionWrapper) ForwardGrantMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	fwd, ok := s.embeddedScorecardSessions.(frontend.GrantMediaForwarder)
	if !ok {
		return false
	}
	return fwd.ForwardGrantMedia(w, r, id)
}
func (s scorecardSessionWrapper) PlexHLSDistributed(id string) bool {
	dist, ok := s.embeddedScorecardSessions.(frontend.EncoderBindingStore)
	if !ok {
		return false
	}
	return dist.PlexHLSDistributed(id)
}
func (s scorecardSessionWrapper) SavePlexBinding(ctx context.Context, id string, raw []byte) error {
	store, ok := s.embeddedScorecardSessions.(frontend.EncoderBindingStore)
	if !ok {
		return core.ErrNotAvailable
	}
	return store.SavePlexBinding(ctx, id, raw)
}
func (s scorecardSessionWrapper) LoadPlexBinding(ctx context.Context, id string) ([]byte, error) {
	store, ok := s.embeddedScorecardSessions.(frontend.EncoderBindingStore)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return store.LoadPlexBinding(ctx, id)
}
func (s scorecardSessionWrapper) DeleteBinding(ctx context.Context, id string) error {
	store, ok := s.embeddedScorecardSessions.(frontend.EncoderBindingDeleter)
	if !ok {
		return core.ErrNotAvailable
	}
	return store.DeleteBinding(ctx, id)
}

func (s scorecardSessionWrapper) TrailerPreview(ctx context.Context, r frontend.TrailerPreviewRequest) (frontend.TrailerPreviewResult, error) {
	if p, ok := s.embeddedScorecardSessions.(frontend.TrailerPreviews); ok {
		return p.TrailerPreview(ctx, r)
	}
	return frontend.TrailerPreviewResult{State: "unavailable", Reason: "unsupported"}, nil
}

func (s scorecardSessionWrapper) TrailerPreviewAvailable() bool {
	if p, ok := s.embeddedScorecardSessions.(frontend.TrailerPreviewAvailability); ok {
		return p.TrailerPreviewAvailable()
	}
	return false
}

func (s scorecardSessionWrapper) StreamDecision(ctx context.Context, a frontend.SessionAccess, id string) (core.Decision, error) {
	if reader, ok := s.embeddedScorecardSessions.(frontend.StreamDecisionReader); ok {
		return reader.StreamDecision(ctx, a, id)
	}
	return core.Decision{}, core.ErrNotAvailable
}

func (s scorecardSessionWrapper) PlayingRelease(ctx context.Context, a frontend.SessionAccess, id string) (frontend.PlayingReleaseState, error) {
	if reader, ok := s.embeddedScorecardSessions.(frontend.PlayingReleaseReader); ok {
		return reader.PlayingRelease(ctx, a, id)
	}
	return frontend.PlayingReleaseState{}, core.ErrNotAvailable
}

func (s scorecardSessionWrapper) AudioFallbackAvailable() bool {
	audio, ok := s.embeddedScorecardSessions.(frontend.AudioFallback)
	return ok && audio.AudioFallbackAvailable()
}
func (s scorecardSessionWrapper) StartAudioFallback(ctx context.Context, a frontend.SessionAccess, id string, track int, pos time.Duration) (frontend.AudioFallbackResult, error) {
	audio, ok := s.embeddedScorecardSessions.(frontend.AudioFallback)
	if !ok {
		return frontend.AudioFallbackResult{}, core.ErrNotAvailable
	}
	return audio.StartAudioFallback(ctx, a, id, track, pos)
}
func (s scorecardSessionWrapper) StopAudioFallback(ctx context.Context, a frontend.SessionAccess, id, audioID string) error {
	audio, ok := s.embeddedScorecardSessions.(frontend.AudioFallback)
	if !ok {
		return core.ErrNotAvailable
	}
	return audio.StopAudioFallback(ctx, a, id, audioID)
}

func (s scorecardSessionWrapper) ProactiveFallbackAvailable() bool {
	quality, ok := s.embeddedScorecardSessions.(frontend.QualitySessions)
	return ok && quality.ProactiveFallbackAvailable()
}
func (s scorecardSessionWrapper) ProactiveFallbackAvailableFor(v *core.Viewer) bool {
	if quality, ok := s.embeddedScorecardSessions.(interface{ ProactiveFallbackAvailableFor(*core.Viewer) bool }); ok {
		return quality.ProactiveFallbackAvailableFor(v)
	}
	return s.ProactiveFallbackAvailable()
}
func (s scorecardSessionWrapper) QualityRungs(ctx context.Context, a frontend.SessionAccess, id string) ([]core.HLSRung, error) {
	quality, ok := s.embeddedScorecardSessions.(frontend.QualitySessions)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return quality.QualityRungs(ctx, a, id)
}
func (s scorecardSessionWrapper) PrepareQuality(ctx context.Context, a frontend.SessionAccess, id, rung string, position time.Duration) (string, time.Duration, error) {
	quality, ok := s.embeddedScorecardSessions.(frontend.QualitySessions)
	if !ok {
		return "", 0, core.ErrNotAvailable
	}
	return quality.PrepareQuality(ctx, a, id, rung, position)
}

func (s scorecardSessionWrapper) AdaptiveHLSUnavailable(ctx context.Context, a frontend.SessionAccess, id string) (string, error) {
	q, ok := s.embeddedScorecardSessions.(interface {
		AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error)
	})
	if !ok {
		return "", core.ErrNotAvailable
	}
	return q.AdaptiveHLSUnavailable(ctx, a, id)
}

func (s scorecardSessionWrapper) ExtraPlaybackAvailable() bool {
	p, ok := s.embeddedScorecardSessions.(frontend.ExtraPlaybacks)
	return ok && p.ExtraPlaybackAvailable()
}
func (s scorecardSessionWrapper) ExtraPlayback(ctx context.Context, r frontend.TrailerPreviewRequest) (frontend.TrailerPreviewResult, error) {
	if p, ok := s.embeddedScorecardSessions.(frontend.ExtraPlaybacks); ok {
		return p.ExtraPlayback(ctx, r)
	}
	return frontend.TrailerPreviewResult{State: "unavailable", Reason: "unsupported"}, nil
}

func (s scorecardSessionWrapper) LiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	if reader, ok := s.embeddedScorecardSessions.(frontend.LiveWindowReader); ok {
		return reader.LiveWindow(ctx, id)
	}
	return frontend.LiveWindow{}, core.ErrNotAvailable
}

func (s scorecardSessionWrapper) SourceTrickplay(ctx context.Context, ps *core.PlaySession, request bool, frame *time.Duration) bool {
	provider, ok := s.embeddedScorecardSessions.(frontend.SourceTrickplay)
	return ok && provider.SourceTrickplay(ctx, ps, request, frame)
}

func (s scorecardSessionWrapper) SourceStoredTrickplay(ps *core.PlaySession) (*os.File, error) {
	if provider, ok := s.embeddedScorecardSessions.(frontend.SourceStoredTrickplay); ok {
		return provider.SourceStoredTrickplay(ps)
	}
	return nil, nil
}

func (s scorecardSessionWrapper) ItemTrickplayBIF(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) ([]byte, error) {
	if provider, ok := s.embeddedScorecardSessions.(frontend.ItemTrickplayBIF); ok {
		return provider.ItemTrickplayBIF(ctx, a, item)
	}
	return nil, core.ErrNotFound
}

func (s scorecardSessionWrapper) ItemTrickplayFrame(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, at time.Duration) ([]byte, error) {
	if provider, ok := s.embeddedScorecardSessions.(frontend.ItemTrickplayBIF); ok {
		return provider.ItemTrickplayFrame(ctx, a, item, at)
	}
	return nil, core.ErrNotFound
}

func (s scorecardSessionWrapper) CheckVersionDelivery(req frontend.PlanRequest, variant core.ReleaseVariant) (bool, *core.VersionIneligibleError) {
	if checker, ok := s.embeddedScorecardSessions.(frontend.VersionDeliveryChecker); ok {
		return checker.CheckVersionDelivery(req, variant)
	}
	return false, nil
}

func (s scorecardSessionWrapper) VelaMasterRungs(id string, hs frontend.HLSSession, query url.Values) []frontend.HLSRung {
	if ladder, ok := s.embeddedScorecardSessions.(frontend.VelaMasterLadder); ok {
		return ladder.VelaMasterRungs(id, hs, query)
	}
	return nil
}

func (s scorecardSessionWrapper) KeepPrerollAlive(a frontend.SessionAccess, item frontend.RatingKey, id string, opened bool) {
	if control, ok := s.embeddedScorecardSessions.(frontend.PrerollSessionControl); ok {
		control.KeepPrerollAlive(a, item, id, opened)
	}
}

func (s scorecardSessionWrapper) PrerollSessionReady(a frontend.SessionAccess, item frontend.RatingKey, id string) bool {
	control, ok := s.embeddedScorecardSessions.(frontend.PrerollSessionControl)
	return ok && control.PrerollSessionReady(a, item, id)
}
