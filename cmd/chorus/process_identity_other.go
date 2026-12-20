//go:build !darwin && !linux

// This file keeps terminal recovery disabled on systems without a process
// identity reader. Those systems can still refresh a live registration.
package main

// readLocalProcess returns no evidence on this platform.
func readLocalProcess(int) (localProcess, bool) {
	return localProcess{}, false
}

// processBootID returns no evidence on this platform.
func processBootID() string {
	return ""
}
