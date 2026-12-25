package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Longer provider cooldowns should promptly reach source failover.
const maxDemandMediaPause = 3 * time.Second

type mediaPause struct {
	until  time.Time
	status int
}

func mediaPauseKey(provider, raw string) string {
	if raw == "" && provider != "" {
		return provider + "\x00"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	// Signed paths and queries are credentials, not a cooldown scope.
	return provider + "\x00" + strings.ToLower(u.Host)
}

type mediaPauseError struct {
	until  time.Time
	err    error
	status int
}

func (e *mediaPauseError) Error() string { return e.err.Error() }
func (e *mediaPauseError) Unwrap() error { return e.err }
func (e *mediaPauseError) RetryAt() time.Time {
	if e.status == http.StatusTooManyRequests {
		return e.until
	}
	return time.Time{}
}

// mediaRefusedUntil returns when a refused read may ask again.
func mediaRefusedUntil(err error) (time.Time, bool) {
	var pause *mediaPauseError
	if errors.As(err, &pause) {
		return pause.until, true
	}
	var host *torBoxHostThrottle
	if errors.As(err, &host) {
		return host.until, true
	}
	return time.Time{}, false
}

func mediaPausedError(p mediaPause, now time.Time) error {
	retryIn := p.until.Sub(now).Round(time.Millisecond)
	var err error
	if p.status == http.StatusNoContent || p.status == http.StatusTooManyRequests || p.status >= 500 {
		err = fmt.Errorf("debrid: media HTTP %d; retry in %s: %w: %w", p.status, retryIn, core.ErrSourceUnavailable, ErrRateLimited)
	} else {
		err = fmt.Errorf("debrid: media HTTP %d; retry in %s: %w", p.status, retryIn, core.ErrSourceUnavailable)
	}
	return &mediaPauseError{until: p.until, err: err, status: p.status}
}

func (e *Engine) accountCooldown(provider string) error {
	if e.svc != nil && provider != "" {
		if account := e.svc.entryByID(provider); account != nil && account.api != nil {
			return account.api.cooldown()
		}
	}
	return nil
}

func (e *Engine) checkMediaPause(provider, raw string) error {
	if err := e.accountMediaRefusal(provider); err != nil {
		return err
	}
	if err := e.accountCooldown(provider); err != nil {
		return fmt.Errorf("%w: %w: %w", err, core.ErrSourceUnavailable, ErrRateLimited)
	}
	return e.checkMediaPauses(&e.mediaPauses, provider, raw)
}

func (e *Engine) checkBackgroundMediaPause(provider, raw string) error {
	if err := e.checkMediaPauses(&e.backgroundMediaPauses, provider, raw); err != nil {
		return fmt.Errorf("%w: %w", core.ErrDebridThrottled, err)
	}
	return nil
}

func (e *Engine) checkMediaPauses(pauses *map[string]mediaPause, provider, raw string) error {
	now := e.now()
	keys := [...]string{mediaPauseKey(provider, raw), mediaPauseKey(provider, "")}
	e.mediaPauseMu.Lock()
	defer e.mediaPauseMu.Unlock()
	for _, key := range keys {
		if p, ok := (*pauses)[key]; ok {
			if now.Before(p.until) {
				return mediaPausedError(p, now)
			}
			delete(*pauses, key)
		}
	}
	return nil
}

const mediaPauseLimit = 5 * time.Minute

func mediaPauseDelay(after time.Duration) time.Duration {
	if after <= 0 {
		return 2 * time.Second
	}
	return min(after, mediaPauseLimit)
}

func (e *Engine) pauseMedia(provider, raw string, status int, after time.Duration) error {
	return e.pauseMediaIn(&e.mediaPauses, provider, raw, status, after)
}

func (e *Engine) pauseBackgroundMedia(provider, raw string, status int, after time.Duration) error {
	// Provider accounts can issue links across multiple CDN hosts. Only
	// unattended reads consult this cooldown, even on the same file.
	if e.svc != nil && e.svc.entryByID(provider) != nil {
		raw = ""
	}
	return fmt.Errorf("%w: %w", core.ErrDebridThrottled, e.pauseMediaIn(&e.backgroundMediaPauses, provider, raw, status, after))
}

func (e *Engine) pauseMediaIn(pauses *map[string]mediaPause, provider, raw string, status int, after time.Duration) error {
	after = mediaPauseDelay(after)
	now := e.now()
	p := mediaPause{until: now.Add(after), status: status}
	if key := mediaPauseKey(provider, raw); key != "" {
		e.mediaPauseMu.Lock()
		if *pauses == nil {
			*pauses = make(map[string]mediaPause)
		}
		for k, v := range *pauses {
			if !now.Before(v.until) {
				delete(*pauses, k)
			}
		}
		if _, exists := (*pauses)[key]; !exists && len(*pauses) >= 512 {
			// Signed links may rotate across many CDN hosts. Bound this
			// advisory cache; evict the entry closest to its retry time.
			var oldest string
			var until time.Time
			for k, v := range *pauses {
				if oldest == "" || v.until.Before(until) {
					oldest, until = k, v.until
				}
			}
			delete(*pauses, oldest)
		}
		if previous, ok := (*pauses)[key]; ok && previous.until.After(p.until) {
			p = previous
		}
		(*pauses)[key] = p
		e.mediaPauseMu.Unlock()
	}
	return mediaPausedError(p, now)
}

// Shared pauses gate discovery of new files; they do not break a healthy
// viewer's established source because another file hit a CDN limit.
// A file that receives its own rate limit always honors its own pause.
func (f *remoteFile) checkMediaPause(provider, raw string) error {
	key, now := mediaPauseKey(provider, raw), f.e.now()
	f.mu.Lock()
	p, own, healthy := f.mediaPause, f.mediaPauseKey == key, f.mediaHealthyKey == key
	f.mu.Unlock()
	if own && now.Before(p.until) {
		return mediaPausedError(p, now)
	}
	if healthy {
		return nil
	}
	return f.e.checkMediaPause(provider, raw)
}

func (f *remoteFile) pauseMedia(provider, raw string, status int, after time.Duration) error {
	delay := mediaPauseDelay(after)
	if after > 0 && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable) {
		delay = min(after, maxAccountPause)
	}
	key := mediaPauseKey(provider, raw)
	pause := mediaPause{until: f.e.now().Add(delay), status: status}
	f.mu.Lock()
	if f.mediaPauseKey != key || pause.until.After(f.mediaPause.until) {
		f.mediaPauseKey, f.mediaPause = key, pause
	}
	f.mu.Unlock()
	return f.e.recordMediaPause(provider, raw, status, after)
}

// A known provider account can hand out links on many CDN hosts. Gate its
// acquisition before asking it for another link during the same cooldown.
func (e *Engine) recordMediaPause(provider, raw string, status int, after time.Duration) error {
	if e.svc != nil {
		if account := e.svc.entryByID(provider); account != nil {
			if account.api != nil && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable && after > 0) {
				delay := mediaPauseDelay(after)
				if after > 0 {
					delay = min(after, maxAccountPause)
				}
				account.api.pause(delay)
				return fmt.Errorf("%w: %w: %w", account.api.throttleErrorAt(account.api.retryAt()), core.ErrSourceUnavailable, ErrRateLimited)
			}
			e.pauseMedia(provider, "", status, after)
		}
	}
	return e.pauseMedia(provider, raw, status, after)
}

// A subtitle scan respects shared cooldowns even on an established link.
// Video reads may keep using that link unless it has its own media pause.
func (f *remoteFile) checkRangePause(ctx context.Context, provider, raw string) error {
	if core.IsUnattendedMedia(ctx) {
		if err := f.e.checkBackgroundMediaPause(provider, raw); err != nil {
			return err
		}
	}
	if core.IsSubtitleRead(ctx) || core.IsUnattendedMedia(ctx) {
		return f.e.checkMediaPause(provider, raw)
	}
	err := f.checkMediaPause(provider, raw)
	if err != nil && gateUrgent(ctx) {
		f.e.mediaThrottleImpact(ctx, provider, err)
	}
	return err
}

func (e *Engine) mediaThrottleImpact(ctx context.Context, provider string, err error) {
	if e.svc != nil && !core.IsUnattendedMedia(ctx) && core.PlaybackReadFrom(ctx).PlayID != "" {
		if account := e.svc.entryByID(provider); account != nil && account.api != nil {
			account.api.throttleImpact(ctx, err)
		}
	}
}

func (e *Engine) mediaThrottleRecovered(provider string, began time.Time) {
	if e.svc != nil && provider != "" {
		if account := e.svc.entryByID(provider); account != nil && account.api != nil {
			account.api.successAfterPause(began)
		}
	}
}
