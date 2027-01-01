// This file checks that Add agent offers only a subscribed local team in the
// current channel, and that a launched agent joins the confirmed channel.
package chorus_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genviewsrv "github.com/goadesign/chorus/gen/http/view/server"
	genview "github.com/goadesign/chorus/gen/view"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// launchDesktop stands in for the Herdr launcher. It starts no process and
// records every target it was asked about.
type launchDesktop struct {
	mu sync.Mutex
	// offered, started and checked record Options, Start and Status targets.
	offered, started, checked []chorus.AgentStartTarget
	// choices records each Start's choice.
	choices []chorus.AgentChoice
	// handles records the name Chorus issued to each Start.
	handles []string
	// shown records Show's terminals.
	shown []string
	// gate, when set, holds every Start until it is closed.
	gate chan struct{}
	// firstStart closes when the first Start records its attempt and name.
	firstStart chan struct{}
	// startErr, when set, is Start's refusal or failure.
	startErr error
	// status is what Status reports; the zero value means uncertain.
	status genview.AgentStartState
}

// launchFixtureModelID is the exact model offered by the simulated launcher.
const launchFixtureModelID = "gpt-6.1-sol"

func (d *launchDesktop) Teams(_ context.Context, terms []hcdriver.Terminal) ([]chorus.HerdrTeam, error) {
	teams := make([]chorus.HerdrTeam, 0, len(terms))
	for _, term := range terms {
		teams = append(teams, chorus.HerdrTeam{
			Space: "local", Name: "Payments", Tab: "team-tab", TabName: "Review", Folder: "/work/payments",
			Terminal: term.Address, Member: term.Labels["chorus.handle"],
			Process: term.Labels["chorus.process-start"],
		})
	}
	return teams, nil
}

func (d *launchDesktop) Options(_ context.Context, target chorus.AgentStartTarget) (chorus.AgentStartOffer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.offered = append(d.offered, target)
	return chorus.AgentStartOffer{
		Clients: []*genview.AgentClient{{
			Option: "r2d2c3pobb4ee5ff6gg7hh2iij", Client: "codex", Name: "Codex", ModelList: "listed",
			Models:           []*genview.ClientModel{{ID: launchFixtureModelID, Name: "GPT-6.1 Sol", Efforts: []string{"high"}}},
			DefaultModel:     &genview.DefaultModel{Efforts: []string{}},
			CustomModel:      &genview.CustomModel{Allowed: true, Efforts: []string{}},
			PermissionBypass: &genview.PermissionBypass{Available: true, Effect: "Runs commands without asking."},
		}},
		Unavailable: []*genview.UnavailableClient{},
	}, nil
}

func (d *launchDesktop) Start(
	_ context.Context, target chorus.AgentStartTarget, handle string, choice chorus.AgentChoice,
) (genview.AgentStartState, error) {
	d.mu.Lock()
	d.started = append(d.started, target)
	d.choices = append(d.choices, choice)
	d.handles = append(d.handles, handle)
	if d.firstStart != nil && len(d.started) == 1 {
		close(d.firstStart)
	}
	gate, err := d.gate, d.startErr
	d.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if err != nil {
		return genview.AgentStartState{}, err
	}
	return genview.NewAgentStartStateRunning(&genview.LaunchedTerminal{Terminal: "t9", Handle: handle}), nil
}

func (d *launchDesktop) Status(_ context.Context, target chorus.AgentStartTarget) (genview.AgentStartState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.checked = append(d.checked, target)
	if d.status.Kind() == "" {
		return genview.NewAgentStartStateUncertain(&genview.UnconfirmedStart{}), nil
	}
	return d.status, nil
}

func (d *launchDesktop) Show(_ context.Context, terminal string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shown = append(d.shown, terminal)
	return nil
}

// startCount reports how many Starts reached the launcher.
func (d *launchDesktop) startCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.started)
}

// TestAgentStartOptionsRequireTheCurrentLocalChannel uses a real dashboard
// request, real Chorus subscriptions, and a stand-in for the Herdr terminal
// and app.
func TestAgentStartOptionsRequireTheCurrentLocalChannel(t *testing.T) {
	const swarm = "payments"
	desk := &launchDesktop{}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat("a", 64)
	})
	// The dashboard is also readable from an allowed site, which still must
	// not start agents.
	const allowedSite = "https://notes.example"
	c := newTestCluster(t, 2, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithAgentLauncher(desk),
	}, allowedSite)
	server := c.replicas[0].httpServer
	client := server.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t1"}
	anchor := c.newAgent(0, swarm, "builder")
	anchor.call("join", map[string]any{"channels": []string{"#reports", "#stay"}})
	peer := c.newAgent(1, swarm, "reviewer")
	peer.call("join", map[string]any{"channels": []string{"#reports", "#spec"}})

	getTeams := func(channel string) genviewsrv.HerdrTeamsResponseBody {
		t.Helper()
		resp, err := client.Get(server.URL + "/swarms/payments/channels/" + channel + "/herdr-teams")
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var result genviewsrv.HerdrTeamsResponseBody
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		return result
	}
	options := func(channel, generation, selection, origin string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/swarms/payments/channels/"+channel+"/agent-start-options",
			strings.NewReader(`{"team":"`+selection+`","generation":"`+generation+`"}`),
		)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		return resp.StatusCode
	}
	reports := getTeams("reports")
	require.Len(t, reports.Teams, 1)
	require.NotEmpty(t, reports.Generation, "a channel without posts has a lifetime")
	assert.Equal(t, "Review", reports.Teams[0].TabName)
	assert.Equal(t, "builder", reports.Teams[0].Member)
	id := reports.Teams[0].ID
	spec := getTeams("spec")
	assert.Empty(t, spec.Teams)
	assert.Equal(t, http.StatusForbidden, options("reports", reports.Generation, id, allowedSite))
	assert.Equal(t, http.StatusConflict, options("spec", spec.Generation, id, ""))
	require.Equal(t, http.StatusOK, options("reports", reports.Generation, id, ""))
	require.Len(t, desk.offered, 1)
	assert.Equal(t, chorus.ChannelLifetime{Name: "#reports", Generation: reports.Generation}, desk.offered[0].Channel)
	assert.Equal(t, swarm, desk.offered[0].Swarm)
	assert.Equal(t, "t1", desk.offered[0].Team.Terminal)
	view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.NotNil(t, view.AgentLaunchAvailable)
	assert.True(t, *view.AgentLaunchAvailable)
	assert.Len(t, view.Agents, 2, "reading options does not register a participant")

	anchor.call("leave", map[string]any{"channels": []string{"#reports"}})
	assert.Equal(t, http.StatusConflict, options("reports", reports.Generation, id, ""))
	assert.Empty(t, getTeams("reports").Teams)

	peer.call("leave", map[string]any{"channels": []string{"#reports"}})
	assert.Equal(t, http.StatusNotFound, options("reports", reports.Generation, id, ""))
	anchor.call("join", map[string]any{"channels": []string{"#reports"}})
	assert.Equal(t, http.StatusConflict, options("reports", reports.Generation, id, ""))
	stale, err := client.Get(server.URL + "/swarms/payments/channels/reports/herdr-teams?generation=" + reports.Generation)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, stale.StatusCode, "an already-open dialog must detect the replacement")
	assert.NoError(t, stale.Body.Close())
	replacement := getTeams("reports")
	require.Len(t, replacement.Teams, 1)
	assert.Equal(t, id, replacement.Teams[0].ID, "the same checkout must not stand in for the old channel")
	assert.NotEqual(t, reports.Generation, replacement.Generation)
	assert.Equal(t, http.StatusConflict, options("reports", reports.Generation, id, ""))
	assert.Len(t, desk.offered, 1)
}

// TestLaunchedAgentJoinsTheConfirmedChannel checks the subscription through
// MCP and the dashboard, with only the terminal inventory simulated.
func TestLaunchedAgentJoinsTheConfirmedChannel(t *testing.T) {
	const swarm, handle, address = "billing", "reviewer", "t3"
	var replaced atomic.Bool
	terminal := testAgentTerminal(address, 17)
	terminal.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": handle, hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		if replaced.Load() {
			return strings.Repeat("b", 64)
		}
		return strings.Repeat("a", 64)
	})
	c := newTestCluster(t, 2, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithAgentLauncher(&launchDesktop{}),
	})
	server := c.replicas[0].httpServer
	reopened := c.replicas[1].httpServer
	client := server.Client()
	transport := client.Transport
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: ""}
	guide := c.newAgent(0, swarm, "guide")
	assert.Contains(t, guide.call("join", map[string]any{"channels": []string{"#reports"}}),
		"joined #reports", "the empty configured header must allow an ordinary join outside Herdr")
	channelURL := server.URL + "/swarms/billing/channels/"
	generation := func(channel string) string {
		t.Helper()
		resp, err := http.DefaultClient.Get(channelURL + channel + "/herdr-teams")
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var result genviewsrv.HerdrTeamsResponseBody
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		require.NotEmpty(t, result.Generation)
		return result.Generation
	}
	prepare := func(agent, terminal, channel, generation string, want int) {
		t.Helper()
		body := strings.NewReader(`{"agent":"` + agent + `","generation":"` + generation + `"}`)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, channelURL+channel+"/prepare-agent-join", body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(chorus.TerminalHeader, terminal)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		bodyBytes, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode, string(bodyBytes))
	}
	reports := generation("reports")
	prepare(handle, address, "reports", reports, http.StatusNoContent)
	prepare(handle, address, "reports", reports, http.StatusNoContent)

	peer := c.newAgent(0, swarm, handle)
	other := c.newAgent(1, swarm, handle)
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: address}
	defaultJoin := map[string]any{"channels": []string{"#billing"}, "topic": "client default"}
	assert.NotContains(t, peer.call("who", nil), "@"+handle)
	other.callExpectingError("join", defaultJoin)

	// A cold replica sees the same invisible preparation during a Core outage.
	inventory.mu.Lock()
	inventory.unavailable = true
	inventory.mu.Unlock()
	notJoined, refused := codexTool(t, peer, "", "join", defaultJoin)
	require.True(t, refused, notJoined)
	assert.Equal(t, "no channels joined by this call: could not verify the calling terminal: read the terminal from Herdr: Herdr core stopped. Retry join.", notJoined)
	t.Log(notJoined)
	view, _ := getView(t, reopened.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Agents, 1)
	require.Len(t, view.Channels, 1)
	inventory.mu.Lock()
	inventory.unavailable = false
	inventory.mu.Unlock()

	// The same terminal ID and PID are insufficient when the process changed.
	replaced.Store(true)
	peer.callExpectingError("join", defaultJoin)
	replaced.Store(false)

	// A failed subscription write leaves the prepared first channel in place.
	failNextRedisCommand(c, "sub:"+handle)
	peer.callExpectingError("join", defaultJoin)
	view, _ = getView(t, reopened.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Agents, 1, "the failed first join must not publish a roster entry")

	// Race the real join with a caller that knows the handle without claiming
	// the assigned terminal. The registration remains owned after it joins.
	unrelatedDone := make(chan struct{})
	go func() {
		defer close(unrelatedDone)
		other.callExpectingError("join", map[string]any{"channels": []string{"#unrelated"}})
	}()
	reply := codexCall(t, peer, codexRoot, "join", defaultJoin, false)
	select {
	case <-unrelatedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the unrelated join did not return")
	}
	assert.Contains(t, reply, "joined #reports")
	assert.NotContains(t, reply, "#billing")
	assert.NotContains(t, reply, "client default")
	view, _ = getView(t, reopened.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Agents, 2)
	require.Equal(t, handle, view.Agents[1].Handle)
	assert.Equal(t, []string{"#reports"}, view.Agents[1].Channels)
	resolved := peer.call("join", map[string]any{"agent": nil, "swarm": nil})
	assert.Contains(t, resolved, "joined #reports")
	assert.Contains(t, resolved, `Use @reviewer in swarm "billing"`)

	assert.Contains(t, codexCall(t, peer, codexRoot, "join", defaultJoin, false), "joined #billing")
	view, _ = getView(t, server.URL, swarm, "", 0, http.StatusOK)
	assert.ElementsMatch(t, []string{"#reports", "#billing"}, view.Agents[1].Channels)

	// A lost terminal lookup must leave both the inbox and channel post untouched.
	guide = c.newAgent(1, swarm, "guide")
	guide.send("@"+handle, "Report waiting for review", 0)
	send := map[string]any{"to": "#reports", "text": "Report reviewed"}
	// A second conversation in the same program cannot take the launch.
	const recovery = "Return to the original conversation in the same running program or ask the user to start a new agent with Add agent"
	assert.Contains(t, codexCall(t, peer, codexChild, "read", nil, true), recovery)
	assert.Contains(t, codexCall(t, peer, codexChild, "send", send, true), recovery)
	_, err := nativeWatchClient(t, server).ClaimWake()(t.Context(), &genwatch.ClaimWakePayload{
		Agent: handle, ThreadID: codexChild, WaitSec: 1,
	})
	assert.ErrorContains(t, err, recovery)
	inventory.mu.Lock()
	inventory.lookupErr = context.DeadlineExceeded
	inventory.mu.Unlock()
	unsent, refused := codexTool(t, peer, "", "send", send)
	require.True(t, refused, unsent)
	const timeout = `could not verify the calling terminal: read the terminal from Herdr: context deadline exceeded \(label guard wait [0-9]+ms\)`
	assert.Regexp(t, `^message not sent: `+timeout+`\. Retry send\.$`, unsent)
	t.Log(unsent)
	unread, refused := codexTool(t, peer, "", "read", nil)
	require.True(t, refused, unread)
	assert.Regexp(t, `^nothing was read: `+timeout+`\. Retry read\.$`, unread)
	t.Log(unread)
	notLeft, refused := codexTool(t, peer, "", "leave", map[string]any{"channels": []string{"#reports"}})
	require.True(t, refused, notLeft)
	assert.Regexp(t, `^subscriptions unchanged by this call: `+timeout+`\. Retry leave\.$`, notLeft)
	t.Log(notLeft)
	view, _ = getView(t, server.URL, swarm, "", 0, http.StatusOK)
	assert.ElementsMatch(t, []string{"#reports", "#billing"}, view.Agents[1].Channels)
	assert.NotContains(t, guide.call("read", nil), "Report reviewed")
	inventory.mu.Lock()
	inventory.lookupErr = nil
	inventory.mu.Unlock()
	assert.Contains(t, codexCall(t, peer, codexRoot, "read", nil, false), "Report waiting for review")
	assert.Contains(t, peer.call("send", send), "sent #reports#")
	assert.Equal(t, 1, strings.Count(guide.call("read", nil), "Report reviewed"))

	// A changed process needs a new launch, even if the address and PID match.
	replaced.Store(true)
	mismatch, refused := codexTool(t, peer, "", "send", send)
	require.True(t, refused, mismatch)
	assert.Contains(t, mismatch, "Reopen Add agent")
	assert.NotContains(t, mismatch, "Retry send.")
	t.Log(mismatch)
	replaced.Store(false)

	// Closing and recreating an empty channel must neither redirect the
	// prepared launch nor accept a delayed Prepare from its original dialog.
	abandoned := testAgentTerminal("t4", 18)
	abandoned.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": "abandoned", hcdriver.AssignedIdentityLabel: "true",
	}
	inventory.mu.Lock()
	inventory.records["t4"] = abandoned
	inventory.mu.Unlock()
	guide.call("join", map[string]any{"channels": []string{"#closed"}})
	closed := generation("closed")
	prepare("abandoned", "t4", "closed", closed, http.StatusNoContent)
	guide.call("leave", map[string]any{"channels": []string{"#closed"}})
	client.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t4"}
	abandonedAgent := c.newAgent(0, swarm, "abandoned")
	abandonedAgent.callExpectingError("join", defaultJoin)
	view, _ = getView(t, reopened.URL, swarm, "", 0, http.StatusOK)
	assert.Len(t, view.Channels, 2, "a delayed join must not reopen the removed channel")
	assert.Len(t, view.Agents, 2, "a refused first join must not list the new agent")
	guide.call("join", map[string]any{"channels": []string{"#closed"}})
	prepare("abandoned", "t4", "closed", closed, http.StatusConflict)
	current := generation("closed")
	require.NotEqual(t, closed, current)
	abandonedAgent.callExpectingError("join", defaultJoin)
	view, _ = getView(t, reopened.URL, swarm, "", 0, http.StatusOK)
	assert.Len(t, view.Agents, 2)

	// The departure sweep removes the invisible preparation once its terminal is gone.
	inventory.mu.Lock()
	delete(inventory.records, "t4")
	inventory.mu.Unlock()
	c.advanceClock(6 * time.Minute)
	c.replicas[0].svc.CheckDepartures(t.Context())
	saved, err := c.rdb.HExists(t.Context(), "map:chorus:billing:state:content", "agent:abandoned").Result()
	require.NoError(t, err)
	assert.False(t, saved)
}
