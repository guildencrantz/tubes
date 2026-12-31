package main

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/getlantern/systray"
	"github.com/guildencrantz/tubes/internal/oslog"
)

const (
	defaultKeepaliveInterval = 15 * time.Second
	defaultKeepaliveTimeout  = 15 * time.Second
)

type SSH struct {
	*ssh.Client
	Name        string
	User        string
	Hostname    string
	Port        *int
	Tunnels     []*Tunnel
	SOCKS5s     []*SOCKS5
	AuthMethods []ssh.AuthMethod
	menu        *systray.MenuItem

	mu                sync.Mutex // guards Client, closed, stopWatch, and menu
	dialMu            sync.Mutex // serializes Connect handshakes
	closed            bool
	stopWatch         chan struct{}
	keepaliveInterval time.Duration
	keepaliveTimeout  time.Duration
}

func (s *SSH) Finalize() {
	if s.Name == "" {
		var p string
		if s.Port != nil {
			p = fmt.Sprintf(":%d", *s.Port)
		}
		s.Name = fmt.Sprintf("%s@%s%s", s.User, s.Hostname, p)
	}

	if len(s.AuthMethods) == 0 {
		s.AuthMethods = DefaultSSHAuthMethods()
	}

	if s.Port == nil {
		s.Port = IntPtr(22)
	}
}

func (s *SSH) activeClient() (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Client != nil {
		return s.Client, nil
	}
	if s.closed {
		return nil, errors.New("ssh client closed")
	}
	return nil, nil
}

func (s *SSH) Connect() error {
	_, _, err := s.ensureClient()
	return err
}

// ensureClient returns the active SSH client, dialing a new one if needed.
// The bool result is true when this call established the connection.
func (s *SSH) ensureClient() (*ssh.Client, bool, error) {
	if c, err := s.activeClient(); c != nil || err != nil {
		return c, false, err
	}

	s.dialMu.Lock()
	defer s.dialMu.Unlock()

	if c, err := s.activeClient(); c != nil || err != nil {
		return c, false, err
	}

	client, err := s.dialSSH()
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		client.Close() //nolint:errcheck // teardown
		return nil, false, errors.New("ssh client closed")
	}
	s.Client = client
	stop := make(chan struct{})
	s.stopWatch = stop
	if s.menu != nil {
		s.menu.Check()
		// Clear any error state from a previous failed attempt.
		s.menu.SetTitle(s.Name)
		s.menu.SetTooltip("")
	}
	s.mu.Unlock()

	go s.watchClient(client, stop)
	return client, true, nil
}

func (s *SSH) dialSSH() (*ssh.Client, error) {
	log := s.logger("Connect")
	hostKeyCallback, err := tofuHostKeyCallback(knownHostsPath)
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("%s:%d", s.Hostname, *s.Port)
	hostKeyAlgos, err := hostKeyAlgorithms(knownHostsPath, addr)
	if err != nil {
		s.menuError(err)
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		Auth:              s.AuthMethods,
		HostKeyCallback:   hostKeyCallback, // TOFU: pin on first use, reject changes
		HostKeyAlgorithms: hostKeyAlgos,
		Timeout:           15 * time.Second, // TODO: Config
	}
	if s.User != "" {
		cfg.User = s.User
	}

	log.Debug("Dialing")
	client, err := ssh.Dial("tcp", addr, cfg) // FIXME: Why is `Timeout` not working when the connection comes in on the port directly? When the host is clicked it works, though?
	// Also might just be worth implementing: https://stackoverflow.com/questions/43116757/golang-ssh-dial-timeout
	if err != nil {
		s.menuError(err)
		return nil, err
	}
	log.Debug("Connected")
	return client, nil
}

func stopped(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// watchClient monitors an active SSH connection via both Wait() and periodic
// keepalive@openssh.com requests, tearing down dead or unresponsive clients so
// connected tunnels return to listening and re-dial SSH on next use.
func (s *SSH) watchClient(client *ssh.Client, stop <-chan struct{}) {
	log := s.logger("watchClient")
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- client.Wait()
	}()

	interval := cmp.Or(s.keepaliveInterval, defaultKeepaliveInterval)
	timeout := cmp.Or(s.keepaliveTimeout, defaultKeepaliveTimeout)

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-stop:
			return
		case err := <-waitCh:
			if !stopped(stop) {
				log.Warn("SSH connection lost", "error", err)
				s.disconnect(client)
			}
			return
		case <-timer.C:
			if !s.keepalive(client, timeout, waitCh, stop) {
				return
			}
			timer.Reset(interval)
		}
	}
}

func (s *SSH) keepalive(client *ssh.Client, timeout time.Duration, waitCh <-chan error, stop <-chan struct{}) bool {
	log := s.logger("keepalive")
	errCh := make(chan error, 1)
	go func() {
		// Any SSH server replies to a global request with wantReply=true
		// (success or failure); either response proves the connection is alive.
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		errCh <- err
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-stop:
		return false
	case err := <-waitCh:
		if !stopped(stop) {
			log.Warn("SSH connection lost", "error", err)
			s.disconnect(client)
		}
		return false
	case err := <-errCh:
		if err != nil {
			if !stopped(stop) {
				log.Warn("SSH keepalive failed", "error", err)
				s.disconnect(client)
			}
			return false
		}
		log.Debug("SSH keepalive succeeded")
		return true
	case <-timer.C:
		if !stopped(stop) {
			log.Warn("SSH keepalive timed out", "timeout", timeout)
			s.disconnect(client)
		}
		return false
	}
}

// disconnect closes and clears the active SSH client without closing tunnel
// listeners. When target is non-nil, it is a no-op if a newer client is active.
func (s *SSH) disconnect(target *ssh.Client) {
	s.mu.Lock()
	client := s.Client
	if client == nil || (target != nil && client != target) {
		s.mu.Unlock()
		return
	}
	s.Client = nil
	if s.stopWatch != nil {
		close(s.stopWatch)
		s.stopWatch = nil
	}
	if s.menu != nil {
		s.menu.Uncheck()
	}
	s.mu.Unlock()

	client.Close() //nolint:errcheck // teardown
}

// menuError surfaces a connection failure in the menu: the item is
// unchecked, prefixed with a warning sign, and the error is shown as the
// tooltip. Without this, connection failures (including host key
// mismatches) are only visible in the logs.
func (s *SSH) menuError(err error) {
	s.mu.Lock()
	if s.menu != nil && s.Client == nil {
		s.menu.Uncheck()
		s.menu.SetTitle("⚠ " + s.Name)
		s.menu.SetTooltip(err.Error())
	}
	s.mu.Unlock()
	notify("tubes: connection failed", s.Name+": "+err.Error())
}

func (s *SSH) NewSession() (*ssh.Session, error) {
	client, _, err := s.ensureClient()
	if err != nil {
		return nil, err
	}
	return client.NewSession()
}

// Dial connects to network, address (first creating the SSH client if it hasn't been created yet).
func (s *SSH) Dial(network, address string) (net.Conn, error) {
	log := s.logger("Dial").With("network", network, "address", address)
	client, fresh, err := s.ensureClient()
	if err != nil {
		return nil, err
	}

	log.Debug("Dialing")
	conn, err := client.Dial(network, address)
	if err == nil {
		return conn, nil
	}
	// Remote channel rejections and malformed addresses do not mean SSH is dead.
	var openErr *ssh.OpenChannelError
	var addrErr *net.AddrError
	if errors.As(err, &openErr) || errors.As(err, &addrErr) {
		return nil, err
	}

	s.disconnect(client)
	if fresh {
		return nil, err
	}

	log.Warn("Dial failed on existing SSH connection, reconnecting", "error", err)
	client, _, err = s.ensureClient()
	if err != nil {
		return nil, err
	}
	return client.Dial(network, address)
}

func (s *SSH) Tunnel() error {
	log := s.logger("Tunnel")

	for _, t := range s.Tunnels {
		t.SSH = s
		t.Finalize()
		// Log the name, not the struct: Tunnel holds an *SSH back-pointer, so
		// the whole value is cyclic and won't serialize cleanly.
		log.With("tunnel", t.Name).Debug("tunnel")
		go func() {
			if err := t.Listen(); err != nil { //nolint:staticcheck // defensive: Listen never returns nil today
				log.Error("tunnel listen failed", "error", err)
			}
		}()
	}

	for _, p := range s.SOCKS5s {
		p.SSH = s
		p.Finalize()
		// Log the name, not the struct: SOCKS5 holds an *SSH back-pointer.
		log.With("SOCKS5", p.Name).Debug("SOCKS5")
		go func() {
			if err := p.Listen(); err != nil { //nolint:staticcheck // defensive: Listen never returns nil today
				log.Error("SOCKS5 listen failed", "error", err)
			}
		}()
	}

	return nil
}

func (s *SSH) Close() {
	log := s.logger("Close")
	log.Warn("Closing")
	defer log.Info("Closed")
	for _, t := range s.Tunnels {
		t.Close()
	}

	for _, p := range s.SOCKS5s {
		p.Close()
	}

	s.mu.Lock()
	s.closed = true
	client := s.Client
	s.Client = nil
	if s.stopWatch != nil {
		close(s.stopWatch)
		s.stopWatch = nil
	}
	if s.menu != nil {
		// No remove?
		s.menu.Hide()
	}
	s.mu.Unlock()

	if client != nil {
		client.Close() //nolint:errcheck // teardown
	}
}

func (s *SSH) systray() {
	systray.AddSeparator()
	s.menu = systray.AddMenuItem(s.Name, "")
	go s.handleClicks()
	for _, t := range s.Tunnels {
		t.systray()
	}

	for _, p := range s.SOCKS5s {
		p.systray()
	}
}

func (s *SSH) logger(method string) *slog.Logger {
	return componentLogger(oslog.CategorySSH).With("type", "SSH", "method", method, "ssh hostname", s.Hostname, "ssh port", *s.Port)
}

func (s *SSH) handleClicks() {
	log := s.logger("handleClicks")
	for range s.menu.ClickedCh {
		s.mu.Lock()
		checked := s.menu.Checked()
		s.mu.Unlock()
		if checked {
			log.Info("Disconnecting")
			s.disconnect(nil)
		} else {
			if err := s.Connect(); err != nil {
				log.Error("Unable to connect", "error", err)
			}
		}
	}
}

func DefaultSSHAuthMethods() []ssh.AuthMethod {
	addr := os.Getenv("SSH_AUTH_SOCK")
	log := componentLogger(oslog.CategorySSH).With("function", "DefaultSSHAuthMethods", "SSH_AUTH_SOCK", addr)

	sock, err := net.Dial("unix", addr)
	if err != nil {
		fatal(log, "Unable to connect to ssh agent", "error", err)
	}

	agent := agent.NewClient(sock)
	signers, err := agent.Signers()
	if err != nil {
		fatal(log, "Unable to get SSH Agent signers", "error", err)
	}

	// TODO: It'd be nice if the auths could be updated, especially if it could happen on failure rather than relying on timed polling.
	return []ssh.AuthMethod{ssh.PublicKeys(signers...)}
}
