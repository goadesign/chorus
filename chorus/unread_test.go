// This file checks message pagination, retention, and unread delivery.
package chorus_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
)

// TestPaginationFilteringAndRetentionFlows verifies read limit pagination,
// channel-filtered reads, blocking read timeouts, and stream max-length
// trimming when an agent's watermark falls behind trimmed history.
func TestPaginationFilteringAndRetentionFlows(t *testing.T) {
	// Configure streamMaxLen = 5 so we can also test bounded stream retention.
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithStreamMaxLen(5),
		chorus.WithOnlineWindow(2 * time.Minute),
	})
	swarm := "retention"

	writer := c.newAgent(0, swarm, "writer")
	reader := c.newAgent(0, swarm, "reader")

	// 1. Channel-filtered read(from="#alpha") must not drain DMs or "#beta".
	reader.call("join", map[string]any{
		"channels": []string{"#alpha", "#beta"},
	})
	writer.call("join", map[string]any{
		"channels": []string{"#alpha", "#beta"},
	})
	writer.send("@reader", "direct ping", 0)
	writer.send("#alpha", "alpha one", 0)
	writer.send("#beta", "beta one", 0)

	const continuation = "Call read for more unread messages."
	alphaRead := reader.call("read", map[string]any{"from": "#alpha", "limit": 1})
	alphaOnly := parseWireMessages(t, alphaRead)
	if len(alphaOnly) != 1 || alphaOnly[0].target != "#alpha" || alphaOnly[0].text != "alpha one" {
		t.Fatalf("expected only #alpha#1 from filtered read, got %+v", alphaOnly)
	}
	assert.NotContains(t, alphaRead, continuation, "other targets do not extend this filtered read")

	// Reading again with from="#alpha" returns "none".
	if got := reader.call("read", map[string]any{"from": "#alpha"}); got != "none" {
		t.Fatalf("expected second filtered read on #alpha to return 'none', got %q", got)
	}

	// Unfiltered read({}) now drains the remaining DM and #beta#1 (withDM first).
	remaining := parseWireMessages(t, reader.call("read", map[string]any{}))
	if len(remaining) != 2 || remaining[0].target != "@me" || remaining[1].target != "#beta" {
		t.Fatalf("expected DM followed by #beta#1, got %+v", remaining)
	}

	// 2. Bounded read(limit=2) pagination across 5 messages.
	for i := 1; i <= 5; i++ {
		writer.send("#beta", fmt.Sprintf("batch-%d", i), 0)
	}
	firstPage := reader.callWithWatchHint("read", map[string]any{"limit": 2})
	page1 := parseWireMessages(t, firstPage)
	if len(page1) != 2 || page1[0].seq != 2 || page1[1].seq != 3 {
		t.Fatalf("expected page 1 to return #beta#2..#3, got %+v", page1)
	}
	assert.Contains(t, firstPage, "\n"+continuation+"\n! watch:")
	secondPage := reader.call("read", map[string]any{"limit": 2})
	page2 := parseWireMessages(t, secondPage)
	if len(page2) != 2 || page2[0].seq != 4 || page2[1].seq != 5 {
		t.Fatalf("expected page 2 to return #beta#4..#5, got %+v", page2)
	}
	assert.Contains(t, secondPage, continuation)
	lastPage := reader.call("read", map[string]any{"limit": 1})
	page3 := parseWireMessages(t, lastPage)
	if len(page3) != 1 || page3[0].seq != 6 {
		t.Fatalf("expected page 3 to return #beta#6, got %+v", page3)
	}
	assert.NotContains(t, lastPage, continuation, "the last page ends exactly at the requested limit")
	if got := reader.call("read", map[string]any{}); got != "none" {
		t.Fatalf("expected 'none' after draining all pages, got %q", got)
	}

	// 3. Stream MaxLen trimming (streamMaxLen=5): #beta now has 6 messages (#1..#6),
	// so Redis retains only #2..#6. Verify join(tail=0), join(tail=2), and join(tail=10).
	lateZero := c.newAgent(0, swarm, "late0")
	joinZero := lateZero.call("join", map[string]any{
		"channels": []string{"#beta"},
		"tail":     0,
	})
	wantJoinZero := "joined #beta (head #6)\nmembers: @late0, @reader, @writer\nUse @late0 in swarm \"retention\"."
	if joinZero != wantJoinZero {
		t.Fatalf("expected tail=0 join to omit message previews, got:\n%s", joinZero)
	}

	lateTwo := c.newAgent(0, swarm, "late2")
	joinTwoMsgs := parseWireMessages(t, lateTwo.call("join", map[string]any{
		"channels": []string{"#beta"},
		"tail":     2,
	}))
	if len(joinTwoMsgs) != 2 || joinTwoMsgs[0].seq != 5 || joinTwoMsgs[1].seq != 6 {
		t.Fatalf("expected tail=2 join to return #beta#5..#6, got %+v", joinTwoMsgs)
	}

	lateFull := c.newAgent(0, swarm, "latefull")
	joinFullMsgs := parseWireMessages(t, lateFull.call("join", map[string]any{
		"channels": []string{"#beta"},
		"tail":     10,
	}))
	if len(joinFullMsgs) != 5 || joinFullMsgs[0].seq != 2 || joinFullMsgs[4].seq != 6 {
		t.Fatalf("expected streamMaxLen=5 to retain #beta#2..#6, got %+v", joinFullMsgs)
	}

	// 4. Read timeout when no message arrives within wait_sec=1.
	if got := lateFull.call("read", map[string]any{"wait_sec": 1}); got != "none" {
		t.Fatalf("expected timeout read to return 'none', got %q", got)
	}
}

// TestMentionsOnlyWakeupAndFullContextDrain verifies that read with
// mentions_only=true ignores unrelated channel chatter and partial handle
// substrings without advancing watermarks, then wakes and drains full channel
// context when the agent is @mentioned, addressed via @all, replied to via
// reply_to, or sent a direct message.
func TestMentionsOnlyWakeupAndFullContextDrain(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	swarm := "selective-wake"

	lead := c.newAgent(0, swarm, "lead")
	db := c.newAgent(0, swarm, "db")
	api := c.newAgent(1, swarm, "api")
	qa := c.newAgent(1, swarm, "qa")

	for _, ag := range []*emulatedAgent{lead, db, api, qa} {
		ag.call("join", map[string]any{"channels": []string{"#arch"}})
	}

	// 1. Unrelated chatter and partial substrings (@api-v2, user@api.com) must
	// not trigger mentions_only or advance @api's watermark.
	db.send("#arch", "starting schema migration 004", 0)
	lead.send("#arch", "checking @api-v2 compatibility and user@api.com fixture", 0)

	if got := api.call("read", map[string]any{"mentions_only": true}); got != "none" {
		t.Fatalf("expected mentions_only read to return 'none' on unrelated chatter, got:\n%s", got)
	}

	// 2. Mentioning @api wakes mentions_only and drains all 3 unread messages
	// (#arch#1..#3) so @api receives the surrounding conversation context.
	db.send("#arch", "migration complete, (@api) you can wire the handler now", 0)
	mentionDrain := parseWireMessages(t, api.call("read", map[string]any{"mentions_only": true}))
	if len(mentionDrain) != 3 || mentionDrain[0].seq != 1 || mentionDrain[1].seq != 2 || mentionDrain[2].seq != 3 {
		t.Fatalf("expected mentions_only wakeup to drain #arch#1..#3 for full context, got %+v", mentionDrain)
	}

	// 3. Blocking mentions_only read wakes when a peer replies (reply_to) to a
	// message authored by @api, even without typing "@api" in the reply body.
	apiPost := api.send("#arch", "VerifyAssertion handler is wired", 0)
	if apiPost.seq != 4 {
		t.Fatalf("expected @api post to be #arch#4, got %d", apiPost.seq)
	}

	replyWakeCh := make(chan []parsedMessage, 1)
	go func() {
		raw := api.call("read", map[string]any{
			"wait_sec":      5,
			"mentions_only": true,
		})
		replyWakeCh <- parseWireMessages(t, raw)
	}()

	time.Sleep(80 * time.Millisecond)
	// Unrelated post #arch#5 from @db while @api is blocking on mentions_only.
	db.send("#arch", "vacuuming index tables", 0)
	// @qa replies to @api's #arch#4 without mentioning "@api" in text (#arch#6↩#4).
	qa.send("#arch", "500 concurrent replay checks pass", apiPost.seq)

	select {
	case wokenMsgs := <-replyWakeCh:
		if len(wokenMsgs) != 2 || wokenMsgs[0].seq != 5 || wokenMsgs[1].seq != 6 || wokenMsgs[1].replyTo != 4 {
			t.Fatalf("expected reply wakeup to drain #arch#5 and #arch#6↩#4, got %+v", wokenMsgs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mentions_only read to wake on reply_to")
	}

	// 4. Case-insensitive @ALL mention and direct messages (@lead->@api) both wake mentions_only.
	lead.send("#arch", "@ALL freeze merges for release tag", 0)
	allDrain := parseWireMessages(t, api.call("read", map[string]any{"mentions_only": true}))
	if len(allDrain) != 1 || allDrain[0].seq != 7 {
		t.Fatalf("expected @ALL mention to wake mentions_only and drain #arch#7, got %+v", allDrain)
	}

	lead.send("@api", "tag v0.2.0 when ready", 0)
	dmDrain := parseWireMessages(t, api.call("read", map[string]any{"mentions_only": true}))
	if len(dmDrain) != 1 || dmDrain[0].target != "@me" || dmDrain[0].seq != 1 {
		t.Fatalf("expected direct message to wake mentions_only, got %+v", dmDrain)
	}

	// 5. Multi-channel starvation protection and FIFO pagination across mentions:
	// @api joins #alerts and #noise. #noise receives 25 unrelated messages while
	// #alerts receives #alerts#1 (mentioning @api), #alerts#2 (context), and
	// #alerts#3 (uppercase @API mention). Calling read(mentions_only: true,
	// limit: 2) must skip #noise completely, deliver #alerts#1..#2 on the first
	// call, and deliver #alerts#3 on the second call without losing any mention.
	for _, ag := range []*emulatedAgent{lead, db, api} {
		ag.call("join", map[string]any{"channels": []string{"#alerts", "#noise"}})
	}
	for i := 1; i <= 25; i++ {
		db.send("#noise", fmt.Sprintf("background job %d", i), 0)
	}
	lead.send("#alerts", "first ping: @api check auth logs", 0)
	db.send("#alerts", "correlating request IDs", 0)
	lead.send("#alerts", "second ping: @API check the latency spike", 0)

	page1 := parseWireMessages(t, api.call("read", map[string]any{
		"mentions_only": true,
		"limit":         2,
	}))
	if len(page1) != 2 ||
		page1[0].target != "#alerts" || page1[0].seq != 1 ||
		page1[1].target != "#alerts" || page1[1].seq != 2 {
		t.Fatalf("expected FIFO page 1 #alerts#1..#2 (skipping #noise), got %+v", page1)
	}

	page2 := parseWireMessages(t, api.call("read", map[string]any{
		"mentions_only": true,
		"limit":         2,
	}))
	if len(page2) != 1 || page2[0].target != "#alerts" || page2[0].seq != 3 {
		t.Fatalf("expected FIFO page 2 #alerts#3 (skipping #noise), got %+v", page2)
	}
}
