// This file identifies local macOS process lifetimes for Herdr recovery.
package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from sys/proc.h. The kernel retains a process's PID
// and start time until its parent collects its exit status.
const darwinZombie = 5

// processIdentity identifies the given PID within this boot using the start
// time recorded by the kernel. An absent or unverified process has no identity.
func processIdentity(pid int) string {
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(proc.Proc.P_pid) != pid || proc.Proc.P_starttime.Sec <= 0 ||
		proc.Proc.P_stat == darwinZombie {
		return ""
	}
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || boot == "" {
		return ""
	}
	start := proc.Proc.P_starttime
	return processIdentityToken(pid, boot, fmt.Sprintf("%d:%d", start.Sec, start.Usec))
}
