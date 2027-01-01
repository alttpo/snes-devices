package retroarch

import (
	"net"
	"sync"
	"testing"
	"time"
)

// Two callers ask a driver for the list at the same moment, as two applications do. RetroArch does not have to be
// running. Without the lock in Detect() one of them can wait forever. It takes bad timing: many drivers at once, each
// with its two callers, only make it happen quickly.
func TestDetectFromTwoCallers(t *testing.T) {
	for round := 1; round <= 10; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			d := NewDriver([]*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: 55355 + i}})
			for caller := 0; caller < 2; caller++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = d.Detect()
				}()
			}
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: Detect() has not returned after 5 s", round)
		}
	}
}
