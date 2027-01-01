package chorus_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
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

// TestOrdinaryTerminalReturnsWithKnownName protects a live owner and lets a
// named local client return after its earlier program has stopped.
func TestOrdinaryTerminalReturnsWithKnownName(t *testing.T) {
	const swarm, original, replacement = "orders", "t3", "t4"
	var stopped atomic.Bool
	alive := func(pid int) bool { return pid != 17 || !stopped.Load() }
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		original: testAgentTerminal(original, 17), replacement: testAgentTerminal(replacement, 18),
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", alive, func(pid int) string {
		if !alive(pid) {
			return ""
		}
		return strings.Repeat("a", 64)
	})
	c := newTestCluster(t, 3, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	firstClient := c.replicas[0].httpServer.Client()
	firstClient.Transport = claimedTerminalTransport{RoundTripper: firstClient.Transport, address: original}
	returnClient := c.replicas[1].httpServer.Client()
	returnClient.Transport = claimedTerminalTransport{RoundTripper: returnClient.Transport, address: replacement}
	first := c.newAgent(0, swarm, "unused")
	returning := c.newAgent(1, swarm, "reviewer-1")
	guide := c.newAgent(2, swarm, "guide")
	guide.call("join", map[string]any{"channels": []string{"#review", "#release"}})
	assert.Contains(t, first.call("join", map[string]any{
		"agent": nil, "channels": []string{"#review", "#release"}, "role": "Reviewer",
	}), "Use @reviewer-1")
	args := map[string]any{"channels": []string{"#review"}}
	assert.Contains(t, returning.callExpectingError("join", args), "different thread or terminal")
	stopped.Store(true)
	inventory.mu.Lock()
	inventory.unavailable = true
	inventory.mu.Unlock()
	assert.Contains(t, returning.callExpectingError("join", args), "could not verify the calling terminal")
	assert.Contains(t, returning.callExpectingError("join", map[string]any{
		"agent": nil, "channels": []string{"#review"}, "role": "Reviewer",
	}), "could not verify the calling terminal")
	inventory.mu.Lock()
	inventory.unavailable = false
	inventory.mu.Unlock()
	guide.send("@reviewer-1", "Waiting in the old inbox", 0)
	guide.send("#release", "Waiting in the old channel", 0)
	assert.Contains(t, returning.call("join", args), "Use @reviewer-1")
	unread := returning.call("read", nil)
	assert.Contains(t, unread, "Waiting in the old inbox")
	assert.Contains(t, unread, "Waiting in the old channel")

	inventory.mu.Lock()
	started := testAgentTerminal(original, 19)
	started.Labels = inventory.records[original].Labels
	inventory.records[original] = started
	inventory.mu.Unlock()
	assert.Contains(t, first.call("join", map[string]any{
		"agent": nil, "channels": []string{"#review"}, "role": "Reviewer",
	}), "Use @reviewer-2")
}

// TestFirstJoinRequiresTerminalProof refuses to publish a name when the
// terminal's actual claim fails. A committed label can finish on retry.
func TestFirstJoinRequiresTerminalProof(t *testing.T) {
	for _, mode := range []string{"inventory fails", "label response lost", "lifetime unavailable"} {
		t.Run(mode, func(t *testing.T) {
			const swarm, address = "orders", "t3"
			inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
				address: testAgentTerminal(address, 17),
			}}
			var unverified atomic.Bool
			switch mode {
			case "inventory fails":
				inventory.listErr = io.ErrUnexpectedEOF
			case "label response lost":
				inventory.labelReplyLost = true
			case "lifetime unavailable":
				unverified.Store(true)
			}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
				if unverified.Load() {
					return ""
				}
				return strings.Repeat("a", 64)
			})
			c := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			client := c.replicas[0].httpServer.Client()
			client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
			peer := c.newAgent(0, swarm, "unused")
			guide := c.newAgent(1, swarm, "guide")
			guide.call("join", map[string]any{"channels": []string{"#review"}})
			args := map[string]any{"agent": nil, "channels": []string{"#review"}}
			assert.Contains(t, peer.callExpectingError("join", args), "could not verify the calling terminal")
			assert.NotContains(t, guide.call("who", nil), "@peer-1")
			assert.Contains(t, guide.callExpectingError("send", map[string]any{
				"to": "@peer-1", "text": "Nobody has joined with this name yet",
			}), "has not joined this swarm")
			inventory.mu.Lock()
			inventory.listErr = nil
			labels := inventory.records[address].Labels
			inventory.mu.Unlock()
			unverified.Store(false)
			want := "peer-2"
			if mode == "label response lost" {
				assert.Equal(t, "peer-1", labels["chorus.handle"])
				want = "peer-1"
			} else {
				assert.Empty(t, labels)
			}
			assert.Contains(t, peer.call("join", args), "Use @"+want)
			assert.Contains(t, peer.call("join", args), "Use @"+want)
		})
	}
}

// TestIssuedInboxRetiresAfterFinalLeave distinguishes a dormant agent from
// a departed issued name. Explicit names remain available for returns.
func TestIssuedInboxRetiresAfterFinalLeave(t *testing.T) {
	const swarm = "orders"
	c := newTestCluster(t, 2, nil)
	guide := c.newAgent(0, swarm, "guide")
	guide.call("join", map[string]any{"channels": []string{"#review"}})
	issued := c.newAgent(1, swarm, "peer-1")
	join := map[string]any{"channels": []string{"#review"}}
	assert.Contains(t, issued.call("join", map[string]any{
		"agent": nil, "channels": []string{"#review"},
	}), "Use @peer-1")
	c.advanceClock(6 * time.Minute)
	c.replicas[0].svc.CheckDepartures(t.Context())
	guide.send("@peer-1", "Work for the dormant agent", 0)
	assert.Contains(t, issued.call("read", nil), "Work for the dormant agent")
	issued.call("leave", join)
	assert.Contains(t, guide.callExpectingError("send", map[string]any{
		"to": "@peer-1", "text": "Work after final leave",
	}), "its name is retired. Check who")
	assert.Contains(t, issued.callExpectingError("join", join), "Chorus already issued")
	assert.Equal(t, "1", c.rdb.HGet(t.Context(), "map:chorus:"+swarm+":state:content", "head:@peer-1").Val())

	explicit := c.newAgent(1, swarm, "reviewer")
	explicit.call("join", join)
	explicit.call("leave", join)
	guide.send("@reviewer", "Work for the returning named agent", 0)
	explicit.call("join", join)
	assert.Contains(t, explicit.call("read", nil), "Work for the returning named agent")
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

// TestWhoDoesNotRegisterOrRefreshTheCaller proves that discovery leaves the
// existing profile, registration and unread positions where they were.
func TestWhoDoesNotRegisterOrRefreshTheCaller(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	leader := cluster.newAgent(0, "library", "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})
	leader.call("send", map[string]any{"to": "@peer-1", "text": "Mail for the explicit handle"})

	visitor := cluster.newAgent(1, "library", "visitor")
	roster := visitor.call("who", nil)
	assert.Contains(t, roster, "@lead")
	assert.Contains(t, roster, "#library")
	assert.NotContains(t, roster, "me:")
	assert.NotContains(t, roster, "dm:")
	assert.NotContains(t, roster, "[unsub,")
	assert.NotContains(t, visitor.call("who", nil), "@visitor")
	assert.Contains(t, visitor.callExpectingError("read", nil), "call join to register")
	const key = "map:chorus:library:state:content"
	before, err := cluster.rdb.HGetAll(t.Context(), key).Result()
	require.NoError(t, err)
	cluster.advanceClock(time.Minute)
	assert.Contains(t, leader.call("who", nil), "#library [head #0]")
	after, err := cluster.rdb.HGetAll(t.Context(), key).Result()
	require.NoError(t, err)
	assert.Equal(t, before, after)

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
	visitor := cluster.newAgent(0, "library", "visitor")
	assert.NotContains(t, visitor.call("who", nil), "@peer-1")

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
	legacy.call("join", map[string]any{"channels": []string{"#work"}})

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
