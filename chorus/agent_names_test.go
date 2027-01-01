package chorus_test

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// TestJoinAllocatesAcrossReplicas proves unverified callers get distinct
// names even when they ask with the same role in different swarms.
func TestJoinAllocatesAcrossReplicas(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	guide := cluster.newAgent(0, "library", "reviewer-1")
	guide.call("join", map[string]any{"channels": []string{"#library"}})
	args := map[string]any{"agent": nil, "channels": []string{"#review"}, "role": "Reviewer"}
	first := cluster.newAgent(0, "library", "unused")
	second := cluster.newAgent(1, "orders", "unused")
	start := make(chan struct{})
	replies := make(chan string, 2)
	for _, peer := range []*emulatedAgent{first, second} {
		go func() {
			<-start
			replies <- peer.call("join", args)
		}()
	}
	close(start)
	var outputs []string
	for range 2 {
		select {
		case result := <-replies:
			outputs = append(outputs, result)
		case <-time.After(5 * time.Second):
			t.Fatal("both replicas did not return their allocated names")
		}
	}
	assert.Contains(t, strings.Join(outputs, "\n"), "Use @reviewer-2")
	assert.Contains(t, strings.Join(outputs, "\n"), "Use @reviewer-3")
	assert.Contains(t, second.call("join", args), `Use @reviewer-4 in swarm "orders"`)
}

// TestAPinCannotAppointAnAgentItPredates pauses publication after the old pin
// checks its recipient. A name reserved in between cannot take over the plan
// when it joins, and the original pin stays readable.
func TestAPinCannotAppointAnAgentItPredates(t *testing.T) {
	const swarm, handle, address, attempt = "library", "peer-1", "t3", "first"
	terminal := testAgentTerminal(address, 17)
	terminal.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": handle, "chorus.row": "peer-" + attempt,
		hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat("a", 64)
	})
	cluster := newTestCluster(t, 3, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithAgentLauncher(&launchDesktop{}),
	})
	leader := cluster.newAgent(0, swarm, "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})

	ready, publish, sent := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(publish) })
	t.Cleanup(finish)
	beforeNextRedisCommand(cluster, "seq:#library", func() {
		close(ready)
		<-publish
	})
	const plan = "Lead: @peer-1 | Earlier plan"
	go func() {
		defer close(sent)
		leader.call("send", map[string]any{"to": "#library", "text": plan, "pin": true})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("pin did not reach publication")
	}
	reserved, err := cluster.replicas[1].svc.ReserveLaunchNameForTest(t.Context(), swarm, attempt)
	require.NoError(t, err)
	require.Equal(t, handle, reserved)
	finish()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the pin did not publish")
	}

	server := cluster.replicas[1].httpServer
	view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	body, err := json.Marshal(map[string]string{"agent": handle, "generation": view.Channels[0].Generation})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		server.URL+"/swarms/library/channels/library/prepare-agent-join", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(chorus.TerminalHeader, address)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	raw, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, readErr)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(raw))

	// The prepared subscription survives the server that saved it. The new
	// replica checks the same terminal before the first Join.
	server.Close()
	require.NoError(t, cluster.replicas[1].svc.Close())
	server = cluster.replicas[2].httpServer
	client := server.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
	issued := cluster.newAgent(2, swarm, handle)
	issued.callExpectingError("join", map[string]any{"agent": nil, "swarm": nil, "channels": []string{}})
	joined := issued.call("join", map[string]any{"agent": nil, "swarm": nil})
	assert.Contains(t, joined, `Use @peer-1 in swarm "library"`)
	assert.Contains(t, joined, "joined #library")
	view, _ = getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.NotNil(t, view.Channels[0].Pin)
	assert.Equal(t, plan, view.Channels[0].Pin.Text)
	assert.Nil(t, view.Channels[0].Pin.Lead)
	assert.Nil(t, view.Channels[0].LeadWithTeam)

	leader.call("send", map[string]any{"to": "#library", "text": "Lead: @peer-1 | New plan", "pin": true})
	view, _ = getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.NotNil(t, view.Channels[0].Pin)
	require.NotNil(t, view.Channels[0].Pin.Lead)
	assert.Equal(t, handle, *view.Channels[0].Pin.Lead)
}

// TestSwarmDirectoryDoesNotRegisterTheCaller compares discovery with the
// inbox and subscription status returned to an agent under its own name.
func TestSwarmDirectoryDoesNotRegisterTheCaller(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	leader := cluster.newAgent(0, "library", "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})
	leader.call("send", map[string]any{"to": "@peer-1", "text": "Mail for the explicit handle"})

	visitor := cluster.newAgent(1, "library", "visitor")
	roster := visitor.call("swarm_directory", nil)
	assert.Contains(t, roster, "@lead")
	assert.Contains(t, roster, "#library")
	assert.NotContains(t, roster, "me:")
	assert.NotContains(t, roster, "dm:")
	assert.NotContains(t, roster, "[unsub,")
	assert.NotContains(t, visitor.call("swarm_directory", nil), "@visitor")
	leaderDirectory := leader.call("who", nil)
	assert.Contains(t, leaderDirectory, "me: @lead")
	assert.Contains(t, leaderDirectory, "dm: 0 unread")
	assert.Contains(t, leaderDirectory, "#library [sub,")

	reserved, err := cluster.replicas[1].svc.ReserveLaunchNameForTest(t.Context(), "library", "first")
	require.NoError(t, err)
	assert.Equal(t, "peer-2", reserved, "the earlier inbox belongs to the explicit handle")
	explicit := cluster.newAgent(1, "library", "peer-1")
	joined := explicit.call("join", map[string]any{"channels": []string{"#library"}})
	assert.Contains(t, joined, "1 unread. Call read")
	assert.Contains(t, explicit.call("read", nil), "Mail for the explicit handle")
}

// TestAnExpiredUnusedNameCannotRegisterExplicitly proves that an assigned
// number cannot be used again after its first-use record expires.
func TestAnExpiredUnusedNameCannotRegisterExplicitly(t *testing.T) {
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithSwarmTTL(time.Hour)})
	service := cluster.replicas[0].svc
	handle, err := service.ReserveLaunchNameForTest(t.Context(), "library", "first")
	require.NoError(t, err)
	require.Equal(t, "peer-1", handle)
	require.NoError(t, cluster.rdb.Del(t.Context(), "chorus:agent-name-reservation:"+handle).Err())
	cluster.advanceClock(2 * time.Hour)
	unused := cluster.newAgent(0, "library", handle)
	assert.Contains(t, unused.callExpectingError("join", map[string]any{
		"channels": []string{"#library"},
	}), "has not joined")
	assert.Contains(t, unused.callExpectingError("who", nil), "has not joined")
	visitor := cluster.newAgent(0, "library", "visitor")
	assert.NotContains(t, visitor.call("swarm_directory", nil), "@peer-1")

	next, err := service.ReserveLaunchNameForTest(t.Context(), "library", "second")
	require.NoError(t, err)
	assert.Equal(t, "peer-2", next)
}

// TestNameAllocationSkipsPinsAndLegacyCaseAcrossReplicas checks that a pin
// and an existing case variant each skip a number and that two dashboard
// reservations on different servers cannot receive the same handle.
func TestNameAllocationSkipsPinsAndLegacyCaseAcrossReplicas(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	leader := cluster.newAgent(0, "library", "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})
	leader.call("send", map[string]any{"to": "#library", "text": "Lead: @peer-1 | Earlier plan", "pin": true})
	legacy := cluster.newAgent(1, "elsewhere", "Peer-2")
	legacy.call("who", nil)

	type reservationResult struct {
		handle string
		err    error
	}
	results := make(chan reservationResult, len(cluster.replicas))
	start := make(chan struct{})
	for i, replica := range cluster.replicas {
		go func() {
			<-start
			handle, err := replica.svc.ReserveLaunchNameForTest(t.Context(), "library", fmt.Sprintf("attempt-%d", i))
			results <- reservationResult{handle: handle, err: err}
		}()
	}
	close(start)
	var names []string
	for range cluster.replicas {
		outcome := <-results
		require.NoError(t, outcome.err)
		names = append(names, outcome.handle)
	}
	assert.ElementsMatch(t, []string{"peer-3", "peer-4"}, names)
	assert.Contains(t, legacy.call("who", nil), "@Peer-2")
	explicit := cluster.newAgent(1, "library", "peer-1")
	assert.Contains(t, explicit.call("join", map[string]any{"channels": []string{"#library"}}), "@peer-1")
}
