//go:build !darwin && !linux

package main

// waitForClosedOutput leaves collection to finish normally on other systems.
func waitForClosedOutput(output, stop int) bool {
	return false
}
