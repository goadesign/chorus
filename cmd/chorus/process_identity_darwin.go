// This file identifies local macOS process lifetimes for Herdr recovery.
package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from sys/proc.h. The kernel retains a process's PID
// and start time until its parent collects its exit status.
const darwinZombie = 5

// readLocalProcess reads this process's parent, controlling terminal, and start
// time from one kernel record. A zombie is no longer a live caller or owner.
func readLocalProcess(pid int) (localProcess, bool) {
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(proc.Proc.P_pid) != pid || proc.Proc.P_starttime.Sec <= 0 ||
		proc.Proc.P_stat == darwinZombie {
		return localProcess{}, false
	}
	start := proc.Proc.P_starttime
	terminal := int64(proc.Eproc.Tdev)
	if terminal == -1 {
		terminal = 0
	}
	return localProcess{
		parent: int(proc.Eproc.Ppid), terminal: terminal,
		started: uint64(start.Sec)*1_000_000 + uint64(start.Usec),
		stamp:   fmt.Sprintf("%d:%d", start.Sec, start.Usec),
	}, true
}

// processBootID separates identical process timestamps on different boots.
func processBootID() string {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	return boot
}
