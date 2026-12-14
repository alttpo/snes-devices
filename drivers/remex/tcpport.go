package remex

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// tcpPort is a remex.Port over a TCP connection to an emulator with built-in
// Remex, such as snes9x-remex (127.0.0.1:24940 by default). The byte stream is
// what flows over the FXPAK's CDC serial port. Connecting opens the port and
// closing the connection drops DTR; a BREAK is sent by reconnecting, which
// resets the device the same way. The emulator speaks only Remex.
type tcpPort struct {
	addr    string
	mu      sync.Mutex // guards conn
	conn    net.Conn
	timeout time.Duration
	closed  atomic.Bool
}

var errTCPPortClosed = errors.New("remex: connection is closed")

const tcpDialTimeout = 2 * time.Second

func openTCPPort(addr string) (*tcpPort, error) {
	c, err := net.DialTimeout("tcp", addr, tcpDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("remex: connect to %s: %w", addr, err)
	}
	return &tcpPort{addr: addr, conn: c, timeout: -1}, nil
}

func (p *tcpPort) c() net.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn
}

func (p *tcpPort) Read(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, errTCPPortClosed
	}
	c := p.c()
	if p.timeout >= 0 {
		_ = c.SetReadDeadline(time.Now().Add(p.timeout))
	} else {
		_ = c.SetReadDeadline(time.Time{})
	}
	n, err := c.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// a read timeout is not an error on a serial port
		return n, nil
	}
	if err != nil && p.closed.Load() {
		err = errTCPPortClosed
	}
	return n, err
}

func (p *tcpPort) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, errTCPPortClosed
	}
	return p.c().Write(b)
}

// Break reconnects, which the emulated device treats as a BREAK: it resets
// everything, and nothing sent on the old connection reaches the new one.
func (p *tcpPort) Break(time.Duration) error {
	if p.closed.Load() {
		return errTCPPortClosed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.conn.Close()
	c, err := net.DialTimeout("tcp", p.addr, tcpDialTimeout)
	if err != nil {
		p.closed.Store(true)
		return fmt.Errorf("remex: reconnect to %s: %w", p.addr, err)
	}
	p.conn = c
	return nil
}

// ResetInputBuffer discards whatever has already arrived.
func (p *tcpPort) ResetInputBuffer() error {
	c := p.c()
	var buf [4096]byte
	for {
		_ = c.SetReadDeadline(time.Now().Add(time.Millisecond))
		n, err := c.Read(buf[:])
		if n == 0 || err != nil {
			return nil
		}
	}
}

// SetReadTimeout bounds each Read; a negative t means no bound.
func (p *tcpPort) SetReadTimeout(t time.Duration) error {
	p.timeout = t
	return nil
}

func (p *tcpPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	return p.c().Close()
}

func (p *tcpPort) ResetOutputBuffer() error { return nil }

// isClosed reports whether the port has been closed.
func (p *tcpPort) isClosed() bool { return p.closed.Load() }

// Abandon implements remex.Abandoner: closing a TCP connection does not
// block, so it closes at once.
func (p *tcpPort) Abandon() { _ = p.Close() }
