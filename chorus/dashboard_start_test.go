// This file checks that one Add agent epoch starts at most one terminal,
// whatever the browser delivers, and that every refusal proves no start.
package chorus_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genviewsrv "github.com/goadesign/chorus/gen/http/view/server"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agentStartReply is a start's HTTP status with its state or error name.
type agentStartReply struct {
	status   int
	state    string
	terminal string
	handle   string
	err      string
}

// TestAgentStartLaunchesOncePerEpoch drives real dashboard requests through
// two Chorus servers sharing one Redis, with only Herdr simulated.
func TestAgentStartLaunchesOncePerEpoch(t *testing.T) {
	const swarm = "payments"
	desk := &launchDesktop{gate: make(chan struct{}), firstStart: make(chan struct{})}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat("a", 64)
	})
	c := newTestCluster(t, 2, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithAgentLauncher(desk), chorus.WithSwarmTTL(time.Hour),
	})
	// A failing assertion must not leave held Starts blocking the servers'
	// shutdown, so cleanup releases them before the cluster stops.
	release := sync.OnceFunc(func() { close(desk.gate) })
	t.Cleanup(release)
	servers := []string{c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL}
	client := c.replicas[0].httpServer.Client()
	transport := client.Transport
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}
	anchor := c.newAgent(0, swarm, "builder")
	anchor.call("join", map[string]any{"channels": []string{"#reports"}})

	send := func(server int, method, path string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, servers[server]+"/swarms/payments/channels/"+path, reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, raw
	}
	teams := func(channel string) genviewsrv.HerdrTeamsResponseBody {
		t.Helper()
		status, raw := send(0, http.MethodGet, channel+"/herdr-teams", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var result genviewsrv.HerdrTeamsResponseBody
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Len(t, result.Teams, 1)
		return result
	}
	reports := teams("reports")
	team, generation := reports.Teams[0].ID, reports.Generation
	options := func() string {
		t.Helper()
		status, raw := send(0, http.MethodPost, "reports/agent-start-options", map[string]string{
			"team": team, "generation": generation,
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var result genviewsrv.AgentStartOptionsResponseBody
		require.NoError(t, json.Unmarshal(raw, &result))
		assert.NotContains(t, string(raw), `"handle"`, "Chorus names the agent only once Start is accepted")
		assert.Regexp(t, regexp.MustCompile(`^[a-z2-7]{26}$`), result.Attempt)
		return result.Attempt
	}
	choice := func(edit func(map[string]any)) map[string]any {
		body := map[string]any{
			"generation": generation, "team": team, "client_option": "r2d2c3pobb4ee5ff6gg7hh2iij",
			"model":              map[string]any{"kind": "exact", "value": launchFixtureModelID},
			"effort":             map[string]any{"kind": "level", "value": "high"},
			"bypass_permissions": false,
		}
		if edit != nil {
			edit(body)
		}
		return body
	}
	reply := func(status int, raw []byte) agentStartReply {
		var body struct {
			Name  string `json:"name"`
			State struct {
				Kind  string `json:"kind"`
				Value struct {
					Terminal string `json:"terminal"`
					Handle   string `json:"handle"`
				} `json:"value"`
			} `json:"state"`
		}
		require.NoError(t, json.Unmarshal(raw, &body), string(raw))
		return agentStartReply{
			status: status, state: body.State.Kind, terminal: body.State.Value.Terminal,
			handle: body.State.Value.Handle, err: body.Name,
		}
	}
	start := func(server int, attempt string, body map[string]any) agentStartReply {
		t.Helper()
		return reply(send(server, http.MethodPost, "reports/agent-starts/"+attempt, body))
	}
	uncertain := agentStartReply{status: http.StatusOK, state: "uncertain"}

	// Two dialogs share the channel's epoch: opening the second leaves the
	// first eligible, with its own attempt and handle.
	a, b := options(), options()
	require.NotEqual(t, a, b)

	// A page loaded before this contract names the client "option". It is
	// refused before the attempt or a name is used.
	old := start(0, a, choice(func(body map[string]any) {
		body["option"] = body["client_option"]
		delete(body, "client_option")
	}))
	assert.Equal(t, http.StatusBadRequest, old.status)
	assert.Equal(t, 0, desk.startCount())

	// The browser delivers one Start seven times. Only one copy reaches the
	// launcher; the others report what they can prove while it runs.
	replies := make(chan agentStartReply, 7)
	for range 7 {
		go func() { replies <- start(0, a, choice(nil)) }()
	}
	for range 6 {
		select {
		case got := <-replies:
			assert.Equal(t, uncertain, got, "a second delivery must not wait for or repeat the launch")
		case <-time.After(10 * time.Second):
			t.Fatal("a repeated Start waited for the launch")
		}
	}
	// Duplicate requests can return while the consuming request reserves its
	// name. Keep the launcher blocked until that request has actually entered.
	select {
	case <-desk.firstStart:
	case <-time.After(5 * time.Second):
		t.Fatal("the consuming Start did not reach the launcher")
	}
	release()
	select {
	case got := <-replies:
		assert.Equal(t, agentStartReply{status: http.StatusOK, state: "running", terminal: "t9", handle: "peer-1"}, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the consuming Start did not finish")
	}
	desk.mu.Lock()
	started, choices, handles := desk.started, desk.choices, desk.handles
	desk.mu.Unlock()
	require.Len(t, started, 1)
	assert.Equal(t, a, started[0].Attempt)
	assert.Equal(t, []string{"peer-1"}, handles, "seven deliveries use one name")
	assert.Equal(t, chorus.ChannelLifetime{Name: "#reports", Generation: generation}, started[0].Channel)
	model, ok := choices[0].Model.AsExact()
	require.True(t, ok)
	assert.Equal(t, genview.ModelChoiceBranchExact(launchFixtureModelID), model)

	// The second dialog's offer was used by the first: a definitive refusal.
	assert.Equal(t, agentStartReply{status: http.StatusConflict, err: "offer_used"}, start(0, b, choice(nil)))
	// An edited choice on the started attempt, or the same Start on the
	// other server, only reports.
	assert.Equal(t, uncertain, start(0, a, choice(func(body map[string]any) { body["bypass_permissions"] = true })))
	assert.Equal(t, uncertain, start(1, a, choice(nil)))
	assert.Equal(t, 1, desk.startCount())

	// An attempt cannot be pointed at another team or channel lifetime.
	next := options()
	other := strings.Repeat("0", 64)
	assert.Equal(t, agentStartReply{status: http.StatusConflict, err: "conflict"},
		start(0, next, choice(func(body map[string]any) { body["team"] = other })))
	assert.Equal(t, agentStartReply{status: http.StatusConflict, err: "conflict"},
		start(0, next, choice(func(body map[string]any) { body["generation"] = generation + "0" })))
	assert.Equal(t, 1, desk.startCount(), "a mismatched request must not use the epoch")
	assert.Equal(t, http.StatusOK, start(1, next, choice(nil)).status)
	assert.Equal(t, 2, desk.startCount())

	// A consumer's refusal ends its attempt and uses its epoch; a failure
	// before the launcher ran is unavailable.
	for _, refusal := range []struct {
		err  error
		want agentStartReply
	}{
		{chorus.AgentStartRefusal{Reason: chorus.RefusedBusy}, agentStartReply{status: http.StatusConflict, err: "busy"}},
		{chorus.AgentStartRefusal{Reason: chorus.RefusedOptionChanged}, agentStartReply{status: http.StatusConflict, err: "option_changed"}},
		{chorus.AgentStartRefusal{Reason: chorus.RefusedTeamChanged}, agentStartReply{status: http.StatusConflict, err: "conflict"}},
		{errors.New("the launcher files do not match"), agentStartReply{status: http.StatusServiceUnavailable, err: "unavailable"}},
	} {
		desk.mu.Lock()
		desk.startErr = refusal.err
		desk.mu.Unlock()
		consumer, waiting := options(), options()
		assert.Equal(t, refusal.want, start(0, consumer, choice(nil)))
		assert.Equal(t, agentStartReply{status: http.StatusConflict, err: "offer_used"}, start(0, waiting, choice(nil)))
		assert.Equal(t, uncertain, start(0, consumer, choice(nil)), "a refused attempt never starts later")
	}
	assert.Equal(t, 6, desk.startCount())

	// Status and Show require the agent record to prove the terminal
	// prepared its join in this channel, not only the launcher's label.
	desk.mu.Lock()
	desk.status = genview.NewAgentStartStateRunning(&genview.LaunchedTerminal{Terminal: "t9", Handle: "peer-1"})
	desk.mu.Unlock()
	path := "reports/agent-starts/" + a
	query := "?generation=" + generation + "&team=" + team
	assert.Equal(t, uncertain, reply(send(0, http.MethodGet, path+query, nil)))
	launched := testAgentTerminal("t9", 19)
	launched.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": "peer-1", "chorus.row": "peer-" + b, hcdriver.AssignedIdentityLabel: "true",
	}
	inventory.mu.Lock()
	inventory.records["t9"] = launched
	inventory.mu.Unlock()
	prepare := func(want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, servers[0]+"/swarms/payments/channels/reports/prepare-agent-join",
			strings.NewReader(`{"agent":"peer-1","generation":"`+generation+`"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(chorus.TerminalHeader, "t9")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { assert.NoError(t, res.Body.Close()) }()
		raw, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, want, res.StatusCode, string(raw))
	}
	prepare(http.StatusConflict)
	require.NoError(t, inventory.SetLabels(t.Context(), "t9", map[string]string{"chorus.row": "peer-" + a}))
	prepare(http.StatusNoContent)
	assert.Equal(t, agentStartReply{status: http.StatusOK, state: "running", terminal: "t9", handle: "peer-1"},
		reply(send(0, http.MethodGet, path+query, nil)))
	status, raw := send(0, http.MethodPost, path+"/show", map[string]string{"generation": generation, "team": team})
	assert.Equal(t, http.StatusNoContent, status, string(raw))
	// The launcher reports t9 for b as well, so only the saved attempt tells them apart.
	assert.Equal(t, uncertain, reply(send(0, http.MethodGet, "reports/agent-starts/"+b+query, nil)))
	status, raw = send(0, http.MethodPost, "reports/agent-starts/"+b+"/show", map[string]string{"generation": generation, "team": team})
	assert.Equal(t, http.StatusConflict, status, "the other dialog must not claim this terminal: %s", raw)
	desk.mu.Lock()
	assert.Equal(t, []string{"t9"}, desk.shown)
	desk.mu.Unlock()

	// Only the prepared terminal can complete the first Join. The handle
	// cannot receive messages or become lead while it is still provisional.
	wrongTerminal := c.newAgent(0, swarm, "peer-1")
	join := map[string]any{"channels": []string{"#payments"}}
	wrongTerminal.callExpectingError("join", join)
	caseVariant := c.newAgent(1, swarm, "Peer-1")
	assert.Contains(t, caseVariant.callExpectingError("join", join), "exact agent name")
	assert.Contains(t, anchor.callExpectingError("send", map[string]any{
		"to": "@peer-1", "text": "Before Join",
	}), "has not joined")
	assert.Contains(t, anchor.callExpectingError("send", map[string]any{
		"to": "#reports", "text": "Lead: @peer-1 | Before Join", "pin": true,
	}), "has not joined")

	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t9"}
	peer := c.newAgent(0, swarm, "peer-1")
	assert.Contains(t, peer.callExpectingError("who", nil), "the agent prepared for #reports must call join first")

	// Losing either the subscription or the final presence write leaves the
	// same registration to finish. The second failure comes after Chorus
	// marks the name as used, so the replica must still hide the participant.
	failNextRedisCommand(c, "sub:peer-1")
	peer.callExpectingError("join", join)
	savedAgent, err := c.rdb.HGet(t.Context(), "map:chorus:payments:state:content", "agent:peer-1").Bytes()
	require.NoError(t, err)
	var pending struct {
		RegistrationID string `json:"registration_id"`
	}
	require.NoError(t, json.Unmarshal(savedAgent, &pending))
	require.NotEmpty(t, pending.RegistrationID)
	beforeNextRedisCommand(c, "chorus:agent-name-exceptions", func() {
		failNextRedisCommand(c, "agent:peer-1")
	})
	assert.Contains(t, peer.callExpectingError("join", join), "complete initial join")
	view, _ := getView(t, servers[1], swarm, "", 0, http.StatusOK)
	require.Len(t, view.Agents, 1)
	assert.Equal(t, "builder", view.Agents[0].Handle)

	// The prepared channel takes priority over the client's default.
	joined := peer.call("join", join)
	assert.Contains(t, joined, "joined #reports")
	assert.NotContains(t, joined, "#payments")
	view, _ = getView(t, servers[1], swarm, "", 0, http.StatusOK)
	require.Len(t, view.Agents, 2)
	assert.Equal(t, "peer-1", view.Agents[1].Handle)
	assert.Equal(t, []string{"#reports"}, view.Agents[1].Channels)
	assert.Equal(t, pending.RegistrationID, view.Agents[1].RegistrationID)
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}
	anchor.call("send", map[string]any{"to": "@peer-1", "text": "Available after Join"})
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t9"}
	inbox := peer.call("read", nil)
	assert.Contains(t, inbox, "Available after Join")
	assert.NotContains(t, inbox, "Before Join")
	peer.call("leave", map[string]any{"channels": []string{"#reports"}})
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}

	// Removing the channel removes its epoch.
	field := "launch-epoch:#reports"
	saved, err := c.rdb.HExists(t.Context(), "map:chorus:payments:state:content", field).Result()
	require.NoError(t, err)
	require.True(t, saved)
	anchor.call("leave", map[string]any{"channels": []string{"#reports"}})
	c.replicas[0].svc.CheckDepartures(t.Context())
	require.Eventually(t, func() bool {
		saved, err := c.rdb.HExists(t.Context(), "map:chorus:payments:state:content", field).Result()
		return err == nil && !saved
	}, 10*time.Second, 50*time.Millisecond, "the removed channel left its launch epoch behind")

	c.advanceClock(2 * time.Hour)
	c.replicas[0].svc.CheckDepartures(t.Context())
	saved, err = c.rdb.HExists(t.Context(), "map:chorus:payments:state:content", "agent:peer-1").Result()
	require.NoError(t, err)
	require.False(t, saved, "the old roster entry expired while the terminal stayed open")
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t9"}
	refusal, failed := codexTool(t, peer, "", "join", map[string]any{"channels": []string{"#reports"}})
	require.True(t, failed, refusal)
	assert.Contains(t, refusal, `Chorus already issued "peer-1". Open a new terminal with Add agent`)
}
