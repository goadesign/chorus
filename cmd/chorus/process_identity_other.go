//go:build !darwin && !linux

// This file keeps terminal recovery disabled on systems without a process
// identity reader. Those systems can still refresh a live registration.
package main

// processIdentity returns no evidence on this platform.
func processIdentity(int) string {
	return ""
}
