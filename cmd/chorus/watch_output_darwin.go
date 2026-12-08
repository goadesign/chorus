// This file waits for the macOS kernel to report a closed output peer.
package main

import "golang.org/x/sys/unix"

// waitForClosedOutput returns true only when the output peer closes. The stop
// pipe wakes the same wait when the command exits for another reason.
func waitForClosedOutput(output, stop int) bool {
	queue, err := unix.Kqueue()
	if err != nil {
		return false
	}
	defer unix.Close(queue)
	unix.CloseOnExec(queue)

	changes := make([]unix.Kevent_t, 2)
	unix.SetKevent(&changes[0], output, unix.EVFILT_WRITE, unix.EV_ADD|unix.EV_CLEAR)
	unix.SetKevent(&changes[1], stop, unix.EVFILT_READ, unix.EV_ADD|unix.EV_CLEAR)
	events := make([]unix.Kevent_t, len(changes))
	for {
		n, err := unix.Kevent(queue, changes, events, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return false
		}
		changes = nil
		for _, event := range events[:n] {
			if event.Flags&unix.EV_ERROR != 0 || int(event.Ident) == stop {
				return false
			}
			if event.Flags&unix.EV_EOF != 0 {
				return true
			}
		}
	}
}
