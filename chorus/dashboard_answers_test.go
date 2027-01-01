// These tests exercise how a person's exact direct replies keep questions
// answered through the local dashboard API.
package chorus_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	genviewsrv "github.com/goadesign/chorus/gen/http/view/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/pulse/streaming"
)

// TestDashboardAnswerOutlivesTheReply answers direct questions while the
// askers' inboxes, which hold the replies, fill faster than the person's
// inbox, which holds the questions. A published exact reply keeps its question
// answered as long as the question is retained, and each reply is saved on its
// own.
func TestDashboardAnswerOutlivesTheReply(t *testing.T) {
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithStreamMaxLen(3)})
	const swarm, viewer = "answered", "dana"
	first, second := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	api := c.newAgent(0, swarm, "api")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	api.call("join", map[string]any{"channels": []string{"#review"}})
	ask := func(asker *emulatedAgent, text string) viewMsg {
		asker.call("send", map[string]any{"to": "@dana", "text": text})
		found := inboxTexts(t, first, swarm, viewer, text)
		require.Len(t, found, 1)
		return found[0]
	}
	answer := func(base string, question viewMsg, to, text string, status int) string {
		_, code := postMessage(t, base, swarm, map[string]any{
			"sender": viewer, "kind": "human", "to": to, "text": text, "reply_position": question.Position,
		}, status)
		return code
	}
	answered := func(base string) []*genviewsrv.MessagePositionResponseBody {
		attention, _ := scopedDashboardView(t, base, swarm, viewer, "", http.StatusOK)
		require.NotNil(t, attention.AnsweredQuestions, "no answers is an empty JSON array")
		return attention.AnsweredQuestions
	}
	builds := func(n int) {
		for range n {
			api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
		}
	}
	merge, tag := ask(lead, "Should I merge?"), ask(lead, "Should I tag?")

	// A refused reply saves nothing.
	assert.Equal(t, "invalid_reply", answer(first, merge, "@api", "Merge it.", http.StatusUnprocessableEntity))
	assert.Empty(t, answered(first))

	// The answer stays after the busy asker's inbox drops the reply.
	answer(first, merge, "@lead", "Merge it.", http.StatusCreated)
	builds(3)
	assert.Empty(t, inboxTexts(t, first, swarm, "lead", "Merge it."), "the reply left the asker's inbox")
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(merge)}, answered(second))

	// A second reply to the same question keeps the one answer, whether it
	// is published at once or by the next message.
	answer(second, merge, "@lead", "Merge it now.", http.StatusCreated)
	failNextRedisCommand(c, "head:@lead")
	answer(first, merge, "@lead", "Merge it after the build.", http.StatusInternalServerError)
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(merge)}, answered(first))
	builds(1)
	assert.Len(t, inboxTexts(t, first, swarm, "lead", "Merge it after the build."), 1,
		"the next message publishes the second reply")
	assert.Len(t, savedAnswerValues(t, c, swarm, viewer), 1, "a question keeps one saved answer")

	// Replies sent at the same time through two servers to two askers are
	// both saved.
	deploy := ask(api, "Should I deploy?")
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i, reply := range []struct {
		base, to string
		question viewMsg
	}{{first, "@lead", tag}, {second, "@api", deploy}} {
		wg.Go(func() {
			statuses[i] = postRaw(t, reply.base, swarm, map[string]any{
				"sender": viewer, "kind": "human", "to": reply.to, "text": "Concurrent answer",
				"reply_position": reply.question.Position,
			})
		})
	}
	wg.Wait()
	assert.Equal(t, []int{http.StatusCreated, http.StatusCreated}, statuses)
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(merge), positionOf(tag), positionOf(deploy)},
		answered(second))

	// An answer ends with its question: once the person's own inbox drops the
	// questions, none is listed, and the next answer removes their answers.
	ask(lead, "Note 1.")
	ask(lead, "Note 2.")
	release := ask(lead, "Should I release?")
	assert.Empty(t, answered(first))
	answer(second, release, "@lead", "Release it.", http.StatusCreated)
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(release)}, answered(first))
	saved := savedAnswerValues(t, c, swarm, viewer)
	require.Len(t, saved, 1, "the saved list keeps only answers whose questions remain")
	assert.True(t, strings.HasPrefix(saved[0], release.Position["generation"]+" "+release.Position["anchor"]+" @lead "),
		"saved answer %q", saved[0])
}

// TestDashboardAnswerSurvivesAnInterruptedSend stops a person's exact reply
// at each step of its send. The post fails, and the reply stays hidden until
// the next message to the asker's inbox publishes whatever was stored. A
// stored reply then answers its question, and keeps answering it after the
// asker's inbox drops it. A reply that was never stored answers nothing.
func TestDashboardAnswerSurvivesAnInterruptedSend(t *testing.T) {
	const swarm = "interrupted"
	for _, tc := range []struct {
		name string
		// fault is an argument of the Redis command that fails.
		fault string
		// stored reports whether the reply was stored before the fault.
		stored bool
	}{
		{
			name: "after the reply is stored", stored: true,
			fault: "answered-questions:dana",
		},
		{
			name: "after the answer is saved", stored: true,
			fault: "head:@lead",
		},
		{
			name: "before the reply is stored", stored: false,
			fault: "pulse:stream:chorus:" + swarm + ":dm:lead",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(3)})
			base := c.replicas[0].httpServer.URL
			lead := c.newAgent(0, swarm, "lead")
			api := c.newAgent(0, swarm, "api")
			lead.call("join", map[string]any{"channels": []string{"#review"}})
			api.call("join", map[string]any{"channels": []string{"#review"}})
			api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			lead.call("send", map[string]any{"to": "@dana", "text": "Should I tag?"})
			found := inboxTexts(t, base, swarm, "dana", "Should I tag?")
			require.Len(t, found, 1)
			question := found[0]
			answered := func() []*genviewsrv.MessagePositionResponseBody {
				attention, _ := scopedDashboardView(t, base, swarm, "dana", "", http.StatusOK)
				return attention.AnsweredQuestions
			}
			want := []*genviewsrv.MessagePositionResponseBody{}
			if tc.stored {
				want = append(want, positionOf(question))
			}

			failNextRedisCommand(c, tc.fault)
			postMessage(t, base, swarm, map[string]any{
				"sender": "dana", "kind": "human", "to": "@lead", "text": "Tag it.",
				"reply_position": question.Position,
			}, http.StatusInternalServerError)
			assert.Empty(t, inboxTexts(t, base, swarm, "lead", "Tag it."), "the reply is not published")
			assert.Empty(t, answered(), "an unpublished reply answers nothing")

			api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			assert.Len(t, inboxTexts(t, base, swarm, "lead", "Tag it."), len(want),
				"the next message publishes the stored reply")
			assert.Equal(t, want, answered())

			for range 3 {
				api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			}
			assert.Empty(t, inboxTexts(t, base, swarm, "lead", "Tag it."), "the reply left the asker's inbox")
			assert.Equal(t, want, answered(), "the answer outlives the reply")
		})
	}
}

// TestDashboardAnswerNeedsItsReplyPublished loses a person's exact reply
// after it is stored and before any send publishes it, while the swarm and the
// question remain. The reply was never published, so it answers nothing, and
// a later reply to the same question that is still stored takes over.
func TestDashboardAnswerNeedsItsReplyPublished(t *testing.T) {
	const swarm = "vanished"
	const streamName = "chorus:" + swarm + ":dm:lead"
	for _, tc := range []struct {
		name string
		// lose removes the stored reply "Tag it." before the next send.
		lose func(t *testing.T, c *testCluster, post func(text string, status int))
		// taken reports whether the later reply "Tag it now." answers.
		taken bool
	}{
		{
			name: "the asker's inbox expires",
			lose: func(t *testing.T, c *testCluster, _ func(string, int)) {
				require.NoError(t, c.rdb.PExpire(t.Context(), "pulse:stream:"+streamName, 0).Err())
			},
		},
		{
			name: "the asker's inbox loses its generation",
			lose: func(t *testing.T, c *testCluster, _ func(string, int)) {
				stream, err := streaming.NewStream(streamName, c.rdb)
				require.NoError(t, err)
				require.NoError(t, stream.Destroy(t.Context()))
			},
		},
		{
			name: "failed sends fill the asker's inbox",
			lose: func(t *testing.T, c *testCluster, post func(string, int)) {
				for range 2 {
					failNextRedisCommand(c, "head:@lead")
					post("Still there?", http.StatusInternalServerError)
				}
			},
		},
		{
			name: "a later reply is still stored", taken: true,
			lose: func(t *testing.T, c *testCluster, post func(string, int)) {
				failNextRedisCommand(c, "head:@lead")
				post("Tag it now.", http.StatusInternalServerError)
				failNextRedisCommand(c, "head:@lead")
				post("Still there?", http.StatusInternalServerError)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(3)})
			base := c.replicas[0].httpServer.URL
			lead := c.newAgent(0, swarm, "lead")
			api := c.newAgent(0, swarm, "api")
			lead.call("join", map[string]any{"channels": []string{"#review"}})
			api.call("join", map[string]any{"channels": []string{"#review"}})
			api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			lead.call("send", map[string]any{"to": "@dana", "text": "Should I tag?"})
			found := inboxTexts(t, base, swarm, "dana", "Should I tag?")
			require.Len(t, found, 1)
			question := found[0]
			post := func(text string, status int) {
				body := map[string]any{"sender": "dana", "kind": "human", "to": "@lead", "text": text}
				if strings.HasPrefix(text, "Tag it") {
					body["reply_position"] = question.Position
				}
				postMessage(t, base, swarm, body, status)
			}
			answered := func() []*genviewsrv.MessagePositionResponseBody {
				attention, _ := scopedDashboardView(t, base, swarm, "dana", "", http.StatusOK)
				return attention.AnsweredQuestions
			}
			want := []*genviewsrv.MessagePositionResponseBody{}
			if tc.taken {
				want = append(want, positionOf(question))
			}

			failNextRedisCommand(c, "head:@lead")
			post("Tag it.", http.StatusInternalServerError)
			tc.lose(t, c, post)
			api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			assert.Empty(t, inboxTexts(t, base, swarm, "lead", "Tag it."), "the first reply is gone")
			assert.Len(t, inboxTexts(t, base, swarm, "lead", "Tag it now."), len(want),
				"the next message publishes the later reply")
			assert.Equal(t, want, answered())
			assert.Len(t, savedAnswerValues(t, c, swarm, "dana"), len(want))

			for range 3 {
				api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
			}
			assert.Empty(t, inboxTexts(t, base, swarm, "lead", "Tag it now."), "the later reply left the inbox")
			assert.Equal(t, want, answered(), "a published answer outlives its reply")
		})
	}
}

// TestDashboardAnswerSurvivesTheUpgrade starts a server of this release on
// the state an earlier release leaves: exact replies published with no saved
// answer. Before serving, the server saves an answer for each published reply
// still in the asker's inbox, so its question stays answered after the reply
// is trimmed or the inbox expires, even before the server first opens the
// swarm. A reply that is gone or unpublished, or whose question the person's
// inbox dropped, saves nothing; of several replies to one question only the
// first is saved; and a published reply replaces an unpublished saved
// answer. A start that fails, even between removing that answer and adding
// the published ones, serves nothing, releases what it took, and the next
// start completes it. A person moving out of the swarm does not open it.
func TestDashboardAnswerSurvivesTheUpgrade(t *testing.T) {
	const maxLen = 6
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(maxLen)})
	const swarm, viewer = "upgrade", "dana"
	old := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	api := c.newAgent(0, swarm, "api")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	api.call("join", map[string]any{"channels": []string{"#review"}})
	ask := func(asker *emulatedAgent, text string) viewMsg {
		asker.call("send", map[string]any{"to": "@dana", "text": text})
		found := inboxTexts(t, old, swarm, viewer, text)
		require.Len(t, found, 1)
		return found[0]
	}
	reply := func(base string, question viewMsg, to, text string, status int) {
		postMessage(t, base, swarm, map[string]any{
			"sender": viewer, "kind": "human", "to": to, "text": text, "reply_position": question.Position,
		}, status)
	}
	wait := ask(lead, "Should I wait?")
	reply(old, wait, "@lead", "Wait.", http.StatusCreated)
	tag, merge, release, deploy := ask(lead, "Should I tag?"), ask(lead, "Should I merge?"),
		ask(lead, "Should I release?"), ask(api, "Should I deploy?")
	ask(lead, "Should I pause?")
	ask(lead, "Should I stop?")
	require.Empty(t, inboxTexts(t, old, swarm, viewer, "Should I wait?"), "the person's inbox dropped it")

	// The earlier release published these replies to @lead (numbers 1 to 4)
	// and stored two more without publishing them (5 and 6). @api's inbox has
	// already dropped its reply.
	reply(old, tag, "@lead", "Tag it.", http.StatusCreated)
	reply(old, release, "@lead", "Release it.", http.StatusCreated)
	reply(old, tag, "@lead", "Tag it, please.", http.StatusCreated)
	failNextRedisCommand(c, "head:@lead")
	reply(old, merge, "@lead", "Merge it.", http.StatusInternalServerError)
	failNextRedisCommand(c, "head:@lead")
	reply(old, release, "@lead", "Release it now.", http.StatusInternalServerError)
	reply(old, deploy, "@api", "Deploy it.", http.StatusCreated)
	for range maxLen {
		lead.call("send", map[string]any{"to": "@api", "text": "Still deploying?"})
	}
	require.Empty(t, inboxTexts(t, old, swarm, "api", "Deploy it."))
	// It saved no answers. A server of this release that was cut short could
	// have left one for the unpublished "Release it now.".
	stateKey, answersField := "map:chorus:"+swarm+":state:content", "answered-questions:"+viewer
	unpublished := release.Position["generation"] + " " + release.Position["anchor"] + " @lead 6"
	pending, err := json.Marshal([]string{unpublished})
	require.NoError(t, err)
	require.NoError(t, c.rdb.HSet(t.Context(), stateKey, answersField, string(pending)).Err())
	running, err := swarmSubscribers(t.Context(), c, swarm)
	require.NoError(t, err)
	defer chorus.SetEarlierAnswersLeaseWait(time.Second)()

	// A start cut short after it removed the unpublished answer, before it
	// added the published ones, fails, serves nothing and closes the swarm
	// it opened. Only the removal sends that answer's value to Redis.
	loseNextRedisReply(c, unpublished)
	_, err = startServer(t, c, chorus.WithStreamMaxLen(maxLen))
	require.Error(t, err)
	assert.ErrorContains(t, err, "@lead")
	requireSwarmSubscribers(t, c, swarm, running)
	assert.False(t, c.rdb.HExists(t.Context(), stateKey, answersField).Val(), "it removed the unpublished answer")

	// A start that waits too long for one inbox's lease converts the other
	// inboxes and keeps them. Taking that lease, and converting @lead, show
	// the failed start released the leases it took.
	holdCtx, cancelHold := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelHold()
	hold, err := chorus.HoldTargetLease(holdCtx, c.rdb, swarm, "@dana")
	require.NoError(t, err, "the failed start released @dana's lease")
	_, err = startServer(t, c, chorus.WithStreamMaxLen(maxLen))
	hold()
	require.Error(t, err)
	assert.ErrorContains(t, err, "@dana: another server kept its send lease")
	saved := savedAnswerValues(t, c, swarm, viewer)
	assert.ElementsMatch(t, []string{
		tag.Position["generation"] + " " + tag.Position["anchor"] + " @lead 2",
		release.Position["generation"] + " " + release.Position["anchor"] + " @lead 3",
	}, saved, "the first published reply to each question replaces the unpublished answer, and nothing else is saved")

	// The next start completes, and one after it saves nothing new.
	base, err := startServer(t, c, chorus.WithStreamMaxLen(maxLen))
	require.NoError(t, err)
	_, err = startServer(t, c, chorus.WithStreamMaxLen(maxLen))
	require.NoError(t, err)
	assert.ElementsMatch(t, saved, savedAnswerValues(t, c, swarm, viewer))

	// Before the new server's first request, another server's next message
	// publishes "Merge it." with its answer and the inbox drops every reply.
	// The answers outlive the replies, and the expiry of the asker's inbox.
	for range maxLen {
		api.call("send", map[string]any{"to": "@lead", "text": "Build passed."})
	}
	assert.Empty(t, inboxTexts(t, old, swarm, "lead", "Tag it."), "the replies left the asker's inbox")
	answered := func() []*genviewsrv.MessagePositionResponseBody {
		attention, _ := scopedDashboardView(t, base, swarm, viewer, "", http.StatusOK)
		return attention.AnsweredQuestions
	}
	all := []*genviewsrv.MessagePositionResponseBody{positionOf(tag), positionOf(merge), positionOf(release)}
	assert.ElementsMatch(t, all, answered())
	require.NoError(t, c.rdb.PExpire(t.Context(), "pulse:stream:chorus:"+swarm+":dm:lead", 0).Err())
	assert.ElementsMatch(t, all, answered())

	// A person moving to another swarm reads this one without opening it, so
	// the move succeeds on a server that has not opened it while a server of
	// the previous release keeps one of its inboxes' leases.
	const window = 2 * time.Minute
	moving, err := startServer(t, c, chorus.WithStreamMaxLen(maxLen), chorus.WithOnlineWindow(window))
	require.NoError(t, err)
	c.advanceClock(window + time.Minute)
	moveCtx, cancelMove := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelMove()
	hold, err = chorus.HoldTargetLease(moveCtx, c.rdb, swarm, "@dana")
	require.NoError(t, err)
	postMessage(t, moving, "upgrade-moved", map[string]any{
		"sender": viewer, "kind": "human", "to": "#general", "text": "Moving here.",
	}, http.StatusCreated)
	hold()
}

// TestDashboardAnswerSurvivesReopening upgrades a swarm that no binding or
// channel closure names, because every handle in it has moved to another
// swarm. The first server of this release cannot find it, and converts it
// when a later post reopens it, before that post or the first view uses it.
// That first open fails while a server of the previous release keeps an
// inbox's send lease, keeping nothing open, and the next post converts it.
func TestDashboardAnswerSurvivesReopening(t *testing.T) {
	const window = 2 * time.Minute
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(window)})
	const swarm, viewer = "reopened", "dana"
	old := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	lead.call("send", map[string]any{"to": "@dana", "text": "Should I tag?"})
	found := inboxTexts(t, old, swarm, viewer, "Should I tag?")
	require.Len(t, found, 1)
	tag := found[0]
	postMessage(t, old, swarm, map[string]any{
		"sender": viewer, "kind": "human", "to": "@lead", "text": "Tag it.", "reply_position": tag.Position,
	}, http.StatusCreated)
	// The earlier release saved no answer. Then the agent and the person
	// moved to another swarm, so no binding names this one.
	stateKey, answersField := "map:chorus:"+swarm+":state:content", "answered-questions:"+viewer
	require.NoError(t, c.rdb.HDel(t.Context(), stateKey, answersField).Err())
	lead.call("leave", map[string]any{"channels": []string{"#review"}})
	c.newAgent(0, "elsewhere", "lead").call("join", map[string]any{"channels": []string{"#work"}})
	c.advanceClock(window + time.Minute)
	postMessage(t, old, "elsewhere", map[string]any{
		"sender": viewer, "kind": "human", "to": "#work", "text": "Here now.",
	}, http.StatusCreated)
	bindings, err := c.rdb.HVals(t.Context(), "chorus:agents").Result()
	require.NoError(t, err)
	require.NotContains(t, bindings, swarm)

	defer chorus.SetEarlierAnswersLeaseWait(time.Second)()
	base, err := startServer(t, c, chorus.WithOnlineWindow(window))
	require.NoError(t, err)
	assert.Empty(t, savedAnswerValues(t, c, swarm, viewer), "the start could not find the swarm")

	// The post that reopens the swarm fails while another server keeps the
	// asker's lease, and keeps the swarm closed. The next post converts it.
	c.advanceClock(window + time.Minute)
	running, err := swarmSubscribers(t.Context(), c, swarm)
	require.NoError(t, err)
	holdCtx, cancelHold := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelHold()
	hold, err := chorus.HoldTargetLease(holdCtx, c.rdb, swarm, "@lead")
	require.NoError(t, err)
	back := map[string]any{"sender": viewer, "kind": "human", "to": "#review", "text": "Back here."}
	postMessage(t, base, swarm, back, http.StatusInternalServerError)
	hold()
	requireSwarmSubscribers(t, c, swarm, running)
	postMessage(t, base, swarm, back, http.StatusCreated)
	assert.Equal(t, []string{tag.Position["generation"] + " " + tag.Position["anchor"] + " @lead 1"},
		savedAnswerValues(t, c, swarm, viewer))
	answered := func() []*genviewsrv.MessagePositionResponseBody {
		attention, _ := scopedDashboardView(t, base, swarm, viewer, "", http.StatusOK)
		return attention.AnsweredQuestions
	}
	want := []*genviewsrv.MessagePositionResponseBody{positionOf(tag)}
	assert.Equal(t, want, answered())
	require.NoError(t, c.rdb.PExpire(t.Context(), "pulse:stream:chorus:"+swarm+":dm:lead", 0).Err())
	assert.Equal(t, want, answered(), "the answer outlives the asker's inbox")
}

// TestDashboardAnswerSurvivesOverlappingConversion opens a swarm on a server
// of this release while another server converts it at the same moment: the
// other server saves the answer first, the reply's inbox then expires, and the
// other server's update message has not reached this server when its
// dashboard view opens the swarm. This server's pass finds no reply and saves
// nothing, and the first view still lists the question as answered, since the
// view reads the server's copy of the swarm state without refreshing it.
func TestDashboardAnswerSurvivesOverlappingConversion(t *testing.T) {
	const window = 2 * time.Minute
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(window)})
	const swarm, viewer = "overlapping", "dana"
	old := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	lead.call("send", map[string]any{"to": "@dana", "text": "Should I tag?"})
	found := inboxTexts(t, old, swarm, viewer, "Should I tag?")
	require.Len(t, found, 1)
	tag := found[0]
	postMessage(t, old, swarm, map[string]any{
		"sender": viewer, "kind": "human", "to": "@lead", "text": "Tag it.", "reply_position": tag.Position,
	}, http.StatusCreated)
	// The earlier release saved no answer, and every handle moved to another
	// swarm, so the start of the next server does not find this one.
	stateKey, answersField := "map:chorus:"+swarm+":state:content", "answered-questions:"+viewer
	require.NoError(t, c.rdb.HDel(t.Context(), stateKey, answersField).Err())
	lead.call("leave", map[string]any{"channels": []string{"#review"}})
	c.newAgent(0, "elsewhere", "lead").call("join", map[string]any{"channels": []string{"#work"}})
	c.advanceClock(window + time.Minute)
	postMessage(t, old, "elsewhere", map[string]any{
		"sender": viewer, "kind": "human", "to": "#work", "text": "Here now.",
	}, http.StatusCreated)
	base, err := startServer(t, c, chorus.WithOnlineWindow(window))
	require.NoError(t, err)
	// The person comes back through a server that has had the swarm open
	// since before the upgrade, so it converts nothing.
	c.advanceClock(window + time.Minute)
	postMessage(t, old, swarm, map[string]any{
		"sender": viewer, "kind": "human", "to": "#review", "text": "Back here.",
	}, http.StatusCreated)

	// Just before this server's pass reads the asker's inbox, the other
	// server's answer is committed without an update message, as one still on
	// its way (see TestStaleReplicaUsesCurrentBinding), and that inbox, which
	// holds the reply, expires.
	answer := tag.Position["generation"] + " " + tag.Position["anchor"] + " @lead 1"
	saved, err := json.Marshal([]string{answer})
	require.NoError(t, err)
	var committed atomic.Bool
	askerInbox := "pulse:stream:chorus:" + swarm + ":dm:lead"
	beforeNextRedisCommand(c, askerInbox, func() {
		ctx := context.Background()
		assert.NoError(t, c.rdb.HSet(ctx, stateKey, answersField, string(saved)).Err())
		assert.NoError(t, c.rdb.HIncrBy(ctx, stateKey, "=rev", 1).Err())
		assert.NoError(t, c.rdb.PExpire(ctx, askerInbox, 0).Err())
		committed.Store(true)
	})
	attention, _ := scopedDashboardView(t, base, swarm, viewer, "", http.StatusOK)
	require.True(t, committed.Load(), "the view opened the swarm and converted it")
	assert.Equal(t, []string{answer}, savedAnswerValues(t, c, swarm, viewer), "this server saved nothing new")
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(tag)}, attention.AnsweredQuestions,
		"the first view lists the answer the other server saved")
}

// TestDashboardAnswerSurvivesInClosedHistory upgrades a swarm whose only
// remaining history is a closed channel's: no binding names it, and the
// dashboard lists it through its retained closure. The first server of this
// release converts it before serving, so the answer survives an asker's inbox
// that expires before anyone opens the swarm.
func TestDashboardAnswerSurvivesInClosedHistory(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm, viewer = "closed-history", "dana"
	old := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	lead.call("send", map[string]any{"to": "@dana", "text": "Should I tag?"})
	found := inboxTexts(t, old, swarm, viewer, "Should I tag?")
	require.Len(t, found, 1)
	tag := found[0]
	postMessage(t, old, swarm, map[string]any{
		"sender": viewer, "kind": "human", "to": "@lead", "text": "Tag it.", "reply_position": tag.Position,
	}, http.StatusCreated)
	// The earlier release saved no answer. A service's channel was closed
	// and archived, and the handles' bindings moved to other swarms.
	stateKey := "map:chorus:" + swarm + ":state:content"
	require.NoError(t, c.rdb.HDel(t.Context(), stateKey, "answered-questions:"+viewer).Err())
	postLocalMessage(t, old, swarm, "publisher", "service", "#reports", "Report published", "")
	lead.call("leave", map[string]any{"channels": []string{"#review"}})
	reports := readCloseChannel(t, old, swarm, "#reports")
	archived := closeChannelAction(t, old, "/swarms/"+swarm+"/channels/reports/close", "sara", map[string]string{
		"revision": reports.Lifecycle.Value.Revision,
	}, http.StatusOK)
	require.Equal(t, "archived", archived.Kind)
	require.NoError(t, c.rdb.HDel(t.Context(), "chorus:agents", "lead", viewer, "publisher", "sara").Err())

	base, err := startServer(t, c)
	require.NoError(t, err)
	require.NoError(t, c.rdb.PExpire(t.Context(), "pulse:stream:chorus:"+swarm+":dm:lead", 0).Err())
	assert.Equal(t, []string{tag.Position["generation"] + " " + tag.Position["anchor"] + " @lead 1"},
		savedAnswerValues(t, c, swarm, viewer), "the start converted the swarm its closure names")
	attention, _ := scopedDashboardView(t, base, swarm, viewer, "", http.StatusOK)
	assert.Equal(t, []*genviewsrv.MessagePositionResponseBody{positionOf(tag)}, attention.AnsweredQuestions)
}

// TestDashboardHidesUnpublishedChannelReply shows that a person's channel
// reply whose publication failed is not in the view, so it cannot answer the
// question it names.
func TestDashboardHidesUnpublishedChannelReply(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "unpublished-reply"
	base := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	lead.call("join", map[string]any{"channels": []string{"#review"}})
	lead.send("#review", "@dana Should we ship?", 0)
	view, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	question := view.Channels[0].Messages[0]

	failNextRedisCommand(c, "head:#review")
	postMessage(t, base, swarm, map[string]any{
		"sender": "dana", "kind": "human", "to": "#review", "text": "Yes, ship it.",
		"reply_position": question.Position,
	}, http.StatusInternalServerError)
	view, _ = getView(t, base, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	for _, message := range view.Channels[0].Messages {
		assert.NotEqual(t, "Yes, ship it.", message.Text)
	}
}

// inboxTexts returns the messages with text that the view shows in
// recipient's inbox.
func inboxTexts(t *testing.T, base, swarm, recipient, text string) []viewMsg {
	t.Helper()
	view, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	var found []viewMsg
	for _, inbox := range view.Inboxes {
		if inbox.Recipient != recipient {
			continue
		}
		for _, message := range inbox.Messages {
			if message.Text == text {
				found = append(found, message)
			}
		}
	}
	return found
}

// startServer starts another server of this release on c's Redis, as an
// upgrade does, and returns its address, or New's error.
func startServer(t *testing.T, c *testCluster, opts ...chorus.Option) (string, error) {
	t.Helper()
	svc, err := chorus.New(c.rdb, append([]chorus.Option{chorus.WithClock(c.currentTime)}, opts...)...)
	if err != nil {
		return "", err
	}
	server := httptest.NewServer(chorus.NewHTTPHandler(svc))
	t.Cleanup(func() {
		server.Close()
		assert.NoError(t, svc.Close())
	})
	return server.URL, nil
}

// savedAnswerValues returns the answers saved for person in the swarm map.
func savedAnswerValues(t *testing.T, c *testCluster, swarm, person string) []string {
	t.Helper()
	raw, err := c.rdb.HGet(t.Context(), "map:chorus:"+swarm+":state:content", "answered-questions:"+person).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	require.NoError(t, err)
	var saved []string
	require.NoError(t, json.Unmarshal([]byte(raw), &saved))
	return saved
}

// swarmSubscribers returns how many Pulse replicas, across the servers on
// c's Redis, have the swarm's state open.
func swarmSubscribers(ctx context.Context, c *testCluster, swarm string) (int64, error) {
	updates := "map:chorus:" + swarm + ":state:updates"
	counts, err := c.rdb.PubSubNumSub(ctx, updates).Result()
	return counts[updates], err
}

// requireSwarmSubscribers waits for Redis to observe the subscription closing
// before checking that the failed start or open released its swarm.
func requireSwarmSubscribers(t *testing.T, c *testCluster, swarm string, want int64) {
	t.Helper()
	const wait = 4 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		count, err := swarmSubscribers(ctx, c, swarm)
		if assert.NoError(check, err) {
			assert.Equal(check, want, count, "subscribers to swarm %q after closing", swarm)
		}
	}, wait, 10*time.Millisecond)
}

// positionOf names a message's position as the view's answered list does.
func positionOf(message viewMsg) *genviewsrv.MessagePositionResponseBody {
	return &genviewsrv.MessagePositionResponseBody{
		Generation: message.Position["generation"], Anchor: message.Position["anchor"],
	}
}

// postRaw sends a browser-style message request from any goroutine and
// returns its status code.
func postRaw(t *testing.T, base, swarm string, body map[string]any) int {
	data, err := json.Marshal(body)
	if !assert.NoError(t, err) {
		return 0
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(base+"/swarms/"+swarm+"/messages", "application/json", bytes.NewReader(data))
	if !assert.NoError(t, err) {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
