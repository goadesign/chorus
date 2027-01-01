// These tests exercise title updates through the verified terminal adapter.
package chorus_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedTitles captures the requested pane and name without touching the
// real desktop. Hook failures and process replacement happen during lookup.
type recordedTitles struct {
	mu       sync.Mutex
	writes   []string
	onLookup func() error
	onWrite  func(context.Context, string) error
}

func (r *recordedTitles) PaneForTerminal(_ context.Context, terminal string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.onLookup != nil {
		if err := r.onLookup(); err != nil {
			return "", err
		}
	}
	return terminal + "-pane", nil
}

func (r *recordedTitles) SetPaneTitle(ctx context.Context, pane, title string) error {
	if r.onWrite != nil {
		if err := r.onWrite(ctx, title); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, pane+"="+title)
	return nil
}

// TestNameTitleChecksTheOriginalProgram verifies that Join and Rename title
// the verified pane and that a replay, unavailable desktop, or process
// replacement during lookup causes no title write.
func TestNameTitleChecksTheOriginalProgram(t *testing.T) {
	const swarm, address = "orders", "t3"
	var generation atomic.Int32
	terminal := testAgentTerminal(address, 17)
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{address: terminal}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat(string(rune('a'+generation.Load())), 64)
	})
	titleStarted, releaseTitle := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(releaseTitle) })
	titles := &recordedTitles{onWrite: func(ctx context.Context, title string) error {
		if title != "Release Reviewer · gpt-6.2-sol" {
			return nil
		}
		close(titleStarted)
		select {
		case <-releaseTitle:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings), chorus.WithTerminalTitles(titles)})
	client := c.replicas[0].httpServer.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: address}
	agent := c.newAgent(0, swarm, "unused")
	base := c.replicas[1].httpServer.URL
	args := map[string]any{"agent": nil, "channels": []string{"#orders"}, "role": "Reviewer", "model": "gpt-6.2-sol"}
	assert.Contains(t, codexCall(t, agent, codexRoot, "join", args, false), "Use @reviewer-1")
	assert.Contains(t, codexCall(t, agent, codexRoot, "join", args, false), "Use @reviewer-1")
	first, second := make(chan renameReply, 1), make(chan renameReply, 1)
	go func() {
		first <- renameResponse(t, base, "reviewer-1", "release-reviewer")
	}()
	select {
	case <-titleStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("the first rename did not reach the title reader")
	}
	go func() {
		second <- renameResponse(t, c.replicas[0].httpServer.URL, "release-reviewer", "release-lead")
	}()
	select {
	case result := <-second:
		t.Fatalf("the second rename returned while the first still held the title write: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	unblock.Do(func() { close(releaseTitle) })
	for i, result := range []<-chan renameReply{first, second} {
		select {
		case reply := <-result:
			require.Equal(t, http.StatusOK, reply.status, reply.Message)
			assert.Equal(t, []string{"release-reviewer", "release-lead"}[i], reply.Name)
		case <-time.After(3 * time.Second):
			t.Fatal("a rename did not finish after releasing the first title write")
		}
	}

	titles.mu.Lock()
	titles.onLookup = func() error { return errors.New("desktop unavailable") }
	titles.mu.Unlock()
	assert.Equal(t, "review-lead", renameAgentAt(t, base, "release-lead", "review-lead", http.StatusOK))
	titles.mu.Lock()
	titles.onLookup = func() error {
		generation.Add(1)
		return nil
	}
	titles.mu.Unlock()
	require.Equal(t, "lead", renameAgentAt(t, base, "review-lead", "lead", http.StatusOK))
	titles.mu.Lock()
	defer titles.mu.Unlock()
	assert.Equal(t, []string{
		"t3-pane=Reviewer 1 · gpt-6.2-sol", "t3-pane=Release Reviewer · gpt-6.2-sol", "t3-pane=Release Lead · gpt-6.2-sol",
	}, titles.writes)
}
