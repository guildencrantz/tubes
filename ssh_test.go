package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

// dummyAuthMethods stands in for real auth methods so Finalize doesn't fall
// through to DefaultSSHAuthMethods, which dials the SSH agent socket and
// calls log.Fatal (os.Exit) if one isn't available.
var dummyAuthMethods = []ssh.AuthMethod{nil}

func TestSSHFinalize(t *testing.T) {
	t.Run("defaults name from user and hostname", func(t *testing.T) {
		s := &SSH{User: "alice", Hostname: "example.com", AuthMethods: dummyAuthMethods}
		s.Finalize()

		if want := "alice@example.com"; s.Name != want {
			t.Errorf("Name = %q, want %q", s.Name, want)
		}
		if s.Port == nil || *s.Port != 22 {
			t.Errorf("Port = %v, want pointer to 22", s.Port)
		}
	})

	t.Run("includes port in default name when set", func(t *testing.T) {
		port := 2200
		s := &SSH{User: "alice", Hostname: "example.com", Port: &port, AuthMethods: dummyAuthMethods}
		s.Finalize()

		if want := "alice@example.com:2200"; s.Name != want {
			t.Errorf("Name = %q, want %q", s.Name, want)
		}
		if s.Port != &port {
			t.Error("Port should not be replaced when already set")
		}
	})

	t.Run("preserves already-set name and auth methods", func(t *testing.T) {
		s := &SSH{Name: "custom", User: "alice", Hostname: "example.com", AuthMethods: dummyAuthMethods}
		s.Finalize()

		if s.Name != "custom" {
			t.Errorf("Name = %q, want %q", s.Name, "custom")
		}
		if len(s.AuthMethods) != len(dummyAuthMethods) {
			t.Errorf("AuthMethods replaced unexpectedly: %v", s.AuthMethods)
		}
	})
}

// controllableSSHServer is an in-process SSH server whose active connections
// can be dropped, stalled (ignoring keepalives), or made to reject channels.
type controllableSSHServer struct {
	addr           string
	listener       net.Listener
	handshakes     atomic.Int32
	keepalives     atomic.Int32
	stallRequests  atomic.Bool
	rejectChannels atomic.Bool

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("creating signer: %v", err)
	}
	return signer
}

func startControllableSSHServer(t *testing.T, addr string, hostSigner ssh.Signer, clientPub ssh.PublicKey) *controllableSSHServer {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), clientPub.Marshal()) {
				return nil, fmt.Errorf("unauthorized key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(hostSigner)

	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listening on %s: %v", addr, err)
	}
	srv := &controllableSSHServer{
		addr:     l.Addr().String(),
		listener: l,
		conns:    make(map[net.Conn]struct{}),
	}

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns[c] = struct{}{}
			srv.mu.Unlock()

			go func(c net.Conn) {
				defer func() {
					srv.mu.Lock()
					delete(srv.conns, c)
					srv.mu.Unlock()
					c.Close() //nolint:errcheck // teardown
				}()

				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				srv.handshakes.Add(1)
				defer sc.Close() //nolint:errcheck // teardown

				go func() {
					for req := range reqs {
						if req.Type == "keepalive@openssh.com" {
							srv.keepalives.Add(1)
						}
						if srv.stallRequests.Load() {
							continue // drop reply without closing TCP
						}
						if req.WantReply {
							req.Reply(false, nil) //nolint:errcheck // best effort
						}
					}
				}()

				for newCh := range chans {
					if newCh.ChannelType() != "direct-tcpip" {
						newCh.Reject(ssh.UnknownChannelType, "unsupported channel") //nolint:errcheck // best effort
						continue
					}
					if srv.rejectChannels.Load() {
						newCh.Reject(ssh.ConnectionFailed, "target unavailable") //nolint:errcheck // best effort
						continue
					}
					go smokeForward(newCh)
				}
			}(c)
		}
	}()
	return srv
}

func (srv *controllableSSHServer) dropConnections() {
	srv.mu.Lock()
	conns := make([]net.Conn, 0, len(srv.conns))
	for c := range srv.conns {
		conns = append(conns, c)
	}
	srv.mu.Unlock()
	for _, c := range conns {
		c.Close() //nolint:errcheck // simulated disconnect
	}
}

func (srv *controllableSSHServer) close() {
	srv.listener.Close() //nolint:errcheck // teardown
	srv.dropConnections()
}

type reconnectFixture struct {
	ssh          *SSH
	srv          *controllableSSHServer
	hostSigner   ssh.Signer
	clientSigner ssh.Signer
	echoAddr     string
	echoPort     int
}

func newReconnectFixture(t *testing.T, addr string) *reconnectFixture {
	t.Helper()
	origPath := knownHostsPath
	knownHostsPath = filepath.Join(t.TempDir(), "known_hosts")
	t.Cleanup(func() { knownHostsPath = origPath })
	stubNotify(t)

	hostSigner, clientSigner := newTestSigner(t), newTestSigner(t)
	srv := startControllableSSHServer(t, addr, hostSigner, clientSigner.PublicKey())
	t.Cleanup(srv.close)

	echoAddr, closeEcho := newEchoServer(t)
	t.Cleanup(closeEcho)

	s := &SSH{
		User:        "tester",
		Hostname:    "127.0.0.1",
		Port:        IntPtr(parsePort(t, srv.addr)),
		AuthMethods: []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
	}
	s.Finalize()
	t.Cleanup(s.Close)

	return &reconnectFixture{
		ssh:          s,
		srv:          srv,
		hostSigner:   hostSigner,
		clientSigner: clientSigner,
		echoAddr:     echoAddr,
		echoPort:     parsePort(t, echoAddr),
	}
}

func (f *reconnectFixture) startTunnel(t *testing.T) string {
	t.Helper()
	port := freePort(t)
	tun := &Tunnel{Port: port, RemotePort: IntPtr(f.echoPort), SSH: f.ssh}
	tun.Finalize()
	go func() { _ = tun.Listen() }()
	t.Cleanup(tun.Close)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	waitForPort(t, addr)
	return addr
}

func parsePort(t *testing.T, addr string) int {
	t.Helper()
	p, err := strconv.Atoi(addr[strings.LastIndexByte(addr, ':')+1:])
	if err != nil {
		t.Fatalf("parsing port from %q: %v", addr, err)
	}
	return p
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func expectClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected connection to close, but read succeeded")
	}
}

func dialTunnel(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dialing %s: %v", addr, err)
	}
	t.Cleanup(func() { c.Close() }) //nolint:errcheck // teardown
	return c
}

func (f *reconnectFixture) client() *ssh.Client {
	c, _ := f.ssh.activeClient()
	return c
}

func TestSSHDisconnectRecovery(t *testing.T) {
	t.Run("tunnel reconnects after server disconnect", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		tunAddr := f.startTunnel(t)

		active := dialTunnel(t, tunAddr)
		echoRoundTrip(t, active)

		f.srv.dropConnections()
		waitUntil(t, "client cleared", func() bool { return f.client() == nil })
		expectClosed(t, active)

		echoRoundTrip(t, dialTunnel(t, tunAddr))
		if got := f.srv.handshakes.Load(); got != 2 {
			t.Errorf("handshakes = %d, want 2", got)
		}
	})

	t.Run("keepalive drops unresponsive peer and reconnects", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		f.ssh.keepaliveInterval = 50 * time.Millisecond
		f.ssh.keepaliveTimeout = 150 * time.Millisecond
		tunAddr := f.startTunnel(t)

		active := dialTunnel(t, tunAddr)
		echoRoundTrip(t, active)

		// Stop replying to keepalive requests without closing TCP.
		f.srv.stallRequests.Store(true)
		waitUntil(t, "keepalive timeout", func() bool { return f.client() == nil })
		expectClosed(t, active)

		// Server responds again; the same tunnel re-dials SSH on next use.
		f.srv.stallRequests.Store(false)
		echoRoundTrip(t, dialTunnel(t, tunAddr))
		if got := f.srv.handshakes.Load(); got != 2 {
			t.Errorf("handshakes = %d, want 2", got)
		}
	})

	t.Run("keepalive keeps healthy connection alive", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		f.ssh.keepaliveInterval = 20 * time.Millisecond
		f.ssh.keepaliveTimeout = time.Second

		if err := f.ssh.Connect(); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		initial := f.client()
		waitUntil(t, "3 keepalives", func() bool { return f.srv.keepalives.Load() >= 3 })

		if got := f.client(); got != initial {
			t.Fatalf("client changed across healthy keepalives: got %p, want %p", got, initial)
		}
		if got := f.srv.handshakes.Load(); got != 1 {
			t.Errorf("handshakes = %d, want 1", got)
		}
	})

	t.Run("tunnel stays listening across temporary SSH outage", func(t *testing.T) {
		sshAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
		f := newReconnectFixture(t, sshAddr)
		tunAddr := f.startTunnel(t)

		echoRoundTrip(t, dialTunnel(t, tunAddr))

		// Stop the SSH server completely; dials during the outage must fail
		// without exiting Tunnel.Listen.
		f.srv.close()
		waitUntil(t, "client cleared", func() bool { return f.client() == nil })
		expectClosed(t, dialTunnel(t, tunAddr))

		// Restart the SSH server on the same port with the same host key.
		srv2 := startControllableSSHServer(t, sshAddr, f.hostSigner, f.clientSigner.PublicKey())
		defer srv2.close()

		echoRoundTrip(t, dialTunnel(t, tunAddr))
	})

	t.Run("SOCKS5 reconnects after server and manual disconnects", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		socksPort := freePort(t)
		p := &SOCKS5{Port: socksPort, SSH: f.ssh}
		p.Finalize()
		go func() { _ = p.Listen() }()
		defer p.Close()
		socksAddr := fmt.Sprintf("127.0.0.1:%d", socksPort)
		waitForPort(t, socksAddr)

		dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
		if err != nil {
			t.Fatalf("SOCKS5 dialer: %v", err)
		}
		roundTrip := func() {
			t.Helper()
			c, err := dialer.Dial("tcp", f.echoAddr)
			if err != nil {
				t.Fatalf("SOCKS5 dial: %v", err)
			}
			defer c.Close() //nolint:errcheck // teardown
			echoRoundTrip(t, c)
		}

		roundTrip()
		f.srv.dropConnections()
		waitUntil(t, "client cleared", func() bool { return f.client() == nil })
		roundTrip()
		f.ssh.disconnect(nil)
		roundTrip()

		if got := f.srv.handshakes.Load(); got != 3 {
			t.Errorf("handshakes = %d, want 3", got)
		}
	})

	t.Run("stale dial retries once and preserves SSH on channel rejection", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		f.ssh.keepaliveInterval = time.Hour

		if err := f.ssh.Connect(); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		first := f.client()

		f.srv.rejectChannels.Store(true)
		_, err := f.ssh.Dial("tcp", f.echoAddr)
		var openErr *ssh.OpenChannelError
		if !errors.As(err, &openErr) {
			t.Fatalf("Dial error = %v, want *ssh.OpenChannelError", err)
		}
		if f.client() != first {
			t.Fatal("OpenChannelError unexpectedly dropped healthy SSH client")
		}
		f.srv.rejectChannels.Store(false)

		first.Close() //nolint:errcheck // simulated transport failure
		conn, err := f.ssh.Dial("tcp", f.echoAddr)
		if err != nil {
			t.Fatalf("Dial after transport close: %v", err)
		}
		defer conn.Close() //nolint:errcheck // teardown
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatalf("write: %v", err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("echo = %q, err = %v", buf, err)
		}
		if got := f.srv.handshakes.Load(); got != 2 {
			t.Errorf("handshakes = %d, want 2", got)
		}
	})

	t.Run("concurrent dials coalesce into one handshake", func(t *testing.T) {
		f := newReconnectFixture(t, "127.0.0.1:0")
		tunAddr := f.startTunnel(t)

		const workers = 8
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, err := net.DialTimeout("tcp", tunAddr, 2*time.Second)
				if err != nil {
					errCh <- err
					return
				}
				defer c.Close() //nolint:errcheck // teardown
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				if _, err := c.Write([]byte("ping")); err != nil {
					errCh <- err
					return
				}
				buf := make([]byte, 4)
				if _, err := io.ReadFull(c, buf); err != nil {
					errCh <- err
					return
				}
				if string(buf) != "ping" {
					errCh <- fmt.Errorf("got %q, want ping", buf)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Errorf("concurrent tunnel dial failed: %v", err)
		}
		if got := f.srv.handshakes.Load(); got != 1 {
			t.Errorf("handshakes = %d, want 1", got)
		}
	})
}
