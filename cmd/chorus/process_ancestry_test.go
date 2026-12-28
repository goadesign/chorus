// This file checks process lifetime and ancestry without relying on PID reuse timing.
package main

import (
	"strconv"
	"testing"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
)

// TestWatchProcessAncestry requires a stable path within the owner's terminal
// and distinguishes a nested controlling terminal from a runner outside the owner.
func TestWatchProcessAncestry(t *testing.T) {
	const ownerPID, shellPID, watchPID, daemonPID = 11, 22, 33, 44
	const boot = "fixture-boot"
	owner := strconv.Itoa(ownerPID) + ":" + processIdentityToken(ownerPID, boot, "owner-start")
	caller := strconv.Itoa(watchPID) + ":" + processIdentityToken(watchPID, boot, "watch-start")
	for _, tc := range []struct {
		name      string
		change    func(map[int]localProcess)
		reparent  bool
		wantMatch chorus.WatchProcessMatch
	}{
		{name: "same terminal with an intervening shell", wantMatch: chorus.WatchProcessMatched},
		{
			name: "watch in another terminal",
			change: func(p map[int]localProcess) {
				p[shellPID] = localProcess{parent: 1, terminal: 8, started: 2, stamp: "shell-start"}
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{
			name: "detached shared background server",
			change: func(p map[int]localProcess) {
				p[daemonPID] = localProcess{parent: 1, started: 1, stamp: "daemon-start"}
				p[shellPID] = localProcess{parent: daemonPID, started: 2, stamp: "shell-start"}
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{
			name: "nested controlling terminal",
			change: func(p map[int]localProcess) {
				p[shellPID] = localProcess{parent: ownerPID, terminal: 8, started: 2, stamp: "shell-start"}
			},
			wantMatch: chorus.WatchProcessDifferentTerminal,
		},
		{
			name: "watcher owns a separate controlling terminal",
			change: func(p map[int]localProcess) {
				p[watchPID] = localProcess{parent: shellPID, terminal: 8, started: 3, stamp: "watch-start"}
			},
			wantMatch: chorus.WatchProcessDifferentTerminal,
		},
		{
			name: "unverified owner",
			change: func(p map[int]localProcess) {
				delete(p, ownerPID)
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{
			name: "watch PID reused",
			change: func(p map[int]localProcess) {
				p[watchPID] = localProcess{parent: shellPID, started: 5, stamp: "later-watch"}
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{
			name: "owner PID reused",
			change: func(p map[int]localProcess) {
				p[ownerPID] = localProcess{parent: 1, terminal: 7, started: 1, stamp: "different-owner"}
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{
			name: "intervening PID reused",
			change: func(p map[int]localProcess) {
				p[shellPID] = localProcess{parent: ownerPID, started: 5, stamp: "later-shell"}
			},
			wantMatch: chorus.WatchProcessOutsideOwner,
		},
		{name: "reparented during proof", reparent: true, wantMatch: chorus.WatchProcessOutsideOwner},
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
