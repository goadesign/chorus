// These tests drive the local rename command and existing MCP tools against
// two servers sharing registration, roster, and message state.
package chorus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
)

// TestRenameKeepsEveryAddress checks that a second rename keeps the earlier
// name reachable, and leaving retires every spelling of a legacy handle.
func TestRenameKeepsEveryAddress(t *testing.T) {
	const swarm, original, middle, current = "orders", "reviewer", "release-reviewer", "release-lead"
	c := newTestCluster(t, 2, nil)
	first, second := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL
	agent := c.newAgent(0, swarm, original)
	guide := c.newAgent(1, swarm, "guide")
	channels := map[string]any{"channels": []string{"#orders"}}
	agent.call("join", channels)
	guide.call("join", channels)
	agent.call("send", map[string]any{"to": "#orders", "text": "Lead: @reviewer | Goal: verify a rename", "pin": true})
	guide.send("@"+original, "Delivery before a rename", 0)
	base, err := url.Parse(first)
	require.NoError(t, err)
	watch := genwatchclient.NewClient(base.Scheme, base.Host, http.DefaultClient, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type watchResult struct {
		result any
		err    error
	}
	watchDone := make(chan watchResult, 1)
	go func() {
		result, err := watch.Collect()(ctx, &genwatch.CollectPayload{
			Agent: original, From: new("#orders"), WaitSec: 10, Limit: 10, MentionsOnly: true,
		})
		watchDone <- watchResult{result: result, err: err}
	}()
	require.Eventually(t, func() bool {
		doc, _ := getView(t, first, swarm, "", 0, http.StatusOK)
		for _, participant := range doc.Agents {
			if participant.Handle == original {
				return participant.Watching
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "the watch must be running before the rename")

	assert.Equal(t, middle, renameAgentAt(t, second, original, middle, http.StatusOK))
	assert.Equal(t, current, renameAgentAt(t, first, middle, current, http.StatusOK))
	assert.Equal(t, "invalid_caller", renameAgentAt(t, second, original, middle, http.StatusConflict))
	assert.Equal(t, current, renameAgentAt(t, second, middle, current, http.StatusOK))
	doc, _ := getView(t, second, swarm, "", 0, http.StatusOK)
	pin := viewChannelNamed(t, doc, "#orders").Pin
	require.NotNil(t, pin)
	require.NotNil(t, pin.Lead)
	assert.Equal(t, original, *pin.Lead, "the original pin still identifies the same lead")
	recovered := agent.call("join", channels)
	assert.Contains(t, recovered, "Use @"+current)
	assert.Contains(t, recovered, "1 unread. Call read")
	assert.Contains(t, guide.call("who", nil), "@"+current)
	assert.NotContains(t, guide.call("who", nil), "@"+middle)
	refused := renameAgentAt(t, first, "guide", middle, http.StatusConflict)
	assert.Equal(t, "name_in_use", refused)

	for _, spelling := range []string{original, middle, current} {
		guide.send("@"+spelling, "Delivery for "+spelling, 0)
	}
	guide.send("#orders", "@release-reviewer A mention of the middle name", 0)
	select {
	case got := <-watchDone:
		require.NoError(t, got.err)
		delivery, ok := got.result.(*genwatch.CollectResult).Outcome.AsDelivery()
		require.True(t, ok)
		assert.Contains(t, delivery.Text, "#orders: 1 new")
		_, err := watch.Confirm()(ctx, &genwatch.ConfirmPayload{Agent: current, Confirmation: delivery.Confirmation})
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the original watch did not signal after the rename")
	}
	alias := c.newAgent(1, swarm, middle)
	read := alias.call("read", map[string]any{"mentions_only": true})
	assert.Contains(t, read, "Delivery before a rename")
	assert.Contains(t, read, "A mention of the middle name")
	for _, spelling := range []string{original, middle, current} {
		assert.Contains(t, read, "Delivery for "+spelling)
	}
	assert.Equal(t, "none", agent.call("read", nil))

	alias.call("send", map[string]any{"to": "#orders", "text": "Lead: @release-reviewer | Goal: continue the plan", "pin": true})
	doc, _ = getView(t, second, swarm, "", 0, http.StatusOK)
	pin = viewChannelNamed(t, doc, "#orders").Pin
	require.NotNil(t, pin)
	assert.Equal(t, current, pin.SenderName)
	require.NotNil(t, pin.Lead)
	assert.Equal(t, original, *pin.Lead, "a new pin can address the same lead by an earlier name")

	assert.Equal(t, "left #orders", alias.call("leave", channels))
	for _, spelling := range []string{original, middle, current} {
		message := guide.callExpectingError("send", map[string]any{"to": "@" + spelling, "text": "Not deliverable"})
		assert.Contains(t, message, "Check who")
	}
}

// TestRenameContestedNames checks the namespace across replicas. Renaming
// never needs a second participant lease, including when agents name each other.
func TestRenameContestedNames(t *testing.T) {
	for _, test := range []struct {
		name      string
		requested [2]string
		statuses  []int
	}{
		{"same new name", [2]string{"release-lead", "release-lead"}, []int{http.StatusOK, http.StatusConflict}},
		{"each other's name", [2]string{"reviewer-b", "reviewer-a"}, []int{http.StatusConflict, http.StatusConflict}},
	} {
		t.Run(test.name, func(t *testing.T) {
			const swarm = "orders"
			c := newTestCluster(t, 2, nil)
			handles := []string{"reviewer-a", "reviewer-b"}
			for i, handle := range handles {
				c.newAgent(i, swarm, handle).call("join", map[string]any{"channels": []string{"#orders"}})
			}
			start := make(chan struct{})
			results := make(chan int, len(handles))
			for i, handle := range handles {
				go func() {
					<-start
					reply := renameResponse(t, c.replicas[i].httpServer.URL, handle, test.requested[i])
					results <- reply.status
				}()
			}
			close(start)
			var statuses []int
			for range handles {
				select {
				case status := <-results:
					statuses = append(statuses, status)
				case <-time.After(3 * time.Second):
					t.Fatal("one of the competing rename calls did not finish")
				}
			}
			assert.ElementsMatch(t, test.statuses, statuses)
		})
	}
	t.Run("join and rename in different swarms", func(t *testing.T) {
		const requested = "release-lead"
		c := newTestCluster(t, 2, nil)
		c.newAgent(0, "orders", "reviewer").call("join", map[string]any{"channels": []string{"#orders"}})
		joining := c.newAgent(1, "shipping", requested)
		start := make(chan struct{})
		decisions := make(chan bool, 2)
		go func() {
			<-start
			reply := renameResponse(t, c.replicas[0].httpServer.URL, "reviewer", requested)
			assert.Contains(t, []int{http.StatusOK, http.StatusConflict}, reply.status, reply.Message)
			decisions <- reply.status == http.StatusOK
		}()
		go func() {
			<-start
			args, err := json.Marshal(joining.withIdentity("join", map[string]any{"channels": []string{"#shipping"}}))
			require.NoError(t, err)
			result, err := joining.replica.mcpClient.ToolsCall()(t.Context(), &genmcpchorus.ToolsCallPayload{
				Name: "join", Arguments: args,
			})
			require.NoError(t, err)
			reply, completed := result.(*genmcpchorus.ToolsCallResult).Outcome.AsComplete()
			require.True(t, completed)
			decisions <- reply.IsError == nil || !*reply.IsError
		}()
		close(start)
		var accepted []bool
		for range 2 {
			select {
			case result := <-decisions:
				accepted = append(accepted, result)
			case <-time.After(3 * time.Second):
				t.Fatal("the competing Join and Rename did not finish")
			}
		}
		assert.ElementsMatch(t, []bool{true, false}, accepted)
	})
}

// renameReply contains the HTTP status and generated name or typed failure.
type renameReply struct {
	status  int
	Name    string `json:"name"`
	Message string `json:"message"`
}

// renameAgentAt calls the same HTTP route used by the CLI and returns either
// the saved public name or the reason the request was refused.
func renameAgentAt(t *testing.T, base, current, requested string, status int) string {
	t.Helper()
	reply := renameResponse(t, base, current, requested)
	require.Equal(t, status, reply.status, reply.Message)
	return reply.Name
}

// renameResponse publishes one rename request and reads its exact HTTP reply.
func renameResponse(t *testing.T, base, current, requested string) renameReply {
	t.Helper()
	body, err := json.Marshal(map[string]string{"current": current, "new_name": requested})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/agent-names/rename", strings.NewReader(string(body)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	result := renameReply{status: response.StatusCode}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	return result
}
