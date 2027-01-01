// This file checks registration and departure through verified terminal callers.
package chorus_test

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTerminalOutageDoesNotStopChorus verifies that a local agent can still
// join, exchange messages and leave when Herdr cannot read its terminal.
func TestTerminalOutageDoesNotStopChorus(t *testing.T) {
	bindings := hcdriver.NewBindings(unavailableTerminalLabels{}, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	client := c.replicas[0].httpServer.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t9"}
	const swarm = "unavailable-terminal"
	worker := c.newAgent(0, swarm, "worker")
	guide := c.newAgent(0, swarm, "guide")
	channels := map[string]any{"channels": []string{"#work"}}
	assert.Contains(t, worker.call("join", channels), "joined #work")
	assert.Contains(t, worker.call("who", nil), "@worker")
	assert.Contains(t, worker.call("send", map[string]any{"to": "#work", "text": "ready"}), "sent #work#1")
	assert.Equal(t, "none", worker.call("read", map[string]any{}))
	guide.call("join", channels)
	guide.call("send", map[string]any{"to": "#work", "text": "@worker message while Herdr is down"})

	watch, err := client.Post(
		c.replicas[0].httpServer.URL+"/watch/signal/collect", "application/json",
		strings.NewReader(`{"agent":"worker","wait_sec":0,"limit":20,"mentions_only":true}`),
	)
	require.NoError(t, err)
	defer func() { assert.NoError(t, watch.Body.Close()) }()
	data, err := io.ReadAll(watch.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, watch.StatusCode, string(data))
	assert.Contains(t, string(data), "#work: 1 new. Call read.")
	assert.Equal(t, "left #work", worker.call("leave", channels))
	worker.callExpectingError("read", map[string]any{})
}

// TestTerminalClaimsFollowMCPMembership verifies the daemon owns the terminal
// from join through the final leave and refuses the same handle in another pane.
func TestTerminalClaimsFollowMCPMembership(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		"t1": testAgentTerminal("t1", 11),
		"t2": testAgentTerminal("t2", 22),
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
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
	result := api.callWithWatchHint("join", join)
	assert.Contains(t, result, "joined #work")
	assert.Contains(t, result, "Run `chorus watch api` as a background command")
	assert.Equal(t, map[string]string{"chorus.swarm": swarm, "chorus.handle": "api", "chorus.bound": "11"}, labels("t1"))
	send := map[string]any{"to": "#work", "text": "ready"}
	assert.Contains(t, api.call("send", send), "Run `chorus watch api` as a background command")

	// The shared watch fact stays available when Herdr cannot read the terminal.
	inventory.mu.Lock()
	inventory.unavailable = true
	inventory.mu.Unlock()
	duringOutage := api.call("send", send)
	assert.Contains(t, duringOutage, "sent #work#2")
	assert.Contains(t, duringOutage, "Run `chorus watch api` as a background command")
	inventory.mu.Lock()
	inventory.unavailable = false
	inventory.mu.Unlock()

	// An attached client can have an inherited address that Herdr no longer
	// recognizes. It must not get wake instructions for the owner in t1.
	selectTerminal("t9")
	assert.Contains(t, api.callWithWatchHint("join", join), "Run `chorus watch api` as a background command")
	assert.Contains(t, api.call("send", send), "Run `chorus watch api` as a background command")
	assert.Equal(t, "api", labels("t1")["chorus.handle"])

	selectTerminal("t2")
	api.callExpectingError("join", join)
	status, body := collectForTerminal(t, server.URL, client)
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, "api is already bound to terminal t1")
	assert.Empty(t, labels("t2"))
	api.callExpectingError("leave", map[string]any{"channels": []string{"#work", "#other"}})
	assert.Equal(t, "api", labels("t1")["chorus.handle"], "the refused pane cannot clear the owner's labels")
	api.callExpectingError("join", join)

	selectTerminal("t1")
	assert.Equal(t, "left #other", api.call("leave", map[string]any{"channels": []string{"#other"}}))
	assert.Equal(t, "api", labels("t1")["chorus.handle"])
	assert.Equal(t, "left #work", api.call("leave", map[string]any{"channels": []string{"#work"}}))
	assert.Empty(t, labels("t1"))

	// A participant that first joined over plain HTTP can identify its terminal
	// on Join, Send, Read, or its first CLI watch. Who only reads the roster.
	for _, operation := range []string{"join", "send", "read", "watch"} {
		t.Run(operation, func(t *testing.T) {
			client.Transport = underlying
			api.call("join", map[string]any{"channels": []string{"#work"}})
			require.Empty(t, labels("t1"))
			selectTerminal("t1")
			assert.Contains(t, api.call("who", nil), "@api")
			assert.Empty(t, labels("t1"))
			switch operation {
			case "join":
				api.call("join", map[string]any{"channels": []string{"#work"}})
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

// TestEitherLiveMatchingTerminalCanLeave covers an idle launcher pane whose
// handle was claimed by another pane before the launcher pane started an agent.
func TestEitherLiveMatchingTerminalCanLeave(t *testing.T) {
	for _, leaving := range []string{"t1", "t2"} {
		t.Run(leaving, func(t *testing.T) {
			const swarm = "launcher-overlap"
			launcher := testAgentTerminal("t1", 11)
			launcher.Foreground = &hcdriver.Foreground{PID: 11, Argv: []string{"zsh"}}
			launcher.Labels = map[string]string{"chorus.swarm": swarm, "chorus.handle": "api"}
			inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
				"t1": launcher, "t2": testAgentTerminal("t2", 22),
			}}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
			cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			api := cluster.newAgent(0, swarm, "api")
			client := cluster.replicas[0].httpServer.Client()
			underlying := client.Transport
			channels := map[string]any{"channels": []string{"#work"}}
			client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t2"}
			require.Contains(t, api.call("join", channels), "joined #work")
			client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
			api.callExpectingError("leave", channels)
			inventory.mu.Lock()
			launcher.Foreground = &hcdriver.Foreground{PID: 12, Argv: []string{"agent"}}
			inventory.records["t1"] = launcher
			inventory.mu.Unlock()
			require.Contains(t, api.call("join", channels), "joined #work")

			client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: leaving}
			assert.Equal(t, "left #work", api.call("leave", channels))
			managed, _, err := inventory.Terminal(t.Context(), "t2")
			require.NoError(t, err)
			assert.Empty(t, managed.Labels)
			launcherAfter, _, err := inventory.Terminal(t.Context(), "t1")
			require.NoError(t, err)
			assert.Equal(t, launcher.Labels, launcherAfter.Labels)
		})
	}
}

// TestTerminalKeepsItsSwarmAfterItsHandleMoves follows one running terminal
// whose agent stops being reachable. While the agent is dormant, its handle
// cannot register in another swarm. Once the first swarm has forgotten the
// handle and another session registered it in a second swarm, a call from the
// terminal is refused instead of being answered in the second swarm, and its
// labels stay. A join from the terminal moves it, keeping the original owner.
func TestTerminalKeepsItsSwarmAfterItsHandleMoves(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		"t1": testAgentTerminal("t1", 11), "t2": testAgentTerminal("t2", 22),
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
	cluster := newTestCluster(t, 1, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithOnlineWindow(2 * time.Minute),
		chorus.WithSwarmTTL(time.Hour),
	})
	ctx := t.Context()
	svc := cluster.replicas[0].svc
	client := cluster.replicas[0].httpServer.Client()
	underlying := client.Transport
	fromTerminal := claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
	client.Transport = fromTerminal
	channels := map[string]any{"channels": []string{"#work"}}
	cluster.newAgent(0, "first", "api").call("join", channels)
	inventory.mu.Lock()
	bound := inventory.records["t1"]
	bound.Foreground = nil
	inventory.records["t1"] = bound
	inventory.mu.Unlock()
	labels := func() map[string]string {
		term, _, err := inventory.Terminal(ctx, "t1")
		require.NoError(t, err)
		return term.Labels
	}

	cluster.advanceClock(3 * time.Minute)
	svc.CheckDepartures(ctx)
	api := cluster.newAgent(0, "second", "api")
	client.Transport = underlying
	api.callExpectingError("join", channels)

	cluster.advanceClock(2 * time.Hour)
	svc.CheckDepartures(ctx)
	api.call("join", channels)
	client.Transport = fromTerminal
	status, body := collectForTerminal(t, cluster.replicas[0].httpServer.URL, client)
	assert.NotEqual(t, http.StatusOK, status, body)
	assert.Contains(t, body, `@api in this terminal registered in swarm \"first\"`)
	assert.Equal(t, "first", labels()["chorus.swarm"], "a refused call leaves the labels")
	api.callExpectingError("leave", channels)
	view, _ := getView(t, cluster.replicas[0].httpServer.URL, "second", "", 0, http.StatusOK)
	work := viewChannelNamed(t, view, "#work")
	var subscribers []string
	for _, position := range work.Positions {
		subscribers = append(subscribers, position.Handle)
	}
	assert.Contains(t, subscribers, "api", "the refused leave keeps the other session's subscription")

	api.call("join", channels)
	assert.Equal(t, "second", labels()["chorus.swarm"])
	assert.Equal(t, "11", labels()["chorus.bound"])
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t2"}
	api.callExpectingError("join", channels)
}

// TestTerminalClaimDoesNotOutliveConcurrentLeave pauses a claiming read at
// Herdr and starts a leave on another replica. The leave cannot clear the
// registration while that read might still put labels on the terminal.
func TestTerminalClaimDoesNotOutliveConcurrentLeave(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	lookup := &pausedTerminalLookup{terminalInventory: inventory, started: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(lookup.resume) })
	defer resume()
	bindings := hcdriver.NewBindings(lookup, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
	cluster := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	api, other := cluster.newAgent(0, "leave-during-bind", "api"), cluster.newAgent(1, "leave-during-bind", "api")
	channels := map[string]any{"channels": []string{"#work"}}
	api.call("join", channels)
	client := cluster.replicas[0].httpServer.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t1"}
	read, left := make(chan string, 1), make(chan string, 1)
	go func() { read <- api.call("read", map[string]any{}) }()
	select {
	case <-lookup.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the claiming read did not reach Herdr")
	}

	const holders = "semaphore:chorus:participant:api:holders"
	count, err := cluster.rdb.ZCard(t.Context(), holders).Result()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "the read holds the registration while Herdr has not answered")
	waiting := make(chan struct{})
	beforeNextRedisCommand(cluster, holders, func() { close(waiting) })
	go func() { left <- other.call("leave", channels) }()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("the leave did not attempt to take the same lease")
	}
	resume()
	select {
	case out := <-read:
		assert.Equal(t, "none", out)
	case <-time.After(3 * time.Second):
		t.Fatal("the read did not finish after Herdr answered")
	}
	select {
	case out := <-left:
		assert.Equal(t, "left #work", out)
	case <-time.After(3 * time.Second):
		t.Fatal("the leave did not finish after the claiming read")
	}
	term, _, err := inventory.Terminal(t.Context(), "t1")
	require.NoError(t, err)
	assert.Empty(t, term.Labels)
}

// TestRecoveredFinalLeaveReleasesTerminal interrupts the last-channel leave
// after unsubscribing. The periodic check records it as left and removes the
// Herdr labels even though the terminal never retries the request.
func TestRecoveredFinalLeaveReleasesTerminal(t *testing.T) {
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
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
