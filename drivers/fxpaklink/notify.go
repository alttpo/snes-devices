package fxpaklink

import (
	"errors"
	"fmt"
	"log"
	"net"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/gobwas/ws/wsutil"
)

// People are told about the problems they can fix themselves, such as a file the Link refuses or a console
// that can no longer be reached. Applications only show that their request failed, if anything, and the
// reason stays in the log.

var (
	notifyMu sync.Mutex
	notifier func(title, msg string)

	// lostAfter is how long a console that was in use must stay out of reach before people are told. Booting
	// a game, or a short drop of the Wi-Fi, makes it vanish for a few seconds.
	lostAfter = 10 * time.Second

	// inUseWithin is how recently an application must have used a console for its loss to matter.
	inUseWithin = 2 * time.Minute
)

// SetNotifier sets how people are told about problems they can fix, such as a desktop notification. f is called
// for each problem, also when the same one happens again, and must not block.
func SetNotifier(f func(title, msg string)) {
	notifyMu.Lock()
	defer notifyMu.Unlock()
	notifier = f
}

// notify passes a message on every time. Its callers already say a thing once, such as a console that is lost
// until it is found again, and a file that fails again has its reason to give again.
func notify(title, msg string) {
	msg = clip(msg, 250) // the longest message a Windows notification shows

	notifyMu.Lock()
	f := notifier
	notifyMu.Unlock()

	log.Printf("%s: %s: %s\n", driverName, title, msg)
	if f != nil {
		f(title, msg)
	}
}

func clip(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// notifyRefusedFile tells people why a file was not sent, when the Link gave a reason.
func notifyRefusedFile(filePath string, err error) {
	var closed wsutil.ClosedError
	if !errors.As(err, &closed) || closed.Reason == "" {
		return
	}
	name := path.Base(filePath)
	switch {
	// the Link says "radio_active: " followed by an explanation:
	case strings.HasPrefix(closed.Reason, "radio_active"):
		notify("The Link refused the file", fmt.Sprintf("Turn off the Link's radio, then send %s again.", name))
	default:
		notify("The Link refused the file", fmt.Sprintf("%s was not sent. The Link said: %s", name, closed.Reason))
	}
}

// notifyDamagedFile tells people that a file reached the card damaged, so they send it again.
func notifyDamagedFile(filePath string, err error) {
	var damaged *damagedFileError
	if !errors.As(err, &damaged) {
		return
	}
	notify("The file on the card is damaged",
		fmt.Sprintf("%s did not reach the card intact. Send it again.", path.Base(filePath)))
}

// notifyInterruptedFile tells people that a file did not get to the card in full, when nothing else explains it:
// the Link was lost half way, or the source stopped giving data. The card may keep the part that arrived.
func notifyInterruptedFile(filePath string) {
	notify("The file was not sent completely",
		fmt.Sprintf("The transfer of %s was interrupted. The file on the card may be incomplete: send it again.", path.Base(filePath)))
}

// notifyUncheckedFile tells people that a file was sent but not checked, so they know what happened to it.
func notifyUncheckedFile(filePath string, err error) {
	name := path.Base(filePath)
	msg := fmt.Sprintf("%s was sent, but SNI could not check it.", name)
	var closed wsutil.ClosedError
	if errors.As(err, &closed) && strings.HasPrefix(closed.Reason, "radio_active") {
		msg += " Turn off the Link's radio, then send it again."
	} else {
		msg += " Send it again if it does not work."
	}
	notify("The file was not checked", msg)
}

// hostName is a host without its port, as people know it.
func hostName(hostPort string) string {
	if host, _, err := net.SplitHostPort(hostPort); err == nil {
		return host
	}
	return hostPort
}

// watchPresence follows whether a host has its console, and tells people when one that an application was
// using stays out of reach, then when it is back. d.mu must be held.
func (d *Driver) watchPresence(host string, state *hostState, wasFound, found bool) {
	if found {
		state.lostGen++ // the console is back before the wait was over
		if state.lostShown {
			state.lostShown = false
			go notify("Console found again", fmt.Sprintf("SNI reaches the console at %s again.", hostName(host)))
		}
		return
	}
	if !wasFound || state.lostShown || !d.inUse(host) {
		return
	}

	state.lostGen++
	gen := state.lostGen
	time.AfterFunc(lostAfter, func() {
		d.mu.Lock()
		show := state.lostGen == gen && !state.result.found
		if show {
			state.lostShown = true
		}
		d.mu.Unlock()
		if show {
			notify("Console lost over Wi-Fi", fmt.Sprintf(
				"SNI no longer reaches the console at %s. Check that the console is on and that the Link is connected to Wi-Fi.",
				hostName(host)))
		}
	})
}

// inUse tells whether an application used the console of a host recently.
func (d *Driver) inUse(host string) bool {
	d.openedMu.Lock()
	dev, ok := d.opened[host]
	d.openedMu.Unlock()
	return ok && !dev.IsClosed() && dev.usedWithin(inUseWithin)
}
