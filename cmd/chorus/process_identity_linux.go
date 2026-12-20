// This file identifies local Linux process lifetimes for Herdr recovery.
package main

import (
	"os"
	"strconv"
	"strings"
)

// readLocalProcess reads parent, controlling terminal, and boot-relative start
// ticks from one procfs record. A zombie is no longer a live caller or owner.
func readLocalProcess(pid int) (localProcess, bool) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return localProcess{}, false
	}
	// Field 2 is the process name in parentheses and can contain spaces or
	// parentheses. Field 22 is the start time, counted from the last boot.
	nameEnd := strings.LastIndexByte(string(stat), ')')
	if nameEnd < 0 {
		return localProcess{}, false
	}
	fields := strings.Fields(string(stat[nameEnd+1:]))
	const parentField, terminalField, startField = 4 - 3, 7 - 3, 22 - 3
	if len(fields) <= startField || fields[0] == "Z" {
		return localProcess{}, false
	}
	parent, parentErr := strconv.Atoi(fields[parentField])
	terminal, terminalErr := strconv.ParseInt(fields[terminalField], 10, 32)
	start, startErr := strconv.ParseUint(fields[startField], 10, 64)
	if parentErr != nil || terminalErr != nil || startErr != nil || start == 0 {
		return localProcess{}, false
	}
	return localProcess{parent: parent, terminal: terminal, started: start, stamp: strconv.FormatUint(start, 10)}, true
}

// processBootID separates identical process timestamps on different boots.
func processBootID() string {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(boot))
}
