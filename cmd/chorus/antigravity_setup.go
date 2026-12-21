// This file owns Antigravity's local Chorus connection. The explicit setup
// command writes the entry and the dashboard reads the same contract.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type (
	// antigravityConfig keeps one existing config and its Chorus server map
	// together so a replacement can preserve unrelated entries.
	antigravityConfig struct {
		root    map[string]json.RawMessage
		servers map[string]json.RawMessage
		raw     []byte
		mode    os.FileMode
	}

	// antigravityRelay is the complete local MCP entry written by setup.
	antigravityRelay struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
)

const (
	// The launcher lists an installed client even when its connection needs work.
	antigravityReady         = "ready"
	antigravitySetupRequired = "setup_required"
	antigravityConflict      = "conflict"
	antigravityWorkspace     = "workspace_conflict"
)

// setupAntigravityRelay changes only the Antigravity Chorus entry. It can move
// a plain local URL or a managed relay to a new local dashboard. It preserves
// custom entries.
func setupAntigravityRelay(home, root, origin, executable string, out io.Writer) error {
	address, err := antigravityRelayAddress(origin)
	if err != nil {
		return err
	}
	config, state, previous := inspectAntigravityConnection(home, root, origin, executable)
	if state == antigravityWorkspace {
		return fmt.Errorf("check the Chorus entry in %s before connecting Antigravity to the dashboard",
			filepath.Join(root, ".agents", "mcp_config.json"))
	}
	if state == antigravityConflict {
		return fmt.Errorf("check the existing Chorus connection in Antigravity's MCP settings (%s) before running setup again",
			antigravityConfigPath(home))
	}
	if state == antigravityReady {
		fmt.Fprintf(out, "Antigravity is already configured for %s using %s.\n", origin, executable)
		return nil
	}

	entry, err := json.Marshal(antigravityRelay{
		Command: executable,
		Args:    []string{"stdio", "-addr", address, "-require-server"},
	})
	if err != nil {
		return err
	}
	config.servers["chorus"] = entry
	servers, err := json.Marshal(config.servers)
	if err != nil {
		return err
	}
	config.root["mcpServers"] = servers
	replacement, err := json.MarshalIndent(config.root, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAntigravityConfig(antigravityConfigPath(home), config, append(replacement, '\n')); err != nil {
		return err
	}
	fmt.Fprintln(out, "Connected Antigravity to "+origin+". Reopen Add agent in Chorus.")
	if len(previous) == 0 {
		fmt.Fprintln(out, "To undo, run agy mcp remove chorus.")
	} else {
		fmt.Fprintln(out, "To restore the previous connection, run "+strings.Join(previous, " "))
	}
	return nil
}

// inspectAntigravityConnection checks the exact command and loopback endpoint.
// A checkout's competing entry prevents proving which connection agy will use.
func inspectAntigravityConnection(home, root, origin, executable string) (antigravityConfig, string, []string) {
	config, err := readAntigravityConfig(antigravityConfigPath(home))
	if err != nil {
		return antigravityConfig{}, antigravityConflict, nil
	}
	workspace, err := readAntigravityConfig(filepath.Join(root, ".agents", "mcp_config.json"))
	if _, found := workspace.servers["chorus"]; err != nil || found {
		return config, antigravityWorkspace, nil
	}
	entry, found := config.servers["chorus"]
	if !found {
		return config, antigravitySetupRequired, nil
	}
	var fields map[string]any
	if err := json.Unmarshal(entry, &fields); err != nil {
		return config, antigravityConflict, nil
	}
	if previous := managedAntigravityURL(fields); previous != "" {
		return config, antigravitySetupRequired, []string{"agy mcp add --type http chorus", antigravityShellArg(previous)}
	}
	if len(fields) == 2 {
		var relay antigravityRelay
		if err := json.Unmarshal(entry, &relay); err == nil &&
			filepath.IsAbs(relay.Command) && len(relay.Args) == 4 &&
			relay.Args[0] == "stdio" && relay.Args[1] == "-addr" && relay.Args[3] == "-require-server" {
			existing := "http://" + relay.Args[2]
			if _, err := antigravityRelayAddress(existing); err != nil {
				return config, antigravityConflict, nil
			}
			matchingExecutable := sameAntigravityExecutable(relay.Command, executable)
			if matchingExecutable && sameAntigravityOrigin(existing, origin) {
				return config, antigravityReady, nil
			}
			// An explicit setup can replace another Chorus installation's
			// relay entry. A filename alone cannot make that relay ready.
			if !matchingExecutable && filepath.Base(relay.Command) != "chorus" {
				return config, antigravityConflict, nil
			}
			undo := []string{"agy mcp add --type stdio chorus --", antigravityShellArg(relay.Command)}
			for _, arg := range relay.Args {
				undo = append(undo, antigravityShellArg(arg))
			}
			return config, antigravitySetupRequired, undo
		}
	}
	return config, antigravityConflict, nil
}

// sameAntigravityExecutable accepts another path to the same installed binary,
// including a symlink, without accepting an unrelated executable by name.
func sameAntigravityExecutable(command, executable string) bool {
	if command == executable {
		return true
	}
	first, err := os.Stat(command)
	if err != nil || !first.Mode().IsRegular() {
		return false
	}
	second, err := os.Stat(executable)
	return err == nil && os.SameFile(first, second)
}

// managedAntigravityURL identifies the plain loopback URL ordinary setup owns.
// Entries with another transport, remote destination or custom fields stay
// under the user's control.
func managedAntigravityURL(entry any) string {
	fields, ok := entry.(map[string]any)
	if !ok || len(fields) != 1 {
		return ""
	}
	previous, _ := fields["url"].(string)
	if origin, ok := strings.CutSuffix(previous, "/mcp"); ok {
		if _, err := antigravityRelayAddress(origin); err == nil {
			return previous
		}
	}
	return ""
}

// antigravityShellArg quotes a command argument for the local setup instructions.
func antigravityShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// antigravityConfigPath names Antigravity's user-level MCP file.
func antigravityConfigPath(home string) string {
	return filepath.Join(home, ".gemini", "config", "mcp_config.json")
}

// readAntigravityConfig treats an absent file as empty and rejects an
// ambiguous or invalid file before setup can replace it.
func readAntigravityConfig(path string) (antigravityConfig, error) {
	config := antigravityConfig{
		root: make(map[string]json.RawMessage), servers: make(map[string]json.RawMessage), mode: 0o600,
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	if !info.Mode().IsRegular() {
		return config, fmt.Errorf("%s is not a regular Antigravity configuration file", path)
	}
	config.mode = info.Mode().Perm()
	config.raw, err = os.ReadFile(path)
	if err != nil {
		return config, err
	}
	if len(bytes.TrimSpace(config.raw)) == 0 {
		return config, nil
	}
	if err := json.Unmarshal(config.raw, &config.root); err != nil || config.root == nil {
		return config, fmt.Errorf("%s must contain an Antigravity configuration object", path)
	}
	if raw, ok := config.root["mcpServers"]; ok {
		if err := json.Unmarshal(raw, &config.servers); err != nil || config.servers == nil {
			return config, fmt.Errorf("%s must contain an mcpServers object", path)
		}
	}
	return config, nil
}

// antigravityRelayAddress accepts only a local HTTP origin without URL options
// so the resulting relay cannot forward terminal identity to another host.
func antigravityRelayAddress(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() == "" || !localMCPDestination(origin) {
		return "", errors.New("Antigravity setup requires a loopback Chorus address with a port")
	}
	return u.Host, nil
}

// sameAntigravityOrigin accepts the loopback spellings normalized by Chorus.
func sameAntigravityOrigin(a, b string) bool {
	first, err := antigravityRelayAddress(a)
	if err != nil {
		return false
	}
	second, err := antigravityRelayAddress(b)
	if err != nil {
		return false
	}
	left, err := localBaseURL(first)
	if err != nil {
		return false
	}
	right, err := localBaseURL(second)
	return err == nil && left == right
}

// writeAntigravityConfig publishes one complete file and leaves the original
// in place if writing fails. It checks the original again just before replacing it.
func writeAntigravityConfig(path string, prior antigravityConfig, replacement []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create Antigravity configuration folder: %w", err)
	}
	file, err := os.CreateTemp(dir, ".chorus-antigravity-*")
	if err != nil {
		return fmt.Errorf("stage Antigravity connection: %w", err)
	}
	defer func() {
		if removeErr := os.Remove(file.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove staged Antigravity connection: %w", removeErr))
		}
	}()
	writeErr := file.Chmod(prior.mode)
	if writeErr == nil {
		_, writeErr = file.Write(replacement)
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write Antigravity connection: %w", err)
	}
	current, err := readAntigravityConfig(path)
	if err != nil || (current.raw == nil) != (prior.raw == nil) ||
		current.mode != prior.mode || !bytes.Equal(current.raw, prior.raw) {
		return errors.New("Antigravity's configuration changed during setup. Check its Chorus entry and retry")
	}
	if prior.raw == nil {
		if err := os.Link(file.Name(), path); err != nil {
			return fmt.Errorf("create Antigravity connection: %w", err)
		}
	} else if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace Antigravity connection: %w", err)
	}
	return nil
}
