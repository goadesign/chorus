// This file checks whether a local watch still descends from its terminal's program.
package main

import (
	"strconv"
	"strings"
)

// localProcess records kernel facts that change when a process moves or exits.
type localProcess struct {
	parent   int
	terminal int64
	started  uint64
	stamp    string
}

// processIdentity returns the existing start fingerprint without a PID prefix.
func processIdentity(pid int) string {
	proc, ok := readLocalProcess(pid)
	if !ok {
		return ""
	}
	boot := processBootID()
	if boot == "" {
		return ""
	}
	return processIdentityToken(pid, boot, proc.stamp)
}

// processLifetime uses the same PID and start format saved with a terminal owner.
func processLifetime(pid int) string {
	if start := processIdentity(pid); start != "" {
		return strconv.Itoa(pid) + ":" + start
	}
	return ""
}

// watchProcessDescendsFromOwner uses the live process table to verify both
// claimed lifetimes and the links between them. The caller must be different
// from the owner, and another controlling terminal cannot lead to that owner.
func watchProcessDescendsFromOwner(caller, owner string) bool {
	boot := processBootID()
	return processDescendsFromOwner(caller, owner, boot, readLocalProcess)
}

// processDescendsFromOwner verifies one stable path without reading process
// environments. A second read detects a process exiting, being replaced, or
// changing parents while the path was being checked.
func processDescendsFromOwner(caller, owner, boot string, read func(int) (localProcess, bool)) bool {
	callerPID, callerStart := splitProcessLifetime(caller)
	ownerPID, ownerStart := splitProcessLifetime(owner)
	if boot == "" || callerPID < 2 || ownerPID < 2 || callerPID == ownerPID {
		return false
	}
	path := make(map[int]localProcess)
	var childStart uint64
	var terminal int64
	for pid := callerPID; pid > 1; {
		proc, ok := read(pid)
		if !ok || childStart != 0 && proc.started > childStart {
			return false
		}
		if _, seen := path[pid]; seen {
			return false
		}
		if proc.terminal != 0 {
			if terminal != 0 && terminal != proc.terminal {
				return false
			}
			terminal = proc.terminal
		}
		path[pid] = proc
		if pid == callerPID && processIdentityToken(pid, boot, proc.stamp) != callerStart {
			return false
		}
		if pid == ownerPID {
			if proc.terminal == 0 || processIdentityToken(pid, boot, proc.stamp) != ownerStart {
				return false
			}
			return processPathStillMatches(path, read)
		}
		childStart, pid = proc.started, proc.parent
	}
	return false
}

// splitProcessLifetime decodes a PID only alongside a nonempty start fingerprint.
func splitProcessLifetime(lifetime string) (int, string) {
	pidText, start, ok := strings.Cut(lifetime, ":")
	pid, err := strconv.Atoi(pidText)
	if !ok || err != nil || strconv.Itoa(pid) != pidText || len(start) != 64 {
		return 0, ""
	}
	return pid, start
}

// processPathStillMatches rejects a path that changed during the kernel reads.
func processPathStillMatches(path map[int]localProcess, read func(int) (localProcess, bool)) bool {
	for pid, before := range path {
		if now, ok := read(pid); !ok || now != before {
			return false
		}
	}
	return true
}
