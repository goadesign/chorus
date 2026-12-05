// This test checks that a macOS process label uses the kernel's start time.
package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestProcessIdentityUsesDarwinStartTime compares the reported process label
// with the start time of the current process recorded by the kernel.
func TestProcessIdentityUsesDarwinStartTime(t *testing.T) {
	pid := os.Getpid()
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	require.NoError(t, err)
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	require.NoError(t, err)
	start := fmt.Sprintf("%d:%d", info.Proc.P_starttime.Sec, info.Proc.P_starttime.Usec)
	assert.Equal(t, processIdentityToken(pid, boot, start), processIdentity(pid))
}
