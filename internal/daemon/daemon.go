package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dpellerin/lanclip/internal/clipboard"
	"github.com/dpellerin/lanclip/internal/config"
	"github.com/dpellerin/lanclip/internal/control"
	"github.com/dpellerin/lanclip/internal/discovery"
	"github.com/dpellerin/lanclip/internal/identity"
	"github.com/dpellerin/lanclip/internal/pairing"
	"github.com/dpellerin/lanclip/internal/protocol"
	syncer "github.com/dpellerin/lanclip/internal/sync"
	"github.com/dpellerin/lanclip/internal/transport"
)

type Stats struct {
	Connected     bool      `json:"connected"`
	Address       string    `json:"address,omitempty"`
	LastSent      time.Time `json:"last_sent,omitempty"`
	SentBytes     int       `json:"sent_bytes,omitempty"`
	LastReceived  time.Time `json:"last_received,omitempty"`
	ReceivedBytes int       `json:"received_bytes,omitempty"`
	Reconnects    int       `json:"reconnects"`
	LastError     string    `json:"last_error,omitempty"`
}
type Status struct {
	Version     string           `json:"version"`
	Uptime      string           `json:"uptime"`
	Name        string           `json:"name"`
	DeviceID    string           `json:"device_id"`
	Fingerprint string           `json:"fingerprint"`
	Clipboard   clipboard.Health `json:"clipboard"`
	Discovery   map[string]any   `json:"discovery"`
	Peers       []PeerStatus     `json:"peers"`
}
type PeerStatus struct {
	pairing.Peer
	Addresses []string `json:"addresses,omitempty"`
	Stats     Stats    `json:"connection"`
}
type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type peerConn struct {
	id       string
	conn     *tls.Conn
	write    sync.Mutex
	outbound bool
	out      chan protocol.Message
	done     chan struct{}
	doneOnce sync.Once
}
type inboundClipboard struct {
	peerID, eventID, text string
}
type pairRate struct {
	window time.Time
	count  int
}
type Daemon struct {
	cfg        config.Config
	paths      config.Paths
	id         *identity.Identity
	store      *pairing.Store
	clip       clipboard.Adapter
	disc       *discovery.Service
	started    time.Time
	version    string
	ctx        context.Context
	cancel     context.CancelFunc
	listener   net.Listener
	ctl        *control.Server
	suppress   *syncer.Suppressor
	mu         sync.RWMutex
	conns      map[string]*peerConn
	stats      map[string]Stats
	connecting map[string]bool
	clipWrites chan inboundClipboard
	handshakes chan struct{}
	pairMu     sync.Mutex
	pairRates  map[string]pairRate
	pairGlobal pairRate
}

const (
	maxConcurrentHandshakes     = 32
	maxPairAttemptsPerMinute    = 10
	maxGlobalPairAttempts       = 64
	maxPairRateEntries          = 256
	maxClipboardFramesPerSecond = 30
)

func New(cfg config.Config, paths config.Paths, id *identity.Identity, store *pairing.Store, version string) (*Daemon, error) {
	d := &Daemon{cfg: cfg, paths: paths, id: id, store: store, version: version, started: time.Now(), clip: clipboard.New(cfg.MaxClipboardBytes), suppress: syncer.NewSuppressor(5 * time.Second), conns: map[string]*peerConn{}, stats: map[string]Stats{}, connecting: map[string]bool{}, clipWrites: make(chan inboundClipboard, 1), handshakes: make(chan struct{}, maxConcurrentHandshakes), pairRates: map[string]pairRate{}}
	return d, nil
}

func (d *Daemon) Run(parent context.Context) error {
	d.ctx, d.cancel = context.WithCancel(parent)
	tlsCfg, err := transport.ServerConfig(d.id, d.store)
	if err != nil {
		return err
	}
	base, err := net.Listen("tcp", fmt.Sprintf(":%d", d.cfg.ListenPort))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	d.listener = tls.NewListener(base, tlsCfg)
	osName := runtime.GOOS
	d.disc, err = discovery.New(d.id.ID, d.cfg.Name, d.id.ShortFingerprint(), osName, d.cfg.ServiceType, d.cfg.ListenPort)
	if err != nil {
		d.listener.Close()
		return fmt.Errorf("discovery: %w", err)
	}
	events, err := d.clip.Start(d.ctx)
	if err != nil {
		d.disc.Close()
		d.listener.Close()
		return fmt.Errorf("clipboard: %w", err)
	}
	d.ctl, err = control.Listen(d.paths.Socket, d.handleControl)
	if err != nil {
		d.clip.Close()
		d.disc.Close()
		d.listener.Close()
		return fmt.Errorf("control: %w", err)
	}
	slog.Info("daemon started", "device", d.cfg.Name, "id", short(d.id.ID), "port", d.cfg.ListenPort)
	go d.disc.Run(d.ctx)
	go d.acceptLoop()
	go d.localLoop(events)
	go d.clipboardWriteLoop()
	go d.connectLoop()
	<-d.ctx.Done()
	slog.Info("daemon stopping", "device", d.cfg.Name, "id", short(d.id.ID))
	d.close()
	return nil
}

func (d *Daemon) close() {
	if d.ctl != nil {
		_ = d.ctl.Close()
	}
	if d.listener != nil {
		_ = d.listener.Close()
	}
	if d.disc != nil {
		_ = d.disc.Close()
	}
	if d.clip != nil {
		_ = d.clip.Close()
	}
	d.mu.Lock()
	for _, c := range d.conns {
		_ = c.conn.Close()
	}
	d.conns = map[string]*peerConn{}
	d.mu.Unlock()
}

func (d *Daemon) acceptLoop() {
	for {
		c, err := d.listener.Accept()
		if err != nil {
			if d.ctx.Err() == nil {
				slog.Warn("accept failed", "error", err)
			}
			return
		}
		remote, ok := c.RemoteAddr().(*net.TCPAddr)
		if !ok || !discovery.IsDirectLANIP(remote.IP) {
			slog.Warn("rejected connection outside directly connected LAN")
			_ = c.Close()
			continue
		}
		select {
		case d.handshakes <- struct{}{}:
			go func() {
				_ = d.handleTLS(c.(*tls.Conn), false, func() { <-d.handshakes })
			}()
		default:
			slog.Warn("rejected inbound connection: max concurrent handshakes reached", "address", c.RemoteAddr().String())
			_ = c.Close()
		}
	}
}
func (d *Daemon) handleTLS(c *tls.Conn, outbound bool, handshakeDone func()) error {
	defer func() {
		if handshakeDone != nil {
			handshakeDone()
		}
	}()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		c.Close()
		return err
	}
	if err := c.HandshakeContext(d.ctx); err != nil {
		if outbound {
			slog.Debug("outbound TLS handshake failed", "address", c.RemoteAddr().String(), "error", safeError(err))
		} else {
			slog.Debug("TLS handshake rejected", "address", c.RemoteAddr().String(), "error", safeError(err))
		}
		c.Close()
		return err
	}
	if handshakeDone != nil {
		handshakeDone()
		handshakeDone = nil
	}
	_ = c.SetDeadline(time.Time{})
	switch c.ConnectionState().NegotiatedProtocol {
	case transport.ALPNPair:
		d.handleIncomingPair(c)
		return nil
	case transport.ALPNSync:
		return d.handleSync(c, outbound)
	default:
		err := fmt.Errorf("unsupported negotiated protocol %q", c.ConnectionState().NegotiatedProtocol)
		slog.Warn("closing connection with unsupported protocol", "direction", directionLabel(outbound), "address", c.RemoteAddr().String(), "protocol", c.ConnectionState().NegotiatedProtocol)
		c.Close()
		return err
	}
}

func (d *Daemon) handleIncomingPair(c *tls.Conn) {
	defer c.Close()
	if !d.allowPairAttempt(c.RemoteAddr()) {
		slog.Debug("pairing request rate limited", "address", c.RemoteAddr().String())
		return
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	m, err := protocol.Read(c, 16<<10)
	if err != nil || m.Type != "pair_offer" {
		return
	}
	peerCert := c.ConnectionState().PeerCertificates[0]
	actual := identity.Fingerprint(peerCert.Raw)
	name := pairing.NormalizeDeviceName(m.Name)
	if !identity.ValidUUID(m.DeviceID) || name == "" || m.Nonce == "" || m.Fingerprint != actual || !ValidateCertificateIdentity(peerCert, m.DeviceID) {
		return
	}
	nonce, err := pairing.RandomNonce()
	if err != nil {
		return
	}
	code := pairing.ComparisonCode(d.id.ID, d.id.Fingerprint(), nonce, m.DeviceID, actual, m.Nonce)
	pending, err := d.store.PutPending(pairing.Peer{ID: m.DeviceID, Name: name, Fingerprint: actual, ComparisonCode: code})
	if err != nil {
		return
	}
	_ = protocol.Write(c, protocol.Message{Type: "pair_answer", DeviceID: d.id.ID, Name: d.cfg.Name, Nonce: nonce, Fingerprint: d.id.Fingerprint()}, 16<<10)
	slog.Info("pairing request pending approval", "peer", pending.Name, "id", short(m.DeviceID))
}

func (d *Daemon) allowPairAttempt(addr net.Addr) bool {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	host = pairRateKey(host)
	now := time.Now()
	d.pairMu.Lock()
	defer d.pairMu.Unlock()
	if d.pairGlobal.window.IsZero() || now.Sub(d.pairGlobal.window) >= time.Minute {
		d.pairGlobal = pairRate{window: now}
	}
	for source, rate := range d.pairRates {
		if now.Sub(rate.window) >= time.Minute {
			delete(d.pairRates, source)
		}
	}
	rate := d.pairRates[host]
	if rate.window.IsZero() && len(d.pairRates) >= maxPairRateEntries {
		return false
	}
	if rate.window.IsZero() || now.Sub(rate.window) >= time.Minute {
		rate = pairRate{window: now}
	}
	if rate.count >= maxPairAttemptsPerMinute {
		return false
	}
	if d.pairGlobal.count >= maxGlobalPairAttempts {
		return false
	}
	rate.count++
	d.pairRates[host] = rate
	d.pairGlobal.count++
	return true
}

func pairRateKey(host string) string {
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	// A single host can cheaply rotate IPv6 interface addresses. Grouping by
	// /64 prevents that from bypassing the per-source limiter on a LAN.
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func (d *Daemon) pair(ctx context.Context, query string) (pairing.Peer, error) {
	p, ok := d.disc.Find(query)
	if !ok {
		return pairing.Peer{}, fmt.Errorf("peer %q is not currently discovered", query)
	}
	endpoint, err := p.Endpoint()
	if err != nil {
		return pairing.Peer{}, err
	}
	cfg, err := transport.ClientConfig(d.id, d.store, transport.ALPNPair, p.Fingerprint)
	if err != nil {
		return pairing.Peer{}, err
	}
	dialer := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 5 * time.Second}}
	raw, err := dialer.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return pairing.Peer{}, err
	}
	c := raw.(*tls.Conn)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	nonce, err := pairing.RandomNonce()
	if err != nil {
		return pairing.Peer{}, err
	}
	if err = protocol.Write(c, protocol.Message{Type: "pair_offer", DeviceID: d.id.ID, Name: d.cfg.Name, Nonce: nonce, Fingerprint: d.id.Fingerprint()}, 16<<10); err != nil {
		return pairing.Peer{}, err
	}
	m, err := protocol.Read(c, 16<<10)
	if err != nil {
		return pairing.Peer{}, err
	}
	peerCert := c.ConnectionState().PeerCertificates[0]
	actual := identity.Fingerprint(peerCert.Raw)
	name := pairing.NormalizeDeviceName(m.Name)
	if m.Type != "pair_answer" || !identity.ValidUUID(m.DeviceID) || m.DeviceID != p.ID || m.Fingerprint != actual || !strings.HasPrefix(actual, p.Fingerprint) || name == "" || m.Nonce == "" || !ValidateCertificateIdentity(peerCert, m.DeviceID) {
		return pairing.Peer{}, errors.New("invalid pairing response")
	}
	code := pairing.ComparisonCode(d.id.ID, d.id.Fingerprint(), nonce, m.DeviceID, m.Fingerprint, m.Nonce)
	peer, err := d.store.PutPending(pairing.Peer{ID: m.DeviceID, Name: name, Fingerprint: actual, ComparisonCode: code})
	if err != nil {
		return pairing.Peer{}, err
	}
	return peer, nil
}

type dialState struct {
	backoff   *transport.Backoff
	lastError string
	failures  int
}

const minHealthySession = 5 * time.Second

func (d *Daemon) connectLoop() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	states := map[string]*dialState{}
	getState := func(id string) *dialState {
		st := states[id]
		if st == nil {
			st = &dialState{backoff: &transport.Backoff{}}
			states[id] = st
		}
		return st
	}
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-tick.C:
			seen := map[string]bool{}
			for _, dp := range d.disc.Peers() {
				seen[dp.ID] = true
				tp, ok := d.store.Get(dp.ID)
				if !ok || tp.State != pairing.Trusted || d.id.ID >= dp.ID || d.connected(dp.ID) || !d.beginConnect(dp.ID) {
					continue
				}
				endpoints := appendUniqueEndpoints(dp.Endpoints(), d.lastKnownEndpoint(dp.ID))
				if len(endpoints) == 0 {
					d.endConnect(dp.ID)
					continue
				}
				st := getState(dp.ID)
				go d.attemptConnect(dp, tp, endpoints, "mdns", st)
			}
			// Fall back to last-known LAN address and manual hostname hints when
			// mDNS discovery is temporarily stale or unavailable. Pinned
			// certificate and hello identity checks still enforce peer trust.
			for _, tp := range d.store.List() {
				if tp.State != pairing.Trusted || d.id.ID >= tp.ID || seen[tp.ID] || d.connected(tp.ID) || !d.beginConnect(tp.ID) {
					continue
				}
				source := "last_known"
				lastEP := d.lastKnownEndpoint(tp.ID)
				manualEPs := d.manualEndpoints()
				if lastEP == "" && len(manualEPs) > 0 {
					source = "manual"
				}
				endpoints := appendUniqueEndpoints(nil, lastEP)
				endpoints = appendUniqueEndpoints(endpoints, manualEPs...)
				if len(endpoints) == 0 {
					d.endConnect(tp.ID)
					continue
				}
				st := getState(tp.ID)
				dp := discovery.Peer{ID: tp.ID, Name: tp.Name, Fingerprint: tp.Fingerprint}
				go d.attemptConnect(dp, tp, endpoints, source, st)
			}
		}
	}
}

func (d *Daemon) attemptConnect(dp discovery.Peer, tp pairing.Peer, endpoints []string, source string, st *dialState) {
	defer d.endConnect(tp.ID)
	var lastErr error
	for _, endpoint := range endpoints {
		started := time.Now()
		err := d.dialSync(dp, tp, endpoint)
		if err == nil {
			// Connection was established and later ended cleanly.
			if time.Since(started) >= minHealthySession {
				st.backoff.Reset()
				st.failures = 0
				st.lastError = ""
				return
			}
			lastErr = errors.New("connection closed immediately")
			continue
		}
		lastErr = err
		if d.ctx.Err() != nil {
			return
		}
		// If the session stayed up long enough to be considered healthy before
		// disconnecting with an error, reset backoff so reconnect is immediate.
		if time.Since(started) >= minHealthySession {
			st.backoff.Reset()
			st.failures = 0
			st.lastError = ""
			return
		}
	}
	if d.ctx.Err() != nil {
		return
	}
	d.recordError(tp.ID, lastErr)
	wait := st.backoff.Next()
	errText := safeError(lastErr)
	st.failures++
	if st.failures == 1 || errText != st.lastError || st.failures%30 == 0 {
		slog.Warn("peer reconnect failed", "peer", tp.Name, "id", short(tp.ID), "source", source, "endpoints", endpoints, "attempt", st.failures, "retry_in", wait.Round(time.Millisecond).String(), "error", errText)
	} else {
		slog.Debug("peer reconnect failed", "peer", tp.Name, "id", short(tp.ID), "source", source, "endpoints", endpoints, "attempt", st.failures, "retry_in", wait.Round(time.Millisecond).String(), "error", errText)
	}
	st.lastError = errText
	_ = transport.Sleep(d.ctx, wait)
}

func (d *Daemon) lastKnownEndpoint(id string) string {
	d.mu.RLock()
	addr := d.stats[id].Address
	d.mu.RUnlock()
	if addr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil || !discovery.IsDirectLANIP(ip) {
		return ""
	}
	return addr
}

func appendUniqueEndpoints(base []string, extra ...string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, ep := range base {
		if ep == "" || seen[ep] {
			continue
		}
		seen[ep] = true
		out = append(out, ep)
	}
	for _, ep := range extra {
		if ep == "" || seen[ep] {
			continue
		}
		seen[ep] = true
		out = append(out, ep)
	}
	return out
}
func (d *Daemon) beginConnect(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.connecting[id] {
		return false
	}
	d.connecting[id] = true
	return true
}
func (d *Daemon) endConnect(id string) { d.mu.Lock(); delete(d.connecting, id); d.mu.Unlock() }
func (d *Daemon) manualEndpoints() []string {
	var out []string
	for _, host := range d.cfg.ManualPeers {
		port := d.cfg.ListenPort
		if parsedHost, parsedPort, err := net.SplitHostPort(host); err == nil {
			host = parsedHost
			if _, err := fmt.Sscan(parsedPort, &port); err != nil || port < 1 || port > 65535 {
				continue
			}
		}
		resolved, err := ResolveManualPeer(host, port)
		if err == nil {
			out = append(out, resolved...)
		}
	}
	return out
}
func (d *Daemon) dialSync(dp discovery.Peer, tp pairing.Peer, endpoint string) error {
	cfg, err := transport.ClientConfig(d.id, d.store, transport.ALPNSync, tp.Fingerprint)
	if err != nil {
		return err
	}
	raw, err := (&tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 5 * time.Second}}).DialContext(d.ctx, "tcp", endpoint)
	if err != nil {
		return err
	}
	return d.handleTLS(raw.(*tls.Conn), true, nil)
}

func (d *Daemon) handleSync(c *tls.Conn, outbound bool) error {
	defer c.Close()
	dir := directionLabel(outbound)
	remoteAddr := c.RemoteAddr().String()
	fp := identity.Fingerprint(c.ConnectionState().PeerCertificates[0].Raw)
	trusted, ok := d.store.TrustedFingerprint(fp)
	if !ok {
		err := errors.New("untrusted peer fingerprint")
		slog.Warn("sync handshake rejected", "direction", dir, "address", remoteAddr, "stage", "trust", "error", err)
		return err
	}
	if outbound {
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := protocol.Write(c, protocol.Message{Type: "hello", DeviceID: d.id.ID, Name: d.cfg.Name}, 16<<10); err != nil {
			slog.Warn("sync handshake failed", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr, "stage", "hello_write", "error", safeError(err))
			return err
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	m, err := protocol.Read(c, 16<<10)
	if err != nil {
		slog.Warn("sync handshake failed", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr, "stage", "hello_read", "error", safeError(err))
		return err
	}
	if m.Type != "hello" || m.DeviceID != trusted.ID {
		err := fmt.Errorf("unexpected hello message (type=%q)", m.Type)
		slog.Warn("sync handshake rejected", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr, "stage", "hello_verify", "error", err)
		return err
	}
	peerName := pairing.NormalizeDeviceName(m.Name)
	if peerName != "" && peerName != trusted.Name {
		if err := d.store.UpdateName(trusted.ID, peerName); err == nil {
			trusted.Name = peerName
		}
	}
	if !outbound {
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err = protocol.Write(c, protocol.Message{Type: "hello", DeviceID: d.id.ID, Name: d.cfg.Name}, 16<<10); err != nil {
			slog.Warn("sync handshake failed", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr, "stage", "hello_write", "error", safeError(err))
			return err
		}
	}
	// Stable UUID connection ownership: smaller ID must be the dialer.
	if outbound != (d.id.ID < trusted.ID) {
		err := errors.New("connection ownership mismatch")
		slog.Debug("sync connection closed due to ownership tie-breaker", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr)
		return err
	}
	pc := &peerConn{id: trusted.ID, conn: c, outbound: outbound, out: make(chan protocol.Message, 1), done: make(chan struct{})}
	if !d.register(pc) {
		return errors.New("failed to register peer connection")
	}
	defer d.unregister(pc)
	connectedAt := time.Now()
	slog.Info("peer connected", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr)
	go d.writeLoop(pc)
	err = d.readLoop(pc)
	reason := "eof"
	if err != nil && !errors.Is(err, io.EOF) {
		reason = safeError(err)
	}
	slog.Info("peer disconnected", "direction", dir, "peer", trusted.Name, "id", short(trusted.ID), "address", remoteAddr, "duration", time.Since(connectedAt).Round(time.Millisecond).String(), "reason", reason)
	return err
}
func (d *Daemon) register(pc *peerConn) bool {
	if pc.out == nil {
		pc.out = make(chan protocol.Message, 1)
	}
	if pc.done == nil {
		pc.done = make(chan struct{})
	}
	d.mu.Lock()
	old := d.conns[pc.id]
	if old == pc {
		d.mu.Unlock()
		return false
	}
	// Connection ownership has already been validated, so a second connection
	// for the same peer is a fresher replacement for a possibly half-open socket.
	// Install it before closing the old one; the old read loop's unregister then
	// observes that it no longer owns the map entry.
	d.conns[pc.id] = pc
	s := d.stats[pc.id]
	s.Connected = true
	s.Address = pc.conn.RemoteAddr().String()
	s.Reconnects++
	s.LastError = ""
	d.stats[pc.id] = s
	d.mu.Unlock()
	if old != nil && old.conn != nil {
		slog.Info("peer connection replaced", "id", short(pc.id), "old_address", old.conn.RemoteAddr().String(), "new_address", pc.conn.RemoteAddr().String())
		_ = old.conn.Close()
	}
	return true
}
func (d *Daemon) unregister(pc *peerConn) {
	pc.doneOnce.Do(func() { close(pc.done) })
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conns[pc.id] == pc {
		delete(d.conns, pc.id)
		s := d.stats[pc.id]
		s.Connected = false
		d.stats[pc.id] = s
	}
}
func (d *Daemon) connected(id string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.conns[id] != nil
}
func (d *Daemon) readLoop(pc *peerConn) error {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	errs := make(chan error, 1)
	go func() {
		clipboardWindow := time.Now()
		clipboardCount := 0
		for {
			_ = pc.conn.SetReadDeadline(time.Now().Add(45 * time.Second))
			m, err := protocol.Read(pc.conn, protocol.DefaultMaxFrame)
			if err != nil {
				errs <- err
				return
			}
			switch m.Type {
			case "clipboard":
				if m.Text == "" || m.MIME != "text/plain;charset=utf-8" || len(m.Text) > d.cfg.MaxClipboardBytes {
					continue
				}
				now := time.Now()
				if now.Sub(clipboardWindow) >= time.Second {
					clipboardWindow, clipboardCount = now, 0
				}
				clipboardCount++
				if clipboardCount > maxClipboardFramesPerSecond {
					errs <- errors.New("peer exceeded clipboard update rate")
					return
				}
				d.enqueueClipboard(inboundClipboard{peerID: pc.id, eventID: m.EventID, text: m.Text})
			case "ping":
				if err := d.send(pc, protocol.Message{Type: "pong", Nonce: m.Nonce}); err != nil {
					errs <- fmt.Errorf("pong write: %w", err)
					return
				}
			case "pong":
			default:
			}
		}
	}()
	for {
		select {
		case <-d.ctx.Done():
			return d.ctx.Err()
		case <-tick.C:
			nonce, _ := pairing.RandomNonce()
			if err := d.send(pc, protocol.Message{Type: "ping", Nonce: nonce}); err != nil {
				err = fmt.Errorf("ping write: %w", err)
				d.recordError(pc.id, err)
				return err
			}
		case err := <-errs:
			if !errors.Is(err, io.EOF) {
				d.recordError(pc.id, err)
			}
			return err
		}
	}
}

func (d *Daemon) localLoop(events <-chan clipboard.Event) {
	for {
		select {
		case <-d.ctx.Done():
			return
		case e, ok := <-events:
			if !ok {
				return
			}
			if e.Text == "" || len(e.Text) > d.cfg.MaxClipboardBytes {
				continue
			}
			if d.suppress.Consume([]byte(e.Text)) {
				continue
			}
			id, err := identity.UUID()
			if err != nil {
				continue
			}
			m := protocol.Message{Type: "clipboard", EventID: id, MIME: "text/plain;charset=utf-8", Text: e.Text}
			d.mu.RLock()
			conns := make([]*peerConn, 0, len(d.conns))
			for _, c := range d.conns {
				conns = append(conns, c)
			}
			d.mu.RUnlock()
			for _, c := range conns {
				d.enqueuePeer(c, m)
			}
		}
	}
}

func (d *Daemon) enqueuePeer(pc *peerConn, m protocol.Message) {
	select {
	case <-pc.done:
		return
	default:
	}
	select {
	case pc.out <- m:
		return
	default:
	}
	// Clipboard state is latest-value state. Replace an unsent update instead of
	// allowing a slow peer to block or grow an unbounded queue.
	select {
	case <-pc.out:
	default:
	}
	select {
	case pc.out <- m:
	case <-pc.done:
	}
}

func (d *Daemon) writeLoop(pc *peerConn) {
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-pc.done:
			return
		case m := <-pc.out:
			if err := d.send(pc, m); err != nil {
				d.recordError(pc.id, err)
				slog.Warn("peer write failed", "id", short(pc.id), "type", m.Type, "error", safeError(err))
				_ = pc.conn.Close()
				return
			}
			d.mu.Lock()
			s := d.stats[pc.id]
			s.LastSent = time.Now()
			s.SentBytes = len(m.Text)
			d.stats[pc.id] = s
			d.mu.Unlock()
		}
	}
}

func (d *Daemon) enqueueClipboard(next inboundClipboard) {
	select {
	case d.clipWrites <- next:
		return
	default:
	}
	select {
	case <-d.clipWrites:
	default:
	}
	select {
	case d.clipWrites <- next:
	case <-d.ctx.Done():
	}
}

func (d *Daemon) clipboardWriteLoop() {
	for {
		select {
		case <-d.ctx.Done():
			return
		case next := <-d.clipWrites:
			d.suppress.Add(next.eventID, []byte(next.text))
			ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
			err := d.clip.Write(ctx, next.text)
			cancel()
			if err != nil {
				d.suppress.Consume([]byte(next.text))
				d.recordError(next.peerID, err)
				continue
			}
			d.mu.Lock()
			s := d.stats[next.peerID]
			s.LastReceived = time.Now()
			s.ReceivedBytes = len(next.text)
			d.stats[next.peerID] = s
			d.mu.Unlock()
		}
	}
}
func (d *Daemon) send(pc *peerConn, m protocol.Message) error {
	pc.write.Lock()
	defer pc.write.Unlock()
	_ = pc.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return protocol.Write(pc.conn, m, protocol.DefaultMaxFrame)
}
func (d *Daemon) recordError(id string, err error) {
	d.mu.Lock()
	s := d.stats[id]
	s.LastError = safeError(err)
	d.stats[id] = s
	d.mu.Unlock()
}

func (d *Daemon) handleControl(ctx context.Context, r control.Request) control.Response {
	switch r.Command {
	case "clipboard-origin":
		return control.Response{OK: true, Data: d.clip.Remote()}
	case "status":
		return control.Response{OK: true, Data: d.status()}
	case "peers":
		return control.Response{OK: true, Data: d.peerStatuses()}
	case "pair":
		p, e := d.pair(ctx, r.Argument)
		if e != nil {
			return fail(e)
		}
		return control.Response{OK: true, Data: p}
	case "approve":
		return result(d.store.Approve(r.Argument, r.PairToken, r.Fingerprint, r.Code))
	case "reject":
		return result(d.store.Reject(r.Argument))
	case "unpair":
		id, _, e := d.store.Resolve(r.Argument, pairing.Trusted)
		if e != nil {
			return fail(e)
		}
		if c := d.getConn(id); c != nil {
			_ = c.conn.Close()
		}
		return result(d.store.Unpair(id))
	case "doctor":
		return control.Response{OK: true, Data: d.doctor()}
	default:
		return fail(fmt.Errorf("unknown command %q", r.Command))
	}
}
func (d *Daemon) getConn(id string) *peerConn { d.mu.RLock(); defer d.mu.RUnlock(); return d.conns[id] }
func (d *Daemon) status() Status {
	last, discErr := d.disc.Health()
	return Status{Version: d.version, Uptime: time.Since(d.started).Round(time.Second).String(), Name: d.cfg.Name, DeviceID: d.id.ID, Fingerprint: d.id.Fingerprint(), Clipboard: d.clip.Health(), Discovery: map[string]any{"last_browse": last, "last_error": discErr, "peers_seen": len(d.disc.Peers())}, Peers: d.peerStatuses()}
}
func (d *Daemon) peerStatuses() []PeerStatus {
	found := map[string]discovery.Peer{}
	for _, p := range d.disc.Peers() {
		found[p.ID] = p
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := []PeerStatus{}
	stored := map[string]bool{}
	for _, p := range d.store.List() {
		stored[p.ID] = true
		stats := d.stats[p.ID]
		if seen, ok := found[p.ID]; ok && seen.Fingerprint != "" && !strings.HasPrefix(p.Fingerprint, seen.Fingerprint) {
			stats.LastError = "discovered peer identity changed"
		}
		out = append(out, PeerStatus{Peer: p, Addresses: found[p.ID].Addresses, Stats: stats})
	}
	for id, seen := range found {
		if stored[id] {
			continue
		}
		out = append(out, PeerStatus{Peer: pairing.Peer{ID: id, Name: seen.Name, Fingerprint: seen.Fingerprint, State: pairing.State("unpaired")}, Addresses: seen.Addresses, Stats: d.stats[id]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
func (d *Daemon) doctor() []DoctorCheck {
	configOK := config.CheckPrivate(d.paths.Config) == nil
	identityOK := config.CheckPrivate(d.paths.Identity) == nil
	peersOK := config.CheckPrivate(d.paths.Peers) == nil
	clip := d.clip.Health()
	clipDetail := "watching for text changes"
	if !clip.Running {
		clipDetail = clip.LastError
		if clipDetail == "" {
			clipDetail = "watcher is not running"
		}
	}
	socketOK := fileMode(d.paths.Socket)&0077 == 0
	listenerOK := d.listener != nil
	checks := []DoctorCheck{
		{"config permissions", configOK, ternary(configOK, "private (0600)", "config file must be mode 0600")},
		{"identity permissions", identityOK, ternary(identityOK, "private (0600)", "identity file must be mode 0600")},
		{"peer store permissions", peersOK, ternary(peersOK, "private (0600)", "peer store must be mode 0600")},
		{"clipboard watcher", clip.Running, clipDetail},
		{"control socket", socketOK, ternary(socketOK, "user-only", "socket permissions are too broad")},
		{"listener port", listenerOK, ternary(listenerOK, fmt.Sprintf("listening on TCP %d", d.cfg.ListenPort), fmt.Sprintf("not listening on TCP %d", d.cfg.ListenPort))},
	}
	if runtime.GOOS == "linux" {
		_, wp := exec.LookPath("wl-paste")
		_, wc := exec.LookPath("wl-copy")
		toolsOK := wp == nil && wc == nil
		sessionOK := os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("XDG_RUNTIME_DIR") != ""
		checks = append(checks,
			DoctorCheck{"wl-clipboard", toolsOK, ternary(toolsOK, "wl-paste and wl-copy found", "install wl-paste and wl-copy")},
			DoctorCheck{"Wayland session", sessionOK, ternary(sessionOK, "session variables available", "WAYLAND_DISPLAY and XDG_RUNTIME_DIR are required")},
		)
	}
	last, e := d.disc.Health()
	trusted := 0
	for _, p := range d.store.List() {
		if p.State == pairing.Trusted {
			trusted++
		}
	}
	discovered := len(d.disc.Peers())
	checks = append(checks,
		DoctorCheck{"mDNS browse", e == "" && !last.IsZero(), ternary(e == "", fmt.Sprintf("last browse %s", last.Format(time.RFC3339)), e)},
		DoctorCheck{"peer discovery", discovered > 0, fmt.Sprintf("%d nearby %s found", discovered, ternary(discovered == 1, "device", "devices"))},
		DoctorCheck{"peer authentication", trusted > 0, fmt.Sprintf("%d paired %s", trusted, ternary(trusted == 1, "device", "devices"))},
	)
	return checks
}
func fileMode(p string) os.FileMode {
	st, e := os.Stat(p)
	if e != nil {
		return 0777
	}
	return st.Mode().Perm()
}
func result(err error) control.Response {
	if err != nil {
		return fail(err)
	}
	return control.Response{OK: true}
}
func fail(err error) control.Response { return control.Response{Error: safeError(err)} }
func safeError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
func directionLabel(outbound bool) string {
	if outbound {
		return "outbound"
	}
	return "inbound"
}
func ternary(ok bool, a, b string) string {
	if ok {
		return a
	}
	return b
}

// ValidateCertificateIdentity is exposed for focused security tests.
func ValidateCertificateIdentity(cert *x509.Certificate, id string) bool {
	return cert.Subject.CommonName == "lanclip:"+id
}

// ResolveManualPeer returns LAN endpoints for diagnostics and fallback dialing.
func ResolveManualPeer(host string, port int) ([]string, error) {
	ips, err := net.LookupIP(strings.TrimSpace(host))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if discovery.IsDirectLANIP(ip) {
			out = append(out, net.JoinHostPort(ip.String(), fmt.Sprint(port)))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("manual peer %q has no address on a directly connected LAN", host)
	}
	sort.Strings(out)
	return out, nil
}
