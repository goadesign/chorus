package chorus_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/pulse/streaming"
	"goa.design/pulse/streaming/options"
)

// olderServer rewrites the Redis commands of a test cluster so that every
// message is stored the way a server older than messageEvent.ReplyToSender
// stored it: without the handle a reply answers.
type olderServer struct {
	// rewrites counts the stored values the hook changed, so a test can
	// check that its replies really were stored in the older form.
	rewrites atomic.Int64
}

// savedReplySender matches the field a current server adds to a stored reply.
var savedReplySender = regexp.MustCompile(`,"reply_to_sender":"[^"]*"`)

// TestUnreadMentionsAndDepartedMembersAreVisible follows a lead that addresses
// four members who then stop reading: one stays present and is mentioned once,
// one stays present and is replied to, mentioned and reached through @all in
// two channels, one expires with two unread mentions, and one leaves. who and
// the dashboard view must both show, for each of them, how many messages
// addressed to it it has not read and when the oldest was sent, and list the
// two that are gone with when they were last seen. A person is never counted
// and never listed as departed: Chorus does not record what a person reads,
// and a person is registered only while posting. A reply to the line that
// announced a departure addresses nobody. The counts go away when the
// member reads and start again from its read position, and a member that
// returns after expiring is present again and still has its unread mentions
// until it reads them.
func TestUnreadMentionsAndDepartedMembersAreVisible(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithOnlineWindow(30 * time.Minute)})
	// Redis stamps each message with the real time, and who measures a
	// message's age on the service clock. Start that clock at the real time,
	// so that every message below is as old as the time the test advances
	// the clock by.
	c.advanceClock(time.Since(c.currentTime()))
	joined := c.currentTime()
	const swarm = "backlog"
	base := c.replicas[0].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	api := c.newAgent(0, swarm, "api")
	db := c.newAgent(0, swarm, "db")
	qa := c.newAgent(0, swarm, "qa")
	ops := c.newAgent(0, swarm, "ops")
	lead.call("join", map[string]any{"channels": []string{"#arch", "#ops"}, "role": "Tech Lead"})
	api.call("join", map[string]any{"channels": []string{"#arch"}, "role": "API Engineer"})
	db.call("join", map[string]any{"channels": []string{"#arch", "#ops"}})
	qa.call("join", map[string]any{"channels": []string{"#arch"}, "role": "QA Engineer"})
	ops.call("join", map[string]any{"channels": []string{"#ops"}})

	postLocalMessage(t, base, swarm, "kim", "human", "#ops", "morning", "") // #ops#1
	db.send("#arch", "schema draft is up", 0)                               // #arch#1
	lead.send("#arch", "@qa please run the suite on the draft", 0)          // #arch#2
	lead.send("#arch", "which tables change?", 1)                           // #arch#3 answers @db

	// Twenty minutes later @ops leaves its only channel, which writes
	// #ops#2, and everyone but @qa and the first person calls Chorus again
	// without reading.
	c.advanceClock(20 * time.Minute)
	left := c.currentTime()
	ops.call("leave", map[string]any{"channels": []string{"#ops"}})
	for _, a := range []*emulatedAgent{api, db} {
		a.call("who", map[string]any{})
	}
	lead.send("#ops", "@db is the deploy window still noon?", 0) // #ops#3
	lead.send("#arch", "@qa any result?", 0)                     // #arch#4
	postLocalMessage(t, base, swarm, "sam", "human", "#arch", "looks good to me", "")
	lead.send("#arch", "@sam thanks. @api can you review the migration?", 0) // #arch#6
	lead.send("#ops", "@all deploy at noon", 0)                              // #ops#4

	// Another twenty minutes later the registrations of @qa and of the first
	// person have run out. The who call records that and tells #arch about
	// @qa in #arch#7, which is not a mention of anyone.
	c.advanceClock(20*time.Minute + 30*time.Second)
	who := lead.call("who", map[string]any{})
	assert.Equal(t, strings.Join([]string{
		"me: @lead (Tech Lead)",
		"present (registered, reachable):",
		"@api (API Engineer) [1 unread mention, 40m ago]",
		"@db [3 unread mentions, oldest 40m ago]",
		"@lead (Tech Lead)",
		"human @sam",
		"departed:",
		"@ops [left, last seen 20m ago]",
		"@qa [expired, last seen 40m ago, 2 unread mentions, oldest 40m ago]",
		"channels:",
		"#arch [sub, 1 unread, head #7]",
		"#ops [sub, 0 unread, head #4]",
		"dm: 0 unread",
	}, "\n"), who)

	// The view gives the same counts, and names the oldest unread mention by
	// the time it was sent.
	doc, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	sentAt := func(channel string, seq int) int64 {
		t.Helper()
		for _, ch := range doc.Channels {
			for _, m := range ch.Messages {
				if ch.Name == channel && m.Seq == seq {
					return m.SentAtMs
				}
			}
		}
		t.Fatalf("no message %s#%d in the view", channel, seq)
		return 0
	}
	require.Less(t, sentAt("#arch", 3), sentAt("#ops", 4), "the test needs @db's mentions sent at different times")
	type backlog struct {
		handle string
		unread int
		oldest int64
	}
	var present []backlog
	for _, a := range doc.Agents {
		b := backlog{handle: a.Handle, unread: a.UnreadMentions}
		if a.OldestUnreadMentionMs != nil {
			b.oldest = *a.OldestUnreadMentionMs
		}
		present = append(present, b)
	}
	assert.Equal(t, []backlog{
		{handle: "api", unread: 1, oldest: sentAt("#arch", 6)},
		{handle: "db", unread: 3, oldest: sentAt("#arch", 3)},
		{handle: "lead"},
		{handle: "sam"},
	}, present)
	assert.Nil(t, doc.Agents[2].OldestUnreadMentionMs, "a member with no unread mention has no oldest one")
	qaRole, model, oldestQA := "QA Engineer", "test-model", sentAt("#arch", 2)
	assert.Equal(t, []viewDeparted{
		{Handle: "ops", Gone: "left", LastSeen: left.Unix()},
		{
			Handle: "qa", Gone: "expired", LastSeen: joined.Unix(), Role: &qaRole, Model: &model,
			UnreadMentions: 2, OldestUnreadMentionMs: &oldestQA,
		},
	}, doc.Departed)

	// @lead answers the line about @qa, which addresses nobody. @api reads,
	// and @qa returns by joining the channel it never left: it is present
	// again and still has not read the two messages addressed to it.
	lead.send("#arch", "noted, I will reassign the suite", 7)
	api.call("read", map[string]any{})
	qa.call("join", map[string]any{"channels": []string{"#arch"}, "tail": 0})
	who = lead.call("who", map[string]any{})
	assert.Contains(t, who, "\n@api (API Engineer)\n@db [3 unread mentions, oldest 40m ago]\n")
	assert.Contains(t, who, "\n@qa (QA Engineer) [2 unread mentions, oldest 40m ago]\nhuman @sam\n"+
		"departed:\n@ops [left, last seen 20m ago]\nchannels:\n")
	qa.call("read", map[string]any{})
	assert.Contains(t, lead.call("who", map[string]any{}), "\n@qa (QA Engineer)\nhuman @sam\ndeparted:\n")

	// A mention @qa has read is not counted again when the next one arrives.
	lead.send("#arch", "@qa thanks for coming back", 0)
	assert.Contains(t, lead.call("who", map[string]any{}), "\n@qa (QA Engineer) [1 unread mention, 40m ago]\n")
}

// TestUnreadMentionsCountOnlyWhatAMemberCanBeWaitingOn verifies the two kinds
// of message that are after a member's read position and still do not count
// as an unread mention of it: a message whose publication did not complete,
// which no reader has been shown, and the member's own message, here an @all
// it sent while it had more unread messages than one send returns.
func TestUnreadMentionsCountOnlyWhatAMemberCanBeWaitingOn(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "countable"
	lead := c.newAgent(0, swarm, "lead")
	api := c.newAgent(0, swarm, "api")
	both := map[string]any{"channels": []string{"#arch", "#busy"}}
	lead.call("join", both)
	api.call("join", both)

	// While nobody has been addressed, who answers from what the server
	// already holds: it does not read a channel's messages.
	var readArch atomic.Bool
	beforeNextRedisCommand(c, "pulse:stream:chorus:"+swarm+":chan:arch", func() { readArch.Store(true) })
	lead.call("who", map[string]any{})
	assert.False(t, readArch.Load(), "who read #arch although nobody had an unread mention there")

	// #arch#1 is stored and recorded as addressed to @api, and then the
	// write that publishes it fails.
	failNextRedisCommand(c, "head:#arch")
	lead.callExpectingError("send", map[string]any{"to": "#arch", "text": "@api ping"})

	// @api falls 21 messages behind in #busy and then sends without reading
	// first: its send returns 20 of them and leaves its read position behind
	// its own message, #busy#22.
	for i := range 21 {
		lead.send("#busy", fmt.Sprintf("note %d", i+1), 0)
	}
	api.send("#busy", "@all I am in", 0)

	assert.Equal(t, strings.Join([]string{
		"me: @lead",
		"present (registered, reachable):",
		"@api",
		"@lead [1 unread mention, 0s ago]",
		"channels:",
		"#arch [sub, 0 unread, head #0]",
		"#busy [sub, 1 unread, head #22]",
		"dm: 0 unread",
	}, "\n"), lead.call("who", map[string]any{}))
}

// TestReplyToTrimmedPinIsAnUnreadMention verifies that a reply to the pinned
// message counts as a mention of the pin's author after the pinned message
// itself is no longer retained: the pin keeps its author, as it does for the
// wake.
func TestReplyToTrimmedPinIsAnUnreadMention(t *testing.T) {
	for _, form := range []string{"current", "older server"} {
		t.Run(form, func(t *testing.T) {
			c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(5)})
			if form == "older server" {
				storeAsAnOlderServer(c)
			}
			const swarm = "trimmed-pin"
			lead := c.newAgent(0, swarm, "lead")
			api := c.newAgent(0, swarm, "api")
			arch := map[string]any{"channels": []string{"#arch"}}
			lead.call("join", arch)
			api.call("join", arch)
			lead.call("send", map[string]any{"to": "#arch", "text": "Goal: ship the migration", "pin": true})
			for i := range 5 {
				api.send("#arch", fmt.Sprintf("progress %d", i+1), 0)
			}
			api.send("#arch", "the first part is done", 1)

			doc, _ := getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusOK)
			require.Len(t, doc.Channels, 1)
			require.Equal(t, 3, doc.Channels[0].Messages[0].Seq, "the pinned message #arch#1 must be trimmed")
			assert.Contains(t, api.call("who", map[string]any{}), "\n@lead [1 unread mention, 0s ago]\n")
		})
	}
}

// TestReplyStaysAnUnreadMentionAfterTheMessageItAnswersIsTrimmed covers a
// reply that does not spell the handle it answers. The reply is addressed to
// the sender of the message it answers, and stays so once that earlier
// message is trimmed from the channel: who, the view, and the member's own
// read must still agree that it is waiting. A later reply that an older server
// stored, whose addressee is looked up among the retained messages, must not
// cost the first reply the addressee it saved.
func TestReplyStaysAnUnreadMentionAfterTheMessageItAnswersIsTrimmed(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(2)})
	const swarm = "trimmed-question"
	lead := c.newAgent(0, swarm, "lead")
	db := c.newAgent(0, swarm, "db")
	api := c.newAgent(0, swarm, "api")
	for _, a := range []*emulatedAgent{lead, db, api} {
		a.call("join", map[string]any{"channels": []string{"#arch"}})
	}
	api.send("#arch", "which table first?", 0)
	lead.send("#arch", "users first", 1)
	storeAsAnOlderServer(c)
	db.send("#arch", "agreed", 2)

	doc, _ := getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusOK)
	require.Len(t, doc.Channels, 1)
	require.Equal(t, 2, doc.Channels[0].Messages[0].Seq, "the question #arch#1 must be trimmed")
	assert.Contains(t, db.call("who", map[string]any{}),
		"\n@api [1 unread mention, 0s ago]\n@db\n@lead [1 unread mention, 0s ago]\n")
	for _, a := range doc.Agents {
		if a.Handle == "api" {
			assert.Equal(t, 1, a.UnreadMentions)
			require.NotNil(t, a.OldestUnreadMentionMs)
			assert.Equal(t, doc.Channels[0].Messages[0].SentAtMs, *a.OldestUnreadMentionMs)
		}
	}
	assert.Equal(t, "#arch#2↩#1 @lead: users first\n#arch#3↩#2 @db: agreed",
		api.call("read", map[string]any{"mentions_only": true}))
}

// TestUnreadMentionsNeverCountAMessageTheMemberCannotRead registers two
// handles that differ only in letter case. Mentions and a member's own
// messages are matched without regard to case, so a read never returns to one
// of them what the other sent. who must not report such a message as waiting.
func TestUnreadMentionsNeverCountAMessageTheMemberCannotRead(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "letter-case"
	lead := c.newAgent(0, swarm, "lead")
	lower := c.newAgent(0, swarm, "api")
	upper := c.newAgent(0, swarm, "API")
	arch := map[string]any{"channels": []string{"#arch"}}
	lead.call("join", arch)
	lower.call("join", arch)
	upper.call("join", arch)
	upper.send("#arch", "@all can you review this?", 0)
	upper.send("#arch", "@api please look", 0)

	who := lead.call("who", map[string]any{})
	assert.Contains(t, who, "\n@API\n@api\n@lead [1 unread mention, 0s ago]\n")
	assert.Equal(t, "none", lower.call("read", map[string]any{"mentions_only": true}))
}

// TestRepliesStoredByAnOlderServerStillCount covers the unread backlog a
// swarm carries across an upgrade. Two members answered a question without
// spelling its author's handle, and the server that stored the replies did not
// yet save whom a reply answers. The question is still retained, so who, the
// view and the member's own read must agree that both replies are waiting.
func TestRepliesStoredByAnOlderServerStillCount(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	older := storeAsAnOlderServer(c)
	const swarm = "older-replies"
	lead := c.newAgent(0, swarm, "lead")
	db := c.newAgent(0, swarm, "db")
	api := c.newAgent(0, swarm, "api")
	for _, a := range []*emulatedAgent{lead, db, api} {
		a.call("join", map[string]any{"channels": []string{"#arch"}})
	}
	api.send("#arch", "which port does staging use?", 0)
	lead.send("#arch", "8443", 1)
	db.send("#arch", "and the firewall needs a rule", 1)
	require.EqualValues(t, 2, older.rewrites.Load(), "both replies must be stored in the older form")

	assert.Contains(t, lead.call("who", map[string]any{}), "\n@api [2 unread mentions, oldest 0s ago]\n")
	doc, _ := getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusOK)
	for _, a := range doc.Agents {
		if a.Handle == "api" {
			assert.Equal(t, 2, a.UnreadMentions)
		}
	}
	assert.Equal(t,
		"#arch#2↩#1 @lead: 8443\n#arch#3↩#1 @db: and the firewall needs a rule",
		api.call("read", map[string]any{"mentions_only": true}))
}

// TestReplyToANumberWithoutAMessageAddressesNobody covers a reply that names
// a number the channel had not reached when the reply was sent. It addressed
// nobody then. When a member later pins the message that takes that number,
// the earlier reply must not become an unread mention for that member.
func TestReplyToANumberWithoutAMessageAddressesNobody(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	const swarm = "reply-ahead"
	api := c.newAgent(0, swarm, "api")
	lead := c.newAgent(0, swarm, "lead")
	for _, a := range []*emulatedAgent{api, lead} {
		a.call("join", map[string]any{"channels": []string{"#arch"}})
	}
	// A send returns at most 20 waiting messages and moves the sender's read
	// position past them only, so 20 earlier messages keep #arch#21 unread
	// for api after it sends the pin.
	for i := range 20 {
		lead.send("#arch", fmt.Sprintf("status %d", i+1), 0)
	}
	require.Equal(t, 21, lead.send("#arch", "answer to a number we do not have", 22).seq)
	pinned := api.call("send", map[string]any{"to": "#arch", "text": "Goal: ship", "pin": true})
	require.Contains(t, pinned, "sent #arch#22")
	lead.send("#arch", "@api now there is a message for you", 0)

	assert.Contains(t, lead.call("who", map[string]any{}), "\n@api [1 unread mention, 0s ago]\n")
	doc, _ := getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusOK)
	for _, a := range doc.Agents {
		if a.Handle == "api" {
			assert.Equal(t, 1, a.UnreadMentions)
		}
	}
}

// TestDamagedStoredMessageIsReportedNotSkipped puts an entry that does not
// decode into a channel where a member has an unread mention. who, the view
// and a leave each decide something from every message of that channel, so
// each must fail on the damaged entry, as a read does, rather than answer
// without it.
func TestDamagedStoredMessageIsReportedNotSkipped(t *testing.T) {
	const swarm, length, ttl = "damaged-message", 8, time.Hour
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithStreamMaxLen(length), chorus.WithSwarmTTL(ttl),
	})
	api := c.newAgent(0, swarm, "api")
	lead := c.newAgent(0, swarm, "lead")
	work := map[string]any{"channels": []string{"#work"}}
	api.call("join", work)
	lead.call("join", work)
	lead.send("#work", "@api release notes ready", 0)
	stream, err := streaming.NewStream("chorus:"+swarm+":chan:work", c.rdb,
		options.WithStreamMaxLen(length), options.WithStreamSlidingTTL(ttl))
	require.NoError(t, err)
	_, err = stream.Add(context.Background(), "msg", []byte("{"))
	require.NoError(t, err)

	lead.callExpectingError("who", map[string]any{})
	getView(t, c.replicas[0].httpServer.URL, swarm, "", 0, http.StatusInternalServerError)
	api.callExpectingError("read", map[string]any{})
	api.callExpectingError("leave", work)
}

// storeAsAnOlderServer makes c store messages as olderServer describes, from
// now on.
func storeAsAnOlderServer(c *testCluster) *olderServer {
	older := &olderServer{}
	c.rdb.AddHook(older)
	return older
}

// DialHook leaves connection setup unchanged.
func (o *olderServer) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

// ProcessPipelineHook leaves pipelined commands unchanged.
func (o *olderServer) ProcessPipelineHook(
	next redis.ProcessPipelineHook,
) redis.ProcessPipelineHook {
	return next
}

// ProcessHook removes the saved reply sender from every argument that holds a
// stored message.
func (o *olderServer) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		for i, arg := range args {
			switch value := arg.(type) {
			case string:
				if older := savedReplySender.ReplaceAllString(value, ""); older != value {
					args[i] = older
					o.rewrites.Add(1)
				}
			case []byte:
				if older := savedReplySender.ReplaceAll(value, nil); len(older) != len(value) {
					args[i] = older
					o.rewrites.Add(1)
				}
			}
		}
		return next(ctx, cmd)
	}
}
