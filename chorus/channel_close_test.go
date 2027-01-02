// These tests drive the dashboard and MCP contracts against shared Redis.
package chorus_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	genwatch "github.com/goadesign/chorus/gen/watch"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/pulse/streaming"
)

type closePhase struct {
	Kind  string `json:"kind"`
	Value struct {
		Revision  string `json:"revision"`
		CanClose  bool   `json:"can_close"`
		RequestID string `json:"request_id"`
		Remaining []struct {
			Handle         string `json:"handle"`
			RegistrationID string `json:"registration_id"`
		} `json:"remaining"`
		ArchivedAt int64 `json:"archived_at_ms"`
	} `json:"value"`
}

// TestCloseIsAvailableOnlyForExtraChannels verifies the same rule at
// the dashboard and at the Close endpoint. Ordinary leave still works.
func TestCloseIsAvailableOnlyForExtraChannels(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm = "Reading-Room"
	base, peer := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL
	writer := c.newAgent(0, swarm, "writer")
	writer.call("join", map[string]any{"channels": []string{"#Reading-Room", "#notices"}})
	main := readCloseChannel(t, base, swarm, "#Reading-Room")
	require.Equal(t, "open", main.Lifecycle.Kind)
	assert.False(t, main.Lifecycle.Value.CanClose)
	require.NotEmpty(t, main.Lifecycle.Value.Revision)
	for _, revision := range []string{main.Lifecycle.Value.Revision, "older-revision"} {
		body, err := json.Marshal(map[string]string{"revision": revision})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, peer+"/swarms/"+swarm+"/channels/"+swarm+"/close", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Chorus-Viewer", "sara")
		req.Header.Set("Content-Type", "application/json")
		assert.Equal(t, "protected_channel", errorName(t, departureCall(t, req, http.StatusConflict)))
	}
	assert.Equal(t, main.Lifecycle, readCloseChannel(t, base, swarm, "#Reading-Room").Lifecycle)
	writer.call("send", map[string]any{"to": "#Reading-Room", "text": "An ordinary team message"})
	assert.Equal(t, "left #Reading-Room", writer.call("leave", map[string]any{"channels": []string{"#Reading-Room"}}))

	// The single extra channel is still eligible once the swarm has no
	// channel whose name matches the swarm itself.
	extra := readCloseChannel(t, peer, swarm, "#notices")
	assert.True(t, extra.Lifecycle.Value.CanClose)
	decision := closeChannelAction(t, peer, "/swarms/"+swarm+"/channels/notices/close", "sara", map[string]string{
		"revision": extra.Lifecycle.Value.Revision,
	}, http.StatusOK)
	assert.Equal(t, "closing", decision.Kind)
	out := writer.call("read", map[string]any{})
	assert.Contains(t, out, "#notices#1 ! @sara started closing #notices.")
	assert.Contains(t, out, "Finish your active work, then call complete_channel_close with channel \"#notices\"")
}

func TestCloseChannelFollowsTheCurrentRequest(t *testing.T) {
	c := newTestCluster(t, 3, nil)
	const swarm = "reports"
	base, peer, cold := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL, c.replicas[2].httpServer.URL
	editor := c.newAgent(0, swarm, "editor")
	writer := c.newAgent(1, swarm, "writer")
	editor.call("join", map[string]any{"channels": []string{"#daily"}})
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	editor.call("send", map[string]any{"to": "#daily", "text": "Lead: @editor\nGoal: Publish the report", "pin": true})

	before := readCloseChannel(t, base, swarm, "#daily")
	require.Equal(t, "open", before.Lifecycle.Kind)
	require.NotEmpty(t, before.Lifecycle.Value.Revision)
	path := "/swarms/" + swarm + "/channels/daily/close"
	body := map[string]string{"revision": before.Lifecycle.Value.Revision}
	closed := closeChannelAction(t, peer, path, "sara", body, http.StatusOK)
	require.Equal(t, "closing", closed.Kind)
	require.Len(t, closed.Value.Remaining, 2)
	assert.Equal(t, "editor", closed.Value.Remaining[0].Handle)
	assert.Equal(t, "writer", closed.Value.Remaining[1].Handle)
	editorRef := readCloseReference(t, editor)
	writerRef := readCloseReference(t, writer)
	assert.NotEqual(t, editorRef, writerRef, "references belong to the current member")
	assert.Equal(t, writerRef, readCloseReference(t, writer), "reading the notice keeps its current action available")
	assert.Equal(t, closed, closeChannelAction(t, base, path, "sara", body, http.StatusOK))

	writer.callExpectingError("send", map[string]any{"to": "#daily", "text": "A new channel post"})
	writer.callExpectingError("send", map[string]any{"to": "@editor", "channel": "#daily", "text": "An explicit association"})
	sent := writer.call("send", map[string]any{"to": "@editor", "text": "An ordinary private update"})
	assert.Contains(t, sent, "sent @editor#")
	assert.NotContains(t, strings.SplitN(sent, "\n", 2)[0], "(#daily)")
	_, errName := postMessage(t, base, swarm, map[string]any{
		"sender": "publisher", "kind": "service", "to": "#daily", "text": "A new service post",
	}, http.StatusConflict)
	assert.Equal(t, "channel_closed", errName)
	outsider := c.newAgent(0, swarm, "outsider")
	outsider.callExpectingError("join", map[string]any{"channels": []string{"#daily"}})
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	assert.Equal(t, writerRef, readCloseReference(t, writer))

	writer.callExpectingError("complete_channel_close", map[string]any{"channel": "#daily", "request": editorRef})
	editor.call("complete_channel_close", map[string]any{
		"channel": "#daily", "request": editorRef, "note": "Report draft is ready for review.",
	})
	cancel := closeChannelAction(t, base, path+"/"+closed.Value.RequestID+"/cancel", "sara", nil, http.StatusOK)
	require.Equal(t, "open", cancel.Kind)
	assert.NotEqual(t, before.Lifecycle.Value.Revision, cancel.Value.Revision)
	writer.callExpectingError("complete_channel_close", map[string]any{"channel": "#daily", "request": writerRef})
	closeChannelAction(t, base, path, "sara", body, http.StatusConflict)
	again := closeChannelAction(t, peer, path, "sara", map[string]string{"revision": cancel.Value.Revision}, http.StatusOK)
	require.Equal(t, "closing", again.Kind)
	require.Len(t, again.Value.Remaining, 1, "cancellation did not restore the editor's subscription")
	assert.Equal(t, "writer", again.Value.Remaining[0].Handle)
	renameAgentAt(t, base, "writer", "author", http.StatusOK)
	closeChannelAction(t, base, path+"/"+closed.Value.RequestID+"/cancel", "sara", nil, http.StatusConflict)
	// The answer must not depend on how soon this server hears about its own
	// last write, the one that records the removal as finished.
	late := delayUpdates(c, `"channel_done":true`)
	archived := closeChannelAction(t, base, path+"/"+again.Value.RequestID+"/remove", "sara", map[string]string{
		"handle": "writer", "registration_id": again.Value.Remaining[0].RegistrationID,
	}, http.StatusOK)
	require.Equal(t, "archived", archived.Kind)
	assert.EqualValues(t, 1, late.writes.Load(), "the finished removal was recorded once")
	assert.Positive(t, archived.Value.ArchivedAt)
	closeChannelAction(t, base, path+"/"+again.Value.RequestID+"/cancel", "sara", nil, http.StatusConflict)

	// Let the rejected service sender's registration expire so discovery can
	// only use retained archives. The stream and its history are unchanged.
	c.advanceClock(6 * time.Minute)
	// A fresh replica without the swarm open finds the archived channel using the normal routes.
	swarms, err := http.Get(cold + "/swarms")
	require.NoError(t, err)
	defer swarms.Body.Close()
	require.Equal(t, http.StatusOK, swarms.StatusCode)
	var list struct {
		Swarms []string `json:"swarms"`
	}
	require.NoError(t, json.NewDecoder(swarms.Body).Decode(&list))
	assert.Contains(t, list.Swarms, swarm)
	after := readCloseChannel(t, cold, swarm, "#daily")
	assert.Equal(t, before.Generation, after.Generation)
	assert.Equal(t, "archived", after.Lifecycle.Kind)
	require.NotNil(t, after.Pin)
	assert.Equal(t, before.Pin.Text, after.Pin.Text)
	var notes, removals int
	for _, msg := range after.Messages {
		switch msg.Text {
		case "Report draft is ready for review.":
			notes++
		case "@sara removed @author from #daily.":
			removals++
		}
	}
	assert.Equal(t, 1, notes)
	assert.Equal(t, 1, removals)
}

func TestCloseChannelWithoutAgentsArchivesImmediately(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "reports"
	base := c.replicas[0].httpServer.URL
	postLocalMessage(t, base, swarm, "publisher", "service", "#daily", "Report published", "")
	current := readCloseChannel(t, base, swarm, "#daily")
	archived := closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
		"revision": current.Lifecycle.Value.Revision,
	}, http.StatusOK)
	assert.Equal(t, "archived", archived.Kind)
	history := readCloseChannel(t, base, swarm, "#daily").Messages
	require.Len(t, history, 2)
	assert.Equal(t, "@sara started closing #daily.", history[1].Text)
}

// TestInterruptedCloseWakesTheWatcher recovers a notice written before
// its wake and checks the final note after an interrupted last removal.
func TestInterruptedCloseWakesTheWatcher(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm = "reports"
	base, replica := c.replicas[0].httpServer.URL, c.replicas[1]
	writer := c.newAgent(1, swarm, "writer")
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	postLocalMessage(t, base, swarm, "sara", "human", "#daily", "The draft is ready.", "")
	current := readCloseChannel(t, base, swarm, "#daily")
	client := nativeWatchClient(t, replica.httpServer)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan warningCall, 1)
	go func() {
		result, err := client.Collect()(ctx, &genwatch.CollectPayload{
			Agent: "writer", WaitSec: 6, Limit: 10, MentionsOnly: true,
		})
		done <- warningCall{result: result, err: err}
	}()
	require.Eventually(t, func() bool {
		view, _ := getView(t, replica.httpServer.URL, swarm, "", 0, http.StatusOK)
		for _, agent := range view.Agents {
			if agent.Handle == "writer" {
				return agent.Watching
			}
		}
		return false
	}, 2*time.Second, 15*time.Millisecond)

	failNextRedisCommand(c, "mention:all:#daily")
	closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
		"revision": current.Lifecycle.Value.Revision,
	}, http.StatusInternalServerError)
	replica.svc.CheckDepartures(ctx)
	result := awaitWarningCall(t, ctx, done)
	delivery, ok := result.(*genwatch.CollectResult).Outcome.AsDelivery()
	require.True(t, ok, "the existing watch receives the recovered notice")
	assert.Contains(t, delivery.Text, "#daily: 2 new, 1 mentions you")

	out := writer.call("read", map[string]any{})
	assert.Equal(t, 1, strings.Count(out, "@sara started closing #daily."))
	request := regexp.MustCompile(`request "([a-f0-9]+)"`).FindStringSubmatch(out)
	require.Len(t, request, 2)
	failNextRedisCommand(c, "head:#daily")
	writer.callExpectingError("complete_channel_close", map[string]any{
		"channel": "#daily", "request": request[1], "note": "The report draft is saved.",
	})
	closing := readCloseChannel(t, base, swarm, "#daily")
	require.Equal(t, "closing", closing.Lifecycle.Kind)
	require.Empty(t, closing.Lifecycle.Value.Remaining, "membership was removed before note publication failed")
	closeChannelAction(t, base, "/swarms/reports/channels/daily/close/"+closing.Lifecycle.Value.RequestID+"/cancel", "sara", nil, http.StatusConflict)
	replica.svc.CheckDepartures(ctx)
	replica.svc.CheckDepartures(ctx)
	recovered := readCloseChannel(t, base, swarm, "#daily")
	assert.Equal(t, "archived", recovered.Lifecycle.Kind)
	var notes int
	for _, msg := range recovered.Messages {
		if msg.Text == "The report draft is saved." {
			notes++
		}
	}
	assert.Equal(t, 1, notes, "a recovered removal publishes the recorded note once")
}

// TestCancelWithExpiredStreamCommitsBeforeReopening stops the
// cancellation after channel history is gone and before its decision is saved.
func TestCancelWithExpiredStreamCommitsBeforeReopening(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm = "reports"
	base, peer := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL
	writer := c.newAgent(0, swarm, "writer")
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	before := readCloseChannel(t, base, swarm, "#daily")
	path := "/swarms/reports/channels/daily/close"
	closing := closeChannelAction(t, base, path, "sara", map[string]string{
		"revision": before.Lifecycle.Value.Revision,
	}, http.StatusOK)

	stream, err := streaming.NewStream("chorus:reports:chan:daily", c.rdb)
	require.NoError(t, err)
	require.NoError(t, stream.Destroy(t.Context()))
	cancel := path + "/" + closing.Value.RequestID + "/cancel"
	failNextRedisCommand(c, "channel-close:#daily")
	closeChannelAction(t, base, cancel, "sara", nil, http.StatusInternalServerError)

	observed := readCloseChannel(t, peer, swarm, "#daily")
	assert.Equal(t, closing, observed.Lifecycle, "the failed cancellation kept the original decision")
	assert.Empty(t, observed.Generation, "a failed cancellation did not establish new history")
	opened := closeChannelAction(t, peer, cancel, "sara", nil, http.StatusOK)
	assert.Equal(t, "open", opened.Kind)
	assert.True(t, opened.Value.CanClose)
	assert.NotEqual(t, before.Lifecycle.Value.Revision, opened.Value.Revision)
	assert.Equal(t, opened, readCloseChannel(t, base, swarm, "#daily").Lifecycle)
	writer.call("send", map[string]any{"to": "#daily", "text": "Continue after cancellation"})
}

// TestClosingWithAnEarlierInterruptedDeparture settles an already
// removed member's individual request before archiving the extra channel. The
// next periodic check or the agent's own retry can finish that departure, and
// either one archives the channel without waiting for another check.
func TestClosingWithAnEarlierInterruptedDeparture(t *testing.T) {
	const swarm = "reports"
	daily := map[string]any{"channels": []string{"#daily"}}
	cases := []struct {
		name   string
		finish func(c *testCluster, writer *emulatedAgent)
	}{
		{name: "periodic check", finish: func(c *testCluster, _ *emulatedAgent) {
			c.replicas[0].svc.CheckDepartures(c.t.Context())
		}},
		{name: "agent's retry", finish: func(_ *testCluster, writer *emulatedAgent) {
			writer.call("leave", daily)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCluster(t, 2, nil)
			base := c.replicas[0].httpServer.URL
			writer := c.newAgent(0, swarm, "writer")
			writer.call("join", map[string]any{"channels": []string{"#daily", "#weekly"}})
			open := readCloseChannel(t, base, swarm, "#daily")
			_, _ = requestDeparture(t, base, swarm, "sara", "#daily", "writer",
				agentRegistration(t, base, swarm, "writer"), open.Generation, http.StatusCreated)
			failNextRedisCommand(c, "head:#daily")
			writer.callExpectingError("leave", daily)

			closing := closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
				"revision": open.Lifecycle.Value.Revision,
			}, http.StatusOK)
			require.Equal(t, "closing", closing.Kind, "archive waits for the earlier departure's publication")
			assert.Empty(t, closing.Value.Remaining)
			late := delayUpdates(c, `"channel_done":true`)
			tc.finish(c, writer)
			assert.EqualValues(t, 1, late.writes.Load(), "the finished departure was recorded once")

			archived := readCloseChannel(t, base, swarm, "#daily")
			assert.Equal(t, "archived", archived.Lifecycle.Kind)
			assert.Empty(t, archived.Departures, "the earlier departure completed")
			writer.call("send", map[string]any{"to": "#weekly", "text": "The weekly report continues."})
		})
	}
}

// TestExpiredClosingChannelStaysExpiredWhenARequestEnds proves that
// a departure about a forgotten subscription cannot establish new history.
func TestExpiredClosingChannelStaysExpiredWhenARequestEnds(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm = "reports"
	base := c.replicas[0].httpServer.URL
	writer := c.newAgent(0, swarm, "writer")
	editor := c.newAgent(1, swarm, "editor")
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	editor.call("join", map[string]any{"channels": []string{"#daily"}})
	open := readCloseChannel(t, base, swarm, "#daily")
	_, _ = requestDeparture(t, base, swarm, "sara", "#daily", "writer",
		agentRegistration(t, base, swarm, "writer"), open.Generation, http.StatusCreated)
	closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
		"revision": open.Lifecycle.Value.Revision,
	}, http.StatusOK)

	stream, err := streaming.NewStream("chorus:reports:chan:daily", c.rdb)
	require.NoError(t, err)
	require.NoError(t, stream.Destroy(t.Context()))
	c.advanceClock(25 * time.Hour)
	editor.call("read", nil)
	// The first pass records dormancy. The next forgets the old registration.
	c.replicas[1].svc.CheckDepartures(t.Context())
	c.replicas[1].svc.CheckDepartures(t.Context())
	closing := readCloseChannel(t, c.replicas[1].httpServer.URL, swarm, "#daily")
	assert.Empty(t, closing.Generation, "ending the request creates no new stream")
	assert.Equal(t, "closing", closing.Lifecycle.Kind)
	require.Len(t, closing.Lifecycle.Value.Remaining, 1)
	assert.Equal(t, "editor", closing.Lifecycle.Value.Remaining[0].Handle)
	assert.Empty(t, closing.Departures)
}

// TestCloseNoticeCannotRecreateHistory loses the stream after its
// generation was checked but before the append can publish the notice.
func TestCloseNoticeCannotRecreateHistory(t *testing.T) {
	cases := []struct {
		name           string
		loseGeneration bool
		interruptSend  bool
	}{
		{name: "generation", loseGeneration: true},
		{name: "events"},
		{name: "events before first commit", interruptSend: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCluster(t, 2, nil)
			const swarm = "reports"
			base := c.replicas[0].httpServer.URL
			writer := c.newAgent(0, swarm, "writer")
			writer.call("join", map[string]any{"channels": []string{"#daily"}})
			post := map[string]any{"to": "#daily", "text": "Earlier report"}
			if tc.interruptSend {
				failNextRedisCommand(c, "head:#daily")
				writer.callExpectingError("send", post)
			} else {
				writer.call("send", post)
			}
			open := readCloseChannel(t, base, swarm, "#daily")
			if tc.interruptSend {
				assert.Empty(t, open.Messages, "the view leaves out a post whose head was never committed")
			} else {
				require.Len(t, open.Messages, 1)
				require.Equal(t, "Earlier report", open.Messages[0].Text)
			}
			const streamKey = "pulse:stream:chorus:reports:chan:daily"
			stored, err := c.rdb.XLen(t.Context(), streamKey).Result()
			require.NoError(t, err)
			require.Equal(t, int64(1), stored, "the stream holds the earlier post")
			stream, err := streaming.NewStream("chorus:reports:chan:daily", c.rdb)
			require.NoError(t, err)
			lost := make(chan error, 1)
			beforeNextRedisCommand(c, "seq:#daily", func() {
				if tc.loseGeneration {
					lost <- stream.Destroy(t.Context())
					return
				}
				lost <- c.rdb.PExpire(t.Context(), streamKey, 0).Err()
			})
			decision := closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
				"revision": open.Lifecycle.Value.Revision,
			}, http.StatusOK)
			select {
			case err := <-lost:
				require.NoError(t, err)
			default:
				t.Fatal("the stream-loss hook never ran")
			}
			assert.Equal(t, "closing", decision.Kind)
			view := readCloseChannel(t, c.replicas[1].httpServer.URL, swarm, "#daily")
			assert.Equal(t, decision, view.Lifecycle)
			assert.Empty(t, view.Messages, "the close notice did not recreate expired history")
		})
	}
}

func closeChannelAction(t *testing.T, base, path, viewer string, body map[string]string, status int) closePhase {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Chorus-Viewer", viewer)
	raw := departureCall(t, req, status)
	if status != http.StatusOK {
		if status == http.StatusConflict {
			assert.Equal(t, "channel_changed", errorName(t, raw))
		}
		return closePhase{}
	}
	var res struct {
		Lifecycle closePhase `json:"lifecycle"`
	}
	require.NoError(t, json.Unmarshal(raw, &res))
	return res.Lifecycle
}

func readCloseChannel(t *testing.T, base, swarm, channel string) viewChannel {
	t.Helper()
	doc, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	return viewChannelNamed(t, doc, channel)
}

func readCloseReference(t *testing.T, agent *emulatedAgent) string {
	t.Helper()
	out := agent.call("read", map[string]any{})
	match := regexp.MustCompile(`call complete_channel_close with channel "#daily" and request "([a-f0-9]+)"`).FindStringSubmatch(out)
	require.Len(t, match, 2, "%s", out)
	return match[1]
}

// TestExpiredArchiveDoesNotSurviveItsStream keeps the swarm active through
// another channel and lets only the archive's own Redis retention run out.
func TestExpiredArchiveDoesNotSurviveItsStream(t *testing.T) {
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithSwarmTTL(2 * time.Second)})
	const swarm = "reports"
	base := c.replicas[0].httpServer.URL
	writer := c.newAgent(0, swarm, "writer")
	writer.call("join", map[string]any{"channels": []string{"#daily", "#weekly"}})
	writer.call("send", map[string]any{"to": "#daily", "text": "Earlier report", "pin": true})
	before := readCloseChannel(t, base, swarm, "#daily")
	closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
		"revision": before.Lifecycle.Value.Revision,
	}, http.StatusOK)
	writer.call("complete_channel_close", map[string]any{
		"channel": "#daily", "request": readCloseReference(t, writer),
	})
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		writer.call("join", map[string]any{"channels": []string{"#weekly"}, "tail": 0})
		writer.call("send", map[string]any{"to": "#weekly", "text": "The weekly channel is still active."})
		doc, _ := getView(t, base, swarm, "", 0, http.StatusOK)
		assert.Len(collect, doc.Channels, 1, "only the live channel remains")
		if len(doc.Channels) == 1 {
			assert.Equal(collect, "#weekly", doc.Channels[0].Name)
		}
	}, 5*time.Second, 100*time.Millisecond)

	c.replicas[0].svc.CheckDepartures(t.Context())
	writer.call("join", map[string]any{"channels": []string{"#daily"}})
	fresh := readCloseChannel(t, c.replicas[1].httpServer.URL, swarm, "#daily")
	assert.Equal(t, "open", fresh.Lifecycle.Kind)
	assert.NotEqual(t, before.Generation, fresh.Generation)
	assert.Nil(t, fresh.Pin)
	assert.Empty(t, fresh.Messages)
	closeChannelAction(t, base, "/swarms/reports/channels/daily/close", "sara", map[string]string{
		"revision": before.Lifecycle.Value.Revision,
	}, http.StatusConflict)
}
