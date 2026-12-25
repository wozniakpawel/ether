// Package egress routes Ether's outbound dials. One optional, node-local
// route proxy is off by default. Host rules can override a route. While it is off, clients follow the process
// environment the way they did before the setting existed, while still
// honoring outbound.bypass in addition to standard environment proxy rules. While it is on,
// source traffic uses that proxy and does not fall back to a direct route,
// and unrouted traffic stays direct.
package egress

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"golang.org/x/net/http/httpproxy"
)

// Capability is one class of outbound call.
type Capability int

const (
	// CapDirect is the update feed, UPnP, reachability, Plex frontend traffic and anything
	// else that must stay on the normal route while a source proxy is on.
	CapDirect Capability = iota
	// CapIndexers is Newznab, Torznab, built-in sites and their definitions.
	CapIndexers
	// CapStremio is addon APIs, NZB downloads and direct addon HTTP streams.
	CapStremio
	// CapDebrid is debrid APIs and debrid CDN streams.
	CapDebrid
	// CapUsenet is NNTP.
	CapUsenet
	// CapMetadata is catalogues, artwork, ratings, subtitles, Trakt, Simkl
	// and the language model. It stays direct unless the owner opts in.
	CapMetadata
	// CapProbe is the public address source traffic leaves from.
	CapProbe
	// CapPlugins is plugin traffic: manifest and artifact fetches, remote
	// plugin calls and plugin http.fetch. It follows the Stremio route
	// decision, so a source proxy carries it with add-on traffic.
	CapPlugins
	// CapLiveTV is IPTV playlists, guide data and provider streams,
	// including Xtream movies and series. It has its own route switch.
	CapLiveTV
	// CapExtras is trailers, extras and theme music (yt-dlp, ffmpeg and
	// direct trailer fetches). It stays direct unless the owner opts in.
	CapExtras
	// CapPlexTV is Plex account/control-plane traffic: PIN sign-in, claim,
	// registration, publishing, access tokens, shares, resources, presence
	// and plex.direct certificate issuance. It excludes PMS/client streams.
	CapPlexTV
)

// Policy is the live routing decision. Proxy is nil when there is nothing
// to dial. The URL may carry a username and password; callers must not log it.
type Policy struct {
	Enabled  bool
	Proxy    *url.URL
	Indexers bool
	Stremio  bool
	LiveTV   bool
	Debrid   bool
	Usenet   bool
	Metadata bool
	Extras   bool
	PlexTV   bool
	Bypass   []string
	rules    []hostRule
}

var current atomic.Pointer[Policy]

func init() { current.Store(&Policy{}) }

// ErrNotConfigured is returned when a routed call has no proxy to dial.
// The request fails. It is not retried on the normal route.
var ErrNotConfigured = errors.New("outbound proxy is not configured")

// Set replaces the process-wide policy. Tests should restore the previous
// policy with t.Cleanup.
func Set(p Policy) {
	if p.Proxy != nil {
		p.Proxy = cloneURL(p.Proxy)
	}
	if p.Bypass != nil {
		p.Bypass = append([]string(nil), p.Bypass...)
	}
	current.Store(&p)
}

// Current returns a copy of the live policy. The proxy URL is shared and
// must not be mutated.
func Current() Policy {
	p := current.Load()
	if p == nil {
		return Policy{}
	}
	return *p
}

// Use installs the owner setting. An enabled proxy with an unusable address
// stays enabled and fails closed. When the setting is on, it overrides
// HTTP_PROXY and HTTPS_PROXY for clients that use this package. ALL_PROXY
// is never read.
func Use(o config.Outbound, log *slog.Logger) {
	proxyDNSLogger.Store(log)
	p := PolicyFrom(o)
	Set(p)
	if log != nil && p.Enabled {
		for _, cap := range outboundCategories {
			if p.routes(cap) {
				logProxyCategory(log, cap, p.Proxy != nil)
			}
		}
	}
	noteEnv(o.Enabled, log)
}

// PolicyFrom builds a policy. Credentials from Username and Password are
// attached to the URL. An invalid URL yields an enabled policy with no
// proxy, so routed dials fail instead of going direct.
func PolicyFrom(o config.Outbound) Policy {
	p := Policy{
		Enabled:  o.Enabled,
		Indexers: o.Indexers,
		Stremio:  o.Stremio,
		LiveTV:   o.LiveTV,
		Debrid:   o.Debrid,
		Usenet:   o.Usenet,
		Metadata: o.Metadata,
		Extras:   o.Extras,
		PlexTV:   o.PlexTV,
		Bypass:   append([]string(nil), o.Bypass...),
	}
	for _, rule := range o.Rules {
		proxy, err := rule.ProxyURL()
		p.rules = append(p.rules, hostRule{config.OutboundHost(rule.Host), proxy, err, o.RuleLocked(rule.Host)})
	}
	if !o.Enabled {
		return p
	}
	u, err := o.ProxyURL()
	if err != nil {
		return p
	}
	if o.Username != "" || o.Password != "" {
		u.User = url.UserPassword(o.Username, o.Password)
	}
	p.Proxy = u
	return p
}

// ProxyFunc is an http.Transport proxy selector for cap. It reads the live
// policy on every request.
func ProxyFunc(cap Capability) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		policy := Current()
		if req == nil {
			return policy.selectProxy(req, cap)
		}
		if _, captured := req.Context().Value(proxyDNSKey{}).(*Capability); captured {
			return policy.selectProxy(req, cap)
		}
		proxy, category, err := SelectGuardedProxy(req, func(r *http.Request) (*url.URL, error) {
			return policy.selectProxy(r, cap)
		})
		if proxy != nil && err == nil {
			LogProxyDNS(category, requestHost(req))
		}
		return proxy, err
	}
}

// ProxyURL resolves the outbound proxy for cap and targetURL against p.
func (p Policy) ProxyURL(cap Capability, targetURL string) (*url.URL, error) {
	proxy, _, err := p.ToolProxy(cap, targetURL)
	return proxy, err
}

// ToolProxy also reports whether a subprocess must replace its ambient proxy
// settings. A direct host rule suppresses those settings for its invocation.
func (p Policy) ToolProxy(cap Capability, targetURL string) (*url.URL, bool, error) {
	target, _ := url.Parse(targetURL)
	if targetURL != "" && target != nil {
		if proxy, rule, err := p.selectRule(target.Hostname()); rule != "" {
			return cloneURL(proxy), true, err
		}
	}
	if !p.Enabled || !p.routes(cap) {
		return nil, p.Enabled, nil
	}
	if targetURL != "" && target != nil && (bypass(target.Hostname(), p.Bypass) || envNoProxyMatches(target)) {
		return nil, true, nil
	}
	if p.Proxy == nil || p.Proxy.Hostname() == "" {
		return nil, true, ErrNotConfigured
	}
	return cloneURL(p.Proxy), true, nil
}

// ScrubProxy replaces proxy URL credentials in s so subprocess stderr or
// transport errors never expose a proxy password in logs or responses.
func ScrubProxy(s string, proxy *url.URL) string {
	if s == "" || proxy == nil {
		return s
	}
	redacted := proxy.Redacted()
	if full := proxy.String(); full != "" && full != redacted {
		s = strings.ReplaceAll(s, full, redacted)
	}
	if proxy.User != nil {
		if uinfo := proxy.User.String(); uinfo != "" {
			s = strings.ReplaceAll(s, uinfo+"@", proxy.User.Username()+":xxxxx@")
		}
		if pass, ok := proxy.User.Password(); ok && pass != "" {
			s = strings.ReplaceAll(s, pass, "xxxxx")
			if enc := url.QueryEscape(pass); enc != pass {
				s = strings.ReplaceAll(s, enc, "xxxxx")
			}
		}
	}
	return s
}

// Transport is a default-like transport whose proxy selector follows cap.
// Both SOCKS5 spellings pass destination hostnames to the proxy. Keep
// destination names intact so HTTP CONNECT can also resolve them remotely.
func Transport(cap Capability) *http.Transport {
	tr := baseTransport()
	tr.Proxy = ProxyFunc(cap)
	return tr
}

// Client is an HTTP client for cap. A zero timeout means no client timeout.
// The proxy selector reads the live policy on every request.
func Client(cap Capability, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport(cap)}
}

// PatientClient is Client for a service that may say nothing for minutes before it
// answers, as a model that thinks does. It asks the network now and then whether the
// service is still there: a machine that is switched off or a line that is cut is
// noticed within about two minutes.
func PatientClient(cap Capability, timeout time.Duration) *http.Client {
	tr := Transport(cap)
	tr.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAliveConfig: net.KeepAliveConfig{
		Enable: true, Idle: 30 * time.Second, Interval: 15 * time.Second, Count: 5,
	}}).DialContext
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 45 * time.Second, PingTimeout: 30 * time.Second}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// SnapshotClient is an HTTP client bound to p, for a check that must not
// follow a policy saved later in the same process.
func (p Policy) SnapshotClient(cap Capability, timeout time.Duration) *http.Client {
	snap := p
	tr := baseTransport()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		return snap.selectProxy(req, cap)
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func baseTransport() *http.Transport {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		return dt.Clone()
	}
	return &http.Transport{ForceAttemptHTTP2: true}
}

type operatorRouteKey struct{}
type pluginSourceRouteKey struct{}

// WithPluginSourceRoute lets a source operation also use its own proxy switch.
// The plugin/Stremio switch still covers the same calls it covered before.
func WithPluginSourceRoute(ctx context.Context, cap Capability) context.Context {
	return context.WithValue(ctx, pluginSourceRouteKey{}, cap)
}

// WithOperatorCredential routes requests carrying an operator credential
// independently of settings the instance owner can change.
func WithOperatorCredential(ctx context.Context) context.Context {
	return context.WithValue(ctx, operatorRouteKey{}, true)
}

func operatorProxy(target *url.URL) (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv("ETHER_OPERATOR_PROXY"))
	switch raw {
	case "":
		return nil, nil
	case "environment":
		return httpproxy.FromEnvironment().ProxyFunc()(target)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return nil, errors.New("invalid ETHER_OPERATOR_PROXY")
	}
	if envNoProxyMatches(target) {
		return nil, nil
	}
	return u, nil
}

func (p Policy) selectProxy(req *http.Request, cap Capability) (*url.URL, error) {
	if req != nil && req.Context().Value(operatorRouteKey{}) == true {
		if proxy, rule, err := p.matchRule(requestHost(req), true); rule != "" {
			return proxy, err
		}
		return operatorProxy(req.URL)
	}
	if proxy, rule, err := p.selectRule(requestHost(req)); rule != "" {
		if proxy != nil || err != nil {
			reportProxyDNS(req, cap)
		}
		return proxy, err
	}
	if !p.Enabled {
		if req == nil || req.URL == nil || bypassListed(req.URL.Hostname(), p.Bypass) {
			return nil, nil
		}
		return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
	}
	routed := p.routes(cap)
	if (cap == CapPlugins || cap == CapStremio) && req != nil {
		source, _ := req.Context().Value(pluginSourceRouteKey{}).(Capability)
		if p.routes(source) {
			cap, routed = source, true
		}
	}
	if !routed {
		return nil, nil
	}
	if req != nil && (bypass(requestHost(req), p.Bypass) || envNoProxyMatches(req.URL)) {
		return nil, nil
	}
	if p.Proxy == nil || p.Proxy.Hostname() == "" {
		reportProxyDNS(req, cap)
		return nil, ErrNotConfigured
	}
	reportProxyDNS(req, cap)
	return p.Proxy, nil
}

func envNoProxyMatches(u *url.URL) bool {
	if u == nil {
		return false
	}
	noProxy := os.Getenv("NO_PROXY")
	if noProxy == "" {
		noProxy = os.Getenv("no_proxy")
	}
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	cfg := httpproxy.Config{
		HTTPProxy:  "http://proxy.invalid:3128",
		HTTPSProxy: "http://proxy.invalid:3128",
		NoProxy:    noProxy,
	}
	proxyURL, err := cfg.ProxyFunc()(u)
	return err == nil && proxyURL == nil
}

func (p Policy) routes(cap Capability) bool {
	switch cap {
	case CapIndexers:
		return p.Indexers
	case CapStremio, CapPlugins:
		return p.Stremio
	case CapLiveTV:
		return p.LiveTV
	case CapDebrid:
		return p.Debrid
	case CapUsenet:
		return p.Usenet
	case CapMetadata:
		return p.Metadata
	case CapExtras:
		return p.Extras
	case CapPlexTV:
		return p.PlexTV
	case CapProbe:
		return p.Indexers || p.Stremio || p.LiveTV || p.Debrid || p.Usenet
	default:
		return false
	}
}

func requestHost(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return req.URL.Hostname()
}

func bypass(host string, extra []string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return host != ""
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return true
		}
	}
	return bypassListed(host, extra)
}

func bypassListed(host string, extra []string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, b := range extra {
		b = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(b)), "."), ".")
		if b == "" {
			continue
		}
		if host == b || strings.HasSuffix(host, "."+b) {
			return true
		}
	}
	return false
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	c := *u
	if u.User != nil {
		password, _ := u.User.Password()
		c.User = url.UserPassword(u.User.Username(), password)
	}
	return &c
}

var envOnce sync.Once

func noteEnv(enabled bool, log *slog.Logger) {
	if !enabled || log == nil {
		return
	}
	if os.Getenv("HTTP_PROXY") == "" && os.Getenv("http_proxy") == "" &&
		os.Getenv("HTTPS_PROXY") == "" && os.Getenv("https_proxy") == "" &&
		os.Getenv("ALL_PROXY") == "" && os.Getenv("all_proxy") == "" {
		return
	}
	envOnce.Do(func() {
		log.Info("outbound proxy setting overrides HTTP_PROXY and HTTPS_PROXY; ALL_PROXY is ignored")
	})
}
