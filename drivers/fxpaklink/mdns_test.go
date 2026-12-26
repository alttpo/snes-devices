package fxpaklink

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeResponder answers every query with one address record for answerName.
func fakeResponder(t *testing.T, answerName string) *net.UDPAddr {
	return lossyResponder(t, answerName, 0)
}

// lossyResponder is a fakeResponder that the first queries do not reach.
func lossyResponder(t *testing.T, answerName string, lost int) *net.UDPAddr {
	s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			_, from, err := s.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if lost > 0 {
				lost--
				continue
			}
			name := dnsmessage.MustNewName(answerName)
			p, _ := (&dnsmessage.Message{
				Header: dnsmessage.Header{Response: true, Authoritative: true},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
					Body:   &dnsmessage.AResource{A: [4]byte{10, 1, 2, 3}},
				}},
			}).Pack()
			_, _ = s.WriteToUDP(p, from)
		}
	}()
	return s.LocalAddr().(*net.UDPAddr)
}

func TestLookupMDNS(t *testing.T) {
	old := mdnsTimeout
	mdnsTimeout = 500 * time.Millisecond
	t.Cleanup(func() { mdnsTimeout = old })
	from := []net.IP{net.IPv4(127, 0, 0, 1)}

	ip, err := lookupMDNS(context.Background(), "sd2snes.local", fakeResponder(t, "SD2SNES.local."), from)
	if err != nil || ip.String() != "10.1.2.3" {
		t.Fatalf("lookupMDNS = %v, %v", ip, err)
	}

	// an answer about another name must be ignored
	ip, err = lookupMDNS(context.Background(), "sd2snes.local", fakeResponder(t, "printer.local."), from)
	if err == nil {
		t.Fatalf("lookupMDNS accepted another name's address %v", ip)
	}

	if _, err = lookupMDNS(context.Background(), "sd2snes.local", fakeResponder(t, "sd2snes.local."), nil); err == nil {
		t.Fatal("lookupMDNS found something without any network")
	}
}

func TestAddressMoved(t *testing.T) {
	ctx := context.Background()
	// the name still leads to the address that failed: the link is there but not answering, not moved.
	if addressMoved(ctx, "localhost:23074", "127.0.0.1:23074") {
		t.Error("localhost:23074 is said to have moved from 127.0.0.1:23074")
	}
	if !addressMoved(ctx, "localhost:23074", "192.0.2.1:23074") {
		t.Error("localhost:23074 is said to still be at 192.0.2.1:23074")
	}
	if !addressMoved(ctx, "localhost:23074", "127.0.0.1:9") {
		t.Error("a different port is not the same address")
	}
	if !addressMoved(ctx, "sni-test-link.invalid:23074", "127.0.0.1:23074") {
		t.Error("a name that cannot be looked up must count as moved")
	}
}

func TestLookupMDNSAsksAgain(t *testing.T) {
	old := mdnsRepeat
	mdnsRepeat = 50 * time.Millisecond
	t.Cleanup(func() { mdnsRepeat = old })

	ip, err := lookupMDNS(context.Background(), "sd2snes.local", lossyResponder(t, "sd2snes.local.", 2), []net.IP{net.IPv4(127, 0, 0, 1)})
	if err != nil || ip.String() != "10.1.2.3" {
		t.Fatalf("lookupMDNS = %v, %v after two lost queries", ip, err)
	}
}

// closeConn says when it is closed.
type closeConn struct {
	net.Conn
	closed chan struct{}
}

func (c *closeConn) Close() error { close(c.closed); return nil }

func TestDialEither(t *testing.T) {
	type dial = func(context.Context) (net.Conn, error)
	newConn := func() *closeConn { return &closeConn{closed: make(chan struct{})} }
	makes := func(conn net.Conn, after time.Duration) dial {
		return func(context.Context) (net.Conn, error) { time.Sleep(after); return conn, nil }
	}
	fails := func(err error) dial { return func(context.Context) (net.Conn, error) { return nil, err } }
	hangs := func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	mustNotRun := func(context.Context) (net.Conn, error) {
		t.Error("the second one was run for nothing")
		return nil, nil
	}
	errFirst, errSecond := errors.New("first"), errors.New("second")
	a, b := newConn(), newConn()

	for _, c := range []struct {
		name          string
		wait          time.Duration
		first, second dial
		conn          net.Conn
		err           error
	}{
		{"the first one answers", time.Hour, makes(a, 0), mustNotRun, a, nil},
		{"the first one fails", time.Hour, fails(errFirst), makes(b, 0), b, nil},
		{"the first one hangs", time.Millisecond, hangs, makes(b, 0), b, nil},
		{"the first one is slow, the second one fails", time.Millisecond, makes(a, 100*time.Millisecond), fails(errSecond), a, nil},
		{"both fail", time.Millisecond, fails(errFirst), fails(errSecond), nil, errSecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := dialEither(ctx, c.wait, c.first, c.second)
			if conn != c.conn || err != c.err {
				t.Errorf("got %v, %v; want %v, %v", conn, err, c.conn, c.err)
			}
		})
	}
	for _, used := range []*closeConn{a, b} {
		select {
		case <-used.closed:
			t.Error("a connection that was returned is closed")
		default:
		}
	}

	t.Run("the connection that comes too late is closed", func(t *testing.T) {
		late, soon := newConn(), newConn()
		conn, err := dialEither(context.Background(), time.Millisecond, makes(late, 100*time.Millisecond), makes(soon, 0))
		if conn != soon || err != nil {
			t.Fatalf("got %v, %v", conn, err)
		}
		select {
		case <-late.closed:
		case <-time.After(5 * time.Second):
			t.Error("it stays open")
		}
	})
	t.Run("nobody waits any more", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if conn, err := dialEither(ctx, time.Millisecond, hangs, hangs); conn != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v, %v", conn, err)
		}
	})
}
