// This file tests which unread messages wake a member that waits only for
// messages addressed to it: a published, retained message addressed to it, or
// a departure line that woke it. The mentions-only read, the text watch, the
// native wake and the dashboard's mention mark must agree on that, whatever
// the wake records Chorus keeps for the channel say on their own, and a
// publication cut short must not lose a wake.
package chorus_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAnEarlierWakeIsNotHiddenByANewerStoredMessage covers a member with an
// unread published message that mentions @all, and a newer mention of the
// member that is stored but not published because the write that publishes
// it failed. The newer message's wake record is above the published head. The
// text watch, a fresh text watch and the mentions-only read must still find
// the earlier message, and deliver nothing past the head.
func TestAnEarlierWakeIsNotHiddenByANewerStoredMessage(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm, channel = "earlier-wake", "#auth"
	arch := c.newAgent(0, swarm, "arch")
	obs := c.newAgent(0, swarm, "obs")
	join := map[string]any{"channels": []string{channel}}
	arch.call("join", join)
	obs.call("join", join)
	arch.send(channel, "@all first look", 0)
	failNextRedisCommand(c, "head:"+channel)
	arch.callExpectingError("send", map[string]any{"to": channel, "text": "@obs second look"})

	watch := nativeWatchClient(t, c.replicas[0].httpServer)
	assert.Equal(t, "#auth: 1 new. Call read.", collectAddressed(t, watch, "obs", false))
	assert.Equal(t, "#auth: 1 new. Call read.", collectAddressed(t, watch, "obs", true),
		"a fresh watch signals the unread message again")
	assert.Equal(t, "#auth#1 @arch: @all first look", obs.call("read", map[string]any{"mentions_only": true}))
}

// TestATrimmedMentionWakesNobody covers a member whose only unread mention was
// trimmed from the channel while the passive posts after it are retained. Its
// wake record still names the trimmed message, but nothing retained is
// addressed to it: the dashboard does not mark it mentioned, and the text
// watch and the mentions-only read stay quiet.
func TestATrimmedMentionWakesNobody(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(2)})
	const swarm, channel = "trimmed-mention", "#auth"
	arch := c.newAgent(0, swarm, "arch")
	obs := c.newAgent(0, swarm, "obs")
	join := map[string]any{"channels": []string{channel}}
	arch.call("join", join)
	obs.call("join", join)
	arch.send(channel, "@obs look at this", 0)
	arch.send(channel, "status: green", 0)
	arch.send(channel, "status: still green", 0)

	assert.False(t, mentionedOnDashboard(t, c, swarm, "obs"))
	assert.Empty(t, collectAddressed(t, nativeWatchClient(t, c.replicas[0].httpServer), "obs", false))
	assert.Equal(t, "none", obs.call("read", map[string]any{"mentions_only": true}))
}

// TestADepartureWakesItsAudienceOnEveryPath covers the line Chorus writes when
// a member expires. The line names nobody, yet it wakes the pin's author, here
// a Codex agent. The native wake offers it, and the mentions-only read still
// returns it after a newer mention of the author is stored but not published,
// which replaces the author's wake record. The dashboard does not mark the
// author mentioned: a departure line is not a mention.
func TestADepartureWakesItsAudienceOnEveryPath(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(2 * time.Minute)})
	const swarm, lead, channel = "departure-audience", "worker", "#arch"
	worker := c.newAgent(0, swarm, lead)
	api := c.newAgent(0, swarm, "api")
	qa := c.newAgent(0, swarm, "qa")
	join := map[string]any{"channels": []string{channel}}
	codexCall(t, worker, codexRoot, "join", join, false)
	api.call("join", join)
	qa.call("join", join)
	codexCall(t, worker, codexRoot, "send", map[string]any{
		"to": channel, "text": "Lead: @worker Goal: the plan.", "pin": true,
	}, false)
	c.advanceClock(90 * time.Second)
	codexCall(t, worker, codexRoot, "read", nil, false)
	qa.call("read", map[string]any{})
	c.advanceClock(60 * time.Second)
	c.replicas[0].svc.CheckDepartures(t.Context())
	failNextRedisCommand(c, "head:"+channel)
	qa.callExpectingError("send", map[string]any{"to": channel, "text": "@worker one more thing"})

	result, err := nativeWatchClient(t, c.replicas[0].httpServer).ClaimWake()(t.Context(), &genwatch.ClaimWakePayload{
		Agent: lead, ThreadID: codexRoot, WaitSec: 1,
		ProcessLifetime: new("22:" + strings.Repeat("2", 64)),
	})
	require.NoError(t, err)
	assert.True(t, result.(*genwatch.ClaimWakeResult).Granted, "the departure line wakes the pin's author")
	assert.False(t, mentionedOnDashboard(t, c, swarm, lead))
	read, _, _ := strings.Cut(codexCall(t, worker, codexRoot, "read", map[string]any{"mentions_only": true}, false),
		"\n! watch:")
	assert.Equal(t, "#arch#2 ! api became unreachable", read)
}

// TestAMentionWhoseWakeRecordFailedWakesOnceAPostPublishesIt covers a send
// whose first wake record write failed: the message is stored, but with none
// of its wake records and unpublished. The next post, which mentions nobody,
// publishes it with its own head write. Both members it mentions are woken:
// the text watch signals obs, the native wake offers it to lead, a Codex
// agent, and the mentions-only read returns it.
func TestAMentionWhoseWakeRecordFailedWakesOnceAPostPublishesIt(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm, channel = "failed-wake-record", "#auth"
	arch := c.newAgent(0, swarm, "arch")
	obs := c.newAgent(0, swarm, "obs")
	lead := c.newAgent(0, swarm, "lead")
	join := map[string]any{"channels": []string{channel}}
	arch.call("join", join)
	obs.call("join", join)
	codexCall(t, lead, codexRoot, "join", join, false)
	failNextRedisCommand(c, "mention:obs:"+channel)
	arch.callExpectingError("send", map[string]any{"to": channel, "text": "@obs @lead please look"})
	arch.send(channel, "status: green", 0)

	watch := nativeWatchClient(t, c.replicas[0].httpServer)
	assert.Equal(t, "#auth: 2 new, 1 mentions you. Call read.", collectAddressed(t, watch, "obs", false))
	result, err := watch.ClaimWake()(t.Context(), &genwatch.ClaimWakePayload{
		Agent: "lead", ThreadID: codexRoot, WaitSec: 1,
		ProcessLifetime: new("22:" + strings.Repeat("2", 64)),
	})
	require.NoError(t, err)
	assert.True(t, result.(*genwatch.ClaimWakeResult).Granted, "the published mention wakes lead")
	assert.Equal(t, "#auth#1 @arch: @obs @lead please look\n#auth#2 @arch: status: green",
		obs.call("read", map[string]any{"mentions_only": true}))
}

// TestAReplyAnOlderServerStoredStillWakesItsParentsAuthor covers a reply that
// a server older than messageEvent.ReplyToSender stored, so it names its
// parent's author only through the parent, which the channel still retains.
// A newer mention of that author is stored but not published, so the
// author's wake record no longer names the reply. The mentions-only read must
// still find the reply, as the dashboard does.
func TestAReplyAnOlderServerStoredStillWakesItsParentsAuthor(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	storeAsAnOlderServer(c)
	const swarm, channel = "older-reply-wake", "#arch"
	api := c.newAgent(0, swarm, "api")
	db := c.newAgent(0, swarm, "db")
	join := map[string]any{"channels": []string{channel}}
	api.call("join", join)
	db.call("join", join)
	api.send(channel, "which port does staging use?", 0)
	db.call("read", map[string]any{})
	db.send(channel, "8443", 1)
	failNextRedisCommand(c, "head:"+channel)
	db.callExpectingError("send", map[string]any{"to": channel, "text": "@api one more thing"})

	assert.Equal(t, "#arch#2↩#1 @db: 8443", api.call("read", map[string]any{"mentions_only": true}))
}

// collectAddressed runs one mentions-only text watch collection for handle and
// returns the signal it would print, confirming it so that the next
// collection starts after it, or "" when no message is waiting.
func collectAddressed(t *testing.T, client *genwatchclient.Client, handle string, fresh bool) string {
	t.Helper()
	raw, err := client.Collect()(t.Context(), &genwatch.CollectPayload{
		Agent: handle, WaitSec: 1, Limit: 20, MentionsOnly: true, Fresh: fresh,
	})
	require.NoError(t, err)
	outcome := raw.(*genwatch.CollectResult).Outcome
	delivery, ok := outcome.AsDelivery()
	if !ok {
		_, quiet := outcome.AsNoMessages()
		require.True(t, quiet, "a collection either signals or finds no messages")
		return ""
	}
	_, err = client.Confirm()(t.Context(), &genwatch.ConfirmPayload{Agent: handle, Confirmation: delivery.Confirmation})
	require.NoError(t, err)
	return delivery.Text
}

// mentionedOnDashboard returns whether the dashboard marks handle mentioned in
// the swarm's only channel.
func mentionedOnDashboard(t *testing.T, c *testCluster, swarm, handle string) bool {
	t.Helper()
	view, _ := getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	for _, position := range view.Channels[0].Positions {
		if position.Handle == handle {
			return position.Mentioned
		}
	}
	require.Failf(t, "no read position", "the dashboard lists no read position for %s", handle)
	return false
}
