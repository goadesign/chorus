// This test checks the process identity reported by the local operating system.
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
