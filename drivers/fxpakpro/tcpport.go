package fxpakpro

import (
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"go.bug.st/serial"
)

// tcpPort carries the USB protocol over TCP, for emulators that serve it
// (and fxpaksim). It behaves as go.bug.st/serial does: a Read that times out
// returns zero bytes and no error. Closing the connection stands for dropping
// DTR.
type tcpPort struct {
	conn net.Conn

	mu          sync.Mutex
	readTimeout time.Duration
}

func dialTCPPort(addr string, timeout time.Duration) (*tcpPort, error) {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return &tcpPort{conn: c}, nil
}

func (p *tcpPort) Read(b []byte) (int, error) {
	p.mu.Lock()
	t := p.readTimeout
	p.mu.Unlock()
	if t > 0 {
		_ = p.conn.SetReadDeadline(time.Now().Add(t))
	} else {
		_ = p.conn.SetReadDeadline(time.Time{})
	}
	n, err := p.conn.Read(b)
	if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		return n, nil
	}
	return n, err
}

func (p *tcpPort) Write(b []byte) (int, error) { return p.conn.Write(b) }

func (p *tcpPort) SetReadTimeout(t time.Duration) error {
	p.mu.Lock()
	p.readTimeout = t
	p.mu.Unlock()
	return nil
}

func (p *tcpPort) Close() error { return p.conn.Close() }

func (p *tcpPort) SetMode(*serial.Mode) error { return nil }
func (p *tcpPort) Drain() error               { return nil }
func (p *tcpPort) ResetInputBuffer() error    { return nil }
func (p *tcpPort) ResetOutputBuffer() error   { return nil }
func (p *tcpPort) SetDTR(bool) error          { return nil }
func (p *tcpPort) SetRTS(bool) error          { return nil }
func (p *tcpPort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return &serial.ModemStatusBits{}, nil
}
func (p *tcpPort) Break(time.Duration) error { return nil }

var _ serial.Port = (*tcpPort)(nil)

// openTCPDevice connects to addr and initializes a Device on it.
func openTCPDevice(addr string) (*Device, error) {
	p, err := dialTCPPort(addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	d := &Device{f: &devicePort{Port: p}, portName: "tcp:" + addr}
	if err = d.Init(); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}
