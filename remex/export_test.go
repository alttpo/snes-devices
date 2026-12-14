package remex

import "time"

// ExitForTest ends the session with $00.
func (s *Session) ExitForTest() error { return s.exit() }

// SetHelloTimeout sets how long Enter waits for the hello, and returns a
// function that restores it.
func SetHelloTimeout(d time.Duration) (restore func()) {
	old := helloTimeout
	helloTimeout = d
	return func() { helloTimeout = old }
}
