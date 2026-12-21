// This file tests when a pinned message replaces a channel's pin: only once
// the message is published, so every reader and every lead-directed action
// keeps the previous pin until then.
package chorus_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPinReplacesThePinOnlyOncePublished verifies that a pinned send that
// fails before publication keeps the previous pin, its lead and its join line,
// that the next message publishes the stored one without making it the pin,
// and that a pin write failing after publication returns the receipt with a
// line saying the message is published and how to check the pin.
func TestPinReplacesThePinOnlyOncePublished(t *testing.T) {
	const handover = "Lead: @obs Goal: second plan."
	for _, tc := range []struct {
		name  string
		fault string
		// send makes the pinned send and checks its outcome.
		send func(t *testing.T, arch *emulatedAgent, args map[string]any)
		// published is the head the failed send leaves.
		published int
	}{
		{
			name:  "the head write fails",
			fault: "head:#auth",
			send: func(t *testing.T, arch *emulatedAgent, args map[string]any) {
				assert.Contains(t, arch.callExpectingError("send", args),
					"; the pinned message of #auth was not replaced, and #auth#3 is stored and may appear there as an ordinary message;"+
						" to replace the pinned message, send it again with pin")
			},
			published: 2,
		},
		{
			name:  "the pin write fails after publication",
			fault: "pin:#auth",
			send: func(t *testing.T, arch *emulatedAgent, args map[string]any) {
				receipt := arch.call("send", args)
				assert.True(t, strings.HasPrefix(receipt, "sent #auth#3\n"), receipt)
				assert.Contains(t, receipt,
					"\n! #auth#3 is published, but Chorus could not confirm that it replaced the pinned message of #auth (")
				assert.Contains(t, receipt, "injected Redis failure); check the pin that join and the dashboard show:"+
					" if it is not #auth#3, send the message again with pin\n")
			},
			published: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCluster(t, 1, nil)
			const swarm = "pin-publication"
			base := c.replicas[0].httpServer.URL
			arch := c.newAgent(0, swarm, "arch")
			obs := c.newAgent(0, swarm, "obs")
			auth := map[string]any{"channels": []string{"#auth"}}
			arch.call("join", auth)
			obs.call("join", auth)
			arch.call("send", map[string]any{"to": "#auth", "text": "Lead: @arch Goal: first plan.", "pin": true})
			arch.send("#auth", "progress one", 0)

			failNextRedisCommand(c, tc.fault)
			tc.send(t, arch, map[string]any{"to": "#auth", "text": handover, "pin": true})
			assertPreviousPin(t, base, swarm, obs, tc.published)

			after := arch.send("#auth", "progress after", 0)
			require.Equal(t, 4, after.seq)
			view := assertPreviousPin(t, base, swarm, obs, 4)
			var texts []string
			for _, message := range view.Messages {
				texts = append(texts, message.Text)
			}
			assert.Contains(t, texts, handover, "the stored message is published as an ordinary message")
		})
	}
}

// assertPreviousPin checks that #auth's head is head and that its pin is
// still #auth#1 with arch as its lead, both in the dashboard view and in the
// pin line join shows obs. It returns the channel's view.
func assertPreviousPin(t *testing.T, base, swarm string, obs *emulatedAgent, head int) viewChannel {
	t.Helper()
	view, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	channel := view.Channels[0]
	assert.Equal(t, head, channel.HeadSeq)
	require.NotNil(t, channel.Pin)
	assert.Equal(t, 1, channel.Pin.Seq)
	if assert.NotNil(t, channel.Pin.Lead) {
		assert.Equal(t, "arch", *channel.Pin.Lead)
	}
	if assert.NotNil(t, channel.LeadWithTeam, "the lead that departures address") {
		assert.Equal(t, "arch", *channel.LeadWithTeam)
	}
	assert.Contains(t, obs.call("join", map[string]any{"channels": []string{"#auth"}}),
		"\npin #auth#1 @arch: Lead: @arch Goal: first plan.")
	return channel
}
