// This file checks which local Codex thread may use an existing Chorus handle.
package chorus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/pulse/rmap"
)

// TestJoinRecoversFromTheSameConversation checks the retry on a different
// server after the first goes away. Discarding the reply cannot discard mail.
func TestJoinRecoversFromTheSameConversation(t *testing.T) {
	const swarm = "orders"
	c := newTestCluster(t, 2, nil)
	guide := c.newAgent(1, swarm, "guide")
	guide.call("join", map[string]any{"channels": []string{"#review"}})
	guide.call("send", map[string]any{"to": "#review", "text": "Review the order workflow", "pin": true})
	first := c.newAgent(0, swarm, "unused")
	second := c.newAgent(1, swarm, "unused")
	args := map[string]any{"agent": nil, "channels": []string{"#review"}, "role": "Reviewer"}
	start := make(chan struct{})
	replies := make(chan string, 2)
	for _, replica := range []*emulatedAgent{first, second} {
		go func() {
			<-start
			replies <- codexCall(t, replica, codexRoot, "join", args, false)
		}()
	}
	close(start)
	for range 2 {
		select {
		case reply := <-replies:
			assert.Contains(t, reply, `Use @reviewer-1 in swarm "orders"`)
		case <-time.After(5 * time.Second):
			t.Fatal("both replicas did not return the same conversation's name")
		}
	}
	guide.send("@reviewer-1", "First assignment", 0)
	c.replicas[0].httpServer.Close()
	require.NoError(t, c.replicas[0].svc.Close())
	retry := c.newAgent(1, swarm, "reviewer-1")
	result := codexCall(t, retry, codexRoot, "join", args, false)
	assert.Contains(t, result, `Use @reviewer-1 in swarm "orders"`)
	assert.Contains(t, result, "Review the order workflow")
	assert.Contains(t, result, "1 unread. Call read")
	assert.Contains(t, result, "chorus watch reviewer-1")
	assert.NotContains(t, result, "First assignment")
	refusal := codexCall(t, retry, codexChild, "read", nil, true)
	assert.Contains(t, refusal, "resume the owning Codex conversation")
	assert.Contains(t, codexCall(t, retry, codexRoot, "read", nil, false), "First assignment")
	assert.Contains(t, codexCall(t, retry, codexChild, "join", args, false), "Use @reviewer-2")
}

// TestJoinRecoversFromTheSameTerminal checks a helper, a different
// conversation, and a restart of the owning conversation in that terminal.
func TestJoinRecoversFromTheSameTerminal(t *testing.T) {
	const swarm, address = "orders", "t3"
	var generation atomic.Int32
	terminal := testAgentTerminal(address, 17)
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat(string(rune('a'+generation.Load())), 64)
	})
	c := newTestCluster(t, 3, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	for _, replica := range c.replicas[:2] {
		client := replica.httpServer.Client()
		client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
	}
	first := c.newAgent(0, swarm, "unused")
	retry := c.newAgent(1, swarm, "reviewer-1")
	args := map[string]any{"agent": nil, "channels": []string{"#review"}, "role": "Reviewer"}
	assert.Contains(t, codexCall(t, first, codexRoot, "join", args, false), "Use @reviewer-1")
	before, _ := getView(t, retry.replica.httpServer.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, before.Agents, 1)
	c.advanceClock(time.Minute)
	parts := map[string]any{"agent": nil, "channels": []string{"#elsewhere"}, "role": "Helper"}
	result := codexCall(t, retry, "", "join", parts, false)
	assert.Contains(t, result, "Use @reviewer-1")
	assert.Contains(t, result, "report your work through @reviewer-1")
	refusal, refused := codexTool(t, retry, codexChild, "join", parts)
	require.True(t, refused, refusal)
	assert.Contains(t, refusal, "Resume the owning Codex conversation or use Add agent")
	after, _ := getView(t, retry.replica.httpServer.URL, swarm, "", 0, http.StatusOK)
	assert.Equal(t, before.Agents, after.Agents, "recovery leaves the registered profile and subscriptions alone")
	assert.Len(t, after.Channels, 1)
	guide := c.newAgent(2, swarm, "guide")
	guide.call("join", map[string]any{"channels": []string{"#review"}})
	saveNativeOrigin(t, c, swarm, "reviewer-1", codexRoot, address, "17:"+strings.Repeat("a", 64))
	guide.send("@reviewer-1", "Review waiting after restart", 0)
	generation.Add(1)
	result = codexCall(t, retry, codexRoot, "join", parts, false)
	assert.Contains(t, result, "Use @reviewer-1")
	assert.Contains(t, result, "joined #review")
	assert.Contains(t, result, "1 unread. Call read")
	assert.NotContains(t, result, "#elsewhere")
	assert.Contains(t, codexCall(t, retry, codexRoot, "read", nil, false), "Review waiting after restart")
	guide.send("@reviewer-1", "Review waiting for a named return", 0)
	generation.Add(1)
	result = codexCall(t, retry, codexRoot, "join", map[string]any{"channels": []string{"#review"}}, false)
	assert.Contains(t, result, "Use @reviewer-1")
	assert.Contains(t, codexCall(t, retry, codexRoot, "read", nil, false), "Review waiting for a named return")
	generation.Add(1)
	assert.Contains(t, codexCall(t, retry, codexChild, "join", args, false), "Use @reviewer-2")
}

// TestJoinFinishesInterruptedAssignmentAfterRestart drives the channel and
// registration APIs through a failed subscription and an owning Codex restart.
func TestJoinFinishesInterruptedAssignmentAfterRestart(t *testing.T) {
	const swarm, address, handle = "orders", "t3", "reviewer-1"
	const stateKey = "map:chorus:" + swarm + ":state:content"
	for _, failure := range []string{"archived before join", "archived during join", "Redis subscription failure"} {
		t.Run(failure, func(t *testing.T) {
			var generation atomic.Int32
			terminal := testAgentTerminal(address, 17)
			inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
				return strings.Repeat(string(rune('a'+generation.Load())), 64)
			})
			c := newTestCluster(t, 3, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			for _, replica := range c.replicas[:2] {
				client := replica.httpServer.Client()
				client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
			}
			first := c.newAgent(0, swarm, "unused")
			retry := c.newAgent(1, swarm, handle)
			guide := c.newAgent(2, swarm, "guide")
			base := guide.replica.httpServer.URL
			guide.call("join", map[string]any{"channels": []string{"#review"}})
			postLocalMessage(t, base, swarm, "publisher", "service", "#archive", "Earlier work", "")
			current := readCloseChannel(t, base, swarm, "#archive")
			archived := make(chan string, 1)
			archive := func() {
				phase := closeChannelAction(t, base, "/swarms/"+swarm+"/channels/archive/close", "sara",
					map[string]string{"revision": current.Lifecycle.Value.Revision}, http.StatusOK)
				archived <- phase.Kind
			}
			channels := []string{"#review", "#archive"}
			wantError := "the channel is closing or archived"
			switch failure {
			case "archived before join":
				archive()
			case "archived during join":
				beforeNextRedisCommand(c, "agent:"+handle, archive)
			case "Redis subscription failure":
				channels = []string{"#review"}
				failNextRedisCommand(c, "sub:"+handle)
				wantError = "injected Redis failure"
			}
			args := map[string]any{"agent": nil, "channels": channels, "role": "Reviewer"}
			refusal, refused := codexTool(t, first, codexRoot, "join", args)
			require.True(t, refused, refusal)
			require.Contains(t, refusal, wantError)
			if failure != "Redis subscription failure" {
				select {
				case phase := <-archived:
					require.Equal(t, "archived", phase)
				default:
					t.Fatal("the selected channel was never closed")
				}
			}
			issued, err := c.rdb.Exists(t.Context(), "chorus:agent-name-counter:reviewer").Result()
			require.NoError(t, err)
			saved, err := c.rdb.HExists(t.Context(), stateKey, "agent:"+handle).Result()
			require.NoError(t, err)
			if failure == "archived before join" {
				assert.Zero(t, issued)
				assert.False(t, saved)
				return
			}
			require.EqualValues(t, 1, issued)
			require.True(t, saved)
			pending, err := c.rdb.HGet(t.Context(), "chorus:agent-name-exceptions", handle).Result()
			require.NoError(t, err)
			require.Equal(t, "awaiting-join", pending)
			guide.send("#review", "A review arrived between Join attempts", 0)
			generation.Add(1)
			result := codexCall(t, retry, codexRoot, "join", map[string]any{
				"agent": nil, "channels": []string{"#review"}, "role": "Reviewer",
			}, false)
			assert.Contains(t, result, "Use @"+handle)
			assert.Contains(t, result, "joined #review")
			assert.NotContains(t, result, "joined #archive")
			pendingCount, err := c.rdb.HExists(t.Context(), "chorus:agent-name-exceptions", handle).Result()
			require.NoError(t, err)
			assert.False(t, pendingCount)
			if failure == "archived during join" {
				assert.Contains(t, result, "1 unread. Call read", "the completed subscription keeps its old position")
				assert.Contains(t, codexCall(t, retry, codexRoot, "read", nil, false), "A review arrived between Join attempts")
			}
			guide.send("@"+handle, "Assignment after the recovered join", 0)
			assert.Contains(t, codexCall(t, retry, codexRoot, "read", nil, false), "Assignment after the recovered join")
		})
	}
}

// TestLiveTerminalRefusesDifferentThreadRegistration checks that discovery
// followed by Join cannot take over a manually named agent that still runs.
// Once its program stops, a new or resumed conversation can reclaim unread mail.
func TestLiveTerminalRefusesDifferentThreadRegistration(t *testing.T) {
	const swarm, address = "orders", "t3"
	var generation atomic.Int32
	terminal := testAgentTerminal(address, 17)
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat(string(rune('a'+generation.Load())), 64)
	})
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	client := c.replicas[0].httpServer.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
	peer := c.newAgent(0, swarm, "reviewer")
	args := map[string]any{"channels": []string{"#review"}}
	assert.Contains(t, codexCall(t, peer, codexRoot, "join", args, false), "joined #review")
	assert.Contains(t, codexCall(t, peer, codexChild, "who", nil, false), "@reviewer")
	refusal, failed := codexTool(t, peer, codexChild, "join", args)
	require.True(t, failed, refusal)
	assert.Contains(t, refusal, "Resume the owning Codex conversation or use Add agent")
	assert.Contains(t, codexCall(t, peer, codexRoot, "read", nil, false), "none")
	generation.Add(1)
	assert.Contains(t, codexCall(t, peer, codexRoot, "join", map[string]any{
		"agent": nil, "channels": []string{"#review"},
	}, false), "Use @reviewer in swarm")

	postLocalMessage(t, c.replicas[0].httpServer.URL, swarm, "guide", "service", "@reviewer", "Check the return", "")
	generation.Add(1)
	refusal = codexCall(t, peer, codexChild, "read", nil, true)
	assert.Contains(t, refusal, `If the original program stopped, call Chorus join with agent "reviewer"`)
	assert.Contains(t, codexCall(t, peer, codexChild, "join", args, false), "1 unread")
	assert.Contains(t, codexCall(t, peer, codexChild, "read", nil, false), "Check the return")

	// With native wake enabled, even the same conversation needs to rejoin
	// when a new program takes over the terminal.
	owner, matched, err := bindings.OwnerIdentity(t.Context(), address, swarm, "reviewer")
	require.NoError(t, err)
	require.True(t, matched)
	require.NotEmpty(t, owner)
	saveNativeOrigin(t, c, swarm, "reviewer", codexChild, address, owner)
	postLocalMessage(t, c.replicas[0].httpServer.URL, swarm, "guide", "service", "@reviewer", "Review the receipt", "")
	generation.Add(1)
	refusal = codexCall(t, peer, codexChild, "read", nil, true)
	assert.Contains(t, refusal, `If the original program stopped, call Chorus join with agent "reviewer"`)
	assert.Contains(t, codexCall(t, peer, codexChild, "join", args, false), "1 unread")
	assert.Contains(t, codexCall(t, peer, codexChild, "read", nil, false), "Review the receipt")
}

const (
	// codexRoot and codexChild identify two independent executing threads.
	codexRoot  = "bed7065f-093f-426a-9811-af2b642cc3bb"
	codexChild = "2335ce12-188e-43ef-8edb-d284d67b4ed6"
)

// TestCodexOriginAllowsPlainRejoin checks that a new conversation can take over
// an ordinary registration without losing unread messages or its subscriptions.
func TestCodexOriginAllowsPlainRejoin(t *testing.T) {
	const swarm, handle = "codex-origin", "api"
	c := newTestCluster(t, 2, nil)
	api := c.newAgent(0, swarm, handle)
	plain := c.newAgent(1, swarm, handle)
	peer := c.newAgent(1, swarm, "lead")
	peer.call("join", map[string]any{"channels": []string{"#lead"}})
	join := map[string]any{"channels": []string{"#work"}}
	// Codex 0.179 can use the legacy protocol. Its Join must bind the same
	// origin that the modern client checks on subsequent calls.
	legacy := postRawJSONRPC(t, api.replica.httpServer.URL+"/mcp", "", "2025-11-25", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "join", "arguments": api.withIdentity("join", join),
			"_meta": map[string]string{"threadId": codexRoot},
		},
	})
	defer legacy.Body.Close()
	var joined struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.NewDecoder(legacy.Body).Decode(&joined))
	require.False(t, joined.Result.IsError)
	require.Len(t, joined.Result.Content, 1)
	assert.Contains(t, joined.Result.Content[0].Text, "joined #work")
	plain.call("join", join)
	peer.send("@api", "Unread before switching threads", 0)
	codexCall(t, api, codexChild, "read", nil, true)
	// Reopening after a crash can call Join while the handle is dormant.
	c.advanceClock(6 * time.Minute)
	assert.Contains(t, codexCall(t, api, codexChild, "join", join, false), "joined #work")
	for _, op := range []struct {
		name string
		args map[string]any
	}{
		{"send", map[string]any{"to": "@lead", "text": "A different thread tried to send"}},
		{"read", nil},
		{"leave", join},
	} {
		refusal := codexCall(t, api, codexRoot, op.name, op.args, true)
		assert.Contains(t, refusal, `call Chorus join from this Codex conversation with agent "api"`)
	}
	assert.NotContains(t, peer.call("read", nil), "A different thread tried to send")
	read := codexCall(t, api, codexChild, "read", nil, false)
	assert.Contains(t, read, "Unread before switching threads")
	peer.send("@api", "Unread before joining from the other thread", 0)
	joinedAgain := codexCall(t, api, codexRoot, "join", join, false)
	assert.Contains(t, joinedAgain, "1 unread. Call read")
	assert.Contains(t, codexCall(t, api, codexRoot, "read", nil, false), "Unread before joining from the other thread")
	codexCall(t, api, codexChild, "read", nil, true)
	codexCall(t, api, codexRoot, "leave", join, false)
	plain.call("join", join)
	peer.send("@api", "For the ordinary replacement", 0)
	codexCall(t, api, codexRoot, "read", nil, true)
	assert.Contains(t, plain.call("read", nil), "For the ordinary replacement")
	plain.call("leave", join)
	codexCall(t, api, codexChild, "join", join, false)
	peer.send("@api", "For the new Codex thread", 0)
	assert.Contains(t, codexCall(t, api, codexChild, "read", nil, false), "For the new Codex thread")
}

// TestCodexOriginRejectsEarlierPlainReadAfterSwitchBack verifies that an old
// read cannot save its selected positions when a new registration has since
// returned to the same thread.
func TestCodexOriginRejectsEarlierPlainReadAfterSwitchBack(t *testing.T) {
	const swarm, handle = "codex-origin-switch-back", "api"
	c := newTestCluster(t, 2, nil)
	api := c.newAgent(0, swarm, handle)
	peer := c.newAgent(1, swarm, "lead")
	peer.call("join", map[string]any{"channels": []string{"#lead"}})
	join := map[string]any{"channels": []string{"#work"}}
	codexCall(t, api, codexRoot, "join", join, false)
	peer.send("@api", "Unread across both switches", 0)
	beforeNextRedisCommand(c, "pulse:stream:chorus:"+swarm+":dm:api:lifecycle", func() {
		codexCall(t, api, codexChild, "join", join, false)
		codexCall(t, api, codexRoot, "join", join, false)
	})
	codexCall(t, api, codexRoot, "read", nil, true)
	read := codexCall(t, api, codexRoot, "read", nil, false)
	assert.Contains(t, read, "Unread across both switches")
}

// TestNativeCodexOriginRejectsEarlierReadAfterRejoin starts from a saved
// native registration, then cuts over while an admitted read is selecting.
// Neither that read nor a fresh cue from the old thread consumes new messages.
func TestNativeCodexOriginRejectsEarlierReadAfterRejoin(t *testing.T) {
	const swarm, handle = "codex-origin-rejoin", "api"
	c := newTestCluster(t, 2, nil)
	api := c.newAgent(0, swarm, handle)
	peer := c.newAgent(1, swarm, "lead")
	peer.call("join", map[string]any{"channels": []string{"#lead"}})
	join := map[string]any{"channels": []string{"#work"}}
	codexCall(t, api, codexRoot, "join", join, false)
	saveNativeOrigin(t, c, swarm, handle, codexRoot, "", "")
	c.replicas[0].httpServer.Close()
	require.NoError(t, c.replicas[0].svc.Close())
	api = c.newAgent(1, swarm, handle)
	codexCall(t, api, "", "read", nil, true)
	assert.Contains(t, codexCall(t, api, codexChild, "who", nil, false), "@api")
	codexCall(t, api, codexChild, "join", join, true)
	peer.send("@api", "Unread before the handoff", 0)
	beforeNextRedisCommand(c, "pulse:stream:chorus:"+swarm+":dm:api:lifecycle", func() {
		codexCall(t, api, codexRoot, "leave", join, false)
		api.call("join", join)
		peer.send("@api", "Unread after the handoff", 0)
	})
	codexCall(t, api, codexRoot, "read", nil, true)
	codexCall(t, api, codexRoot, "read", nil, true)
	read := api.call("read", nil)
	assert.Contains(t, read, "Unread after the handoff")
}

// TestNativeCodexOriginAllowsReclaimAfterManagedProgramStops verifies that
// a different running terminal can reclaim without a Codex thread once the
// terminal that owned native wake stops, while its old thread cannot read.
func TestNativeCodexOriginAllowsReclaimAfterManagedProgramStops(t *testing.T) {
	const swarm, handle = "codex-origin-reclaim", "api"
	var stopped atomic.Bool
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		"t1": testAgentTerminal("t1", 11),
		"t2": testAgentTerminal("t2", 22),
	}}
	alive := func(pid int) bool { return pid != 11 || !stopped.Load() }
	bindings := hcdriver.NewBindings(inventory, "zsh", alive, func(pid int) string {
		if !alive(pid) {
			return ""
		}
		return strconv.Itoa(pid)
	})
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	for i, address := range []string{"t1", "t2"} {
		client := c.replicas[i].httpServer.Client()
		client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
	}
	api := c.newAgent(0, swarm, handle)
	replacement := c.newAgent(1, swarm, handle)
	join := map[string]any{"channels": []string{"#work"}}
	codexCall(t, api, codexRoot, "join", join, false)
	codexCall(t, replacement, codexChild, "join", join, true)
	owner, matched, err := bindings.OwnerIdentity(t.Context(), "t1", swarm, handle)
	require.NoError(t, err)
	require.True(t, matched)
	require.NotEmpty(t, owner)
	saveNativeOrigin(t, c, swarm, handle, codexRoot, "t1", owner)
	codexCall(t, replacement, "", "join", join, true)

	inventory.mu.Lock()
	delete(inventory.records, "t1")
	inventory.mu.Unlock()
	stopped.Store(true)
	refusal := codexCall(t, replacement, codexChild, "read", nil, true)
	assert.Contains(t, refusal, `If the original program stopped, call Chorus join with agent "api"`)
	replacement.call("join", join)
	assert.Equal(t, "none", replacement.call("read", nil))
	codexCall(t, api, codexRoot, "read", nil, true)
}

// TestNativeCodexEntryTimeoutNamesTheFailedOperation checks the terminal
// lookup that runs before Send or Read can select any messages to commit.
func TestNativeCodexEntryTimeoutNamesTheFailedOperation(t *testing.T) {
	const swarm = "codex-entry-terminal-timeout"
	c, inventory, claimant, peer := terminalReadCluster(t, swarm)
	codexCall(t, claimant, codexRoot, "join", map[string]any{"channels": []string{"#work"}}, false)
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, strconv.Itoa)
	owner, matched, err := bindings.OwnerIdentity(t.Context(), "t1", swarm, "api")
	require.NoError(t, err)
	require.True(t, matched)
	saveNativeOrigin(t, c, swarm, "api", codexRoot, "t1", owner)
	peer.call("join", map[string]any{"channels": []string{"#work"}})
	peer.send("@api", "Waiting for the current thread", 0)
	send := map[string]any{"to": "#work", "text": "One post from the current thread"}

	wrongThread := codexCall(t, claimant, codexChild, "send", send, true)
	assert.NotContains(t, wrongThread, "Retry send.")
	inventory.mu.Lock()
	inventory.lookupErr = context.DeadlineExceeded
	inventory.mu.Unlock()
	unsent, refused := codexTool(t, claimant, codexRoot, "send", send)
	require.True(t, refused, unsent)
	assert.Contains(t, unsent, "message not sent:")
	assert.Contains(t, unsent, "context deadline exceeded")
	assert.Contains(t, unsent, "Retry send.")
	unread, refused := codexTool(t, claimant, codexRoot, "read", nil)
	require.True(t, refused, unread)
	assert.Contains(t, unread, "nothing was read:")
	assert.Contains(t, unread, "Retry read.")
	assert.NotContains(t, peer.call("read", nil), "One post from the current thread")

	inventory.mu.Lock()
	inventory.lookupErr = nil
	inventory.mu.Unlock()
	retried := codexCall(t, claimant, codexRoot, "send", send, false)
	assert.Contains(t, retried, "sent #work#")
	assert.Contains(t, retried, "Waiting for the current thread")
	assert.Contains(t, peer.call("read", nil), "One post from the current thread")
}

// TestManagedJoinPreservesRegistrationDuringHerdrFailure checks that Join cannot
// update the profile without proving the saved owner. The same ordinary
// registration can still read and send when the terminal claim is unavailable.
func TestManagedJoinPreservesRegistrationDuringHerdrFailure(t *testing.T) {
	const swarm, handle = "managed-join", "api"
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{
		"t1": testAgentTerminal("t1", 11),
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, strconv.Itoa)
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	client := c.replicas[0].httpServer.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t1"}
	api := c.newAgent(0, swarm, handle)
	peer := c.newAgent(1, swarm, "lead")
	join := map[string]any{"channels": []string{"#work"}, "role": "Original role"}
	codexCall(t, api, codexRoot, "join", join, false)
	peer.call("join", map[string]any{"channels": []string{"#work"}})
	state, err := rmap.Join(t.Context(), "chorus:"+swarm+":state", c.rdb)
	require.NoError(t, err)
	t.Cleanup(state.Close)
	profile, ok := state.Get("agent:" + handle)
	require.True(t, ok)
	var registration, recovered struct {
		ID     string `json:"registration_id"`
		Origin struct {
			Owner string `json:"owner"`
		} `json:"origin"`
	}
	require.NoError(t, json.Unmarshal([]byte(profile), &registration))
	require.NotEmpty(t, registration.ID)
	require.NotEmpty(t, registration.Origin.Owner)

	c.advanceClock(time.Second)
	inventory.mu.Lock()
	inventory.lookupErr = context.DeadlineExceeded
	inventory.mu.Unlock()
	update := map[string]any{"channels": []string{"#work"}, "role": "New role"}
	words, refused := codexTool(t, api, codexRoot, "join", update)
	require.True(t, refused)
	assert.Contains(t, words, "no channels joined by this call: could not verify the calling terminal: read the terminal from Herdr: context deadline exceeded")
	assert.Contains(t, words, "Retry join.")
	t.Log(words)
	assert.NotContains(t, words, "invalid caller state")
	assert.Regexp(t, `label guard wait [0-9]+ms`, words)
	inventory.mu.Lock()
	inventory.lookupErr = nil
	inventory.unavailable = true
	inventory.mu.Unlock()
	for range 4 {
		words, refused := codexTool(t, api, codexRoot, "join", update)
		require.True(t, refused)
		assert.Contains(t, words, "could not verify the calling terminal: read the terminal from Herdr: Herdr core stopped")
	}
	require.NoError(t, state.Sync(t.Context()))
	saved, ok := state.Get("agent:" + handle)
	require.True(t, ok)
	assert.Equal(t, profile, saved, "failed Join cannot replace or refresh the registration")
	role, _ := state.Get("role:" + handle)
	assert.Equal(t, "Original role", role)

	peer.send("@api", "Existing subscription still works", 0)
	assert.Contains(t, codexCall(t, api, codexRoot, "read", nil, false), "Existing subscription still works")
	codexCall(t, api, codexRoot, "send", map[string]any{"to": "@lead", "text": "Ordinary reply"}, false)
	assert.Contains(t, peer.call("read", nil), "Ordinary reply")

	inventory.mu.Lock()
	inventory.unavailable = false
	inventory.mu.Unlock()
	assert.Contains(t, codexCall(t, api, codexRoot, "join", update, false), "joined #work")
	require.NoError(t, state.Sync(t.Context()))
	saved, ok = state.Get("agent:" + handle)
	require.True(t, ok)
	require.NoError(t, json.Unmarshal([]byte(saved), &recovered))
	assert.Equal(t, registration, recovered)
	role, _ = state.Get("role:" + handle)
	assert.Equal(t, "New role", role)
}

// codexCall checks the registration result returned for a Codex tool call.
func codexCall(t *testing.T, a *emulatedAgent, thread, name string, args map[string]any, refused bool) string {
	t.Helper()
	text, failed := codexTool(t, a, thread, name, args)
	if refused {
		assert.Contains(t, text, "registration")
	}
	assert.Equal(t, refused, failed, text)
	return text
}

// codexTool sends the same tools/call metadata as the stock Codex client
// through the generated HTTP transport, without a thread field in arguments.
func codexTool(t *testing.T, a *emulatedAgent, thread, name string, args map[string]any) (string, bool) {
	t.Helper()
	input, err := json.Marshal(a.withIdentity(name, args))
	require.NoError(t, err)
	var meta json.RawMessage
	if thread != "" {
		meta, err = json.Marshal(map[string]string{"threadId": thread})
		require.NoError(t, err)
	}
	result, err := a.replica.mcpClient.ToolsCall()(t.Context(), &genmcpchorus.ToolsCallPayload{
		Name: name, Arguments: input, Meta: meta,
	})
	require.NoError(t, err)
	complete, ok := result.(*genmcpchorus.ToolsCallResult).Outcome.AsComplete()
	require.True(t, ok)
	require.Len(t, complete.Content, 1)
	require.NotNil(t, complete.Content[0].Text)
	return *complete.Content[0].Text, complete.IsError != nil && *complete.IsError
}

// saveNativeOrigin supplies the retained registration left by a native watch.
// ClaimWake integration exercises how that watch creates the same state.
func saveNativeOrigin(t *testing.T, c *testCluster, swarm, handle, thread, terminal, owner string) {
	t.Helper()
	state, err := rmap.Join(t.Context(), "chorus:"+swarm+":state", c.rdb)
	require.NoError(t, err)
	defer state.Close()
	raw, _ := state.Get("agent:" + handle)
	var record map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &record))
	origin, err := json.Marshal(map[string]any{
		"thread_id": thread, "native_wake": true, "terminal": terminal, "owner": owner,
	})
	require.NoError(t, err)
	record["origin"] = origin
	saved, err := json.Marshal(record)
	require.NoError(t, err)
	_, err = state.SetAndWait(t.Context(), "agent:"+handle, string(saved))
	require.NoError(t, err)
}
