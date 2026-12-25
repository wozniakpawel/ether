package livetv

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestPlaybackCDNSourceGrants(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://edge.cdn.example.com/segment", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	s := testService(t, Options{HTTPClient: origin.Client()})
	const pluginID = "example.channels"
	for _, id := range []string{"a", "b"} {
		_, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES(?,?)`,
			id, `{"id":"`+id+`","kind":"plugin:example.channels/channels"}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, invalid := range []string{"*", "*.com", "https://cdn.example.com", "cdn.example.com:443", "cdn.example.com/path", "127.0.0.1", "foo.*.example.com", "foo..example.com"} {
		if _, err := s.setPlaybackDomains(t.Context(), "a", []string{invalid}); err == nil {
			t.Errorf("accepted invalid domain %q", invalid)
		}
	}
	got, err := s.setPlaybackDomains(t.Context(), "a", []string{" Exact.Example.com. ", "*.CDN.example.com", "*.cdn.example.com"})
	if err != nil || !slices.Equal(got, []string{"exact.example.com", "*.cdn.example.com"}) {
		t.Fatalf("save: %v, %v", got, err)
	}

	// Route checked public DNS answers to the TLS fixture and reject a CDN
	// name whose DNS points to a private address before it can dial.
	upstream, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, name string) ([]netip.Addr, error) {
			if name == "private.cdn.example.com" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Host)
		},
	}
	tlsClient := *origin.Client()
	transport := tlsClient.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	tlsClient.Transport = transport
	s.pluginStreamClient = guard.Client(&tlsClient)
	s.SetPluginStreamURLAuthorizer(func(ctx context.Context, id string, u *url.URL, allowCDN func() bool) (context.Context, bool, error) {
		if id == pluginID && (u.Hostname() == "origin.example.com" || allowCDN()) {
			return ctx, true, nil
		}
		return ctx, false, errStreamDestination
	})
	const edge = "https://edge.cdn.example.com/segment"
	input := StreamSource{AuthSourceID: "a", URL: edge}
	if _, _, err := s.resolveStreamSource(t.Context(), Channel{SourceID: "b"}, &input); err != nil {
		t.Fatalf("first URL on merged source: %v", err)
	}
	probe := &session{info: SessionInfo{Channel: Channel{SourceID: "b"}}}
	if err := s.grantInputForContext(t.Context(), probe, input, nil, false, 0); errors.Is(err, errStreamDestination) {
		t.Fatalf("a merged source ignored its grant: %v", err)
	}
	policy := *input.resolvedPolicy
	other, err := s.streamPolicy(t.Context(), Channel{SourceID: "b"}, StreamSource{URL: edge})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.checkRaw(t.Context(), edge); !errors.Is(err, errStreamDestination) {
		t.Fatalf("another source for the same plugin inherited the grant: %v", err)
	}
	if err := policy.checkRaw(t.Context(), "http://edge.cdn.example.com/segment"); err != nil {
		t.Errorf("source grant refused an http:// redirect: %v", err)
	}
	for _, raw := range []string{"http://192.168.1.20/segment", "https://cdn.example.com", "https://edge.cdn.example.com.other.net", "https://sub.exact.example.com"} {
		if err := policy.checkRaw(t.Context(), raw); !errors.Is(err, errStreamDestination) {
			t.Errorf("unexpected grant for %s: %v", raw, err)
		}
	}
	checkFetch := func(raw string, wantAllowed bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		res, err := s.upstreamWithHeaders(t.Context(), raw, req, nil, "https://origin.example.com", policy)
		if res != nil {
			res.Body.Close()
		}
		if wantAllowed {
			if err != nil || res.StatusCode != http.StatusNoContent {
				t.Fatalf("fetch of %s: %v", raw, err)
			}
		} else if !errors.Is(err, errStreamDestination) {
			t.Fatalf("expected fetch of %s to be blocked: %v", raw, err)
		}
	}
	checkFetch("https://origin.example.com/redirect", true)
	checkFetch("https://exact.example.com/segment", true)
	checkFetch(edge, true)
	checkFetch("https://private.cdn.example.com/segment", false)
	stale, err := s.storedSourceByID(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.setPlaybackDomains(t.Context(), "a", nil); err != nil {
		t.Fatal(err)
	}
	// A refresh that started before the edit must keep the current grant.
	tx, err := s.o.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := s.writeImportedSource(t.Context(), tx, &stale); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkFetch("https://origin.example.com/redirect", false)
	checkFetch(edge, false)
	checkFetch("https://origin.example.com/segment", true)
}
