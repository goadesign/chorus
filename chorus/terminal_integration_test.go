// This file exercises terminal claims from Chorus's HTTP entry points.
package chorus_test

import (
	"context"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// terminalInventory returns stable terminal records and applies the same
// partial label writes as Herdr. The test server and the test share it.
type terminalInventory struct {
	// mu serializes label writes and snapshots across HTTP handlers.
	mu sync.Mutex
	// records owns label maps; writes replace them so earlier snapshots stay valid.
	records map[string]hcdriver.Terminal
}

// TestTerminalClaimsFollowMCPMembership verifies the daemon owns the terminal
// from join through the final leave and refuses the same handle in another pane.
func TestTerminalClaimsFollowMCPMembership(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		"t1": testAgentTerminal("t1", 11),
		"t2": testAgentTerminal("t2", 22),
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true })
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	server := cluster.replicas[0].httpServer
	client := server.Client()
	underlying := client.Transport
	selectTerminal := func(address string) {
		client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: address}
	}
	labels := func(address string) map[string]string {
		term, found, err := inventory.Terminal(t.Context(), address)
		require.NoError(t, err)
		require.True(t, found)
		return term.Labels
	}
	const swarm = "terminal-claims"
	api := cluster.newAgent(0, swarm, "api")
	join := map[string]any{"channels": []string{"#work", "#other"}}
	selectTerminal("t1")
	assert.Contains(t, api.call("join", join), "joined #work")
	assert.Equal(t, map[string]string{"chorus.swarm": swarm, "chorus.handle": "api", "chorus.bound": "11"}, labels("t1"))

	selectTerminal("t2")
	api.callExpectingError("join", join)
	status, body := collectForTerminal(t, server.URL, client)
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, "api is already bound to terminal t1")
	assert.Empty(t, labels("t2"))

	selectTerminal("t1")
	assert.Equal(t, "left #other", api.call("leave", map[string]any{"channels": []string{"#other"}}))
	assert.Equal(t, "api", labels("t1")["chorus.handle"])
	assert.Equal(t, "left #work", api.call("leave", map[string]any{"channels": []string{"#work"}}))
	assert.Empty(t, labels("t1"))

	// A participant that first joined over plain HTTP can identify its terminal
	// on any subsequent tool call or on its first CLI watch.
	for _, operation := range []string{"who", "send", "read", "watch"} {
		t.Run(operation, func(t *testing.T) {
			client.Transport = underlying
			api.call("join", map[string]any{"channels": []string{"#work"}})
			require.Empty(t, labels("t1"))
			selectTerminal("t1")
			switch operation {
			case "send":
				api.call("send", map[string]any{"to": "#work", "text": "ready"})
			case "watch":
				status, body := collectForTerminal(t, server.URL, client)
				assert.Equal(t, http.StatusOK, status)
				assert.Contains(t, body, "none")
			default:
				api.call(operation, map[string]any{})
			}
			assert.Equal(t, "api", labels("t1")["chorus.handle"])
			api.call("leave", map[string]any{"channels": []string{"#work"}})
		})
	}
}

// TestRecoveredFinalLeaveReleasesTerminal interrupts the last-channel leave
// after unsubscribing. The periodic check records it as left and removes the
// Herdr labels even though the terminal never retries the request.
func TestRecoveredFinalLeaveReleasesTerminal(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true })
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	replica := cluster.replicas[0]
	client := replica.httpServer.Client()
	underlying := client.Transport
	lead := cluster.newAgent(0, "recover-terminal-leave", "lead")
	api := cluster.newAgent(0, "recover-terminal-leave", "api")
	channels := map[string]any{"channels": []string{"#work"}}
	lead.call("join", channels)
	lead.call("send", map[string]any{"to": "#work", "text": "Goal: finish the review", "pin": true})
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
	api.call("join", channels)

	failNextRedisCommand(cluster, "mention:lead:#work")
	api.callExpectingError("leave", channels)
	before, _, err := inventory.Terminal(t.Context(), "t1")
	require.NoError(t, err)
	require.Equal(t, "api", before.Labels["chorus.handle"], "the final departure is not saved yet")

	replica.svc.CheckDepartures(t.Context())
	client.Transport = underlying
	assert.Equal(t, "#work#2 ! api left #work", lead.call("read", map[string]any{"mentions_only": true}))
	api.callExpectingError("read", map[string]any{})
	after, _, err := inventory.Terminal(t.Context(), "t1")
	require.NoError(t, err)
	assert.Empty(t, after.Labels)
}

// collectForTerminal invokes the same route as the CLI through the supplied
// client so tests can attach the claiming terminal to the collection request.
func collectForTerminal(t *testing.T, base string, client *http.Client) (int, string) {
	t.Helper()
	response, err := client.Post(base+"/watch/collect", "application/json",
		strings.NewReader(`{"agent":"api","wait_sec":0,"limit":20,"mentions_only":true}`))
	require.NoError(t, err)
	defer func() { assert.NoError(t, response.Body.Close()) }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(body)
}

// testAgentTerminal represents a local terminal whose agent is in the foreground.
func testAgentTerminal(address string, pid int) hcdriver.Terminal {
	return hcdriver.Terminal{
		Address:    address,
		State:      "live",
		PID:        &pid,
		Foreground: &hcdriver.Foreground{PID: pid, Argv: []string{"agent"}},
	}
}

// Terminal loads the named terminal record.
func (f *terminalInventory) Terminal(_ context.Context, address string) (hcdriver.Terminal, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	terminal, found := f.records[address]
	return terminal, found, nil
}

// Terminals loads all terminal records, which are live in this fixture.
func (f *terminalInventory) Terminals(context.Context, bool) ([]hcdriver.Terminal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	terminals := make([]hcdriver.Terminal, 0, len(f.records))
	for _, terminal := range f.records {
		terminals = append(terminals, terminal)
	}
	return terminals, nil
}

// SetLabels replaces only the named labels and leaves previous observations
// immutable for the caller.
func (f *terminalInventory) SetLabels(_ context.Context, address string, updates map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	terminal := f.records[address]
	terminal.Labels = make(map[string]string, len(terminal.Labels)+len(updates))
	maps.Copy(terminal.Labels, f.records[address].Labels)
	for key, value := range updates {
		if value == "" {
			delete(terminal.Labels, key)
		} else {
			terminal.Labels[key] = value
		}
	}
	f.records[address] = terminal
	return nil
}
