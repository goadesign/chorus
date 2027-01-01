package chorus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
)

// testNameAllocation decodes the single JSON text result seen by an MCP host.
type testNameAllocation struct {
	Agent     string    `json:"agent"`
	NameClaim string    `json:"name_claim"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TestAPinCannotAppointAnAgentItPredates pauses publication after the old
// pin checks its recipient. A name reserved in between must not take over
// the plan when it joins, even though the original pin remains legible.
func TestAPinCannotAppointAnAgentItPredates(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	leader := cluster.newAgent(0, "library", "lead")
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
	visitor := cluster.newAgent(1, "library", "visitor")
	var allocation testNameAllocation
	require.NoError(t, json.Unmarshal([]byte(visitor.call("allocate_agent_name", nil)), &allocation))
	require.Equal(t, "peer-1", allocation.Agent)
	finish()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the pin did not publish")
	}
	issued := cluster.newAgent(1, "library", allocation.Agent)
	issued.call("join", map[string]any{"channels": []string{"#library"}, "name_claim": allocation.NameClaim})
	view, _ := getView(t, cluster.replicas[1].httpServer.URL, "library", "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.NotNil(t, view.Channels[0].Pin)
	assert.Equal(t, plan, view.Channels[0].Pin.Text)
	assert.Nil(t, view.Channels[0].Pin.Lead)
	assert.Nil(t, view.Channels[0].LeadWithTeam)

	leader.call("send", map[string]any{"to": "#library", "text": "Lead: @peer-1 | New plan", "pin": true})
	view, _ = getView(t, cluster.replicas[1].httpServer.URL, "library", "", 0, http.StatusOK)
	require.NotNil(t, view.Channels[0].Pin.Lead)
	assert.Equal(t, allocation.Agent, *view.Channels[0].Pin.Lead)
}

// TestIssuedNamesProtectTheFirstJoin checks old inbox and lead references,
// first-use refusal, replay, and an ordinary return after the claim expires.
func TestIssuedNamesProtectTheFirstJoin(t *testing.T) {
	cluster := newTestCluster(t, 2, []chorus.Option{
		chorus.WithOnlineWindow(2 * time.Minute), chorus.WithSwarmTTL(time.Hour),
	})
	leader := cluster.newAgent(0, "library", "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})
	leader.call("send", map[string]any{"to": "@peer-1", "text": "Mail for the explicit handle"})
	leader.call("send", map[string]any{"to": "#library", "text": "Lead: @peer-1 | Earlier plan", "pin": true})

	visitor := cluster.newAgent(1, "library", "visitor")
	var allocation testNameAllocation
	require.NoError(t, json.Unmarshal([]byte(visitor.call("allocate_agent_name", nil)), &allocation))
	assert.Equal(t, "peer-2", allocation.Agent)
	assert.NotEmpty(t, allocation.NameClaim)
	assert.True(t, allocation.ExpiresAt.After(cluster.currentTime()))
	roster := visitor.call("swarm_directory", nil)
	assert.Contains(t, roster, "@lead")
	assert.Contains(t, roster, "#library")
	assert.NotContains(t, roster, "me:")
	assert.NotContains(t, roster, "dm:")
	assert.NotContains(t, roster, "[unsub,")
	leaderDirectory := leader.call("who", nil)
	assert.Contains(t, leaderDirectory, "me: @lead")
	assert.Contains(t, leaderDirectory, "dm: 0 unread")
	assert.Contains(t, leaderDirectory, "#library [sub,")
	assert.NotContains(t, roster, "@visitor")
	assert.NotContains(t, roster, "@peer-2")
	assert.False(t, strings.Contains(roster, allocation.NameClaim))

	first := cluster.newAgent(1, "library", "peer-1")
	firstJoin := first.call("join", map[string]any{"channels": []string{"#library"}})
	assert.Contains(t, firstJoin, "Mail for the explicit handle")

	unnamed := cluster.newAgent(1, "library", "peer-2")
	assert.Contains(t, unnamed.callExpectingError("who", nil), "has not joined")
	caseVariant := cluster.newAgent(0, "library", "Peer-2")
	assert.Contains(t, caseVariant.callExpectingError("join", map[string]any{"channels": []string{"#library"}}), "exact agent name")
	assert.Contains(t, leader.callExpectingError("send", map[string]any{"to": "@peer-2", "text": "Too early"}), "has not joined")
	assert.Contains(t, leader.callExpectingError("send", map[string]any{
		"to": "#library", "text": "Lead: @peer-2 | Too early", "pin": true,
	}), "has not joined")

	join := map[string]any{"channels": []string{"#library"}, "name_claim": allocation.NameClaim}
	// Losing a subscription write has yet to establish the issued name.
	failNextRedisCommand(cluster, "sub:peer-2")
	unnamed.callExpectingError("join", join)
	assert.Contains(t, unnamed.callExpectingError("join", map[string]any{"channels": []string{"#library"}}), "original claim")
	// Once the proven subscriptions commit, a failed presence write must
	// leave the agent hidden and let a retry finish publishing the same name.
	beforeNextRedisCommand(cluster, "chorus:agent-name-exceptions", func() {
		failNextRedisCommand(cluster, "agent:peer-2")
	})
	assert.Contains(t, unnamed.callExpectingError("join", join), "complete initial join")
	assert.NotContains(t, visitor.call("swarm_directory", nil), "@peer-2")
	assert.Contains(t, unnamed.call("join", join), "@peer-2")
	assert.Contains(t, unnamed.call("join", join), "@peer-2")
	leader.call("send", map[string]any{"to": "@peer-2", "text": "Mail after the first join"})
	unread := unnamed.call("read", nil)
	assert.Contains(t, unread, "Mail after the first join")
	assert.NotContains(t, unread, "Too early")

	// Expiring the proof removes only first-use authorization. The established
	// participant still has the right to rejoin in its original swarm.
	require.NoError(t, cluster.rdb.Del(context.Background(), "chorus:agent-name-reservation:peer-2").Err())
	assert.Contains(t, unnamed.callExpectingError("join", join), "omit the claim")
	unnamed.call("leave", map[string]any{"channels": []string{"#library"}})
	cluster.advanceClock(2 * time.Hour)
	leader.call("who", nil)
	assert.NotContains(t, visitor.call("swarm_directory", nil), "@peer-2", "the swarm forgot its old roster entry")
	assert.Contains(t, unnamed.call("join", map[string]any{"channels": []string{"#library"}}), "@peer-2")
	assert.Contains(t, caseVariant.callExpectingError("join", map[string]any{"channels": []string{"#library"}}), "exact agent name")
	unnamed.call("leave", map[string]any{"channels": []string{"#library"}})
	moved := cluster.newAgent(1, "another-library", allocation.Agent)
	assert.Contains(t, moved.call("join", map[string]any{"channels": []string{"#reports"}}), "joined #reports")
	guide := cluster.newAgent(0, "another-library", "guide")
	guide.call("join", map[string]any{"channels": []string{"#reports"}})
	guide.call("send", map[string]any{"to": "@peer-2", "text": "First message in the new swarm"})
	assert.Contains(t, moved.call("read", nil), "First message in the new swarm")
}

// TestAnExpiredUnusedNameCannotRegisterExplicitly proves that the issued
// number remains unavailable after only its first-use proof is removed.
func TestAnExpiredUnusedNameCannotRegisterExplicitly(t *testing.T) {
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithSwarmTTL(time.Hour)})
	visitor := cluster.newAgent(0, "library", "visitor")
	var allocation testNameAllocation
	require.NoError(t, json.Unmarshal([]byte(visitor.call("allocate_agent_name", nil)), &allocation))
	require.NoError(t, cluster.rdb.Del(context.Background(), "chorus:agent-name-reservation:peer-1").Err())
	cluster.advanceClock(2 * time.Hour)
	unused := cluster.newAgent(0, "library", allocation.Agent)
	assert.Contains(t, unused.callExpectingError("join", map[string]any{
		"channels": []string{"#library"}, "name_claim": allocation.NameClaim,
	}), "allocate a new name")
	assert.Contains(t, unused.callExpectingError("who", nil), "has not joined")
	assert.NotContains(t, visitor.call("swarm_directory", nil), "@peer-1")

	var next testNameAllocation
	require.NoError(t, json.Unmarshal([]byte(visitor.call("allocate_agent_name", nil)), &next))
	assert.Equal(t, "peer-2", next.Agent)
}

// TestNameAllocationSkipsPinsAndLegacyCaseAcrossReplicas verifies separately
// that a pin and an existing case variant are enough to skip a number, then
// starts two allocations for the same stem at the same time.
func TestNameAllocationSkipsPinsAndLegacyCaseAcrossReplicas(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	leader := cluster.newAgent(0, "library", "lead")
	leader.call("join", map[string]any{"channels": []string{"#library"}})
	leader.call("send", map[string]any{"to": "#library", "text": "Lead: @reviewer-1 | Earlier plan", "pin": true})
	legacy := cluster.newAgent(1, "elsewhere", "Reviewer-2")
	legacy.call("who", nil)

	type callResult struct {
		result any
		err    error
	}
	results := make(chan callResult, len(cluster.replicas))
	start := make(chan struct{})
	for _, replica := range cluster.replicas {
		go func() {
			<-start
			result, err := replica.mcpClient.ToolsCall()(context.Background(), &genmcpchorus.ToolsCallPayload{
				Name:      "allocate_agent_name",
				Arguments: json.RawMessage(`{"swarm":"library","stem":"reviewer"}`),
			})
			results <- callResult{result: result, err: err}
		}()
	}
	close(start)
	var names []string
	for range cluster.replicas {
		outcome := <-results
		require.NoError(t, outcome.err)
		result := outcome.result.(*genmcpchorus.ToolsCallResult)
		complete, ok := result.Outcome.AsComplete()
		require.True(t, ok)
		require.Len(t, complete.Content, 1)
		require.NotNil(t, complete.Content[0].Text)
		var allocation testNameAllocation
		require.NoError(t, json.Unmarshal([]byte(*complete.Content[0].Text), &allocation))
		names = append(names, allocation.Agent)
	}
	assert.ElementsMatch(t, []string{"reviewer-3", "reviewer-4"}, names)
	assert.Contains(t, legacy.call("who", nil), "@Reviewer-2")
	explicit := cluster.newAgent(1, "library", "reviewer-1")
	assert.Contains(t, explicit.call("join", map[string]any{"channels": []string{"#library"}}), "@reviewer-1")
}
