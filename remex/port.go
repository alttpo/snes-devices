package remex

import (
	"fmt"
	"io"
	"log"
	"time"
)

// Port is the byte stream a session runs on: the FXPAK's CDC serial port
// (any go.bug.st/serial Port will do), or a TCP connection to an emulator
// that behaves like one.
type Port interface {
	io.ReadWriteCloser
	// SetReadTimeout bounds each Read; a Read that times out returns 0 bytes
	// and no error.
	SetReadTimeout(t time.Duration) error
	// Break sends a CDC BREAK, which resets the device's USB state.
	Break(d time.Duration) error
	ResetInputBuffer() error
	ResetOutputBuffer() error
}

// Abandoner is a Port that can be marked unusable without waiting for a
// close to finish. A port that is not one is closed in the background.
type Abandoner interface {
	// Abandon marks the port closed at once and closes it in the background:
	// a synchronous close may block behind a write that is stuck.
	Abandon()
}

// writeWithTimeout writes buf, and abandons the port if the write makes no
// progress for timeout. The goroutine doing the write is still inside Write
// then and may yet put bytes on the wire, so the port must not be used again:
// abandoning it makes the pending Write fail and every later one fail at once.
func writeWithTimeout(w io.Writer, buf []byte, timeout time.Duration, name string) (int, error) {
	type result struct {
		n   int
		err error
	}
	// buffered so the goroutine can always finish even if we stopped waiting:
	done := make(chan result, 1)
	go func() {
		n, err := w.Write(buf)
		for err == nil && n < len(buf) {
			var k int
			k, err = w.Write(buf[n:])
			n += k
		}
		done <- result{n, err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.n, r.err
	case <-timer.C:
		abandonPort(w, name)
		return 0, fmt.Errorf("write: device accepted no data for %v while writing %d bytes", timeout, len(buf))
	}
}

// abandonPort closes the port underneath a write we have stopped waiting for,
// or a session whose stream is out of step.
func abandonPort(w io.Writer, name string) {
	if a, ok := w.(Abandoner); ok {
		a.Abandon()
		return
	}
	if c, ok := w.(io.Closer); ok {
		go func() {
			if err := c.Close(); err != nil {
				log.Printf("%s: closing abandoned port: %v\n", name, err)
			}
		}()
	}
}
