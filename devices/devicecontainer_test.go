package devices

import (
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent callers that all find the device missing open it once and share
// it (o2's reads and its watch check did this at startup, and the second open
// found the serial port busy).
func TestGetOrOpenDevice_OpensOnce(t *testing.T) {
	// the window is between a caller's lookup and its open, so try often
	for round := 0; round < 200; round++ {
		var opens atomic.Int32
		c := NewDeviceDriverContainer(func(uri *url.URL) (Device, error) {
			opens.Add(1)
			time.Sleep(time.Millisecond)
			return nil, nil
		})
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := c.GetOrOpenDevice("k", &url.URL{}); err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if n := opens.Load(); n != 1 {
			t.Fatalf("round %d: opened %d times; want 1", round, n)
		}
	}
}
