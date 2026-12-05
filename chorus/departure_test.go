package chorus_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExpiredMemberIsAnnounced verifies what a swarm learns when a member's
// registration runs out while nobody calls join or who: the periodic check
// appends one line about the member to each channel it is subscribed to, that
// line wakes the author of the channel's pin and every sender still waiting on
// a message the member never read, and nobody else. It then verifies that a
// channel is told again only after the member returned and either wrote there
// or was addressed there.
func TestExpiredMemberIsAnnounced(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(2 * time.Minute)})
	const swarm = "departures"
	svc := c.replicas[0].svc
	base := c.replicas[0].httpServer.URL
	ctx := context.Background()
	lead := c.newAgent(0, swarm, "lead")
	db := c.newAgent(0, swarm, "db")
	qa := c.newAgent(0, swarm, "qa")
	api := c.newAgent(0, swarm, "api")
	lead.call("join", map[string]any{"channels": []string{"#arch"}})
	db.call("join", map[string]any{"channels": []string{"#arch"}})
	qa.call("join", map[string]any{"channels": []string{"#ops"}})
	api.call("join", map[string]any{"channels": []string{"#arch", "#ops"}})

	// @lead keeps the board of #arch, @qa waits on @api in #ops, and @db is
	// waiting on nobody. A person posts once and then stays away as well.
	lead.call("send", map[string]any{"to": "#arch", "text": "Goal: ship the migration", "pin": true})
	postLocalMessage(t, base, swarm, "sam", "human", "#arch", "looks good", "")
	qa.send("#ops", "@api which port does staging use?", 0)
	others := []*emulatedAgent{lead, db, qa}
	for _, a := range others {
		a.call("read", map[string]any{})
	}

	// Only @api and the person stop calling. Nobody calls join or who at the
	// time their registrations run out; the others stay registered because
	// each of them reads before and after every check.
	expire := func() {
		c.advanceClock(90 * time.Second)
		for _, a := range others {
			a.call("read", map[string]any{"mentions_only": true})
		}
		c.advanceClock(60 * time.Second)
		svc.CheckDepartures(ctx)
	}
	onlyAddressed := map[string]any{"mentions_only": true}
	expire()

	const first = "#arch#3 ! api expired (last seen 2m ago; not reachable)"
	assert.Equal(t, first, lead.call("read", onlyAddressed), "the line wakes the author of the pin")
	assert.Equal(t, "#ops#2 ! api expired (last seen 2m ago; not reachable)", qa.call("read", onlyAddressed),
		"the line wakes the sender of a message the member never read")
	assert.Equal(t, "none", db.call("read", onlyAddressed), "the line wakes nobody else")
	assert.Equal(t, first, db.call("read", map[string]any{}), "every member reads the line with the channel")
	out := lead.call("send", map[string]any{"to": "#arch", "text": "@api ping"})
	assert.Equal(t, []string{"! not present: @api (expired, last seen 2m ago; saved for return)"}, noticeLines(out))

	// A second check adds nothing. Then @api returns (who keeps its
	// subscriptions) and drops out again without reading the ping: #arch is
	// told again because of the ping, #ops is not.
	svc.CheckDepartures(ctx)
	assert.Equal(t, "none", qa.call("read", map[string]any{}))
	api.call("who", map[string]any{})
	expire()
	const second = "#arch#5 ! api expired (last seen 2m ago; not reachable)"
	assert.Equal(t, second, lead.call("read", onlyAddressed))
	assert.Equal(t, "#arch#4 @lead: @api ping\n"+second, db.call("read", map[string]any{}))
	assert.Equal(t, "none", qa.call("read", map[string]any{}), "#ops has nothing new to learn")

	// @api returns, reads what it missed, including the lines that announced
	// its own expiry, writes in #ops only, and drops out a third time.
	api.call("who", map[string]any{})
	assert.Equal(t, []string{
		"#arch#1 @lead: Goal: ship the migration",
		"#arch#2 @sam (human): looks good",
		"#arch#3 ! api expired (last seen 5m ago; not reachable)",
		"#arch#4 @lead: @api ping",
		"#arch#5 ! api expired (last seen 2m ago; not reachable)",
		"#ops#1 @qa: @api which port does staging use?",
		"#ops#2 ! api expired (last seen 5m ago; not reachable)",
	}, strings.Split(api.call("read", map[string]any{}), "\n"), "a later reader sees each age as of its own read")
	api.send("#ops", "staging uses 8443", 0)
	assert.Equal(t, "#ops#3 @api: staging uses 8443", qa.call("read", map[string]any{}))
	expire()
	assert.Equal(t, "none", lead.call("read", map[string]any{}), "#arch has nothing new to learn")
	assert.Equal(t, "none", db.call("read", map[string]any{}))
	assert.Equal(t, "#ops#4 ! api expired (last seen 2m ago; not reachable)", qa.call("read", map[string]any{}))
}

// TestDepartureAnnouncementResumesAfterFailure verifies that an expiry cut
// short by a storage failure is finished by the next check: the line already
// stored in the first channel is published once, with its wake, and the second
// channel still gets its own line. The failure injected is the write that
// would have woken the author of the pin.
func TestDepartureAnnouncementResumesAfterFailure(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(2 * time.Minute)})
	const swarm = "resume-departure"
	svc := c.replicas[0].svc
	ctx := context.Background()
	lead := c.newAgent(0, swarm, "lead")
	api := c.newAgent(0, swarm, "api")
	lead.call("join", map[string]any{"channels": []string{"#arch", "#ops"}})
	api.call("join", map[string]any{"channels": []string{"#arch", "#ops"}})
	lead.call("send", map[string]any{"to": "#arch", "text": "Goal: ship the migration", "pin": true})
	lead.call("send", map[string]any{"to": "#ops", "text": "Goal: keep staging up", "pin": true})

	c.advanceClock(90 * time.Second)
	lead.call("read", map[string]any{})
	c.advanceClock(60 * time.Second)
	failNextRedisCommand(c, "mention:lead:#arch")
	svc.CheckDepartures(ctx)
	require.Equal(t, "none", lead.call("read", map[string]any{}), "the interrupted line is not yet published")

	svc.CheckDepartures(ctx)
	assert.Equal(t, []string{
		"#arch#2 ! api expired (last seen 2m ago; not reachable)",
		"#ops#2 ! api expired (last seen 2m ago; not reachable)",
	}, strings.Split(lead.call("read", map[string]any{"mentions_only": true}), "\n"))

	svc.CheckDepartures(ctx)
	assert.Equal(t, "none", lead.call("read", map[string]any{}), "a finished expiry is not announced again")
}

// TestLeaveIsAnnouncedToRemainingMembers verifies that the members who stay in
// a channel are told when another member leaves it: one line in that channel
// only, waking the author of the pin and a sender still waiting on the leaver,
// while the leaver stays registered through its other channel. A reply to that
// line is addressed to nobody.
func TestLeaveIsAnnouncedToRemainingMembers(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "leaving"
	lead := c.newAgent(0, swarm, "lead")
	qa := c.newAgent(0, swarm, "qa")
	ops := c.newAgent(0, swarm, "ops")
	db := c.newAgent(0, swarm, "db")
	for _, a := range []*emulatedAgent{lead, qa, ops} {
		a.call("join", map[string]any{"channels": []string{"#arch"}})
	}
	db.call("join", map[string]any{"channels": []string{"#arch", "#data"}})
	lead.call("send", map[string]any{"to": "#arch", "text": "Goal: ship the migration", "pin": true})
	qa.send("#arch", "@db is migration 004 applied?", 0)
	for _, a := range []*emulatedAgent{lead, qa, ops} {
		a.call("read", map[string]any{})
	}

	assert.Equal(t, "left #arch", db.call("leave", map[string]any{"channels": []string{"#arch"}}))

	onlyAddressed := map[string]any{"mentions_only": true}
	assert.Equal(t, "#arch#3 ! db left #arch", lead.call("read", onlyAddressed), "the line wakes the author of the pin")
	assert.Equal(t, "#arch#3 ! db left #arch", qa.call("read", onlyAddressed),
		"the line wakes the sender of a message the leaver never read")
	assert.Equal(t, "none", ops.call("read", onlyAddressed), "the line wakes nobody else")
	assert.Equal(t, "#arch#3 ! db left #arch", ops.call("read", map[string]any{}))
	assert.Equal(t, "none", db.call("read", map[string]any{}), "#data is told nothing")
	assert.Contains(t, lead.call("who", map[string]any{}), "@db", "the leaver is still registered through #data")

	out := lead.call("send", map[string]any{"to": "#arch", "text": "noted", "reply_to": 3})
	assert.Empty(t, noticeLines(out), "a reply to the line is addressed to nobody")
}
