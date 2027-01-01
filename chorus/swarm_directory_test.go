// This file checks discovery across independent swarm registrations.
package chorus_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/stretchr/testify/assert"
)

// TestMultiSwarmIsolationAndLiveness verifies that distinct swarm namespaces
// are completely isolated and that registration expiry preserves channels.
func TestMultiSwarmIsolationAndLiveness(t *testing.T) {
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithOnlineWindow(2 * time.Minute),
	})

	alphaLead := c.newAgent(0, "swarm-alpha", "alpha-lead")
	betaLead := c.newAgent(0, "swarm-beta", "beta-lead")

	alphaLead.call("join", map[string]any{
		"channels": []string{"#arch"},
		"topic":    "Alpha Topic",
		"role":     "Alpha Lead",
	})
	alphaLead.call("send", map[string]any{"to": "#arch", "text": "alpha secret message", "pin": true})

	// Attempting to join a different swarm using an already-active handle must fail.
	collision := c.newAgent(0, "swarm-beta", "alpha-lead")
	collision.callExpectingError("join", map[string]any{
		"channels": []string{"#arch"},
	})

	// When @alpha-lead has an active blocking watch and leaves its last channel,
	// the watch wakes immediately, the Redis swarm binding is released, and
	// @alpha-lead can re-join swarm-alpha cleanly without replaying already-read DMs.
	alphaPeer := c.newAgent(0, "swarm-alpha", "alpha-peer")
	alphaPeer.call("join", map[string]any{"channels": []string{"#arch"}})
	alphaPeer.send("@alpha-lead", "dm 1 before leave", 0)
	if got := alphaLead.call("read", map[string]any{}); !strings.Contains(got, "@alpha-peer->me#1 (#arch): dm 1 before leave") {
		t.Fatalf("expected @alpha-lead to read dm #1 before leaving, got %q", got)
	}
	alphaPeer.call("leave", map[string]any{"channels": []string{"#arch"}})
	if got := alphaLead.call("read", map[string]any{}); got != "#arch#2 ! alpha-peer left #arch" {
		t.Fatalf("expected the line announcing that @alpha-peer left, got %q", got)
	}

	watchDone := make(chan string, 1)
	go func() {
		watchDone <- alphaLead.call("read", map[string]any{"wait_sec": 5})
	}()
	time.Sleep(80 * time.Millisecond)
	alphaLead.call("leave", map[string]any{"channels": []string{"#arch"}})
	select {
	case out := <-watchDone:
		if out != "none" {
			t.Fatalf("expected active watch to exit cleanly with 'none' upon leaving last channel, got %q", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active watch to terminate upon leaving last channel")
	}
	rejoined := alphaLead.call("join", map[string]any{
		"channels": []string{"#arch"},
		"topic":    "Alpha Topic",
		"role":     "Alpha Lead",
	})
	if strings.Contains(rejoined, "alpha secret message") || !strings.Contains(rejoined, "head #0") {
		t.Fatalf("explicit last leave must remove channel history and pin, got %q", rejoined)
	}
	if got := alphaLead.call("read", map[string]any{}); got != "none" {
		t.Fatalf("expected already-read dm #1 not to replay after leave and rejoin, got %q", got)
	}
	alphaLead.call("send", map[string]any{"to": "#arch", "text": "retained manifest", "pin": true})

	betaLead.call("join", map[string]any{
		"channels": []string{"#arch"},
		"topic":    "Beta Topic",
		"role":     "Beta Lead",
	})

	whoBeta := betaLead.call("who", map[string]any{})
	if strings.Contains(whoBeta, "Alpha") || !strings.Contains(whoBeta, "#arch [sub, 0 unread, head #0] - Beta Topic") {
		t.Fatalf("swarm-beta observed state from swarm-alpha:\n%s", whoBeta)
	}

	// Advance synthetic clock past onlineWindow (2m): @alpha-lead stops being
	// reachable but stays a member. A peer's who lists it as not reachable
	// while its channel survives, and its own next call, with no join,
	// resumes it and returns what it missed.
	c.advanceClock(3 * time.Minute)
	alphaObserver := c.newAgent(0, "swarm-alpha", "observer")
	whoAlpha := alphaObserver.call("who", map[string]any{"role": "Observer"})
	// #arch#2 is the line telling the channel that @alpha-lead is not reachable.
	wantAlpha := "me: @observer (Observer)\n" +
		"present (registered):\n" +
		"@observer (Observer) [no chorus watch running]\n" +
		"not reachable (still subscribed):\n" +
		"@alpha-lead (Alpha Lead) [last seen 3m ago]\n" +
		"departed:\n" +
		"@alpha-peer [left, last seen 3m ago]\n" +
		"channels:\n" +
		"#arch [unsub, head #2] - Alpha Topic\n" +
		"dm: 0 unread"
	if whoAlpha != wantAlpha {
		t.Fatalf("expected the dormant member listed as not reachable and its channel retained, got:\n%s", whoAlpha)
	}

	// A peer's DM to the dormant @alpha-lead is delivered by its next call,
	// without replaying already-read DM #1.
	retained := alphaObserver.call("join", map[string]any{"channels": []string{"#arch"}})
	if !strings.Contains(retained, "pin #arch#1 @alpha-lead: retained manifest") {
		t.Fatalf("expected retained pin and history while the member is not reachable, got %q", retained)
	}
	alphaObserver.send("@alpha-lead", "dm 2 while not reachable", 0)
	// The channel line tells the returning member what #arch was told about it.
	wantReturn := "@observer->me#2 (#arch): dm 2 while not reachable\n" +
		"#arch#2 ! alpha-lead became unreachable"
	assert.Equal(t, wantReturn, alphaLead.call("read", map[string]any{}))
	assert.Equal(t, "none", alphaLead.call("read", map[string]any{}))
	assert.Contains(t, alphaLead.call("send", map[string]any{"to": "#arch", "text": "back without a join"}), "sent #arch#3")

	// A member that stopped being reachable keeps its subscriptions and
	// read positions, so its who shows @beta-lead still a member of the
	// channel it never left.
	whoBetaExpiredSelf := betaLead.call("who", map[string]any{"role": "Beta Lead"})
	if !strings.Contains(whoBetaExpiredSelf, "#arch [sub, 0 unread, head #0] - Beta Topic") {
		t.Fatalf("expected the returning member to keep its subscription, got:\n%s", whoBetaExpiredSelf)
	}
}

// TestDeclarationOnStaleServer verifies who on a server whose copy is out of
// date, in both directions: re-declaring the model that copy already holds
// still saves it over a different model stored through another server, and
// omitting the role leaves the stored role untouched. The test changes the
// stored values without the update notification so the copy stays stale.
func TestDeclarationOnStaleServer(t *testing.T) {
	cases := []struct {
		// copyModel is declared normally, so the server's copy holds it.
		copyModel string
		// storedModel then replaces it in Redis only.
		storedModel string
	}{
		{copyModel: "gpt-5-codex", storedModel: "Claude"},
		{copyModel: "Claude", storedModel: "gpt-5-codex"},
	}
	for i, tc := range cases {
		c := newTestCluster(t, 1, nil)
		swarm := fmt.Sprintf("declare%d", i)
		hashKey := "map:chorus:" + swarm + ":state:content"
		ctx := context.Background()
		reader := c.newAgent(0, swarm, "reader")
		reader.call("join", map[string]any{"channels": []string{"#d"}})
		agent := c.newAgent(0, swarm, "raphael")
		agent.call("join", map[string]any{"channels": []string{"#d"}, "model": tc.copyModel, "role": "Old"})

		if err := c.rdb.HSet(ctx, hashKey, "model:raphael", tc.storedModel, "role:raphael", "Lead").Err(); err != nil {
			t.Fatalf("case %d: write stored declaration: %v", i, err)
		}
		if got := viewedModel(t, c.replicas[0].httpServer.URL, swarm, "raphael"); got != tc.copyModel {
			t.Fatalf("case %d: server copy holds %q, want stale %q", i, got, tc.copyModel)
		}

		agent.call("who", map[string]any{"model": tc.copyModel})
		stored, err := c.rdb.HMGet(ctx, hashKey, "model:raphael", "role:raphael").Result()
		if err != nil {
			t.Fatalf("case %d: read stored declaration: %v", i, err)
		}
		if stored[0] != tc.copyModel || stored[1] != "Lead" {
			t.Fatalf("case %d: stored model/role = %v/%v, want %q/%q", i, stored[0], stored[1], tc.copyModel, "Lead")
		}
	}
}
