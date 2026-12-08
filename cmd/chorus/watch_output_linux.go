// This file waits for the Linux kernel to report a closed output peer.
package main

import "golang.org/x/sys/unix"

// waitForClosedOutput waits for a broken pipe or disconnected socket. Neither
// file's ordinary readiness is relevant, so poll only reports terminal events.
func waitForClosedOutput(output, stop int) bool {
	fds := []unix.PollFd{{Fd: int32(output)}, {Fd: int32(stop)}}
	for {
		_, err := unix.Poll(fds, -1)
		if err == unix.EINTR {
			continue
		}
		return err == nil && fds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0
	}
}
