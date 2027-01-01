// This file supplies simulated terminal inventory and observation to service tests.
package chorus_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// terminalInventory returns stable terminal records and applies the same
// partial label writes as Herdr. The test server and the test share it.
type terminalInventory struct {
	// mu serializes label writes and snapshots across HTTP handlers.
	mu sync.Mutex
	// records owns label maps; writes replace them so earlier snapshots stay valid.
	records map[string]hcdriver.Terminal
	// unavailable models a stopped Herdr core while the Chorus server stays up.
	unavailable bool
	// lookupErr is a failure returned by a named terminal lookup.
	lookupErr error
	// listErr makes registration fail after reading the calling terminal.
	listErr error
	// labelReplyLost loses one response after committing a label update.
	labelReplyLost bool
	// failRelease leaves the old labels in place when a participant leaves.
	failRelease bool
}

// presenceTerminals observes the same records used by the real watch handler.
type presenceTerminals struct {
	*terminalInventory
	lists atomic.Int64
}

// pausedTerminalLookup holds a claimed read after it resolved its registration.
type pausedTerminalLookup struct {
	*terminalInventory
	started chan struct{}
	resume  chan struct{}
	signal  sync.Once
}

// pausedRegistrationRefresh can hold a driver's refresh before it reaches
// the real service and updates the agent's saved registration.
type pausedRegistrationRefresh struct {
	*chorus.Service
	// started reports that the driver reached the refresh call.
	started chan<- struct{}
	// resume releases the held refresh and all subsequent calls.
	resume <-chan struct{}
}

// RefreshTerminalRegistration forwards the driver's refresh after the test
// releases its hold. Cancelling the driver also unblocks a paused call.
func (f pausedRegistrationRefresh) RefreshTerminalRegistration(
	ctx context.Context, swarm, handle string, observed hcdriver.Terminal,
) error {
	select {
	case f.started <- struct{}{}:
	default:
	}
	select {
	case <-f.resume:
		return f.Service.RefreshTerminalRegistration(ctx, swarm, handle, observed)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unverifiedProcessIdentity models a system that can check a PID but cannot
// verify its process start time.
func unverifiedProcessIdentity(int) string { return "" }

// assertStoredRegistration checks the registration record saved for handle:
// when it was last seen and whether a departure was recorded ("" while the
// handle is registered). The view alone cannot tell a recorded expiry from a
// registration whose time ran out before the departure check judged it.
func assertStoredRegistration(t *testing.T, c *testCluster, swarm, handle string, lastSeen int64, gone string) {
	t.Helper()
	raw, err := c.rdb.HGet(t.Context(), "map:chorus:"+swarm+":state:content", "agent:"+handle).Result()
	require.NoError(t, err)
	var record struct {
		LastSeen int64  `json:"ts"`
		Gone     string `json:"gone"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &record), raw)
	assert.Equal(t, lastSeen, record.LastSeen, "last seen")
	assert.Equal(t, gone, record.Gone, "recorded departure")
}

// collectForTerminal invokes the same route as the CLI through the supplied
// client so tests can attach the claiming terminal to the collection request.
func collectForTerminal(t *testing.T, base string, client *http.Client) (int, string) {
	t.Helper()
	response, err := client.Post(base+"/watch/signal/collect", "application/json",
		strings.NewReader(`{"agent":"api","wait_sec":0,"limit":20,"mentions_only":true}`))
	require.NoError(t, err)
	defer func() { assert.NoError(t, response.Body.Close()) }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(body)
}

// testAgentTerminal represents a local terminal whose agent is in the foreground.
func testAgentTerminal(address string, pid int) hcdriver.Terminal {
	return hcdriver.Terminal{
		Address:    address,
		State:      "live",
		PID:        &pid,
		Foreground: &hcdriver.Foreground{PID: pid, Argv: []string{"agent"}},
	}
}

// Terminal loads the named terminal record.
func (f *terminalInventory) Terminal(_ context.Context, address string) (hcdriver.Terminal, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return hcdriver.Terminal{}, false, f.lookupErr
	}
	if f.unavailable {
		return hcdriver.Terminal{}, false, errors.New("Herdr core stopped")
	}
	terminal, found := f.records[address]
	return terminal, found, nil
}

// Terminals loads all terminal records, which are live in this fixture.
func (f *terminalInventory) Terminals(context.Context, bool) ([]hcdriver.Terminal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	terminals := make([]hcdriver.Terminal, 0, len(f.records))
	for _, terminal := range f.records {
		terminals = append(terminals, terminal)
	}
	return terminals, nil
}

// SetLabels replaces only the named labels and leaves previous observations
// immutable for the caller.
func (f *terminalInventory) SetLabels(_ context.Context, address string, updates map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if bound, exists := updates["chorus.bound"]; exists && bound == "" && f.failRelease {
		return errors.New("Herdr could not release the terminal labels")
	}
	terminal := f.records[address]
	terminal.Labels = make(map[string]string, len(terminal.Labels)+len(updates))
	maps.Copy(terminal.Labels, f.records[address].Labels)
	for key, value := range updates {
		if value == "" {
			delete(terminal.Labels, key)
		} else {
			terminal.Labels[key] = value
		}
	}
	f.records[address] = terminal
	if f.labelReplyLost {
		f.labelReplyLost = false
		return errors.New("Herdr did not acknowledge the label update")
	}
	return nil
}

// Terminal resumes its lookup when the test releases the paused request.
func (f *pausedTerminalLookup) Terminal(ctx context.Context, address string) (hcdriver.Terminal, bool, error) {
	f.signal.Do(func() { close(f.started) })
	select {
	case <-f.resume:
		return f.terminalInventory.Terminal(ctx, address)
	case <-ctx.Done():
		return hcdriver.Terminal{}, false, ctx.Err()
	}
}

// Subscribe publishes the initial Herdr snapshot and waits for shutdown.
func (f *presenceTerminals) Subscribe(ctx context.Context, emit func(hcdriver.Update)) error {
	terms, err := f.Terminals(ctx, false)
	if err != nil {
		return err
	}
	emit(hcdriver.Update{Snapshot: true, Terminals: terms})
	<-ctx.Done()
	return ctx.Err()
}

// Terminals counts inventory reads from the subscription and later scans.
func (f *presenceTerminals) Terminals(ctx context.Context, finished bool) ([]hcdriver.Terminal, error) {
	f.lists.Add(1)
	return f.terminalInventory.Terminals(ctx, finished)
}
