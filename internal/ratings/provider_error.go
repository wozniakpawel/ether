package ratings

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ProviderErrorCode string

const (
	ProviderKeyRejected ProviderErrorCode = "key_rejected"
	ProviderDailyLimit  ProviderErrorCode = "daily_limit"
	ProviderSlowDown    ProviderErrorCode = "slow_down"
	ProviderUnavailable ProviderErrorCode = "unavailable"
)

// ProviderError contains only safe details. Provider replies and request URLs
// can contain credentials and must never reach task status or logs.
type ProviderError struct {
	Provider string
	Code     ProviderErrorCode
	RetryAt  time.Time
	// Reason says what went wrong with an unavailable provider, for the log.
	Reason string
	// Unusable marks a reply that arrived but holds no usable answer. It can
	// concern this title alone, unlike a failed connection.
	Unusable bool
}

func (e *ProviderError) Name() string {
	if e.Provider == "mdblist" {
		return "MDBList"
	}
	return "OMDb"
}

func (e *ProviderError) Error() string {
	name := e.Name()
	switch e.Code {
	case ProviderKeyRejected:
		return name + " rejected the key. Check the key in Metadata › Ratings."
	case ProviderDailyLimit:
		return "Daily limit for " + name + " reached. Ratings continue at the next run."
	case ProviderSlowDown:
		return name + " asked Ether to slow down. Ether will try again later."
	default:
		return "Couldn't get ratings from " + name + ". Ether will try again later."
	}
}

func unusableReply(provider, reason string) *ProviderError {
	return &ProviderError{Provider: provider, Code: ProviderUnavailable, Reason: reason, Unusable: true}
}

// connectionFailed keeps the cause and drops the request URL around it,
// which carries the API key.
func connectionFailed(provider string, err error) *ProviderError {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &ProviderError{Provider: provider, Code: ProviderUnavailable, Reason: err.Error()}
}

func providerMessage(provider, message string) ProviderErrorCode {
	message = strings.ToLower(strings.TrimSpace(message))
	switch {
	case strings.Contains(message, "daily") && (strings.Contains(message, "limit") || strings.Contains(message, "quota")),
		provider == "omdb" && strings.TrimRight(message, "!.") == "request limit reached":
		return ProviderDailyLimit
	case strings.Contains(message, "invalid api key"), strings.Contains(message, "no api key provided"),
		strings.Contains(message, "missing api key"):
		return ProviderKeyRejected
	default:
		return ""
	}
}

func nextQuotaDay(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
}

func providerResponseError(provider string, resp *http.Response, data []byte, now time.Time) *ProviderError {
	var body struct {
		Error string
	}
	_ = json.Unmarshal(data, &body)
	code := providerMessage(provider, body.Error)
	if resp.StatusCode == http.StatusTooManyRequests && code == "" {
		code = ProviderSlowDown
		if provider == "mdblist" && resp.Header.Get("X-RateLimit-Remaining") == "0" {
			code = ProviderDailyLimit
		}
	}
	if code == "" && resp.StatusCode == http.StatusUnauthorized {
		code = ProviderKeyRejected
	}
	if code == "" {
		return nil
	}
	failure := &ProviderError{Provider: provider, Code: code}
	switch code {
	case ProviderDailyLimit:
		failure.RetryAt = dailyLimitRetryAt(resp.Header, now)
	case ProviderSlowDown:
		failure.RetryAt = retryAfter(resp.Header, now)
		if !failure.RetryAt.After(now) {
			failure.RetryAt = now.Add(retryDelay)
		}
	}
	return failure
}

func dailyLimitRetryAt(header http.Header, now time.Time) time.Time {
	reset, _ := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64)
	if end := time.Unix(reset, 0); end.After(now) {
		return end
	}
	if end := retryAfter(header, now); end.After(now) {
		return end
	}
	return nextQuotaDay(now)
}

func retryAfter(header http.Header, now time.Time) time.Time {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseInt(raw, 10, 32); err == nil && seconds > 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	date, _ := http.ParseTime(raw)
	return date
}
