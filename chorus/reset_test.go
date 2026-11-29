package chorus_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResetClearsWorkspaceForNextProject plays the reuse case behind the
// dashboard's Reset button: a finished project left a pinned plan, a topic,
// channel history, and an unread direct message. After a person resets the
// workspace through another replica, the agents stay joined, see none of the
// old content, receive only the reset note, and the next message continues the
// numbering so their read positions stay valid.
func TestResetClearsWorkspaceForNextProject(t *testing.T) {
	cluster := newTestCluster(t, 2, nil)
	first, second := cluster.replicas[0].httpServer.URL, cluster.replicas[1].httpServer.URL
	lead := cluster.newAgent(0, "auth", "lead")
	api := cluster.newAgent(0, "auth", "api")
	lead.call("join", map[string]any{"channels": []string{"#auth"}, "topic": "Passkey challenges"})
	api.call("join", map[string]any{"channels": []string{"#auth"}})
	lead.call("send", map[string]any{"to": "#auth", "text": "Goal: passkeys | @api verify.go", "pin": true})
	lead.send("#auth", "@api old task detail", 0)
	lead.send("@api", "old follow-up DM", 0)
	postLocalMessage(t, first, "auth", "dana", "human", "#auth", "Looks good", "")
	before, beforeETag := getView(t, first, "auth", "", 0, http.StatusOK)
	require.Len(t, before.Channels, 1)
	oldHead := before.Channels[0].HeadSeq
	require.Equal(t, 3, oldHead)
	require.Len(t, before.Inboxes, 1)

	assert.Equal(t, "", resetSwarm(t, second, "auth", "dana", http.StatusNoContent))

	after, _ := getView(t, first, "auth", beforeETag, 5, http.StatusOK)
	require.Len(t, after.Agents, 3, "participants stay joined")
	require.Len(t, after.Channels, 1)
	ch := after.Channels[0]
	assert.Nil(t, ch.Pin, "the old plan is gone")
	assert.Equal(t, oldHead+1, ch.HeadSeq, "numbering continues after the reset note")
	require.Len(t, ch.Messages, 1)
	assert.Equal(t, "dana", ch.Messages[0].Sender)
	assert.Contains(t, ch.Messages[0].Text, "Workspace reset")
	assert.Empty(t, after.Inboxes, "direct messages are gone")
	for _, pos := range ch.Positions {
		assert.False(t, pos.Mentioned, "@%s keeps no stale mention", pos.Handle)
		if pos.Handle == "dana" {
			assert.Zero(t, pos.Behind)
			continue
		}
		assert.Equal(t, 1, pos.Behind, "@%s has only the reset note unread", pos.Handle)
	}

	// The agent that never read the old mention or DM receives only the note.
	unread := api.call("read", map[string]any{"wait_sec": 0})
	assert.Contains(t, unread, "Workspace reset")
	assert.NotContains(t, unread, "old task detail")
	assert.NotContains(t, unread, "old follow-up DM")
	assert.NotContains(t, unread, "Goal: passkeys")

	// A newcomer joining the channel sees no topic, no pin, and no old history.
	joined := cluster.newAgent(1, "auth", "docs").call("join", map[string]any{"channels": []string{"#auth"}})
	assert.NotContains(t, joined, "Passkey challenges")
	assert.NotContains(t, joined, "Goal: passkeys")
	assert.NotContains(t, joined, "old task detail")

	// The next project's first post continues the numbering.
	next := lead.send("#auth", "Goal: rate limits", 0)
	assert.Equal(t, oldHead+2, next.seq)
	assert.Contains(t, api.call("read", map[string]any{"wait_sec": 0}), "Goal: rate limits")
}

// TestResetRejectsAgentHandleAndRemotePeer verifies that only a local person
// can reset a workspace: an agent's handle is refused with handle_in_use, and a
// caller reaching a non-loopback listener is refused even with a loopback Host.
func TestResetRejectsAgentHandleAndRemotePeer(t *testing.T) {
	cluster := newTestCluster(t, 1, nil)
	base := cluster.replicas[0].httpServer.URL
	lead := cluster.newAgent(0, "auth", "lead")
	lead.call("join", map[string]any{"channels": []string{"#auth"}})
	lead.call("send", map[string]any{"to": "#auth", "text": "Goal: keep me", "pin": true})

	assert.Equal(t, "handle_in_use", resetSwarm(t, base, "auth", "lead", http.StatusConflict))

	handler := chorus.NewHTTPHandler(cluster.replicas[0].svc)
	req := httptest.NewRequest(http.MethodPost, "http://localhost/swarms/auth/reset",
		strings.NewReader(`{"sender":"dana"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:12345"
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	assert.Equal(t, http.StatusForbidden, resp.Code)

	view, _ := getView(t, base, "auth", "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.NotNil(t, view.Channels[0].Pin, "refused resets leave the plan in place")
}

// TestResetSerializesConcurrentPinWithResetNote verifies that clearing a
// channel and posting its reset note run under one publication lock: a
// concurrent pinned send lands either before the reset (and is wiped) or after
// the reset note, never leaving an earlier message or pin ahead of the note.
func TestResetSerializesConcurrentPinWithResetNote(t *testing.T) {
	cluster := newTestCluster(t, 1, nil)
	base := cluster.replicas[0].httpServer.URL
	lead := cluster.newAgent(0, "race", "lead")
	lead.call("join", map[string]any{"channels": []string{"#a", "#b", "#c"}})
	postLocalMessage(t, base, "race", "dana", "human", "#a", "seed", "")

	for i := range 8 {
		lead.send("@lead", "old dm", 0)
		lead.call("send", map[string]any{"to": "#b", "text": "old b", "pin": true})
		lead.call("send", map[string]any{"to": "#c", "text": "old c", "pin": true})

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func(iter int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					lead.call("send", map[string]any{
						"to":   "#a",
						"text": "Goal: racing pin",
						"pin":  true,
					})
				}
			}
		}(i)

		assert.Equal(t, "", resetSwarm(t, base, "race", "dana", http.StatusNoContent))
		close(stop)
		wg.Wait()

		view, _ := getView(t, base, "race", "", 0, http.StatusOK)
		require.NotEmpty(t, view.Channels)
		ch := view.Channels[0]
		require.Equal(t, "#a", ch.Name)
		require.NotEmpty(t, ch.Messages)
		assert.Contains(t, ch.Messages[0].Text, "Workspace reset",
			"iteration %d: reset note must be the first remaining message, got %+v", i, ch.Messages)
		if ch.Pin != nil {
			assert.Greater(t, ch.Pin.Seq, ch.Messages[0].Seq,
				"iteration %d: any surviving pin must come after the reset note", i)
		}
	}
}

// resetSwarm sends the dashboard's reset request for swarm as sender, asserts
// the status, and returns the error name for failures ("" on success).
func resetSwarm(t *testing.T, base, swarm, sender string, status int) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"sender": sender})
	require.NoError(t, err)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(base+"/swarms/"+swarm+"/reset", "application/json", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, "%s", raw)
	if status == http.StatusNoContent {
		return ""
	}
	var failure struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(raw, &failure))
	return failure.Name
}
