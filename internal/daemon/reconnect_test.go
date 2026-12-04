package daemon

import (
	"context"
	"crypto/tls"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dpellerin/lanclip/internal/config"
	"github.com/dpellerin/lanclip/internal/discovery"
	"github.com/dpellerin/lanclip/internal/identity"
	"github.com/dpellerin/lanclip/internal/pairing"
	"github.com/dpellerin/lanclip/internal/protocol"
	"github.com/dpellerin/lanclip/internal/transport"
)

func firstDirectLANIP(t *testing.T) net.IP {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("interfaces: %v", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil && discovery.IsDirectLANIP(ip4) {
				return ip4
			}
		}
	}
	t.Skip("no direct LAN IPv4 interface available")
	return nil
}

func makePairIdentities(t *testing.T) (dialerID, serverID *identity.Identity) {
	t.Helper()
	dir := t.TempDir()
	a, err := identity.LoadOrCreate(filepath.Join(dir, "a.pem"))
	if err != nil {
		t.Fatalf("load id a: %v", err)
	}
	b, err := identity.LoadOrCreate(filepath.Join(dir, "b.pem"))
	if err != nil {
		t.Fatalf("load id b: %v", err)
	}
	if a.ID < b.ID {
		return a, b
	}
	return b, a
}

func trustPair(t *testing.T, dialerID, serverID *identity.Identity) (*pairing.Store, *pairing.Store) {
	t.Helper()
	dir := t.TempDir()
	dialerStore, err := pairing.Load(filepath.Join(dir, "dialer_peers.json"))
	if err != nil {
		t.Fatalf("dialer store: %v", err)
	}
	serverStore, err := pairing.Load(filepath.Join(dir, "server_peers.json"))
	if err != nil {
		t.Fatalf("server store: %v", err)
	}
	p1, err := dialerStore.PutPending(pairing.Peer{ID: serverID.ID, Name: "peer-server", Fingerprint: serverID.Fingerprint(), ComparisonCode: "111-111"})
	if err != nil {
		t.Fatalf("put pending dialer: %v", err)
	}
	if err := dialerStore.Approve(serverID.ID, p1.ApprovalToken, serverID.Fingerprint(), "111-111"); err != nil {
		t.Fatalf("approve dialer: %v", err)
	}
	p2, err := serverStore.PutPending(pairing.Peer{ID: dialerID.ID, Name: "dialer", Fingerprint: dialerID.Fingerprint(), ComparisonCode: "111-111"})
	if err != nil {
		t.Fatalf("put pending server: %v", err)
	}
	if err := serverStore.Approve(dialerID.ID, p2.ApprovalToken, dialerID.Fingerprint(), "111-111"); err != nil {
		t.Fatalf("approve server: %v", err)
	}
	return dialerStore, serverStore
}

func startPeerServer(t *testing.T, ip net.IP, serverID *identity.Identity, serverStore *pairing.Store, onConn func(*tls.Conn)) (string, func()) {
	t.Helper()
	tlsCfg, err := transport.ServerConfig(serverID, serverStore)
	if err != nil {
		t.Fatalf("server tls config: %v", err)
	}
	base, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := tls.NewListener(base, tlsCfg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(tc *tls.Conn) {
				defer tc.Close()
				if err := tc.Handshake(); err != nil {
					return
				}
				m, err := protocol.Read(tc, 16<<10)
				if err != nil || m.Type != "hello" {
					return
				}
				if err := protocol.Write(tc, protocol.Message{Type: "hello", DeviceID: serverID.ID, Name: "peer-server"}, 16<<10); err != nil {
					return
				}
				onConn(tc)
			}(c.(*tls.Conn))
		}
	}()
	return base.Addr().String(), func() {
		_ = ln.Close()
		<-done
	}
}

func TestReconnectAfterDisconnectWhenMDNSStale(t *testing.T) {
	lanIP := firstDirectLANIP(t)
	dialerID, serverID := makePairIdentities(t)
	dialerStore, serverStore := trustPair(t, dialerID, serverID)

	var connCount atomic.Int32
	dropFirst := make(chan struct{})
	firstConnected := make(chan struct{})
	secondConnected := make(chan struct{})

	addr, stopServer := startPeerServer(t, lanIP, serverID, serverStore, func(tc *tls.Conn) {
		n := connCount.Add(1)
		if n == 1 {
			close(firstConnected)
			<-dropFirst
			_ = tc.Close()
			return
		}
		if n == 2 {
			close(secondConnected)
			time.Sleep(2 * time.Second)
		}
	})
	defer stopServer()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	disc, err := discovery.New(dialerID.ID, "dialer", dialerID.ShortFingerprint(), "darwin", "_lanclip._tcp", 24872)
	if err != nil {
		t.Fatalf("discovery.New: %v", err)
	}
	defer disc.Close()

	cfg := config.Default()
	cfg.Name = "dialer"
	d := &Daemon{
		cfg:        cfg,
		id:         dialerID,
		store:      dialerStore,
		disc:       disc,
		ctx:        ctx,
		cancel:     cancel,
		conns:      map[string]*peerConn{},
		stats:      map[string]Stats{},
		connecting: map[string]bool{},
		clipWrites: make(chan inboundClipboard, 1),
		handshakes: make(chan struct{}, maxConcurrentHandshakes),
		pairRates:  map[string]pairRate{},
	}

	disc.ObserveForTest(discovery.Peer{
		ID:          serverID.ID,
		Name:        "peer-server",
		Fingerprint: serverID.ShortFingerprint(),
		Addresses:   []string{addr},
		LastSeen:    time.Now(),
	})

	go d.connectLoop()

	select {
	case <-firstConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial connection")
	}

	// Simulate mDNS entry expiring (>45s TTL) while connected.
	disc.ObserveForTest(discovery.Peer{
		ID:          serverID.ID,
		Name:        "peer-server",
		Fingerprint: serverID.ShortFingerprint(),
		Addresses:   []string{addr},
		LastSeen:    time.Now().Add(-time.Minute),
	})

	close(dropFirst)

	select {
	case <-secondConnected:
	case <-time.After(3 * time.Second):
		t.Fatalf("did not reconnect after disconnect when mDNS entry expired (connCount=%d)", connCount.Load())
	}
}

func TestReconnectWhenFirstDiscoveredAddressUnreachable(t *testing.T) {
	lanIP := firstDirectLANIP(t)
	dialerID, serverID := makePairIdentities(t)
	dialerStore, serverStore := trustPair(t, dialerID, serverID)

	connected := make(chan struct{})
	addr, stopServer := startPeerServer(t, lanIP, serverID, serverStore, func(tc *tls.Conn) {
		select {
		case <-connected:
		default:
			close(connected)
		}
		time.Sleep(2 * time.Second)
	})
	defer stopServer()

	deadLn, err := net.Listen("tcp", net.JoinHostPort(lanIP.String(), "0"))
	if err != nil {
		t.Fatalf("dead listen: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	disc, err := discovery.New(dialerID.ID, "dialer", dialerID.ShortFingerprint(), "darwin", "_lanclip._tcp", 24872)
	if err != nil {
		t.Fatalf("discovery.New: %v", err)
	}
	defer disc.Close()

	cfg := config.Default()
	cfg.Name = "dialer"
	d := &Daemon{
		cfg:        cfg,
		id:         dialerID,
		store:      dialerStore,
		disc:       disc,
		ctx:        ctx,
		cancel:     cancel,
		conns:      map[string]*peerConn{},
		stats:      map[string]Stats{},
		connecting: map[string]bool{},
		clipWrites: make(chan inboundClipboard, 1),
		handshakes: make(chan struct{}, maxConcurrentHandshakes),
		pairRates:  map[string]pairRate{},
	}

	disc.ObserveForTest(discovery.Peer{
		ID:          serverID.ID,
		Name:        "peer-server",
		Fingerprint: serverID.ShortFingerprint(),
		Addresses:   []string{deadAddr, addr},
		LastSeen:    time.Now(),
	})

	go d.connectLoop()

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatalf("did not fall back to second discovered address (dead=%s, live=%s)", deadAddr, addr)
	}
}
