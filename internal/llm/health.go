package llm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// Health is the latest observed health of the saved model on this server.
// LastError is a fixed reason code. Provider messages and request data never
// enter the snapshot.
type Health struct {
	Configured          bool       `json:"configured"`
	LastSuccessAt       *time.Time `json:"lastSuccessAt,omitempty"`
	LastError           string     `json:"lastError,omitempty"`
	ConsecutiveFailures int        `json:"consecutiveFailures"`
}

type healthConnection struct {
	provider, base, model, key string
	builtIn                    bool
}

func connection(cfg config.LLM) healthConnection {
	p, base := cfg.Endpoint()
	return healthConnection{p.ID, base, cfg.Model, cfg.APIKey, cfg.BuiltIn}
}

// HealthTracker shares completion outcomes across clients without writing to
// storage. Changing the saved connection starts a new observation period.
type HealthTracker struct {
	mu         sync.Mutex
	config     healthConnection
	generation uint64
	state      Health
}

func (h *HealthTracker) SetConfig(cfg config.LLM) {
	if !cfg.BuiltIn {
		cfg = cfg.Effective()
	}
	conn := connection(cfg)
	configured := cfg.Enabled && conn.base != "" && conn.model != ""
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.config != conn || h.state.Configured != configured {
		h.config = conn
		h.generation++
		h.state = Health{Configured: configured}
	}
}

// Snapshot reads the last outcome without calling the provider.
func (h *HealthTracker) Snapshot() Health {
	if h == nil {
		return Health{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.state
	if state.LastSuccessAt != nil {
		at := *state.LastSuccessAt
		state.LastSuccessAt = &at
	}
	return state
}

func (h *HealthTracker) begin(cfg config.LLM) uint64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.state.Configured || h.config != connection(cfg) {
		return 0
	}
	return h.generation
}

func (h *HealthTracker) finish(generation uint64, err error) {
	if generation == 0 || errors.Is(err, context.Canceled) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation {
		return
	}
	if err == nil {
		now := time.Now().UTC()
		h.state.LastSuccessAt = &now
		h.state.ConsecutiveFailures = 0
		return
	}
	h.state.LastError = healthError(err)
	h.state.ConsecutiveFailures++
}

func healthError(err error) string {
	var networkError net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errTruncated):
		return "truncated"
	case errors.Is(err, ErrToolsUnsupported):
		return "tools_unsupported"
	case errors.As(err, &networkError) && networkError.Timeout():
		return "timeout"
	}
	if errors.Is(err, ErrNoConnection) {
		return "unavailable"
	}
	var providerError *providerHTTPError
	if errors.As(err, &providerError) {
		switch providerError.code {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "access_denied"
		case http.StatusTooManyRequests:
			return "rate_limited"
		case http.StatusNotFound:
			return "not_found"
		}
		if providerError.code >= 500 {
			return "unavailable"
		}
	}
	return "request_failed"
}
