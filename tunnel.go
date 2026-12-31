package main

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"

	"github.com/getlantern/systray"
	"github.com/guildencrantz/tubes/internal/oslog"
)

type TunnelDisabledError struct{}

func (e TunnelDisabledError) String() string {
	return "Tunnel Disabled"
}
func (e TunnelDisabledError) Error() string {
	return e.String()
}

type Tunnel struct {
	//TODO: Remote flag
	Name       string
	LocalBind  string
	Port       int
	RemoteBind string
	RemotePort *int
	Disabled   bool
	SSH        *SSH
	mu         sync.Mutex
	local      net.Listener
	remote     net.Conn
	menu       *systray.MenuItem
}

func (t *Tunnel) Finalize() {
	if t.Name == "" {
		t.Name = "TODO: Create a tunnel name based on the binds and ports"
	}

	if t.LocalBind == "" {
		t.LocalBind = "127.0.0.1"
	}

	if t.RemoteBind == "" {
		t.RemoteBind = "127.0.0.1"
	}

	if t.RemotePort == nil {
		t.RemotePort = IntPtr(t.Port)
	}
}

func (t *Tunnel) Listen() (err error) { //nolint:staticcheck // blocks forever; only returns on error (intentional)
	t.mu.Lock()
	if t.Disabled {
		t.mu.Unlock()
		return TunnelDisabledError{}
	}

	log := t.logger("Listen")
	// TODO: Non-tcp

	l := t.local
	if l == nil {
		l, err = net.Listen("tcp", fmt.Sprintf("%s:%d", t.LocalBind, t.Port))
		if err != nil {
			t.mu.Unlock()
			return err
		}
		t.local = l
		log.Debug("listening")
	}
	t.mu.Unlock()

	for {
		c, err := l.Accept()
		if err != nil {
			// Accept fails routinely on teardown (listener closed); the error
			// is returned for the caller to log at its level.
			log.Debug("accept failed", "error", err)
			t.mu.Lock()
			if t.local == l {
				t.local = nil
			}
			t.mu.Unlock()
			return err
		}
		log.Debug("Connection accepted")

		// Dial and plumb each connection in its own goroutine so SSH connect or
		// dial failures close only this connection and leave the tunnel
		// listening to re-dial SSH on next use.
		go t.handleConn(c)
	}
}

func (t *Tunnel) handleConn(c net.Conn) {
	log := t.logger("handleConn")
	if t.SSH == nil {
		log.Error("dial failed", "error", "no ssh target")
		c.Close() //nolint:errcheck // best effort
		return
	}

	addr := fmt.Sprintf("%s:%d", t.RemoteBind, *t.RemotePort)
	log.Debug("dialing")

	r, err := t.SSH.Dial("tcp", addr)
	if err != nil {
		log.Error("dial failed", "error", err)
		c.Close() //nolint:errcheck // best effort
		return
	}

	plumb(c, r)
}

func (t *Tunnel) Close() {
	log := t.logger("Close")
	log.Warn("Closing")
	defer log.Info("Closed")

	t.mu.Lock()
	l := t.local
	t.local = nil
	r := t.remote
	t.remote = nil
	if t.menu != nil {
		t.menu.Hide()
	}
	t.mu.Unlock()

	if l != nil {
		l.Close() //nolint:errcheck // teardown
	}
	if r != nil {
		r.Close() //nolint:errcheck // teardown
	}
}

func (t *Tunnel) systray() {
	t.menu = systray.AddMenuItem(t.Name, strconv.Itoa(t.Port))
	if !t.Disabled {
		t.menu.Check()
	}
	go t.handleClicks()
}

func (t *Tunnel) handleClicks() {
	log := t.logger("handleClicks")

	for range t.menu.ClickedCh {
		t.mu.Lock()
		if t.Disabled {
			log.Info("Enabling tunnel")
			t.Disabled = false
			t.menu.Check()
			t.mu.Unlock()
			go func() {
				if err := t.Listen(); err != nil { //nolint:staticcheck // defensive: Listen never returns nil today
					log.Error("listen failed", "error", err)
				}
			}()
		} else {
			log.Warn("Disabling tunnel")
			t.Disabled = true
			l := t.local
			t.local = nil
			t.menu.Uncheck()
			t.mu.Unlock()
			if l != nil {
				l.Close() //nolint:errcheck // teardown
			}
		}
	}
}

func (t *Tunnel) logger(method string) *slog.Logger {
	// RemotePort is a *int; log the value, not the pointer address.
	var remotePort any
	if t.RemotePort != nil {
		remotePort = *t.RemotePort
	}
	return componentLogger(oslog.CategoryTunnel).With(
		"type", "Tunnel",
		"method", method,
		"LocalBind", t.LocalBind,
		"Port", t.Port,
		"RemoteBind", t.RemoteBind,
		"RemotePort", remotePort,
	)
}

// Copy the bytes from a to b, and b to a (bidirectionally connect the ports). When copying completes (error or otherwise) both connections are closed.
func plumb(a, b net.Conn) {
	log := componentLogger(oslog.CategoryTunnel).With("function", "plumb")
	// TODO: What to do on copy errors?

	var once sync.Once
	close := func() {
		a.Close() //nolint:errcheck // teardown
		b.Close() //nolint:errcheck // teardown
	}

	go func() {
		defer once.Do(close)
		if _, err := io.Copy(a, b); err != nil {
			// Copy errors are routine on disconnect/teardown.
			log.Debug("copy", "error", err)
		}
	}()

	// Copy remote to local
	go func() {
		defer once.Do(close)
		if _, err := io.Copy(b, a); err != nil {
			log.Debug("copy", "error", err)
		}
	}()
}
