// This test checks that a macOS process label uses the kernel's start time.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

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

// TestProcessIdentityRejectsAnExitedDarwinChild uses a real child because
// Darwin retains its PID and start time after exit, until the parent waits.
// Closing the child's input triggers the transition without a long-lived task.
func TestProcessIdentityRejectsAnExitedDarwinChild(t *testing.T) {
	// The child's context stays valid until cleanup reaps it.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	child := exec.CommandContext(ctx, "/bin/cat")
	input, err := child.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	t.Cleanup(func() { assert.NoError(t, child.Wait()) })
	pid := child.Process.Pid
	require.NotEmpty(t, processIdentity(pid), "the original child is running")
	require.NoError(t, input.Close())
	const zombie = 5 // Darwin's SZOMB in sys/proc.h.
	require.Eventually(t, func() bool {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		return err == nil && info.Proc.P_stat == zombie
	}, 2*time.Second, 3*time.Millisecond)
	assert.Empty(t, processIdentity(pid), "the exited child still has a start time in the kernel")
}
