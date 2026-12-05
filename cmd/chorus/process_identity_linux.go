// This file identifies local Linux process lifetimes for Herdr recovery.
package main

import (
	"os"
	"strconv"
	"strings"
)

// processIdentity identifies the given PID within this boot using the start
// ticks recorded in procfs. An absent or unverified process has no identity.
func processIdentity(pid int) string {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// Field 2 is the process name in parentheses and can contain spaces or
	// parentheses. Field 22 is the start time, counted from the last boot.
	nameEnd := strings.LastIndexByte(string(stat), ')')
	if nameEnd < 0 {
		return ""
	}
	fields := strings.Fields(string(stat[nameEnd+1:]))
	const startField = 22 - 3
	if len(fields) <= startField || fields[0] == "Z" {
		return ""
	}
	start, err := strconv.ParseUint(fields[startField], 10, 64)
	if err != nil || start == 0 {
		return ""
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || len(boot) == 0 {
		return ""
	}
	return processIdentityToken(pid, strings.TrimSpace(string(boot)), strconv.FormatUint(start, 10))
}
