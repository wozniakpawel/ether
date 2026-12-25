package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

// ---- Setup status ----

// SetupStep is one wizard step's completion state.
type SetupStep struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Complete bool   `json:"complete"`
	Required bool   `json:"required"`
	Detail   string `json:"detail,omitempty"`
}

// OwnMedia is what a server plays without a debrid account, a Usenet provider
// or an indexer. A server that has it is complete without those.
type OwnMedia struct {
	Folders bool `json:"folders"`
	LiveTV  bool `json:"liveTV"`
}

// SetupStatus derives wizard progress from the stored config.
func SetupStatus(cfg config.Config) (steps []SetupStep, complete bool) {
	cfg = RuntimeSourceConfig(cfg)
	plexDone := cfg.Plex.Claimed && cfg.Plex.Token != ""
	plexDetail := "not signed in"
	if plexDone {
		plexDetail = "claimed"
		if cfg.Plex.OwnerUsername != "" {
			plexDetail = "claimed by " + cfg.Plex.OwnerUsername
		}
	} else if cfg.Plex.Token != "" {
		plexDetail = "signed in, not claimed"
	}
	// Sources: a debrid account or a Usenet provider; either is enough.
	enabledProviders, enabledDebrid := 0, 0
	for _, p := range cfg.Usenet.Providers {
		if p.Enabled {
			enabledProviders++
		}
	}
	invalidDebrid := cfg.Debrid.InvalidProviderIndexes()
	for i, p := range cfg.Debrid.Providers {
		if p.Enabled && !invalidDebrid[i] && cfg.OperatorPolicy().AllowsDebridKind(p.Kind) {
			enabledDebrid++
		}
	}
	enabledIndexers, keylessSources := 0, 0
	for _, ix := range cfg.EffectiveIndexers() {
		if !ix.Enabled {
			continue
		}
		enabledIndexers++
		// A Stremio add-on is a source on its own: it needs no debrid or Usenet account.
		if ix.IsStremio() && strings.TrimSpace(ix.URL) != "" {
			keylessSources++
		}
	}
	cacheRequired := cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache)
	cacheDone := !cacheRequired || (strings.TrimSpace(cfg.Cache.Dir) != "" && cfg.Cache.BudgetBytes >= 0)
	sourcesDone := enabledProviders+enabledDebrid+keylessSources > 0
	steps = []SetupStep{
		{ID: accountSetupID, Title: "Sign in to plex.tv and claim", Complete: plexDone, Required: true, Detail: plexDetail},
		{ID: "sources", Title: "Debrid accounts or Usenet providers", Complete: sourcesDone, Required: true,
			Detail: fmt.Sprintf("%d debrid, %d Usenet, %d addon", enabledDebrid, enabledProviders, keylessSources)},
		{ID: "indexers", Title: "Indexers", Complete: enabledIndexers > 0, Required: true,
			Detail: fmt.Sprintf("%d enabled", enabledIndexers)},
		{ID: "cache", Title: "Cache folder and disk budget", Complete: cacheDone, Required: cacheRequired, Detail: cfg.Cache.Dir},
		{ID: "catalog", Title: "Metadata sources", Complete: tmdb.ResolveKey(cfg.Catalog) != "" || tvdb.Enabled(cfg.Catalog)},
		{ID: "optional", Title: "Optional integrations", Complete: true, Required: false,
			Detail: "Trakt, OpenSubtitles, LLM, cam policy"},
	}
	complete = cfg.SetupComplete
	return steps, complete
}

// setupStatus uses the existing Plex requirement for legacy installs; once
// front ends are selected, a Plex-free household instead needs a local owner.
// A local owner also satisfies the step when Plex stays on but is connected later.
func (h *Handler) setupStatus(r *http.Request) ([]SetupStep, bool) {
	cfg := h.deps.Config.Read()
	steps, complete := SetupStatus(cfg)
	// Account setup is wired to the main listener frontend.
	accountOff := cfg.Frontends != nil && !cfg.Frontends[accountSetupID].Enabled
	var own OwnMedia
	if h.deps.OwnMedia != nil {
		own = h.deps.OwnMedia(r.Context())
	}
	for i := range steps {
		if (steps[i].ID == "sources" || steps[i].ID == "indexers") && (own.Folders || own.LiveTV) {
			steps[i].Complete = true
		}
		if steps[i].ID != accountSetupID {
			continue
		}
		if cfg.Plex.SetupOwnerRetained {
			steps[i].Complete = true
			steps[i].Detail = "signed in"
			continue
		}
		if !accountOff && steps[i].Complete {
			continue
		}
		local := h.deps.LocalOwnerConfigured != nil && h.deps.LocalOwnerConfigured(r.Context())
		if accountOff {
			steps[i].Title = "Create local owner"
			steps[i].Complete = local
			if local {
				steps[i].Detail = "created"
			} else {
				steps[i].Detail = "not created"
			}
		} else if local {
			steps[i].Complete = true
			steps[i].Detail = "connect Plex later"
		}
	}
	return steps, complete
}

func plainSetupGap(id string) string {
	switch id {
	case "sources":
		return "Add a debrid account, a Usenet provider, or a torrent addon, or skip the Sources step."
	case "indexers":
		return "Add an indexer or skip the Indexers step."
	case "cache":
		return "Choose a cache folder before finishing."
	default:
		return "Finish the remaining setup step."
	}
}

func (h *Handler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	steps, complete := h.setupStatus(r)
	requiredDone := true
	for _, s := range steps {
		if s.Required && !s.Complete {
			requiredDone = false
		}
	}
	cacheRestartRequired := h.deps.CacheRestartRequired != nil && h.deps.CacheRestartRequired()
	body := map[string]any{
		"setupComplete": complete, "requiredComplete": requiredDone, "steps": steps,
		"cacheRestartRequired": cacheRestartRequired,
		"identityPreserved":    h.deps.Config.Get().Plex.SetupOwnerRetained,
	}
	if cacheVolumeMounted() {
		body["cacheVolume"] = "/cache"
	}
	writeJSON(w, http.StatusOK, body)
}

func (h *Handler) handleSetupComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Force        bool     `json:"force"` // Older consoles defer both optional connections.
		SkippedSteps []string `json:"skippedSteps"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid setup completion request")
			return
		}
	}
	for _, id := range body.SkippedSteps {
		if id != "sources" && id != "indexers" {
			writeError(w, http.StatusBadRequest, "invalid_request", "Only Sources and Indexers can be skipped")
			return
		}
	}
	steps, _ := h.setupStatus(r)
	// Finishing closes unauthenticated setup access, so the owner must already be able to sign in.
	for _, s := range steps {
		if !s.Required || s.Complete {
			continue
		}
		if s.ID == accountSetupID {
			writeError(w, http.StatusConflict, "plex_required",
				"create a local owner or claim Plex before completing setup")
			return
		}
		if (s.ID == "sources" || s.ID == "indexers") && (body.Force || slices.Contains(body.SkippedSteps, s.ID)) {
			continue
		}
		writeError(w, http.StatusConflict, "setup_incomplete", plainSetupGap(s.ID))
		return
	}
	cfg := h.deps.Config.Read()
	if !cfg.SetupComplete && !cfg.Plex.SetupOwnerRetained && h.deps.SeedInitialHome != nil {
		if err := h.deps.SeedInitialHome(r.Context()); err != nil {
			h.log.Warn("admin: seed initial Home", "err", err)
			writeError(w, http.StatusInternalServerError, "save_failed", "could not save the initial Home layout")
			return
		}
	}
	if err := h.deps.Config.Update(func(c *config.Config) error { c.SetupComplete = true; c.Plex.SetupOwnerRetained = false; return nil }); err != nil {
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
		return
	}
	if code := h.deps.SetupCode; code != nil {
		removeSetupCode(code.file, h.log)
	}
	h.log.Info("admin: setup marked complete", "forced", body.Force)
	h.handleSetupStatus(w, r)
}

// handleSetupReopen lets the owner run the wizard again. Once setup is
// complete this route is reachable only with an owner credential, and the
// wizard works with that credential, so setup stays marked complete:
// clearing it would reopen the tokenless local-network access meant for a
// fresh install, letting any device on the LAN (or any client of a
// reverse proxy on this host) reconfigure the server, replace its plex.tv
// sign-in and claim it to another account.
func (h *Handler) handleSetupReopen(w http.ResponseWriter, r *http.Request) {
	h.handleSetupStatus(w, r)
}

// ---- Plex sign-in ----

func (h *Handler) handlePINStart(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	id, code, authURL, err := h.deps.PlexAuth.StartPIN(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "plex_pin_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "code": code, "authUrl": authURL})
}

func (h *Handler) handlePINPoll(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	done, err := h.deps.PlexAuth.PollPIN(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadGateway, "plex_pin_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"done": done})
}

func (h *Handler) handleClaim(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	var err error
	if r.ContentLength != 0 {
		var in struct {
			Code *string `json:"code"`
		}
		if err := decodeJSON(r, &in); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", "invalid claim request")
			return
		}
		if in.Code != nil {
			err = h.claimPlexWithCode(ctx, *in.Code)
		} else {
			err = h.deps.PlexAuth.Claim(ctx)
		}
	} else {
		err = h.deps.PlexAuth.Claim(ctx)
	}
	if err != nil {
		msg := err.Error()
		if errors.Is(err, plextv.ErrClaimExchangeFailed) {
			msg = "Plex couldn't link this server. Try again in a minute."
		}
		writeError(w, http.StatusBadGateway, "plex_claim_failed", msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) claimPlexWithCode(ctx context.Context, code string) error {
	if config.EnvPlexClaimSet() {
		return errors.New("Plex claim code is set by the environment")
	}
	claim, ok := h.deps.PlexAuth.(interface {
		ClaimWithCode(context.Context, string) error
	})
	if !ok {
		return errors.New("Plex claim is unavailable")
	}
	return claim.ClaimWithCode(ctx, code)
}

func (h *Handler) handleCheckPlexRemote(w http.ResponseWriter, r *http.Request) {
	if h.deps.CheckPlexRemote == nil {
		writeError(w, http.StatusServiceUnavailable, "plex_unavailable", "Remote access checks are unavailable.")
		return
	}
	result, err := h.deps.CheckPlexRemote(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "plex_remote_check_failed", "Remote access checks are unavailable.")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) handleSyncPlexFriends(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Get()
	if !cfg.Plex.Claimed || cfg.Plex.Token == "" {
		writeError(w, http.StatusConflict, "plex_not_claimed", "Sign in and claim this server first.")
		return
	}
	syncer, ok := h.deps.PlexAuth.(PlexFriendSyncer)
	if !ok || syncer == nil {
		writeError(w, http.StatusServiceUnavailable, "plex_unavailable", "Plex friend sync is unavailable.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	if err := syncer.SyncFriends(ctx); err != nil {
		writeError(w, http.StatusBadGateway, "plex_friends_sync_failed", err.Error())
		return
	}
	if h.deps.RefreshViewers != nil {
		_ = h.deps.RefreshViewers(ctx)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"detail": h.safeStatus(r, func(context.Context) any { return h.deps.PlexAuth.Status() }),
	})
}

func (h *Handler) handlePlexStatus(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Get()
	status := h.deps.RemoteStatus
	if status == nil {
		status = func(context.Context) any { return h.deps.PlexAuth.Status() }
	}
	out := map[string]any{
		"claimed":       cfg.Plex.Claimed,
		"signedIn":      cfg.Plex.Token != "",
		"ownerUsername": cfg.Plex.OwnerUsername,
		"ownerPlexId":   cfg.Plex.OwnerPlexID,
		"detail":        h.safeStatus(r, status),
	}
	if h.deps.PlexWebhookStatus != nil {
		out["webhooks"] = h.deps.PlexWebhookStatus()
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- Testers ----

type testResult struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

func (h *Handler) runTest(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context) error) {
	h.runTestWithin(w, r, h.deps.TestTimeout, fn)
}

func (h *Handler) runTestWithin(w http.ResponseWriter, r *http.Request, timeout time.Duration, fn func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	start := time.Now()
	err := func() (err error) {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("tester panicked: %v", rec)
			}
		}()
		return fn(ctx)
	}()
	res := testResult{OK: err == nil, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		res.Error = err.Error()
	}
	// A failed test is a successful API call: 200 with ok:false so the
	// wizard can show the provider's error inline.
	writeJSON(w, http.StatusOK, res)
}

// Testers take unsaved settings. A secret the UI sent back as the
// placeholder is replaced by the stored one only while it is bound to the
// same entry and destination (UnredactConfig); otherwise the request is
// refused, so a test can never send a stored secret somewhere new. Single
// settings objects are decoded onto the redacted stored value, so leaving
// a secret out behaves like sending the placeholder.

// decodeTestBody decodes optional tester settings onto dst: an empty body
// keeps dst, a malformed one is an error (so a half-parsed request never
// runs a test with stored secrets).
func decodeTestBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dst); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "bad_json", "invalid JSON body")
		return false
	}
	return true
}

func writeSecretRequired(w http.ResponseWriter, errs []FieldError) {
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"error": map[string]any{
			"code": "secret_required", "message": "enter the secret again to test changed connection settings", "fields": errs,
		},
	})
}

func (h *Handler) handleTestUsenet(w http.ResponseWriter, r *http.Request) {
	var p config.UsenetProvider
	if err := decodeJSONLenient(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var perrs placeholderErrors
	p = perrs.unredactProvider("password", p, h.deps.Config.Get().Usenet.Providers)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	if errs := ValidateConfig(withProvider(p)); len(errs) > 0 {
		writeValidationError(w, errs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestUsenet(ctx, p) })
}

func withProvider(p config.UsenetProvider) config.Config {
	c := config.Defaults(os.TempDir())
	c.Usenet.Providers = []config.UsenetProvider{p}
	return c
}

type indexerTestResult struct {
	OK          bool                  `json:"ok"`
	Error       string                `json:"error,omitempty"`
	DurationMs  int64                 `json:"durationMs"`
	Profile     string                `json:"profile,omitempty"`
	RuleID      string                `json:"ruleId,omitempty"`
	RequestType string                `json:"requestType,omitempty"`
	Route       string                `json:"route,omitempty"`
	Note        *core.IndexerTestNote `json:"note,omitempty"`
}

func (h *Handler) handleTestIndexer(w http.ResponseWriter, r *http.Request) {
	var ix config.Indexer
	if err := decodeJSONLenient(r, &ix); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	prev := h.deps.Config.Read()
	var perrs placeholderErrors
	ix = perrs.unredactIndexer("indexer", ix, prev.IndexerSites.FlareSolverrURL, prev)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	if h.deps.TestIndexerDetailed == nil {
		h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestIndexer(ctx, ix) })
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	start := time.Now()
	var rep IndexerTestReport
	err := func() (err error) {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("tester panicked: %v", rec)
			}
		}()
		rep, err = h.deps.TestIndexerDetailed(ctx, ix)
		return err
	}()
	res := indexerTestResult{
		OK:          err == nil,
		DurationMs:  time.Since(start).Milliseconds(),
		Profile:     rep.Profile,
		RuleID:      rep.RuleID,
		RequestType: rep.RequestType,
		Route:       rep.Route,
	}
	if err != nil {
		res.Error = err.Error()
	} else {
		res.Note = rep.Note
	}
	writeJSON(w, http.StatusOK, res)
}

// IndexerPreviewRequest is the payload accepted by POST /api/indexer/preview.
type IndexerPreviewRequest struct {
	Rule     *config.IdentityRule  `json:"rule,omitempty"`
	Rules    []config.IdentityRule `json:"rules,omitempty"`
	HasRules bool                  `json:"-"`
	Indexer  *config.Indexer       `json:"indexer,omitempty"`
}

func (h *Handler) handleIndexerPreview(w http.ResponseWriter, r *http.Request) {
	if h.deps.IndexerPreview == nil {
		writeError(w, http.StatusNotImplemented, "unavailable", "request preview is unavailable")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(raw) > maxBodyBytes {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var req IndexerPreviewRequest
	_, hasRule := probe["rule"]
	_, hasRules := probe["rules"]
	_, hasIndexer := probe["indexer"]
	if hasRule || hasRules || hasIndexer {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		req.HasRules = hasRules
	} else {
		var ix config.Indexer
		if err := json.Unmarshal(raw, &ix); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		req.Indexer = &ix
	}
	// The preview masks API keys and sensitive overrides itself; redacted
	// placeholders in the draft are passed through untouched.
	out, err := h.deps.IndexerPreview(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "preview_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleTestIndexerIdentity(w http.ResponseWriter, r *http.Request) {
	if h.deps.TestIndexerIdentity == nil && h.deps.TestIndexerIdentityDetailed == nil {
		writeError(w, http.StatusNotImplemented, "not_available", "identity test is not available")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(raw) > maxBodyBytes {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var body struct {
		IndexerID string                `json:"indexerId"`
		Rules     []config.IdentityRule `json:"rules,omitempty"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	prev := h.deps.Config.Get()
	var target config.Indexer
	found := false
	for _, ix := range prev.Indexers {
		if ix.ID == strings.TrimSpace(body.IndexerID) {
			target, found = ix, true
			break
		}
	}
	if !found {
		writeError(w, http.StatusBadRequest, "unknown_indexer", "choose a configured indexer to test")
		return
	}
	if target.IsBuiltin() || target.IsStremio() {
		writeError(w, http.StatusBadRequest, "unsupported_indexer", "caps testing is available for Newznab and Torznab indexers")
		return
	}
	policy := prev.ClientIdentity
	if _, hasRules := probe["rules"]; hasRules {
		var perrs placeholderErrors
		policy = config.ClientIdentity{Rules: perrs.unredactIdentityRules(body.Rules, prev.ClientIdentity.Rules)}
		if len(perrs) > 0 {
			writeSecretRequired(w, perrs)
			return
		}
		if verrs := policy.Validate(); len(verrs) > 0 {
			out := make([]FieldError, 0, len(verrs))
			for _, e := range verrs {
				out = append(out, FieldError{Field: "clientIdentity." + e.Field, Message: e.Message})
			}
			writeValidationError(w, out)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	start := time.Now()
	var rep IndexerTestReport
	var testErr error
	if h.deps.TestIndexerIdentityDetailed != nil {
		rep, testErr = h.deps.TestIndexerIdentityDetailed(ctx, target, policy)
	} else {
		id, err := h.deps.TestIndexerIdentity(ctx, target, policy)
		testErr = err
		route := "direct"
		if newznab.IsProwlarrIndexer(target) {
			route = "prowlarr"
		}
		rep = IndexerTestReport{
			Profile:     id.Profile,
			RuleID:      id.RuleID,
			UserAgent:   id.UserAgent,
			RequestType: "caps",
			Route:       route,
		}
	}
	ua := rep.UserAgent
	if target.APIKey != "" {
		ua = strings.ReplaceAll(ua, target.APIKey, "••••")
	}
	res := map[string]any{
		"ok":          testErr == nil,
		"durationMs":  time.Since(start).Milliseconds(),
		"profile":     rep.Profile,
		"ruleId":      rep.RuleID,
		"userAgent":   ua,
		"requestType": rep.RequestType,
		"route":       rep.Route,
	}
	if testErr != nil {
		res["error"] = testErr.Error()
	} else if rep.Note != nil {
		res["note"] = rep.Note
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleTestDebrid(w http.ResponseWriter, r *http.Request) {
	var p config.DebridProvider
	if err := decodeJSONLenient(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	if !h.deps.Config.OperatorPolicy().AllowsDebridKind(p.Kind) {
		operatorpolicy.DenyHTTP(w, (&config.DebridKindPolicyError{Kind: p.Kind}).Error())
		return
	}
	var perrs placeholderErrors
	p = perrs.unredactDebrid("apiKey", p, h.deps.Config.Get().Debrid.Providers)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	if errs := ValidateConfig(withDebridProvider(p)); len(errs) > 0 {
		writeValidationError(w, errs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestDebrid(ctx, p.WithEffectiveBaseURL()) })
}

func withDebridProvider(p config.DebridProvider) config.Config {
	c := config.Defaults(os.TempDir())
	c.Debrid.Providers = []config.DebridProvider{p}
	return c
}

func (h *Handler) handleTestIntroDB(w http.ResponseWriter, r *http.Request) {
	if h.deps.TestIntroDB == nil {
		writeError(w, http.StatusNotImplemented, "not_available", "TheIntroDB test is not available")
		return
	}
	var body struct {
		APIKey string `json:"apiKey"`
	}
	if !decodeTestBody(w, r, &body) {
		return
	}
	key := body.APIKey
	if isRedacted(key) || key == "" {
		key = h.deps.Config.Get().Markers.APIKey
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestIntroDB(ctx, key) })
}

func (h *Handler) handleTestSkipDB(w http.ResponseWriter, r *http.Request) {
	if h.deps.TestSkipDB == nil {
		writeError(w, http.StatusNotImplemented, "not_available", "SkipDB test is not available")
		return
	}
	var body struct {
		APIKey string `json:"apiKey"`
	}
	if !decodeTestBody(w, r, &body) {
		return
	}
	key := body.APIKey
	if isRedacted(key) || key == "" {
		key = h.deps.Config.Get().Markers.SkipDBAPIKey
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestSkipDB(ctx, key) })
}

func (h *Handler) handleTestTVDB(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if !decodeTestBody(w, r, &body) {
		return
	}
	key := body.Key
	var operator bool
	// An empty or placeholder key tests the effective key, which may come
	// from ETHER_TVDB_API_KEY.
	if isRedacted(key) || strings.TrimSpace(key) == "" {
		key, operator = tvdb.CandidateCredential(h.deps.Config.Get().Catalog)
	}
	h.runTest(w, r, func(ctx context.Context) error {
		if operator {
			ctx = egress.WithOperatorCredential(ctx)
		}
		return tvdb.Test(ctx, key)
	})
}

func (h *Handler) handleTestFanart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if !decodeTestBody(w, r, &body) {
		return
	}
	key := body.Key
	var operator bool
	if isRedacted(key) || strings.TrimSpace(key) == "" {
		key, operator = fanart.CandidateCredential(h.deps.Config.Get().Catalog)
	}
	h.runTest(w, r, func(ctx context.Context) error {
		if operator {
			ctx = egress.WithOperatorCredential(ctx)
		}
		return fanart.Test(ctx, key, operator)
	})
}

func (h *Handler) handleTestTMDB(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if !decodeTestBody(w, r, &body) {
		return
	}
	key := body.Key
	var operator bool
	// An empty or placeholder key tests the effective TMDB key.
	if isRedacted(key) || strings.TrimSpace(key) == "" {
		key, operator = tmdb.ResolveCredential(h.deps.Config.Get().Catalog)
	}
	h.runTest(w, r, func(ctx context.Context) error {
		if operator {
			ctx = egress.WithOperatorCredential(ctx)
		}
		return h.deps.TestTMDB(ctx, key)
	})
}

func (h *Handler) handleTestOpenSubtitles(w http.ResponseWriter, r *http.Request) {
	prev := h.deps.Config.Get().OpenSubtitles
	cfg := redactOpenSubtitles(prev)
	if !decodeTestBody(w, r, &cfg) {
		return
	}
	var perrs placeholderErrors
	cfg = perrs.unredactOpenSubtitles(cfg, prev)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestOpenSubtitles(ctx, cfg) })
}

func (h *Handler) handleTestSubDL(w http.ResponseWriter, r *http.Request) {
	prev := h.deps.Config.Get().SubDL
	cfg := prev
	cfg.APIKey = redact(prev.APIKey)
	if !decodeTestBody(w, r, &cfg) {
		return
	}
	var perrs placeholderErrors
	cfg.APIKey = perrs.restore("subdl.apiKey", cfg.APIKey, prev.APIKey, true)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestSubDL(ctx, cfg) })
}

func (h *Handler) handleTestSubSource(w http.ResponseWriter, r *http.Request) {
	prev := h.deps.Config.Get().SubSource
	cfg := prev
	cfg.APIKey = redact(prev.APIKey)
	if !decodeTestBody(w, r, &cfg) {
		return
	}
	var perrs placeholderErrors
	cfg.APIKey = perrs.restore("subsource.apiKey", cfg.APIKey, prev.APIKey, true)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestSubSource(ctx, cfg) })
}

func (h *Handler) handleTestNapisy24(w http.ResponseWriter, r *http.Request) {
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestNapisy24(ctx) })
}

func (h *Handler) handleTestNapiProjekt(w http.ResponseWriter, r *http.Request) {
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestNapiProjekt(ctx) })
}

// llmSettings decodes posted (unsaved) language-model settings onto the
// stored ones and restores a bound API key.
func (h *Handler) llmSettings(w http.ResponseWriter, r *http.Request) (config.LLM, bool) {
	prev := h.deps.Config.Get().LLM
	if prev.LockedOff() {
		lock := &config.OperatorLockError{Path: "llm.enabled"}
		writeValidationError(w, []FieldError{{Field: lock.Path, Message: lock.Error()}})
		return config.LLM{}, false
	}
	cfg := redactLLM(prev)
	cfg.OwnerConfigured = false
	cfg.DefaultApplied = false
	cfg.BuiltIn = false
	if !decodeTestBody(w, r, &cfg) {
		return cfg, false
	}
	hasChatFields := strings.TrimSpace(cfg.Provider) != "" ||
		strings.TrimSpace(cfg.BaseURL) != "" ||
		strings.TrimSpace(cfg.APIKey) != "" ||
		strings.TrimSpace(cfg.Model) != ""
	if prev.UsingBuiltIn() && !hasChatFields {
		return prev.Effective(), true
	}
	var perrs placeholderErrors
	cfg = perrs.unredactLLM(cfg, prev)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return cfg, false
	}
	cfg.OwnerConfigured = true
	cfg.BuiltIn = false
	return cfg, true
}

func (h *Handler) handleTestLLM(w http.ResponseWriter, r *http.Request) {
	cfg, ok := h.llmSettings(w, r)
	if !ok {
		return
	}
	h.runTestWithin(w, r, llmTestTimeout, func(ctx context.Context) error { return h.deps.TestLLM(ctx, cfg) })
}

// llmTestTimeout bounds the language-model test. Thinking models (Gemini,
// o-series, DeepSeek R1) reason before answering even "reply ok", and the
// OpenAI-compatible endpoint returns nothing until they finish, so the
// 20-second budget other testers use failed them with "context deadline
// exceeded". It matches the model client's own request limit.
const llmTestTimeout = 2 * time.Minute

// LLMModel is one model a language-model provider offers.
type LLMModel struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

func (h *Handler) handleLLMProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": config.LLMProviders})
}

// handleLLMModels lists models for the posted (unsaved) settings. Like the
// testers, a provider failure is a successful call carrying the provider's
// message, so the model picker can show it inline.
func (h *Handler) handleLLMModels(w http.ResponseWriter, r *http.Request) {
	if h.deps.LLMModels == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "model listing is not available")
		return
	}
	cfg, ok := h.llmSettings(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.TestTimeout)
	defer cancel()
	models, err := h.deps.LLMModels(ctx, cfg)
	res := struct {
		Models []LLMModel `json:"models"`
		Error  string     `json:"error,omitempty"`
	}{Models: models}
	if res.Models == nil {
		res.Models = []LLMModel{}
	}
	if err != nil {
		res.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleTestTrakt(w http.ResponseWriter, r *http.Request) {
	prev := h.deps.Config.Get().Trakt
	cfg := redactTrakt(prev)
	if !decodeTestBody(w, r, &cfg) {
		return
	}
	var perrs placeholderErrors
	cfg = perrs.unredactTrakt(cfg, prev)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.TestTrakt(ctx, cfg) })
}

// ---- Dashboard / status / traces ----

func (h *Handler) statusProviders() map[string]StatusFunc {
	out := map[string]StatusFunc{}
	add := func(name string, fn StatusFunc) {
		if fn != nil {
			out[name] = fn
		}
	}
	add("sessions", h.deps.SessionsStatus)
	add("cache", h.deps.CacheStatus)
	add("providers", h.deps.ProvidersStatus)
	add("indexers", h.deps.IndexersStatus)
	add("catalog", h.deps.CatalogStatus)
	add("remote", h.deps.RemoteStatus)
	if h.deps.OwnMedia != nil {
		add("own-media", func(ctx context.Context) any { return h.deps.OwnMedia(ctx) })
	}
	add("hwaccel", h.deps.HWAccelStatus)
	for name, fn := range h.deps.ExtraStatus {
		add(name, fn)
	}
	return out
}

// safeStatus calls a provider with a timeout and panic recovery, in the
// request goroutine (providers are expected to be quick snapshots).
func (h *Handler) safeStatus(r *http.Request, fn StatusFunc) any {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.StatusTimeout)
	defer cancel()
	var out any
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				h.log.Error("admin: status provider panicked", "panic", rec)
				out = map[string]any{"error": fmt.Sprintf("status provider failed: %v", rec)}
			}
		}()
		out = fn(ctx)
	}()
	if ctx.Err() == context.DeadlineExceeded {
		return map[string]any{"error": "status provider timed out"}
	}
	return out
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.dashboardBody(r))
}

func (h *Handler) handleSystemLoad(w http.ResponseWriter, r *http.Request) {
	if h.deps.SystemLoad == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "system load is not available")
		return
	}
	writeJSON(w, http.StatusOK, h.safeStatus(r, h.deps.SystemLoad))
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	fn, ok := h.statusProviders()[name]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_status", "no status provider named "+strconv.Quote(name))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "value": h.safeStatus(r, fn)})
}

func (h *Handler) handleTraces(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.StatusTimeout)
	defer cancel()
	v, err := h.deps.ResolverTraces(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "traces_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"traces": v})
}

// ---- Disk ----

func (h *Handler) handleDisk(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Get()
	access, _ := RequestAccess(r.Context())
	path := r.URL.Query().Get("path")
	if path == "" || !access.Owner {
		path = cfg.Cache.Dir
	}
	// Statfs needs an existing path: walk up to the nearest existing parent.
	probe := path
	for probe != "" {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	usage := datafs.Usage
	if h.deps.DiskUsage != nil {
		usage = h.deps.DiskUsage
	}
	total, free, err := usage(probe)
	if err != nil {
		writeError(w, http.StatusBadRequest, "disk_failed", "could not read free space for "+path+": "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": path, "probedPath": probe,
		"totalBytes": total, "freeBytes": free, "usedBytes": total - free,
		"cacheBudgetBytes": cfg.Cache.BudgetBytes,
	})
}

// ---- Users ----

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	records, err := h.storedViewers(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "users_failed", err.Error())
		return
	}
	users := make([]userWithLifecycle, 0, len(records))
	for _, u := range records {
		users = append(users, toUserWithLifecycle(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "user id must be a number")
		return
	}
	// Merge onto the stored user so PATCH-style partial bodies work and
	// identity fields the client omitted are not blanked.
	existing, err := h.viewerDirectory(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "users_failed", err.Error())
		return
	}
	var u *core.User
	for i := range existing {
		if existing[i].ID == id {
			uu := existing[i]
			u = &uu
			break
		}
	}
	if u == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such user")
		return
	}
	previousTitle := u.Title
	// Languages belong to the viewer's Audio & subtitles rules, which mirror
	// them onto the user record; this endpoint does not write them.
	subtitles, audio := slices.Clone(u.SubtitleLanguages), slices.Clone(u.AudioLanguages)
	if err := decodeJSONLenient(r, u); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	u.ID = id // path wins over body
	u.SubtitleLanguages, u.AudioLanguages = subtitles, audio
	u.MaxContentRating = strings.TrimSpace(u.MaxContentRating)
	var invalid []FieldError
	if u.Title != previousTitle {
		u.Title = strings.TrimSpace(u.Title)
		if !validProfileName(u.Title) {
			invalid = append(invalid, FieldError{Field: "title", Message: "Enter a name between 1 and 80 characters."})
		}
	}
	if u.StreamLimit < 0 {
		invalid = append(invalid, FieldError{Field: "streamLimit", Message: "must be >= 0"})
	}
	if u.MaxContentRating != "" && contentrating.LevelOf(u.MaxContentRating) == contentrating.Unrated {
		invalid = append(invalid, FieldError{Field: "maxContentRating", Message: "unrecognized rating"})
	}
	if len(invalid) > 0 {
		writeValidationError(w, invalid)
		return
	}
	if err := h.deps.Users.UpdateUser(r.Context(), *u); err != nil {
		writeError(w, http.StatusBadGateway, "users_failed", err.Error())
		return
	}
	if h.deps.ProfileDetails != nil && u.Title != previousTitle {
		if err := h.deps.ProfileDetails.SetProfileDetails(r.Context(), id, &u.Title, nil); err != nil {
			writeError(w, http.StatusBadGateway, "users_failed", err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// ---- Logs ----

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request) {
	limit := 500
	if s := r.URL.Query().Get("limit"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			if n > 5000 {
				n = 5000
			}
			limit = n
		}
	}
	filter := logFilterFromQuery(r.URL.Query())
	writeJSON(w, http.StatusOK, h.logs.snapshot(limit, filter))
}

func (h *Handler) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	oldestID := h.logs.Clear()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "oldestId": oldestID})
}

// DiskFree reports available bytes on the filesystem containing path.
func DiskFree(path string) (int64, error) { _, free, err := datafs.Usage(path); return free, err }

// DiskUsage reports the size and free bytes of the volume holding path.
func DiskUsage(path string) (total, free int64, err error) { return datafs.Usage(path) }

func (h *Handler) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "owner_required", "sign in as the owner to manage maintenance")
		return
	}
	if h.deps.MaintenanceStatus == nil || h.deps.RunMaintenance == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "maintenance is unavailable")
		return
	}
	var value any
	var err error
	if r.Method == http.MethodPost {
		var input struct {
			Confirmed bool `json:"confirmed"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid maintenance request")
			return
		}
		value, err = h.deps.RunMaintenance(r.Context(), r.PathValue("task"), input.Confirmed)
	} else {
		value, err = h.deps.MaintenanceStatus(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusConflict, "maintenance_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, value)
}

// handleDatabaseCompact reports (GET) or starts (POST) the owner's one-time
// database compaction. POST returns at once; the compaction runs in the
// background and GET reports it.
func (h *Handler) handleDatabaseCompact(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "owner_required", "sign in as the owner to compact the database")
		return
	}
	fn := h.deps.DatabaseCompactStatus
	if r.Method == http.MethodPost {
		fn = h.deps.DatabaseCompact
	}
	if fn == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "database compaction is not available")
		return
	}
	value, err := fn(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, "database_compact_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value})
}

func (h *Handler) handleHardwareRetest(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "owner_required", "sign in as the owner to test transcoding hardware")
		return
	}
	if h.deps.RetestHardware == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "hardware testing is unavailable")
		return
	}
	h.deps.RetestHardware()
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (h *Handler) handleDatabaseCheck(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "owner_required", "sign in as the owner to check the database")
		return
	}
	if h.deps.DatabaseCheck == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "database checks are not available")
		return
	}
	// The check runs in the background and this answers at once with it
	// running; its result shows in GET /api/status/database when it is done.
	value, err := h.deps.DatabaseCheck(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "database_check_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value})
}
