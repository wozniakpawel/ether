package subtitles

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/braedonsaunders/ether/internal/retryafter"
)

type automaticHTTPKey struct{}
type automaticTerminalPauseKey struct{}

// refusedError is a service's clear refusal: it sent no file and counted none.
type refusedError struct {
	err     error
	until   time.Time // when it can be asked again, if it said so
	unasked bool      // it was still resting and got no request
}

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

// refusedResponse marks err as a refusal when response is one.
func refusedResponse(err error, response *http.Response, now time.Time) error {
	if response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusServiceUnavailable {
		return err
	}
	refused := &refusedError{err: err}
	if wait, ok := retryafter.Parse(response.Header.Get("Retry-After"), now, automaticLongestRest); ok {
		refused.until = now.Add(wait)
	}
	return refused
}

const automaticStatusTimeout = 2 * time.Second

func automaticBudget(ctx context.Context) *AutomaticBudget {
	b, _ := ctx.Value(automaticHTTPKey{}).(*AutomaticBudget)
	return b
}

func (s *Service) automaticPause(ctx context.Context, response *http.Response) error {
	b := automaticBudget(ctx)
	if b == nil || response.StatusCode != http.StatusTooManyRequests || s.polishProviderResponse(response) {
		return nil
	}
	wait, ok := retryafter.Parse(response.Header.Get("Retry-After"), s.now(), 0)
	if !ok {
		wait = time.Minute
	}
	if ready, _ := ctx.Value(automaticTerminalPauseKey{}).(func()); ready != nil {
		ready()
	}
	pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automaticStatusTimeout)
	defer cancel()
	return b.Pause(pauseCtx, s.now().Add(wait))
}

// polishProviderResponse reports an answer from Napisy24 or NapiProjekt. The
// pause above is OpenSubtitles' quota pause; NapiProjekt's Cloudflare rule
// answers 429 to a burst of a few lookups (seen live), which must not stop
// OpenSubtitles. Their 429 fails only their own search.
func (s *Service) polishProviderResponse(response *http.Response) bool {
	if response.Request == nil || response.Request.URL == nil {
		return false
	}
	host := response.Request.URL.Host
	s.mu.Lock()
	bases := []string{s.napisy24Base, s.napiprojektBase}
	s.mu.Unlock()
	for _, base := range bases {
		if u, err := url.Parse(base); err == nil && u.Host != "" && u.Host == host {
			return true
		}
	}
	return false
}
