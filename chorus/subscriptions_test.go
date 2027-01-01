// This file checks the pin and membership returned with a channel subscription.
package chorus_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
)

// TestPinnedManifestAndChannelMembersOnJoin verifies that join returns the
// subscribed channel members (with roles) and the channel's active
// pinned collaboration manifest (deduplicated when inside tail, preserved in
// rmap even after scrolling past tail and streamMaxLen trimming, overwritten in
// place when a newer message sets pin=true, and waking mentions_only watchers
// exactly as an unpinned channel message would).
func TestPinnedManifestAndChannelMembersOnJoin(t *testing.T) {
	c := newTestCluster(t, 2, []chorus.Option{
		chorus.WithStreamMaxLen(5),
	})
	swarm := "manifest-pin"

	arch := c.newAgent(0, swarm, "arch")
	api := c.newAgent(1, swarm, "api")
	qa := c.newAgent(0, swarm, "qa")
	db := c.newAgent(1, swarm, "db")

	// 1. @arch creates #auth and pins the initial collaboration manifest (#auth#1).
	archJoin := arch.call("join", map[string]any{
		"channels": []string{"#auth"},
		"topic":    "Passkey replay protection",
		"role":     "Architect · owns design/design.go",
	})
	if !strings.Contains(archJoin, "members: @arch (Architect · owns design/design.go)") {
		t.Fatalf("expected @arch in join members, got:\n%s", archJoin)
	}

	arch.call("send", map[string]any{
		"to":   "#auth",
		"text": "Goal: single-use challenge. @api owns service.go, @db owns store.go, @qa owns service_test.go",
		"pin":  true,
	})
	arch.send("#auth", "starting threat model review", 0)

	// 2. @api joins #auth while #auth#1 is still within tail=5. Verify members
	// includes both @api and @arch, and #auth#1 is emitted once with the "pin "
	// prefix (not duplicated in the tail list).
	apiJoinRaw := api.call("join", map[string]any{
		"channels": []string{"#auth"},
		"role":     "API · owns chorus/service.go",
		"tail":     5,
	})
	wantMembers := "members: @api (API · owns chorus/service.go), @arch (Architect · owns design/design.go)"
	if !strings.Contains(apiJoinRaw, wantMembers) {
		t.Fatalf("expected join output to include %q, got:\n%s", wantMembers, apiJoinRaw)
	}
	if !strings.Contains(apiJoinRaw, "\npin #auth#1 @arch: Goal: single-use challenge.") {
		t.Fatalf("expected join output to include pinned #auth#1 line, got:\n%s", apiJoinRaw)
	}
	apiJoinMsgs := parseWireMessages(t, apiJoinRaw)
	if len(apiJoinMsgs) != 2 || apiJoinMsgs[0].seq != 1 || apiJoinMsgs[1].seq != 2 {
		t.Fatalf("expected deduplicated #auth#1 (pinned) and #auth#2 on join, got %+v", apiJoinMsgs)
	}

	// 3. Publish 6 more messages (#auth#3..#8) so #auth#1 scrolls past tail=2
	// AND is trimmed from the Redis stream (streamMaxLen=5 retains only #4..#8).
	for i := 3; i <= 8; i++ {
		api.send("#auth", fmt.Sprintf("progress update %d", i), 0)
	}

	// 4. @db joins late with tail=2. Even though #auth#1 was trimmed from the
	// Redis stream, join still returns the pinned manifest from rmap above #7..#8.
	dbJoinRaw := db.call("join", map[string]any{
		"channels": []string{"#auth"},
		"role":     "DB · owns store/passkey.go",
		"tail":     2,
	})
	if !strings.Contains(dbJoinRaw, "\npin #auth#1 @arch: Goal: single-use challenge.") {
		t.Fatalf("expected pinned #auth#1 to survive streamMaxLen trimming on join, got:\n%s", dbJoinRaw)
	}
	dbJoinMsgs := parseWireMessages(t, dbJoinRaw)
	if len(dbJoinMsgs) != 3 || dbJoinMsgs[0].seq != 1 || dbJoinMsgs[1].seq != 7 || dbJoinMsgs[2].seq != 8 {
		t.Fatalf("expected [#1 (pin), #7, #8] from late join(tail=2), got %+v", dbJoinMsgs)
	}

	// Verify that replying (reply_to=1) to the pinned manifest (#auth#1) still
	// resolves @arch as the author from rmap and wakes @arch's mentions_only
	// watcher even after #auth#1 was trimmed from the Redis stream.
	arch.call("read", map[string]any{})
	archWakeCh := make(chan []parsedMessage, 1)
	go func() {
		raw := arch.call("read", map[string]any{
			"wait_sec":      5,
			"mentions_only": true,
		})
		archWakeCh <- parseWireMessages(t, raw)
	}()
	time.Sleep(80 * time.Millisecond)

	db.send("#auth", "store/passkey.go GETDEL ready for review", 1)
	select {
	case archWoken := <-archWakeCh:
		if len(archWoken) != 1 || archWoken[0].seq != 9 || archWoken[0].replyTo != 1 || archWoken[0].sender != "db" {
			t.Fatalf("expected @arch to wake on reply_to=#1 (pinned manifest), got %+v", archWoken)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for @arch to wake on reply_to trimmed pinned manifest")
	}

	// 5. @qa joins and blocks on read(mentions_only=true). When @arch pins an
	// updated manifest (#auth#10) that mentions @qa, @qa wakes like it would
	// for any channel message that mentions it, and the new pin replaces
	// #auth#1 in place.
	qa.call("join", map[string]any{
		"channels": []string{"#auth"},
		"role":     "QA · owns chorus/service_test.go",
	})
	qaWakeCh := make(chan []parsedMessage, 1)
	go func() {
		raw := qa.call("read", map[string]any{
			"wait_sec":      5,
			"mentions_only": true,
		})
		qaWakeCh <- parseWireMessages(t, raw)
	}()
	time.Sleep(80 * time.Millisecond)

	arch.call("send", map[string]any{
		"to":   "#auth",
		"text": "Updated manifest: 401 challenge_expired landed; @qa final sign-off",
		"pin":  true,
	})

	select {
	case woken := <-qaWakeCh:
		if len(woken) != 1 || woken[0].seq != 10 || woken[0].sender != "arch" {
			t.Fatalf("expected mentions_only watcher to wake on pinned #auth#10, got %+v", woken)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mentions_only watcher to wake on pinned manifest update")
	}

	rejoinRaw := qa.call("join", map[string]any{
		"channels": []string{"#auth"},
		"tail":     2,
	})
	if strings.Contains(rejoinRaw, "pin #auth#1 ") || !strings.Contains(rejoinRaw, "\npin #auth#10 @arch: Updated manifest:") {
		t.Fatalf("expected #auth#10 to overwrite #auth#1 as the single channel pin, got:\n%s", rejoinRaw)
	}

	// A pin that mentions nobody replaces the board without waking anyone: a
	// mentions_only read finds nothing to act on, while an ordinary read still
	// delivers the message, and a later join shows it as the channel's pin.
	arch.call("send", map[string]any{
		"to":   "#auth",
		"text": "Updated manifest: release notes drafted",
		"pin":  true,
	})
	if got := qa.call("read", map[string]any{"mentions_only": true}); got != "none" {
		t.Fatalf("expected a pin with no mention to leave a mentions_only read at 'none', got:\n%s", got)
	}
	quietPin := parseWireMessages(t, qa.call("read", map[string]any{}))
	if len(quietPin) != 1 || quietPin[0].seq != 11 || quietPin[0].sender != "arch" {
		t.Fatalf("expected an ordinary read to deliver pinned #auth#11, got %+v", quietPin)
	}
	if raw := db.call("join", map[string]any{"channels": []string{"#auth"}}); !strings.Contains(raw, "\npin #auth#11 @arch: Updated manifest: release notes drafted") {
		t.Fatalf("expected #auth#11 to be the channel pin on join, got:\n%s", raw)
	}

	// 6. When all subscribed members leave #auth, the channel, its pin, and its
	// stream history are removed so who no longer lists #auth and re-creating
	// #auth starts cleanly at head #0. The members that left their last
	// channel are no longer present; who lists them as departed.
	for _, ag := range []*emulatedAgent{arch, api, db, qa} {
		ag.call("leave", map[string]any{"channels": []string{"#auth"}})
	}
	whoAfterAllLeft := arch.call("who", map[string]any{})
	present, departed, _ := strings.Cut(whoAfterAllLeft, "departed:\n")
	if strings.Contains(whoAfterAllLeft, "#auth") ||
		strings.Contains(present, "@api") || strings.Contains(present, "@db") || strings.Contains(present, "@qa") ||
		!strings.HasPrefix(departed, "@api [left, last seen 0s ago]\n@arch [left, last seen 0s ago]\n@db [left, last seen 0s ago]\n@qa [left, last seen 0s ago]\n") {
		t.Fatalf("expected #auth removed and @api, @db, @qa listed as departed after leaving their last channel, got:\n%s", whoAfterAllLeft)
	}
	recreatedJoin := arch.call("join", map[string]any{
		"channels": []string{"#auth"},
		"topic":    "Fresh auth channel",
	})
	if !strings.HasPrefix(recreatedJoin, "joined #auth (head #0) - Fresh auth channel\n") ||
		len(parseWireMessages(t, recreatedJoin)) != 0 {
		t.Fatalf("expected re-created #auth to start at head #0 with no old messages, got:\n%s", recreatedJoin)
	}
	freshSend := arch.send("#auth", "first message in fresh channel", 0)
	if freshSend.seq != 1 {
		t.Fatalf("expected first message in re-created #auth to get seq #1, got #%d", freshSend.seq)
	}

	// 7. Participants that declared model "human" (such as from the browser UI)
	// are annotated with "(human)" on channel and direct-message wire lines so
	// agents immediately distinguish human steering from peer worker messages.
	// The role is free text and never decides it.
	arch.call("join", map[string]any{
		"channels": []string{"#ui-review"},
	})
	base := c.replicas[0].httpServer.URL
	impostor := c.newAgent(0, swarm, "worker")
	impostor.call("join", map[string]any{
		"channels": []string{"#ui-review"},
		"role":     "human",
	})
	impostor.call("send", map[string]any{
		"to":   "#ui-review",
		"text": "role text alone",
	})
	postLocalMessage(t, base, swarm, "raphael", "human", "#ui-review", "Please prioritize accessibility and contrast", "Reviewer")
	postLocalMessage(t, base, swarm, "raphael", "human", "@arch", "Can you check the header spacing?", "")
	archRead := arch.call("read", map[string]any{})
	if !strings.Contains(archRead, "#ui-review#2 @raphael (human): Please prioritize accessibility and contrast") {
		t.Fatalf("expected channel message from model=human to carry (human) tag, got:\n%s", archRead)
	}
	if !strings.Contains(archRead, "@raphael (human)->me#1: Can you check the header spacing?") {
		t.Fatalf("expected direct message from model=human to carry (human) tag, got:\n%s", archRead)
	}
	if !strings.Contains(archRead, "@worker: role text alone") {
		t.Fatalf("expected role=human without model=human to stay untagged, got:\n%s", archRead)
	}

	// Directory and member lines mark a person from the declared model only,
	// outside the role's parentheses: a person with a descriptive role still
	// reads as human, and an agent whose role says "human" does not.
	dir := arch.call("who", map[string]any{})
	if !strings.Contains(dir, "\nhuman @raphael (Reviewer)\n") {
		t.Fatalf("expected person listed as human with their role, got:\n%s", dir)
	}
	if !strings.Contains(dir, "\n@worker (human) [") {
		t.Fatalf("expected agent with role \"human\" listed as an agent, got:\n%s", dir)
	}
	members := arch.call("join", map[string]any{"channels": []string{"#ui-review"}})
	if !strings.Contains(members, "human @raphael (Reviewer)") {
		t.Fatalf("expected members line to keep the declared role and mark the person, got:\n%s", members)
	}
	parsedHuman := parseWireMessages(t, archRead)
	if len(parsedHuman) != 3 {
		t.Fatalf("expected parseWireMessages to parse all three messages, got %d", len(parsedHuman))
	}
}
