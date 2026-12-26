package fxpaklink

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// Spaces of the usb2snes protocol.
const (
	spaceSNES = "SNES"
	spaceCMD  = "CMD"
)

// maxMessageSize bounds a single websocket message received from the server. The Link sends binary data in
// frames of at most 4 KiB and its text replies are small.
const maxMessageSize = 1 << 20

// Timeouts are variables so that tests can shorten them.
var (
	// long enough for a first mDNS lookup, which can take several seconds:
	dialTimeout = 10 * time.Second
	// ioTimeout is the longest the server may stay silent. The Link itself gives up on a busy cartridge
	// after 20 seconds and closes the connection with a reason, which is more useful than our own timeout.
	ioTimeout = 25 * time.Second
	// replyTimeout is the longest a memory read, or a check that the link is still there, waits for its
	// reply. The Link answers them in about 50 ms (2 s at worst in hours of reading), and the application
	// that asked is frozen meanwhile: a Link that is unplugged or out of Wi-Fi sends no error, so it must be
	// noticed this way, in seconds rather than after ioTimeout.
	replyTimeout = 5 * time.Second
	// syncTimeout bounds the wait for the cartridge to finish a command that has no reply of its own.
	syncTimeout = 60 * time.Second
	// refusalWait is how long the server is given to refuse a command before its data is sent.
	refusalWait = 200 * time.Millisecond
)

type request struct {
	Opcode   string   `json:"Opcode"`
	Space    string   `json:"Space"`
	Operands []string `json:"Operands,omitempty"`
}

type reply struct {
	Results []string `json:"Results"`
}

// client is a minimal usb2snes websocket client. It is not safe for concurrent use.
type client struct {
	conn    net.Conn
	source  *bufio.Reader // what reader reads from, so that arriving data can be noticed without taking it
	reader  *wsutil.Reader
	control wsutil.FrameHandlerFunc
	// heard, when set, receives the time of each frame received and each message sent, in Unix nanoseconds:
	// it tells whether the server is still there while a request is running.
	heard *atomic.Int64
	// frames counts the frame headers received, so that a caller can tell whether anything arrived.
	frames int
}

// errMessageStalled marks a message whose start arrived but not the rest.
var errMessageStalled = errors.New("a message stopped half way")

func (c *client) noteHeard() {
	if c.heard != nil {
		c.heard.Store(time.Now().UnixNano())
	}
}

func dial(ctx context.Context, hostPort string) (*client, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, br, _, err := ws.Dialer{NetDial: dialHost}.Dial(ctx, "ws://"+hostPort+"/")
	if err != nil {
		if ctx.Err() == nil && !isTimeout(err) {
			// something answers there, but not as a link does: look the name up again next time.
			forgetAddress(hostPort)
		}
		return nil, fmt.Errorf("connect to %s: %w", hostPort, err)
	}

	// the handshake may have buffered the first bytes sent by the server:
	var src io.Reader = conn
	if br != nil {
		src = bufferedFirst(br, conn)
	}

	control := wsutil.ControlFrameHandler(conn, ws.StateClientSide)
	c := &client{
		conn:   conn,
		source: bufio.NewReader(src),
		// answering a ping is a write: the deadline left by the last request has passed during a long transfer.
		control: func(h ws.Header, r io.Reader) error {
			if err := conn.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
				return err
			}
			return control(h, r)
		},
	}
	c.reader = &wsutil.Reader{
		Source:         c.source,
		State:          ws.StateClientSide,
		OnIntermediate: c.control,
	}
	return c, nil
}

func bufferedFirst(br *bufio.Reader, conn net.Conn) io.Reader {
	buffered, _ := br.Peek(br.Buffered())
	head := append([]byte(nil), buffered...)
	ws.PutReader(br)
	return io.MultiReader(strings.NewReader(string(head)), conn)
}

func (c *client) Close() error {
	return c.conn.Close()
}

// watch closes the connection if ctx ends before stop is called. A request cannot be abandoned half way on a
// connection that stays open: its late reply would be taken for the answer to the next request.
func (c *client) watch(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() { _ = c.conn.Close() })
}

func (c *client) writeMessage(op ws.OpCode, payload []byte) error {
	if err := c.conn.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
		return err
	}
	// copy: masking must never modify the caller's buffer.
	if err := wsutil.WriteClientMessage(c.conn, op, append([]byte(nil), payload...)); err != nil {
		return err
	}
	c.noteHeard()
	return nil
}

func (c *client) send(opcode, space string, operands ...string) error {
	b, err := json.Marshal(request{Opcode: opcode, Space: space, Operands: operands})
	if err != nil {
		return err
	}
	return c.writeMessage(ws.OpText, b)
}

func (c *client) sendBinary(p []byte) error {
	return c.writeMessage(ws.OpBinary, p)
}

// readMessage returns the next data message, answering control frames along the way.
func (c *client) readMessage(timeout time.Duration) (ws.OpCode, []byte, error) {
	// one limit for the whole message: a server that keeps sending pings must not be able to extend it for ever.
	deadline := time.Now().Add(timeout)
	for {
		if err := c.conn.SetReadDeadline(deadline); err != nil {
			return 0, nil, err
		}
		hdr, err := c.reader.NextFrame()
		if isTimeout(err) {
			return 0, nil, fmt.Errorf("the link did not answer within %v: %w", timeout, err)
		}
		if err != nil {
			return 0, nil, err
		}
		c.noteHeard()
		c.frames++
		if hdr.OpCode.IsControl() {
			// returns wsutil.ClosedError for a close frame, which carries the server's reason.
			if err = c.control(hdr, c.reader); err != nil {
				return 0, nil, err
			}
			continue
		}
		p, err := io.ReadAll(io.LimitReader(c.reader, maxMessageSize+1))
		if isTimeout(err) {
			return 0, nil, fmt.Errorf("the link stopped answering within %v: %w: %w", timeout, errMessageStalled, err)
		}
		if err != nil {
			return 0, nil, err
		}
		if len(p) > maxMessageSize {
			return 0, nil, errors.New("message from server is too large")
		}
		return hdr.OpCode, p, nil
	}
}

func (c *client) readResults(timeout time.Duration) ([]string, error) {
	op, p, err := c.readMessage(timeout)
	if err != nil {
		return nil, err
	}
	if op != ws.OpText {
		return nil, fmt.Errorf("expected a text reply, got opcode %d", op)
	}
	var r reply
	if err = json.Unmarshal(p, &r); err != nil {
		return nil, fmt.Errorf("bad reply: %w", err)
	}
	return r.Results, nil
}

// readBinary receives exactly size bytes of binary data, possibly spread over several messages, each of
// which must arrive within timeout.
func (c *client) readBinary(size int, timeout time.Duration, each func(p []byte) error) error {
	for received := 0; received < size; {
		op, p, err := c.readMessage(timeout)
		if err != nil {
			return err
		}
		if op != ws.OpBinary {
			return fmt.Errorf("expected binary data, got opcode %d", op)
		}
		if received+len(p) > size {
			return fmt.Errorf("server sent more data than requested: %d > %d", received+len(p), size)
		}
		received += len(p)
		if err = each(p); err != nil {
			return err
		}
	}
	return nil
}

// call sends a request that has a text reply.
func (c *client) call(opcode string, operands ...string) ([]string, error) {
	return c.callWithin(ioTimeout, opcode, operands...)
}

// callWithin sends a request that has a text reply, which must arrive within timeout.
func (c *client) callWithin(timeout time.Duration, opcode string, operands ...string) ([]string, error) {
	if err := c.send(opcode, spaceSNES, operands...); err != nil {
		return nil, err
	}
	return c.readResults(timeout)
}

// awaitRefusal gives the server a moment to refuse the command just sent, which it does by closing the
// connection. It returns nil if the server stays silent. Once data is on its way to a server that has closed,
// the connection is reset and the reason is usually lost, so a command followed by data has to look first.
func (c *client) awaitRefusal() error {
	if err := c.conn.SetReadDeadline(time.Now().Add(refusalWait)); err != nil {
		return err
	}
	_, err := c.source.Peek(1)
	if err == nil {
		before := c.frames
		_, _, err = c.readMessage(refusalWait)
		if err == nil {
			return errors.New("the server replied before the data was sent")
		}
		// something began to arrive and did not finish: that is no silence, and data sent now would follow it.
		if isTimeout(err) && (c.frames == before || errors.Is(err, errMessageStalled)) {
			return err
		}
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return nil
	}
	return err
}

// sync waits until the server has finished the commands sent before it. Many commands have no reply, and an
// error is only reported by closing the connection. The server runs requests one at a time, so a reply to
// a later Info request proves the earlier commands were accepted.
func (c *client) sync() error {
	return c.syncWithin(syncTimeout)
}

// syncWithin is sync, with its own limit on the wait for the reply.
func (c *client) syncWithin(timeout time.Duration) error {
	sendErr := c.send("Info", spaceSNES)
	if sendErr != nil {
		// the server may have refused the command and closed already; its reason may still be waiting.
		timeout = time.Second
	}
	_, err := c.readResults(timeout)
	if sendErr != nil && !isRefusal(err) {
		return sendErr
	}
	return err
}

func hexOperand(v uint32) string {
	return strconv.FormatUint(uint64(v), 16)
}

// isTimeout reports whether the server stayed silent for too long.
func isTimeout(err error) bool {
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// isRefusal reports whether the server deliberately closed the connection, as opposed to the connection
// simply having been lost.
func isRefusal(err error) bool {
	var closed wsutil.ClosedError
	return errors.As(err, &closed) && closed.Reason != ""
}
