package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAntigravitySetupPreservesOtherConnections exercises both setup entry
// points against disposable client settings.
func TestAntigravitySetupPreservesOtherConnections(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, root := t.TempDir(), t.TempDir()
	const (
		origin     = "http://localhost:9440"
		executable = "/opt/homebrew/bin/chorus"
	)
	path := antigravityConfigPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	const original = `{"mcpServers":{"chorus":{"url":"http://127.0.0.1:9440/mcp"},"notes":{"command":"notes"}},"caption":"Keep this"}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	_, state, _ := inspectAntigravityConnection(home, root, origin, executable)
	require.Equal(t, antigravitySetupRequired, state)
	var output bytes.Buffer
	require.NoError(t, setupAntigravityRelay(home, root, origin, executable, &output))
	assert.Contains(t, output.String(), "agy mcp add --type http chorus 'http://127.0.0.1:9440/mcp'")
	config, state, _ := inspectAntigravityConnection(home, root, origin, executable)
	assert.Equal(t, antigravityReady, state)
	assert.JSONEq(t, `{"command":"notes"}`, string(config.servers["notes"]))
	assert.JSONEq(t, `"Keep this"`, string(config.root["caption"]))
	assert.JSONEq(t, `{"command":"/opt/homebrew/bin/chorus","args":["stdio","-addr","localhost:9440","-require-server"]}`,
		string(config.servers["chorus"]))
	assert.Equal(t, os.FileMode(0o600), config.mode)

	_, err := setupMCPConfigs(root, home, "http://localhost:8444/mcp", true)
	require.NoError(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, config.raw, after, "ordinary setup preserves the deliberate Antigravity connection")

	output.Reset()
	require.NoError(t, setupAntigravityRelay(home, root, origin, executable, &output))
	assert.Contains(t, output.String(), "already configured for http://localhost:9440 using /opt/homebrew/bin/chorus")
	_, state, _ = inspectAntigravityConnection(home, root, "http://localhost:8444", executable)
	assert.Equal(t, antigravitySetupRequired, state, "another dashboard requires an explicit relay update")
}

// TestAntigravitySetupMovesManagedConnections verifies the two setup paths
// handle address changes without replacing a client-managed connection.
func TestAntigravitySetupMovesManagedConnections(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, root := t.TempDir(), t.TempDir()
	const (
		oldURL     = `{"mcpServers":{"chorus":{"url":"http://localhost:9440/mcp"}}}`
		origin     = "http://localhost:9450"
		executable = "/opt/new/bin/chorus"
		oldRelay   = `{"mcpServers":{"chorus":{"command":"/opt/old/bin/chorus","args":["stdio","-addr","localhost:9440","-require-server"]}}}`
		custom     = `{"mcpServers":{"chorus":{"url":"https://example.test/mcp","headers":{}}}}`
	)
	path := antigravityConfigPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(oldURL), 0o600))
	_, err := setupMCPConfigs(root, home, origin+"/mcp", true)
	require.NoError(t, err)
	config, err := readAntigravityConfig(path)
	require.NoError(t, err)
	assert.JSONEq(t, `{"url":"http://localhost:9450/mcp"}`, string(config.servers["chorus"]))

	for _, tc := range []struct{ config, undo string }{
		{oldURL, "agy mcp add --type http chorus 'http://localhost:9440/mcp'"},
		{oldRelay, "agy mcp add --type stdio chorus -- '/opt/old/bin/chorus' 'stdio' '-addr' 'localhost:9440' '-require-server'"},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
		var out bytes.Buffer
		assert.NoError(t, setupAntigravityRelay(home, root, origin, executable, &out))
		assert.Contains(t, out.String(), tc.undo)
		_, state, _ := inspectAntigravityConnection(home, root, origin, executable)
		assert.Equal(t, antigravityReady, state)
	}

	require.NoError(t, os.WriteFile(path, []byte(custom), 0o600))
	_, err = setupMCPConfigs(root, home, origin+"/mcp", true)
	require.NoError(t, err)
	assert.Error(t, setupAntigravityRelay(home, root, origin, executable, &bytes.Buffer{}))
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, custom, string(saved))
}

// TestAntigravitySetupRefusesConflicts protects a competing connection and a
// simultaneous edit before setup replaces the user's MCP file.
func TestAntigravitySetupRefusesConflicts(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	const (
		origin     = "http://localhost:9440"
		executable = "/usr/local/bin/chorus"
		other      = `{"mcpServers":{"chorus":{"url":"http://localhost:9441/mcp"}}}`
	)
	path := antigravityConfigPath(home)
	workspace := filepath.Join(root, ".agents", "mcp_config.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(workspace), 0o700))
	require.NoError(t, os.WriteFile(workspace, []byte(other), 0o600))
	var output bytes.Buffer
	assert.ErrorContains(t, setupAntigravityRelay(home, root, origin, executable, &output), workspace)
	_, err := os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist, "a workspace conflict never creates a global connection")

	uncontested := t.TempDir()
	require.NoError(t, setupAntigravityRelay(home, uncontested, origin, executable, &output))
	assert.Contains(t, output.String(), "agy mcp remove chorus")
	prior, state, _ := inspectAntigravityConnection(home, uncontested, origin, executable)
	require.Equal(t, antigravityReady, state)
	require.NoError(t, os.WriteFile(path, []byte(other), 0o600))
	assert.ErrorContains(t, writeAntigravityConfig(path, prior, []byte("{}")), "changed during setup")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, other, string(saved))
}

// TestAntigravitySetupRecognizesTheSameExecutableThroughASymlink accepts a
// different path only when it leads to the same installed executable.
func TestAntigravitySetupRecognizesTheSameExecutableThroughASymlink(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	installed := filepath.Join(root, "chorus")
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.WriteFile(installed, nil, 0o700))
	require.NoError(t, os.Symlink(installed, alias))
	const origin = "http://127.0.0.1:9440"
	require.NoError(t, setupAntigravityRelay(home, root, origin, alias, io.Discard))
	_, state, _ := inspectAntigravityConnection(home, root, origin, installed)
	assert.Equal(t, antigravityReady, state)

	other := filepath.Join(t.TempDir(), "chorus")
	require.NoError(t, os.WriteFile(other, nil, 0o700))
	_, state, _ = inspectAntigravityConnection(home, root, origin, other)
	assert.Equal(t, antigravityConflict, state)
}
