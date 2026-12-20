// This file checks process lifetime and ancestry without relying on PID reuse timing.
package main

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWatchProcessAncestry requires a stable path within the owner's terminal.
func TestWatchProcessAncestry(t *testing.T) {
	const ownerPID, shellPID, watchPID = 11, 22, 33
	const boot = "fixture-boot"
	owner := strconv.Itoa(ownerPID) + ":" + processIdentityToken(ownerPID, boot, "owner-start")
	caller := strconv.Itoa(watchPID) + ":" + processIdentityToken(watchPID, boot, "watch-start")
	for _, tc := range []struct {
		name      string
		change    func(map[int]localProcess)
		reparent  bool
		wantMatch bool
	}{
		{name: "same terminal with an intervening shell", wantMatch: true},
		{name: "watch in another terminal", change: func(p map[int]localProcess) {
			p[shellPID] = localProcess{parent: 1, terminal: 8, started: 2, stamp: "shell-start"}
		}},
		{name: "nested controlling terminal", change: func(p map[int]localProcess) {
			p[shellPID] = localProcess{parent: ownerPID, terminal: 8, started: 2, stamp: "shell-start"}
		}},
		{name: "unverified owner", change: func(p map[int]localProcess) {
			delete(p, ownerPID)
		}},
		{name: "watch PID reused", change: func(p map[int]localProcess) {
			p[watchPID] = localProcess{parent: shellPID, started: 5, stamp: "later-watch"}
		}},
		{name: "owner PID reused", change: func(p map[int]localProcess) {
			p[ownerPID] = localProcess{parent: 1, terminal: 7, started: 1, stamp: "different-owner"}
		}},
		{name: "intervening PID reused", change: func(p map[int]localProcess) {
			p[shellPID] = localProcess{parent: ownerPID, started: 5, stamp: "later-shell"}
		}},
		{name: "reparented during proof", reparent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processes := map[int]localProcess{
				ownerPID: {parent: 1, terminal: 7, started: 1, stamp: "owner-start"},
				shellPID: {parent: ownerPID, started: 2, stamp: "shell-start"},
				watchPID: {parent: shellPID, started: 3, stamp: "watch-start"},
			}
			if tc.change != nil {
				tc.change(processes)
			}
			reads := make(map[int]int)
			read := func(pid int) (localProcess, bool) {
				reads[pid]++
				proc, ok := processes[pid]
				if tc.reparent && pid == shellPID && reads[pid] > 1 {
					proc.parent = 1
				}
				return proc, ok
			}
			assert.Equal(t, tc.wantMatch, processDescendsFromOwner(caller, owner, boot, read))
		})
	}
}
