package fxpaklink

// The driver asks the network itself for ".local" names (multicast DNS). Windows and macOS can do it for
// applications, but Windows takes several seconds the first time, and Linux does it only through system libraries
// that a binary built without cgo cannot use.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

var (
	mdnsGroup   = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	mdnsTimeout = 3 * time.Second
	// a query is lost now and then, as Wi-Fi does not send multicasts again. RFC 6762 asks for a second at least
	// before repeating it.
	mdnsRepeat = time.Second
)

// unicastReply is the bit of the question class that asks for an answer sent directly to the asker.
const unicastReply = 1 << 15

// rememberedDialTimeout bounds a connection to the address a name had last time. On the local network a link
// answers in milliseconds; a longer wait means it has moved, and the name is looked up again.
var rememberedDialTimeout = 2 * time.Second

// addresses remembers the address each host:port was last reached at. Looking a ".local" name up is slow
// (seconds the first time on Windows) and sometimes fails for no reason; an application then finds no device
// and has to try again.
var addresses = struct {
	sync.Mutex
	m map[string]string
}{m: make(map[string]string)}

func rememberAddress(hostPort, addr string) {
	addresses.Lock()
	defer addresses.Unlock()
	addresses.m[hostPort] = addr
}

func forgetAddress(hostPort string) {
	addresses.Lock()
	defer addresses.Unlock()
	delete(addresses.m, hostPort)
}

func rememberedAddress(hostPort string) (string, bool) {
	addresses.Lock()
	defer addresses.Unlock()
	addr, ok := addresses.m[hostPort]
	return addr, ok
}

// dialHost dials the address a name was last reached at, and looks the name up when there is none or when it does
// not work any more.
func dialHost(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	if addr, ok := rememberedAddress(address); ok {
		quick, cancel := context.WithTimeout(ctx, rememberedDialTimeout)
		conn, err := d.DialContext(quick, network, addr)
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		// a link that is off or restarting does not answer at its address; one that moved has a new one, which
		// only the name tells. Waiting for a connection to the address that just failed would only freeze the
		// application that asked, up to dialTimeout.
		if isTimeout(err) && !addressMoved(ctx, address, addr) {
			return nil, fmt.Errorf("connect to %s: the link does not answer at %s: %w", address, addr, err)
		}
		forgetAddress(address)
	}

	conn, err := dialByName(ctx, &d, network, address)
	if err == nil {
		if host, _, splitErr := net.SplitHostPort(address); splitErr == nil && net.ParseIP(strings.Trim(host, "[]")) == nil {
			rememberAddress(address, conn.RemoteAddr().String())
		}
	}
	return conn, err
}

// addressMoved tells whether the name of hostPort now leads somewhere other than addr. A name that cannot be
// looked up counts as moved, so that the usual dial, and its error, follow.
func addressMoved(ctx context.Context, hostPort, addr string) bool {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return true
	}
	var ips []net.IP
	if found, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil {
		for _, ip := range found {
			ips = append(ips, ip.IP)
		}
	} else if strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".local") {
		if ip, err := lookupMDNS(ctx, host, mdnsGroup, localAddresses()); err == nil {
			ips = append(ips, ip)
		}
	}
	for _, ip := range ips {
		if net.JoinHostPort(ip.String(), port) == addr {
			return false
		}
	}
	return true
}

// systemLookupAfter is how long the driver's own lookup has to succeed before the system is asked as well.
var systemLookupAfter = 300 * time.Millisecond

func dialByName(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
	bySystem := func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, network, address) }

	host, port, err := net.SplitHostPort(address)
	if err != nil || !strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".local") {
		return bySystem(ctx)
	}
	byMulticast := func(ctx context.Context) (net.Conn, error) {
		ip, err := lookupMDNS(ctx, host, mdnsGroup, localAddresses())
		if err != nil {
			return nil, err
		}
		return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	return dialEither(ctx, systemLookupAfter, byMulticast, bySystem)
}

// dialEither returns the connection that first or second makes, whichever is there sooner. second starts when
// first fails, or has taken longer than wait. When both fail, the error is that of second.
func dialEither(ctx context.Context, wait time.Duration, first, second func(context.Context) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	made := make(chan net.Conn)
	dial := func(by func(context.Context) (net.Conn, error)) error {
		conn, err := by(ctx)
		if err != nil {
			return err
		}
		select {
		case made <- conn:
		case <-ctx.Done():
			// the other one was faster, or nobody waits any more
			_ = conn.Close()
		}
		return nil
	}

	firstFailed := make(chan struct{})
	bothFailed := make(chan error, 1)
	go func() {
		if dial(first) != nil {
			close(firstFailed)
		}
	}()
	go func() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-firstFailed:
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		if err := dial(second); err != nil {
			select {
			case <-firstFailed:
				bothFailed <- err
			case <-ctx.Done():
			}
		}
	}()

	select {
	case conn := <-made:
		return conn, nil
	case err := <-bothFailed:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// localAddresses lists the IPv4 address of every network the computer can multicast on.
func localAddresses() (ips []net.IP) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagMulticast == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addresses {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				ips = append(ips, n.IP.To4())
			}
		}
	}
	return ips
}

// lookupMDNS asks `to` for the IPv4 address of name, once from each of the `from` addresses, and returns
// the first answer.
func lookupMDNS(ctx context.Context, name string, to *net.UDPAddr, from []net.IP) (net.IP, error) {
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	qname, err := dnsmessage.NewName(name)
	if err != nil {
		return nil, err
	}
	query, err := (&dnsmessage.Message{Questions: []dnsmessage.Question{
		{Name: qname, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET | unicastReply},
	}}).Pack()
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(mdnsTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	found := make(chan net.IP, len(from))
	done := make(chan struct{}, len(from))
	var sockets []*net.UDPConn
	defer func() {
		for _, s := range sockets {
			_ = s.Close()
		}
	}()
	for _, ip := range from {
		s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		if err != nil {
			continue
		}
		sockets = append(sockets, s)
		_ = s.SetDeadline(deadline)
		if _, err = s.WriteToUDP(query, to); err != nil {
			done <- struct{}{}
			continue
		}
		go func() {
			defer func() { done <- struct{}{} }()
			buf := make([]byte, 9000)
			for {
				n, _, err := s.ReadFromUDP(buf)
				if err != nil {
					return
				}
				if answer := addressOf(buf[:n], name); answer != nil {
					found <- answer
					return
				}
			}
		}()
	}

	repeat := time.NewTicker(mdnsRepeat)
	defer repeat.Stop()
	for waiting := len(sockets); waiting > 0; {
		select {
		case ip := <-found:
			return ip, nil
		case <-done:
			waiting--
		case <-repeat.C:
			for _, s := range sockets {
				_, _ = s.WriteToUDP(query, to)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// the last reader may have answered just before finishing:
	select {
	case ip := <-found:
		return ip, nil
	default:
		return nil, errors.New("no multicast DNS answer for " + name)
	}
}

// addressOf returns the address that a DNS response gives for name, or nil.
func addressOf(packet []byte, name string) net.IP {
	var m dnsmessage.Message
	if m.Unpack(packet) != nil || !m.Header.Response {
		return nil
	}
	for _, r := range append(m.Answers, m.Additionals...) {
		if a, ok := r.Body.(*dnsmessage.AResource); ok && strings.EqualFold(r.Header.Name.String(), name) {
			return net.IPv4(a.A[0], a.A[1], a.A[2], a.A[3])
		}
	}
	return nil
}
