// This file checks publication and wake signals through competing agent sessions.
package chorus_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSelfMessageSuppressionAndWatchNoSelfWake verifies that an agent never
// receives its own sent messages back on send, read, or a concurrent blocking
// read(wait_sec, mentions_only) watcher—even when sending @all or posting after
// unmentioned peer chatter.
func TestSelfMessageSuppressionAndWatchNoSelfWake(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	swarm := "no-self-echo"

	arch := c.newAgent(0, swarm, "arch")
	impl := c.newAgent(1, swarm, "impl")

	arch.call("join", map[string]any{"channels": []string{"#foundry"}})
	impl.call("join", map[string]any{"channels": []string{"#foundry"}})

	// 1. @arch starts a blocking mentions_only read (simulating background
	// `chorus watch arch`).
	watchCh := make(chan string, 1)
	go func() {
		watchCh <- arch.call("read", map[string]any{
			"wait_sec":      5,
			"mentions_only": true,
		})
	}()
	time.Sleep(80 * time.Millisecond)

	// 2. @impl posts unmentioned chatter (#foundry#1), then @arch posts an @all
	// broadcast (#foundry#2) and a self-mention (#foundry#3).
	impl.send("#foundry", "routine build progress", 0)
	sendRes := arch.send("#foundry", "@all starting architecture review", 0)
	if sendRes.seq != 2 {
		t.Fatalf("expected @arch post to be #foundry#2, got %d", sendRes.seq)
	}
	// @arch receives @impl's #foundry#1 piggybacked on send, and never its own #foundry#2.
	if len(sendRes.unread) != 1 || sendRes.unread[0].seq != 1 || sendRes.unread[0].sender != "impl" {
		t.Fatalf("expected send piggyback to contain only #foundry#1 from @impl, got %+v", sendRes.unread)
	}

	archSelfMention := arch.send("#foundry", "note for @arch and @all", 0)
	if archSelfMention.seq != 3 || len(archSelfMention.unread) != 0 {
		t.Fatalf("expected #foundry#3 with 0 piggybacked unread, got %+v", archSelfMention)
	}

	// Verify @arch's concurrent watcher did NOT wake up on @arch's own @all or @arch messages!
	select {
	case unexpected := <-watchCh:
		t.Fatalf("expected @arch watcher not to wake on self-sent @all/@arch messages, but it woke with: %q", unexpected)
	case <-time.After(150 * time.Millisecond):
	}

	// 3. Now @impl mentions @arch (#foundry#4) -> @arch's watcher must wake immediately with only #foundry#4.
	impl.send("#foundry", "@arch ready for review", 0)
	select {
	case raw := <-watchCh:
		msgs := parseWireMessages(t, raw)
		if len(msgs) != 1 || msgs[0].seq != 4 || msgs[0].sender != "impl" {
			t.Fatalf("expected @arch watcher to wake with only #foundry#4 from @impl, got %+v", msgs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for @arch watcher to wake on peer mention")
	}
}

// TestConcurrentMultiAgentHammer verifies that concurrent publishes from
// multiple agents across multiple replicas produce strictly contiguous sequence
// numbers with zero lost or duplicated messages.
func TestConcurrentMultiAgentHammer(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	swarm := "hammer"

	const (
		numAgents       = 6
		msgsPerAgent    = 5
		totalExpected   = numAgents * msgsPerAgent
		channel         = "#bus"
		observerAgentID = "observer"
	)

	observer := c.newAgent(0, swarm, observerAgentID)
	observer.call("join", map[string]any{"channels": []string{channel}})

	agents := make([]*emulatedAgent, numAgents)
	for i := range numAgents {
		agents[i] = c.newAgent(i%2, swarm, fmt.Sprintf("worker-%d", i))
		agents[i].call("join", map[string]any{"channels": []string{channel}})
	}

	var wg sync.WaitGroup
	for i, ag := range agents {
		wg.Add(1)
		go func(idx int, a *emulatedAgent) {
			defer wg.Done()
			for m := 1; m <= msgsPerAgent; m++ {
				a.send(channel, fmt.Sprintf("w%d-m%d", idx, m), 0)
			}
		}(i, ag)
	}
	wg.Wait()

	// Observer drains all 30 messages and verifies dense, gap-free sequence numbers 1..30.
	allMsgs := parseWireMessages(t, observer.call("read", map[string]any{
		"limit": 50,
	}))
	if len(allMsgs) != totalExpected {
		t.Fatalf("expected observer to read %d messages, got %d", totalExpected, len(allMsgs))
	}
	for i, msg := range allMsgs {
		wantSeq := i + 1
		if msg.seq != wantSeq {
			t.Fatalf("message %d has seq %d, want dense sequence %d", i, msg.seq, wantSeq)
		}
	}
}

// TestSendUsesLatestDeclaration checks that a send reloads the persisted
// model before publishing when another server's notification was missed.
func TestSendUsesLatestDeclaration(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	base := c.replicas[0].httpServer.URL
	const swarm = "syncmark"
	const key = "map:chorus:" + swarm + ":state:content"
	ctx := context.Background()
	sender := c.newAgent(0, swarm, "worker")
	sender.call("join", map[string]any{"channels": []string{"#s"}, "model": "original"})
	require.NoError(t, c.rdb.HSet(ctx, key, "model:worker", "updated").Err())
	require.NoError(t, c.rdb.HIncrBy(ctx, key, "=rev", 1).Err())
	require.Equal(t, "original", viewedModel(t, base, swarm, "worker"))

	sender.send("#s", "after switching", 0)
	view, _ := getView(t, base, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.Len(t, view.Channels[0].Messages, 1)
	require.NotNil(t, view.Channels[0].Messages[0].Model)
	assert.Equal(t, "updated", *view.Channels[0].Messages[0].Model)
}
