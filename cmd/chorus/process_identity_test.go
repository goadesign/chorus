//go:build darwin || linux

// These tests check the identity of a process reported by the operating system.
package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProcessIdentity is run on a supported host to verify that the kernel
// supplies a repeatable identity for the same live process.
func TestProcessIdentity(t *testing.T) {
	pid := os.Getpid()
	identity := processIdentity(pid)
	require.NotEmpty(t, identity)
	assert.Equal(t, identity, processIdentity(pid))
}

// TestProcessIdentityToken distinguishes both another boot and a reuse of the
// same PID in the current boot.
func TestProcessIdentityToken(t *testing.T) {
	original := processIdentityToken(11, "first boot", "start")
	assert.NotEqual(t, original, processIdentityToken(11, "second boot", "start"))
	assert.NotEqual(t, original, processIdentityToken(11, "first boot", "next start"))
}
