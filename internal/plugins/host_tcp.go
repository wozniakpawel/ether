package plugins

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const (
	maxTCPSockets      = 8
	maxTCPChunk        = 32 << 10
	maxTCPBytes        = 2 << 20
	maxTCPLifetime     = 20 * time.Second
	maxTCPIO           = 5 * time.Second
	tcpPermissionLabel = "This plugin can connect to servers you list"
)

var (
	errTCPArgument   = errors.New("invalid TCP arguments")
	errTCPConnection = errors.New("server connection failed")
	errTCPLimit      = errors.New("server connection limit reached")
)

type tcpScopeKey struct{}
type tcpScope struct {
	playback *byteSourceSession
	state    json.RawMessage
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	next     int
	dials    int
	bytes    int64
	sockets  map[int]*tcpSocket
}

func (s *tcpScope) closeAll() {
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.state)
	s.state = nil
	for id, socket := range s.sockets {
		socket.close()
		delete(s.sockets, id)
	}
}

type tcpSocket struct {
	conn                      net.Conn
	close                     func()
	address                   string
	ip                        netip.Addr
	tlsConfig                 *tls.Config
	encrypted                 bool
	expires                   time.Time
	readTimeout, writeTimeout time.Duration
	remaining                 int64
}

func tcpAddress(raw string) string {
	norm, err := NormalizeOperatorHost(raw)
	if err != nil {
		return ""
	}
	host, port, err := net.SplitHostPort(norm)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || n == 0 {
		return ""
	}
	return net.JoinHostPort(host, strconv.FormatUint(n, 10))
}

// Public names may be declared by a bundle. Local names and all IP literals
// belong in the owner's address list instead.
func manifestTCPAddress(raw string) string {
	address := tcpAddress(raw)
	host, _, _ := net.SplitHostPort(address)
	if IsLocalNetworkHost(host) || strings.HasSuffix(host, ".ts.net") ||
		strings.HasSuffix(host, ".tailscale.net") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localdomain") {
		return ""
	}
	return address
}

func declaresOperatorTCP(man Manifest) bool {
	return man.Ether != nil && man.Ether.Permissions.TCP != nil &&
		slices.Contains(man.Ether.Permissions.TCP.Destinations, OperatorNetworkEntry)
}

func operatorTCPApproved(granted []string, address string) bool {
	return slices.ContainsFunc(granted, func(raw string) bool { return tcpAddress(raw) == address })
}

func tcpPermissionLines(p *TCPPermission) []string {
	if p == nil {
		return nil
	}
	var lines []string
	for _, target := range p.Destinations {
		if target == OperatorNetworkEntry {
			lines = append(lines, tcpPermissionLabel, "May reach your network when you enter a server IP address and port")
		} else if manifestTCPAddress(target) == "" {
			lines = append(lines, "May reach on your network: "+target)
		} else {
			lines = append(lines, "Connects to "+target)
		}
	}
	if p.Playback {
		lines = append(lines, "Keeps approved server connections open while you watch")
	}
	if p.CASetting != "" {
		lines = append(lines, "Can use a certificate you provide in "+p.CASetting)
	}
	if p.InsecureSetting != "" {
		lines = append(lines, "Can skip checking a server’s identity if you turn on "+p.InsecureSetting)
	}
	return lines
}

func tcpTrustSettings(p *TCPPermission) (ca, insecure string) {
	if p != nil {
		return p.CASetting, p.InsecureSetting
	}
	return "", ""
}

func resetReboundTCPSettings(row settingsRow, old, next Manifest) {
	oldCA, oldInsecure := tcpTrustSettings(old.EffectiveEther().Permissions.TCP)
	nextCA, nextInsecure := tcpTrustSettings(next.EffectiveEther().Permissions.TCP)
	for _, pair := range [][2]string{{oldCA, nextCA}, {oldInsecure, nextInsecure}} {
		if previous, key := pair[0], pair[1]; key != "" && key != previous {
			delete(row.Settings, key)
			delete(row.Secrets, key)
		}
	}
}

func tcpPermissionIncreased(old, next *TCPPermission) bool {
	if next == nil {
		return false
	}
	if old == nil || (next.Playback && !old.Playback) || old.CASetting != next.CASetting || old.InsecureSetting != next.InsecureSetting {
		return true
	}
	for _, target := range next.Destinations {
		if !slices.Contains(old.Destinations, target) {
			return true
		}
	}
	return false
}

type tcpAccess struct {
	permission    *TCPPermission
	operatorHosts []string
}

func (a tcpAccess) allowsIP(address string, ip netip.Addr) bool {
	ip = ip.Unmap()
	host, port, _ := net.SplitHostPort(address)
	literal, _ := netip.ParseAddr(host)
	listedIP := slices.ContainsFunc(a.operatorHosts, func(raw string) bool {
		return tcpAddress(raw) == net.JoinHostPort(ip.String(), port)
	})
	return safefetch.PluginTCPIPAllowed(ip, listedIP, literal.Unmap() == ip)
}

func (h *host) tcpAccess(ctx context.Context, address string) (tcpAccess, error) {
	r, g, err := h.record(ctx)
	if err != nil {
		return tcpAccess{}, err
	}
	if r.Shadow || !h.m.effectiveRecord(r).Enabled || r.Manifest.Ether == nil ||
		r.Manifest.RuntimeKind() != "hosted" || g.revoked("network") || g.revoked("tcp") {
		return tcpAccess{}, ErrPermissionDenied
	}
	p := r.Manifest.Ether.Permissions.TCP
	if p == nil || address == "" || playbackSocketRevoked(ctx, g) {
		return tcpAccess{}, ErrPermissionDenied
	}
	host, port, _ := net.SplitHostPort(address)
	if h.m.checkIndexerNetwork(host, port) != nil {
		return tcpAccess{}, ErrPermissionDenied
	}
	access := tcpAccess{permission: p}
	if declaresOperatorTCP(r.Manifest) {
		access.operatorHosts = g.OperatorHosts
	}
	if operatorTCPApproved(access.operatorHosts, address) || slices.ContainsFunc(p.Destinations, func(raw string) bool { return manifestTCPAddress(raw) == address }) {
		return access, nil
	}
	if declaresOperatorTCP(r.Manifest) {
		h.m.noteBlockedOperatorHost(ctx, h.plugin, address)
	}
	return tcpAccess{}, ErrPermissionDenied
}

func (h *host) reserveTCPSocket(ctx context.Context) (func(), bool) {
	m := h.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || m.tcpConnections[h.plugin] >= maxTCPSockets {
		return nil, false
	}
	budget := m.tcpBudgetLocked(h.plugin)
	now := budget.second()
	dials, _ := budget.usage(now)
	if dials >= maxPluginTCPDials {
		return nil, false
	}
	budget.bucket(now).dials++
	if m.tcpConnections == nil {
		m.tcpConnections = make(map[string]int)
	}
	m.tcpConnections[h.plugin]++
	return func() {
		m.mu.Lock()
		m.tcpConnections[h.plugin]--
		if m.tcpConnections[h.plugin] == 0 {
			delete(m.tcpConnections, h.plugin)
		}
		m.mu.Unlock()
	}, true
}

func (h *host) dialTCP(ctx context.Context, scope *tcpScope, address string, implicitTLS bool) (any, error) {
	access, err := h.tcpAccess(ctx, address)
	if err != nil {
		return nil, err
	}
	if !scope.admits(access, address) {
		return nil, ErrPermissionDenied
	}
	release, ok := h.reserveTCPSocket(scope.ctx)
	if !ok {
		return nil, errTCPLimit
	}
	dialCtx, cancel := context.WithTimeout(ctx, maxTCPIO)
	defer cancel()
	conn, ip, cfg, err := h.openTCP(dialCtx, access, address)
	if err != nil {
		release()
		return nil, err
	}
	var once sync.Once
	closeSocket := func() { once.Do(func() { _ = conn.Close(); release() }) }
	var life context.Context
	var end context.CancelFunc
	if scope.playback == nil {
		life, end = context.WithTimeout(scope.ctx, maxTCPLifetime)
	} else {
		life, end = context.WithCancel(scope.ctx)
	}
	stop := context.AfterFunc(life, closeSocket)
	s := &tcpSocket{
		conn: conn, address: address, ip: ip, tlsConfig: cfg, remaining: maxTCPBytes,
		readTimeout: maxTCPIO, writeTimeout: maxTCPIO,
		close: func() { stop(); end(); closeSocket() },
	}
	s.expires, _ = life.Deadline()
	if scope.playback != nil {
		s.remaining = scope.playback.limit
	}
	if implicitTLS {
		if err := s.startTLS(dialCtx); err != nil {
			s.close()
			return nil, err
		}
	}
	if dialCtx.Err() != nil || life.Err() != nil {
		s.close()
		return nil, errTCPConnection
	}
	scope.next++
	scope.sockets[scope.next] = s
	return scope.next, nil
}

func (h *host) openTCP(ctx context.Context, access tcpAccess, address string) (net.Conn, netip.Addr, *tls.Config, error) {
	host, port, _ := net.SplitHostPort(address)
	p := access.permission
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if p.CASetting != "" || p.InsecureSetting != "" {
		row, err := h.m.store.requestSettings(ctx, h.plugin)
		if err != nil || validateTCPSettings(p, row.Schema) != nil {
			return nil, netip.Addr{}, nil, errTCPConnection
		}
		if p.InsecureSetting != "" {
			cfg.InsecureSkipVerify, _ = row.Settings[p.InsecureSetting].(bool)
		}
		if pem, _ := row.Settings[p.CASetting].(string); p.CASetting != "" && strings.TrimSpace(pem) != "" {
			if len(pem) > 64<<10 {
				return nil, netip.Addr{}, nil, errTCPArgument
			}
			cfg.RootCAs, err = x509.SystemCertPool()
			if err != nil || cfg.RootCAs == nil {
				cfg.RootCAs = x509.NewCertPool()
			}
			if !cfg.RootCAs.AppendCertsFromPEM([]byte(pem)) {
				return nil, netip.Addr{}, nil, errTCPArgument
			}
		}
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, netip.Addr{}, nil, errTCPConnection
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if !access.allowsIP(address, ip) ||
			h.m.checkIndexerNetwork(ip.String(), port) != nil {
			return nil, netip.Addr{}, nil, ErrPermissionDenied
		}
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		conn, err := dialPinnedTCP(ctx, address, ip)
		if err == nil {
			h.m.store.addLog(ctx, h.plugin, "info: Connected to "+address)
			return conn, ip, cfg, nil
		}
	}
	return nil, netip.Addr{}, nil, errTCPConnection
}

func dialPinnedTCP(ctx context.Context, address string, ip netip.Addr) (net.Conn, error) {
	_, port, _ := net.SplitHostPort(address)
	pinned := net.JoinHostPort(ip.String(), port)
	if !safefetch.IsPublicIP(ip) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", pinned)
	}
	return egress.DialPluginTCP(ctx, address, pinned)
}

func (s *tcpSocket) startTLS(ctx context.Context) error {
	if s.encrypted {
		return errTCPArgument
	}
	c := tls.Client(s.conn, s.tlsConfig)
	if err := c.HandshakeContext(ctx); err != nil {
		s.close()
		return errTCPConnection
	}
	s.conn, s.encrypted = c, true
	return nil
}

func tcpArg[T any](args []json.RawMessage, index int) (T, bool) {
	var value T
	ok := index < len(args) && string(args[index]) != "null" && json.Unmarshal(args[index], &value) == nil
	return value, ok
}

func (h *host) callTCP(ctx context.Context, scope *tcpScope, name string, args []json.RawMessage) (any, error) {
	if err := h.rejectReadOnlyTool(ctx, "connect to a server"); err != nil {
		return nil, err
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if ctx.Err() != nil || scope.ctx.Err() != nil {
		return nil, errTCPConnection
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(scope.ctx, cancel)
	defer cancel()
	defer stop()
	if name == "tcp.dial" {
		if scope.dials >= 16 {
			return nil, errTCPLimit
		}
		scope.dials++
		address, ok := tcpArg[string](args, 0)
		implicitTLS, valid := tcpArg[bool](args, 1)
		if !ok || !valid || tcpAddress(address) == "" {
			return nil, errTCPArgument
		}
		return h.dialTCP(ctx, scope, tcpAddress(address), implicitTLS)
	}
	id, ok := tcpArg[int](args, 0)
	s := scope.sockets[id]
	if !ok || s == nil {
		return nil, errTCPArgument
	}
	drop := func() {
		delete(scope.sockets, id)
		s.close()
	}
	if name == "tcp.close" {
		drop()
		return nil, nil
	}
	access, err := h.tcpAccess(ctx, s.address)
	if err != nil || !scope.admits(access, s.address) || !access.allowsIP(s.address, s.ip) {
		drop()
		return nil, ErrPermissionDenied
	}
	if scope.playback != nil {
		interrupt := context.AfterFunc(ctx, s.close)
		defer interrupt()
	}
	deadline, _ := ctx.Deadline()
	now := time.Now()
	_ = s.conn.SetReadDeadline(earliestTCPDeadline(now.Add(s.readTimeout), s.expires, deadline))
	_ = s.conn.SetWriteDeadline(earliestTCPDeadline(now.Add(s.writeTimeout), s.expires, deadline))
	switch name {
	case "tcp.startTLS":
		err := s.startTLS(ctx)
		if err != nil {
			drop()
		}
		return nil, err
	case "tcp.deadlines":
		readMs, readOK := tcpArg[int](args, 1)
		writeMs, writeOK := tcpArg[int](args, 2)
		if !readOK || !writeOK || readMs < 1 || writeMs < 1 || readMs > int(maxTCPIO.Milliseconds()) || writeMs > int(maxTCPIO.Milliseconds()) {
			return nil, errTCPArgument
		}
		s.readTimeout = time.Duration(readMs) * time.Millisecond
		s.writeTimeout = time.Duration(writeMs) * time.Millisecond
		return nil, nil
	case "tcp.read":
		size, ok := tcpArg[int](args, 1)
		if !ok || size < 1 || size > maxTCPChunk {
			return nil, errTCPArgument
		}
		if s.remaining == 0 || scope.bytesLeft() == 0 {
			drop()
			return nil, errTCPLimit
		}
		size, settle := h.reserveScopedTCPBytes(scope, int(min(int64(size), s.remaining, scope.bytesLeft())), 1)
		if settle == nil {
			drop()
			return nil, errTCPLimit
		}
		buf := make([]byte, size)
		n, err := s.conn.Read(buf)
		settle(n)
		s.remaining -= int64(n)
		scope.recordBytes(n)
		if err != nil && !errors.Is(err, io.EOF) {
			drop()
			return nil, errTCPConnection
		}
		return base64.StdEncoding.EncodeToString(buf[:n]), nil
	case "tcp.write":
		body, ok := tcpArg[string](args, 1)
		if !ok || len(body) > base64.StdEncoding.EncodedLen(maxTCPChunk) {
			return nil, errTCPArgument
		}
		buf, err := base64.StdEncoding.DecodeString(body)
		if err != nil || len(buf) > maxTCPChunk {
			return nil, errTCPArgument
		}
		if int64(len(buf)) > s.remaining || int64(len(buf)) > scope.bytesLeft() {
			drop()
			return nil, errTCPLimit
		}
		_, settle := h.reserveScopedTCPBytes(scope, len(buf), len(buf))
		if settle == nil {
			drop()
			return nil, errTCPLimit
		}
		n, err := s.conn.Write(buf)
		settle(n)
		s.remaining -= int64(n)
		scope.recordBytes(n)
		if err != nil || n != len(buf) {
			drop()
			return nil, errTCPConnection
		}
		return n, nil
	default:
		return nil, errTCPArgument
	}
}

func earliestTCPDeadline(a, b, c time.Time) time.Time {
	if !b.IsZero() && b.Before(a) {
		a = b
	}
	if !c.IsZero() && c.Before(a) {
		a = c
	}
	return a
}

func validateTCPSettings(p *TCPPermission, schema json.RawMessage) error {
	if p == nil || (p.CASetting == "" && p.InsecureSetting == "") {
		return nil
	}
	var doc map[string]any
	_ = json.Unmarshal(schema, &doc)
	var caFound, insecureFound bool
	caOK, insecureOK := true, true
	visitSettingsFields(doc, func(key string, field map[string]any) {
		kind, _ := field["kind"].(string)
		if key == p.CASetting {
			caFound = true
			text := kind == "text" || kind == "textarea" ||
				(kind == "" && field["type"] == "string" && field["format"] != "password")
			_, hasDefault := field["default"]
			caOK = caOK && text && !hasDefault
		}
		if key == p.InsecureSetting {
			boolean := kind == "bool" || (kind == "" && field["type"] == "boolean")
			insecureFound = true
			insecureOK = insecureOK && boolean && (field["default"] == nil || field["default"] == false)
		}
	})
	var problems []FieldError
	if p.CASetting != "" && (!caFound || !caOK) {
		problems = append(problems, FieldError{"ether.permissions.tcp.caSetting", "must name a text setting with no starting value for the certificate"})
	}
	if p.InsecureSetting != "" && (!insecureFound || !insecureOK) {
		problems = append(problems, FieldError{"ether.permissions.tcp.insecureSetting", "must name a switch that starts off"})
	}
	if len(problems) != 0 {
		return &ValidationError{problems}
	}
	return nil
}
