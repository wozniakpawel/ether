package usenet

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

func randData(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func dialServer(t *testing.T, s *nntptest.Server) *Conn {
	t.Helper()
	p := s.Provider("t", 1)
	c, err := Dial(context.Background(), DialOptions{
		Host: p.Host, Port: p.Port, TLS: p.TLS, Username: p.Username, Password: p.Password,
		TLSConfig: s.ClientTLSConfig(), Timeout: 2 * time.Second, CommandTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestConnBodyStatGroupDate(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pw", TLS: true})
	data := randData(1, 750_000)
	if _, err := s.AddYenc("seg1@test", data, yenc.EncodeOptions{Name: "a.bin", Part: 1, Total: 2, Begin: 1, FileSize: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	s.AddArticle("text@test", []byte(".dot first\n..double\nplain\n"))
	c := dialServer(t, s)

	part, err := c.BodyDecode(context.Background(), "seg1@test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(part.Data, data) || part.Header.End != 750_000 || part.Header.Size != 1_000_000 {
		t.Fatalf("header %+v", part.Header)
	}

	br, err := c.Body(context.Background(), "<text@test>")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != ".dot first\r\n..double\r\nplain\r\n" {
		t.Fatalf("raw %q", raw)
	}
	br.Close()

	// ReadLine path, then early Close drains the rest.
	br, err = c.Body(context.Background(), "text@test")
	if err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadLine()
	if err != nil || string(line) != ".dot first" {
		t.Fatalf("line %q %v", line, err)
	}
	if err := br.Close(); err != nil {
		t.Fatal(err)
	}

	ok, err := c.Stat(context.Background(), "seg1@test")
	if err != nil || !ok {
		t.Fatalf("stat %v %v", ok, err)
	}
	ok, err = c.Stat(context.Background(), "nope@test")
	if err != nil || ok {
		t.Fatalf("stat missing %v %v", ok, err)
	}
	if _, err := c.Body(context.Background(), "nope@test"); !errors.Is(err, ErrNoSuchArticle) {
		t.Fatalf("err = %v", err)
	}
	if err := c.Group(context.Background(), "alt.binaries.test"); err != nil || c.CurrentGroup() != "alt.binaries.test" {
		t.Fatal(err)
	}
	if d, err := c.Date(context.Background()); err != nil || time.Since(d) > time.Hour {
		t.Fatalf("date %v %v", d, err)
	}
	if c.Broken() {
		t.Fatal("connection should be healthy")
	}
	if err := c.Quit(); err != nil {
		t.Fatal(err)
	}
}

func TestConnStatManyMixedPresenceAndDroppedPipeline(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	s.AddArticle("yes@test", []byte("ok"))
	c := dialServer(t, s)
	got, err := c.StatMany(context.Background(), []string{"yes@test", "no@test", "yes@test"})
	if err != nil || !got["yes@test"] || got["no@test"] {
		t.Fatalf("result=%v err=%v", got, err)
	}

	dropped := nntptest.Start(t, nntptest.Options{})
	dropped.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "second@test" {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	dc := dialServer(t, dropped)
	if _, err := dc.StatMany(context.Background(), []string{"first@test", "second@test", "third@test"}); err == nil {
		t.Fatal("expected dropped pipeline error")
	}
	if !dc.Broken() {
		t.Fatal("dropped pipeline connection must be discarded")
	}
}

func TestConnInvalidMessageID(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	c := dialServer(t, s)
	for _, id := range []string{"", "a b@c", "a\r\nQUIT@x", "<>"} {
		if _, err := c.Body(context.Background(), id); !errors.Is(err, ErrInvalidMessageID) {
			t.Fatalf("%q: err = %v", id, err)
		}
	}
	if c.Broken() {
		t.Fatal("invalid ids must not break the connection")
	}
}

func TestConnAuthFailure(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pw"})
	p := s.Provider("t", 1)
	_, err := Dial(context.Background(), DialOptions{Host: p.Host, Port: p.Port, Username: "user", Password: "bad"})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v", err)
	}
	// No credentials: the first article command gets 480.
	c, err := Dial(context.Background(), DialOptions{Host: p.Host, Port: p.Port})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Stat(context.Background(), "x@y"); !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("err = %v", err)
	}
}

func TestConnAuthConnectionLimitIsNotBadPassword(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pw"})
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "AUTHINFO" && len(arg) > 4 && arg[:4] == "PASS" {
			return nntptest.Fault{Code: 481, Text: "too many connections for your account"}
		}
		return nntptest.Fault{}
	})
	p := s.Provider("t", 1)
	_, err := Dial(context.Background(), DialOptions{Host: p.Host, Port: p.Port, Username: p.Username, Password: p.Password})
	if !errors.Is(err, ErrServiceUnavailable) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v", err)
	}
}

func TestConnGreetingRefused(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 1})
	_ = dialServer(t, s)
	p := s.Provider("t", 1)
	_, err := Dial(context.Background(), DialOptions{Host: p.Host, Port: p.Port})
	if !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestConnCancelMidCommand(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	s.AddArticle("slow@x", []byte("data"))
	c := dialServer(t, s)
	s.SetLatency(600 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Body(ctx, "slow@x")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if !c.Broken() {
		t.Fatal("interrupted connection must be broken")
	}
	if _, err := c.Stat(context.Background(), "slow@x"); !errors.Is(err, ErrConnBroken) {
		t.Fatalf("err = %v", err)
	}
}

func TestConnTruncatedBody(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	_, _ = s.AddYenc("t@x", randData(2, 100_000), yenc.EncodeOptions{Name: "t"})
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Truncate: true}
		}
		return nntptest.Fault{}
	})
	c := dialServer(t, s)
	_, err := c.BodyDecode(context.Background(), "t@x", nil)
	if err == nil || errors.Is(err, ErrCorrupt) || !isNetworkError(err) {
		t.Fatalf("err = %v", err)
	}
	if !c.Broken() {
		t.Fatal("must be broken")
	}
}

func TestConnCorruptKeepsConnection(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	data := randData(3, 50_000)
	_, _ = s.AddYenc("c@x", data, yenc.EncodeOptions{Name: "c"})
	_ = s.Corrupt("c@x")
	s.AddArticle("plain@x", []byte("not yenc at all"))
	c := dialServer(t, s)
	_, err := c.BodyDecode(context.Background(), "c@x", nil)
	if !errors.Is(err, ErrCorrupt) || !errors.Is(err, yenc.ErrCRCMismatch) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.BodyDecode(context.Background(), "plain@x", nil); !errors.Is(err, ErrCorrupt) || !errors.Is(err, yenc.ErrNoHeader) {
		t.Fatalf("err = %v", err)
	}
	if c.Broken() {
		t.Fatal("corrupt articles must not break the connection")
	}
	if ok, err := c.Stat(context.Background(), "c@x"); !ok || err != nil {
		t.Fatal("connection unusable after corrupt article")
	}
}

func TestConnBytesCounted(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	_, _ = s.AddYenc("b@x", randData(4, 10_000), yenc.EncodeOptions{Name: "b"})
	p := s.Provider("t", 1)
	var o DialOptions
	o.Host, o.Port = p.Host, p.Port
	var n atomic.Int64
	o.BytesRead = &n
	c, err := Dial(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.BodyDecode(context.Background(), "b@x", nil); err != nil {
		t.Fatal(err)
	}
	if n.Load() < 10_000 {
		t.Fatalf("counted %d", n.Load())
	}
}

func TestDialRefused(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().(*net.TCPAddr)
	ln.Close()
	_, err := Dial(context.Background(), DialOptions{Host: "127.0.0.1", Port: addr.Port, Timeout: time.Second})
	if err == nil || !isNetworkError(err) {
		t.Fatalf("err = %v", err)
	}
}

// A server that streams one endless line must not make the body reader
// buffer it without bound; the article is corrupt and the connection,
// left mid-body, must not be reused.
func TestBodyEndlessLineIsBounded(t *testing.T) {
	old := maxBodyLine
	maxBodyLine = 256 << 10
	t.Cleanup(func() { maxBodyLine = old })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var sent atomic.Int64
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		nc.Write([]byte("200 hello\r\n"))
		buf := make([]byte, 512)
		if _, err := nc.Read(buf); err != nil {
			return
		}
		nc.Write([]byte("222 0 <a@b> body\r\n=ybegin line=128 size=10 name=x\r\n"))
		chunk := bytes.Repeat([]byte{'a'}, 32<<10)
		for sent.Load() < 64<<20 {
			n, err := nc.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	c, err := Dial(context.Background(), DialOptions{Host: "127.0.0.1", Port: addr.Port, Timeout: 2 * time.Second, CommandTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.BodyDecode(context.Background(), "a@b", nil)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
	if !c.Broken() {
		t.Fatal("connection left mid-body is still reusable")
	}
	if n := sent.Load(); n >= 64<<20 {
		t.Fatalf("read the whole %d-byte line", n)
	}
}

func TestDialDoesNotRestartDeadlineOrRepeatIPv4(t *testing.T) {
	t.Run("stalled dial respects single deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var networks []string
			start := time.Now()
			_, err := Dial(context.Background(), DialOptions{
				Host:    "aunews.frugalusenet.com",
				Port:    563,
				Timeout: 50 * time.Millisecond,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					networks = append(networks, network)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			})
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("expected deadline error")
			}
			if len(networks) != 1 || networks[0] != "tcp" {
				t.Fatalf("networks = %v, want single [tcp] dial", networks)
			}
			if elapsed != 50*time.Millisecond {
				t.Fatalf("dial restarted deadline: elapsed = %s, want 50ms", elapsed)
			}
		})
	})

	t.Run("IPv4 literal does not repeat tcp4", func(t *testing.T) {
		var networks []string
		_, err := Dial(context.Background(), DialOptions{
			Host:    "192.0.2.1",
			Port:    563,
			Timeout: 200 * time.Millisecond,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				networks = append(networks, network)
				return nil, errors.New("connect: network is unreachable")
			},
		})
		if err == nil {
			t.Fatal("expected error for unreachable IPv4 literal")
		}
		if len(networks) != 1 || networks[0] != "tcp" {
			t.Fatalf("networks = %v, want single [tcp] dial", networks)
		}
	})
}

func TestDialIPv4FallbackOnNetworkUnreachable(t *testing.T) {
	var networks []string
	c, err := Dial(context.Background(), DialOptions{
		Host:    "aunews.frugalusenet.com",
		Port:    563,
		Timeout: time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			networks = append(networks, network)
			if network == "tcp" {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}
			}
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				_, _ = server.Write([]byte("200 hello\r\n"))
			}()
			return client, nil
		},
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer c.Close()
	if len(networks) != 2 || networks[0] != "tcp" || networks[1] != "tcp4" {
		t.Fatalf("networks = %v, want [tcp tcp4]", networks)
	}
}

func TestDialNoIPv4FallbackForIPv6Literal(t *testing.T) {
	var networks []string
	_, err := Dial(context.Background(), DialOptions{
		Host:    "2607:bc40:102::3",
		Port:    563,
		Timeout: 50 * time.Millisecond,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			networks = append(networks, network)
			return nil, errors.New("connect: network is unreachable")
		},
	})
	if err == nil {
		t.Fatal("expected error for unreachable IPv6 literal")
	}
	if len(networks) != 1 || networks[0] != "tcp" {
		t.Fatalf("networks = %v, want [tcp]", networks)
	}
}

// A dual-stack hostname whose IPv4 address the address planner already tried
// during the "tcp" dial must not be dialed again by the tcp4 fallback.
func TestDialIPv4FallbackSkipsAddressesAlreadyTried(t *testing.T) {
	v4 := netip.MustParseAddr("192.0.2.10")
	v6 := netip.MustParseAddr("2001:db8::10")
	var mu sync.Mutex
	attempts := map[string]int{}
	ap := &addrPlan{
		host: "news.example.net",
		port: 563,
		lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{v6, v4}, nil
		},
		dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			mu.Lock()
			attempts[addr]++
			mu.Unlock()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}
		},
		now:   time.Now,
		rates: make(map[netip.Addr]addrRateStat),
	}
	_, err := Dial(context.Background(), DialOptions{
		Host:        "news.example.net",
		Port:        563,
		Timeout:     time.Second,
		DialContext: ap.dialContext,
	})
	if err == nil {
		t.Fatal("expected dial error")
	}
	mu.Lock()
	defer mu.Unlock()
	if n := attempts[net.JoinHostPort(v4.String(), "563")]; n != 1 {
		t.Fatalf("IPv4 address dialed %d times, want 1 (attempts: %v)", n, attempts)
	}
}

func TestDialIPv4FallbackTriesAddressesBeyondFirstRace(t *testing.T) {
	ips := []netip.Addr{
		netip.MustParseAddr("192.0.2.1"),
		netip.MustParseAddr("192.0.2.2"),
		netip.MustParseAddr("192.0.2.3"),
		netip.MustParseAddr("192.0.2.4"),
		netip.MustParseAddr("192.0.2.5"),
		netip.MustParseAddr("192.0.2.6"),
		netip.MustParseAddr("192.0.2.7"),
		netip.MustParseAddr("2001:db8::1"),
	}
	const reachable = "192.0.2.7:119"
	ap := newAddrPlan("news.example.net", 119, false)
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) { return ips, nil }
	var mu sync.Mutex
	attempts := make(map[string]int)
	ap.dial = func(_ context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		attempts[addr]++
		mu.Unlock()
		if network == "tcp4" && addr == reachable {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				_, _ = io.WriteString(server, "200 ready\r\n")
			}()
			return client, nil
		}
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("network is unreachable")}
	}
	c, err := Dial(context.Background(), DialOptions{Host: ap.host, Timeout: time.Second, DialContext: ap.dialContext})
	if err != nil {
		t.Fatalf("fallback skipped the reachable seventh IPv4 address: %v", err)
	}
	_ = c.Close()
	mu.Lock()
	defer mu.Unlock()
	for addr, n := range attempts {
		if n != 1 {
			t.Errorf("%s dialed %d times, want 1", addr, n)
		}
	}
}

func TestSTATRejectsMismatchedEcho(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		text string
	}{
		{"present", 223, "0 <different@test>"},
		{"absent", 430, "no such article <different@test>"},
		{"absent number", 423, "0 <different@test>"},
		{"taken down", 451, "0 <different@test>"},
		{"missing success echo", 223, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			s.SetFault(func(cmd, arg string) nntptest.Fault {
				if cmd == "STAT" && arg == "asked@test" {
					return nntptest.Fault{Code: tc.code, Text: tc.text}
				}
				return nntptest.Fault{}
			})
			ctx := context.Background()
			pipelined := dialServer(t, s)
			got, err := pipelined.StatMany(ctx, []string{"asked@test", "second@test"})
			if err == nil || len(got) != 0 || !pipelined.Broken() {
				t.Fatalf("pipelined STAT = (%v, %v), broken=%v", got, err, pipelined.Broken())
			}
			sequential := dialServer(t, s)
			if _, err := sequential.Stat(ctx, "asked@test"); err == nil || !sequential.Broken() {
				t.Fatalf("sequential STAT error = %v, broken=%v", err, sequential.Broken())
			}
		})
	}
}
