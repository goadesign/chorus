package hcdriver

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGuardedWake checks that retries never drop the status guard and that
// one read prompt consumes a turn's opportunity to wake on the same mail.
func TestGuardedWake(t *testing.T) {
	terminal := trackedTerminal()
	terminal.Status = &Status{State: "done"}
	bus := &testBus{sequences: map[string]int{"@guide": 1}}
	hc := &testHC{sendErr: ErrGuardUnsupported}
	d := &driver{bus: bus, hc: hc, wakes: make(map[string]delivery)}
	ctx := context.Background()
	attemptWake(ctx, d, terminal)
	attemptWake(ctx, d, terminal)
	require.Equal(t, []string{"done"}, hc.guards)

	hc.sendErr = ErrStatusChanged
	terminal.Status = &Status{State: "idle"}
	attemptWake(ctx, d, terminal)
	hc.sendErr = nil
	attemptWake(ctx, d, terminal)
	require.Equal(t, []string{"done", "idle", "idle"}, hc.guards)
	assert.Contains(t, hc.text, "swarm review for @guide")
	assert.Contains(t, hc.text, "agent \"guide\"")
	assert.Equal(t, terminal.Address, hc.address)

	terminal.Turn++
	attemptWake(ctx, d, terminal)
	assert.Len(t, hc.guards, 3, "stale unread mail must not start an automatic loop")
	bus.sequences = map[string]int{"#review": 1}
	terminal.Status = &Status{State: "working"}
	attemptWake(ctx, d, terminal)
	assert.Len(t, hc.guards, 3)
	terminal.Status = &Status{State: "idle"}
	attemptWake(ctx, d, terminal)
	attemptWake(ctx, d, terminal)
	assert.Equal(t, []string{"done", "idle", "idle", "idle"}, hc.guards)

	terminal.Turn++
	terminal.Status = &Status{State: "working"}
	bus.sequences = nil
	attemptWake(ctx, d, terminal)
	terminal.Status = &Status{State: "idle"}
	bus.sequences = map[string]int{"#review": 1}
	hc.sendErr = ErrWakeNotSubmitted
	attemptWake(ctx, d, terminal)
	hc.sendErr = errors.New("reply lost after submission")
	attemptWake(ctx, d, terminal)
	hc.sendErr = nil
	attemptWake(ctx, d, terminal)
	assert.Equal(t, []string{"done", "idle", "idle", "idle", "idle", "idle"}, hc.guards)
}

// attemptWake applies one driver decision and completes it synchronously.
func attemptWake(ctx context.Context, d *driver, term Terminal) {
	attempt := d.planWake(ctx, term)
	if attempt == nil {
		return
	}
	sendCtx, cancel := context.WithCancel(ctx)
	attempt.cancel = cancel
	d.wakes[term.Address] = attempt.current
	results := make(chan wakeResult, 1)
	d.sendWake(sendCtx, attempt, results)
	d.finishWake(<-results)
}

// TestSessionRefreshesPresentTerminal drives the presence timer directly.
// A running owner is refreshed and its exited process loses the binding even
// if Herdr still shows a different foreground program in the same terminal.
func TestSessionRefreshesPresentTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	updates := make(chan Update, 1)
	bus := &testBus{touches: make(chan string, 3)}
	hc := &testHC{updates: updates}
	terminal := trackedTerminal()
	terminal.Labels[boundLabel] = "100"
	terminal.Foreground = &Foreground{PID: 200, Argv: []string{"vim"}}
	terminals := bindingTerminals{terminal.Address: terminal}
	var alive atomic.Bool
	alive.Store(true)
	bindings := NewBindings(terminals, "zsh", func(pid int) bool { return pid == 100 && alive.Load() }, unverifiedProcessIdentity)
	d := &driver{bus: bus, hc: hc, bindings: bindings, wakes: make(map[string]delivery)}
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() { done <- d.runSession(ctx, ticks) }()
	updates <- Update{Snapshot: true, Terminals: []Terminal{terminal}}
	select {
	case target := <-bus.touches:
		assert.Equal(t, "review/guide", target)
	case <-ctx.Done():
		t.Fatal("terminal was never registered with the driver")
	}
	select {
	case ticks <- time.Now():
	case <-ctx.Done():
		t.Fatal("presence timer was never consumed")
	}
	select {
	case target := <-bus.touches:
		assert.Equal(t, "review/guide", target)
	case <-ctx.Done():
		t.Fatal("presence timer did not refresh the terminal")
	}
	alive.Store(false)
	for range 2 {
		select {
		case ticks <- time.Now():
		case <-ctx.Done():
			t.Fatal("driver did not recheck the exited process")
		}
	}
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
	assert.Empty(t, bus.touches, "an editor cannot keep the exited agent present")
	assert.Empty(t, terminals[terminal.Address].Labels)
}

// TestTerminalUpdatesRemoveBindings verifies the driver drops wake state and
// cleans up Herdr's labels when its foreground owner loses the process.
func TestTerminalUpdatesRemoveBindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
	}{
		{name: "lost process", state: "live"},
		{name: "finished terminal", state: "finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := trackedTerminal()
			term.Labels[boundLabel] = "100"
			terminals := bindingTerminals{term.Address: term}
			bindings := NewBindings(terminals, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
			bus := &testBus{touches: make(chan string, 1)}
			d := &driver{bus: bus, bindings: bindings, wakes: map[string]delivery{term.Address: {owner: terminalIdentity(term)}}}
			tracked := map[string]Terminal{term.Address: term}

			term.State, term.PID = tc.state, nil
			terminals[term.Address] = term
			d.applyUpdate(t.Context(), tracked, Update{Terminals: []Terminal{term}})
			assert.Empty(t, terminals[term.Address].Labels)
			assert.Empty(t, tracked)
			assert.Empty(t, d.wakes)
			assert.Empty(t, bus.touches)
		})
	}
}

// TestDriverRemovesStaleProcessIdentity exercises an old proof after rollback
// and a proof that belongs to a PID whose program really changed.
func TestDriverRemovesStaleProcessIdentity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		label       string
		keepsLabels bool
	}{
		{name: "stale proof after rebinding by old server", label: "99:earlier-start", keepsLabels: true},
		{name: "same PID was reused", label: "100:earlier-start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := trackedTerminal()
			term.Labels[boundLabel] = "100"
			term.Labels[processIdentityLabel] = tc.label
			terminals := bindingTerminals{term.Address: term}
			bindings := NewBindings(terminals, "zsh", func(int) bool { return true }, func(int) string { return "current-start" })
			bus := &testBus{touches: make(chan string, 1)}
			d := &driver{bus: bus, bindings: bindings, wakes: make(map[string]delivery)}
			tracked := make(map[string]Terminal)
			d.applyUpdate(t.Context(), tracked, Update{Snapshot: true, Terminals: []Terminal{term}})
			labels := terminals[term.Address].Labels
			if tc.keepsLabels {
				assert.Equal(t, map[string]string{swarmLabel: "review", handleLabel: "guide", boundLabel: "100"}, labels)
				assert.Len(t, bus.touches, 1, "a stale proof must not stop ordinary heartbeats")
			} else {
				assert.Empty(t, labels, "a replacement process must lose the old claim")
				assert.Empty(t, bus.touches)
				assert.Empty(t, tracked)
			}
		})
	}
}

// TestDriverCleanupKeepsANewerClaim supplies an old Herdr event after the
// terminal acquired a valid claim. Cleanup must judge the current labels.
func TestDriverCleanupKeepsANewerClaim(t *testing.T) {
	old := runningBindingTerminal("t1", 11, "agent")
	old.Labels = map[string]string{processIdentityLabel: "91:old"}
	current := old
	current.Labels = map[string]string{
		swarmLabel: "work", handleLabel: "api", boundLabel: "11", processIdentityLabel: "11:start",
	}
	inventory := bindingTerminals{"t1": current}
	bindings := NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string { return "start" })
	bus := &testBus{touches: make(chan string, 1)}
	d := &driver{bus: bus, bindings: bindings, wakes: make(map[string]delivery)}
	d.applyUpdate(t.Context(), make(map[string]Terminal), Update{Snapshot: true, Terminals: []Terminal{old}})
	assert.Equal(t, current.Labels, inventory["t1"].Labels)
	assert.Empty(t, d.pendingCleanup)
}

// TestDriverRefreshesBeforeCleaningUpStaleIdentities stalls a rollback
// cleanup read. Both panes still get their refresh and the next orphan cannot
// spend another deadline in the same snapshot or tick.
func TestDriverRefreshesBeforeCleaningUpStaleIdentities(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first := runningBindingTerminal("t1", 11, "agent")
	first.Labels = map[string]string{swarmLabel: "work", handleLabel: "api", boundLabel: "11", processIdentityLabel: "51:old"}
	second := runningBindingTerminal("t2", 22, "agent")
	second.Labels = map[string]string{swarmLabel: "work", handleLabel: "db", boundLabel: "22", processIdentityLabel: "52:old"}
	removedBinding := runningBindingTerminal("t3", 33, "agent")
	removedBinding.Labels = map[string]string{processIdentityLabel: "53:old"}
	reused := runningBindingTerminal("t4", 44, "agent")
	reused.Labels = map[string]string{swarmLabel: "work", handleLabel: "retired", boundLabel: "44", processIdentityLabel: "44:old"}
	bus := &testBus{touches: make(chan string, 2)}
	lookups := make(chan orphanLookup, 4)
	inventory := &stalledOrphanReads{
		bindingTerminals: bindingTerminals{"t1": first, "t2": second, "t3": removedBinding, "t4": reused},
		touches:          bus.touches,
		entered:          lookups,
	}
	bindings := NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string { return "start" })
	bindings.changeTimeout = 20 * time.Millisecond
	updates := make(chan Update, 1)
	d := &driver{hc: &testHC{updates: updates}, bus: bus, bindings: bindings, wakes: make(map[string]delivery)}
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() { done <- d.runSession(ctx, ticks) }()
	t.Cleanup(func() {
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
	updates <- Update{Snapshot: true, Terminals: []Terminal{reused, removedBinding, first, second}}
	for _, pass := range []string{"snapshot", "tick"} {
		if pass == "tick" {
			select {
			case ticks <- time.Now():
			case <-ctx.Done():
				t.Fatal("the cleanup stalled the next driver tick")
			}
		}
		select {
		case lookup := <-lookups:
			assert.Equal(t, 2, lookup.refreshed, pass)
			assert.LessOrEqual(t, lookup.wait, bindings.changeTimeout, pass)
		case <-ctx.Done():
			t.Fatal("the driver did not attempt rollback cleanup")
		}
		for range 2 {
			select {
			case <-bus.touches:
			case <-ctx.Done():
				t.Fatalf("%s did not refresh both panes", pass)
			}
		}
	}
	assert.Empty(t, lookups, "one stalled orphan used the pass's entire cleanup deadline")
}

// TestDriverRetriesCleanupForUntrackedPanes times out twice on the first
// rollback pane. The driver keeps both addresses for later ticks and lets
// the healthy lookup run before trying the first one again.
func TestDriverRetriesCleanupForUntrackedPanes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first := runningBindingTerminal("t1", 11, "agent")
	first.Labels = map[string]string{processIdentityLabel: "91:old"}
	second := runningBindingTerminal("t2", 22, "agent")
	second.Labels = map[string]string{processIdentityLabel: "92:old"}
	healthy := runningBindingTerminal("t3", 33, "agent")
	healthy.Labels = map[string]string{swarmLabel: "work", handleLabel: "api"}
	inventory := &retryLabelReads{
		bindingTerminals: bindingTerminals{"t1": first, "t2": second, "t3": healthy},
		stallAddress:     "t1",
		stallsLeft:       2,
	}
	bindings := NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string { return "start" })
	bindings.changeTimeout = 20 * time.Millisecond
	bus := &testBus{touches: make(chan string, 1)}
	updates := make(chan Update, 1)
	d := &driver{hc: &testHC{updates: updates}, bus: bus, bindings: bindings, wakes: make(map[string]delivery)}
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() { done <- d.runSession(ctx, ticks) }()
	updates <- Update{Snapshot: true, Terminals: []Terminal{first, second, healthy}}
	for pass := range 4 {
		if pass > 0 {
			select {
			case ticks <- time.Now():
			case <-ctx.Done():
				t.Fatal("driver stalled before another presence tick")
			}
		}
		select {
		case refresh := <-bus.touches:
			assert.Equal(t, "work/api", refresh)
		case <-ctx.Done():
			t.Fatal("driver did not refresh the healthy pane")
		}
	}
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, []string{"t1", "t2", "t1", "t1"}, inventory.lookups)
	assert.Empty(t, inventory.bindingTerminals["t1"].Labels)
	assert.Empty(t, inventory.bindingTerminals["t2"].Labels)
	assert.Empty(t, d.pendingCleanup)
}

// TestDriverDropsCleanupForRemovedPanes removes a pane while its lookup is
// pending. The remaining addresses keep their retry order, including across a
// replacement snapshot that reports the two surviving panes in reverse order.
func TestDriverDropsCleanupForRemovedPanes(t *testing.T) {
	for _, mode := range []string{"removed event", "replacement snapshot"} {
		t.Run(mode, func(t *testing.T) {
			removed := runningBindingTerminal("t1", 11, "agent")
			removed.Labels = map[string]string{processIdentityLabel: "91:old"}
			first := runningBindingTerminal("t2", 22, "agent")
			first.Labels = map[string]string{processIdentityLabel: "92:old"}
			second := runningBindingTerminal("t3", 33, "agent")
			second.Labels = map[string]string{processIdentityLabel: "93:old"}
			inventory := &retryLabelReads{
				bindingTerminals: bindingTerminals{"t1": removed, "t2": first, "t3": second},
				stallAddress:     "t1",
				stallsLeft:       1,
			}
			bindings := NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string { return "start" })
			bindings.changeTimeout = 20 * time.Millisecond
			bus := &testBus{touches: make(chan string, 1)}
			d := &driver{bus: bus, bindings: bindings, wakes: make(map[string]delivery)}
			tracked := make(map[string]Terminal)
			d.applyUpdate(t.Context(), tracked, Update{Snapshot: true, Terminals: []Terminal{removed, first, second}})
			require.Equal(t, []string{"t1"}, inventory.lookups)

			delete(inventory.bindingTerminals, "t1")
			update := Update{Terminals: []Terminal{{Address: "t1"}}}
			if mode == "replacement snapshot" {
				update = Update{Snapshot: true, Terminals: []Terminal{second, first}}
			}
			d.applyUpdate(t.Context(), tracked, update)
			d.cleanupLabels(t.Context())
			assert.Equal(t, []string{"t1", "t2", "t3"}, inventory.lookups,
				"a removal cancels the retry without reordering the others")
			assert.Empty(t, inventory.bindingTerminals["t2"].Labels)
			assert.Empty(t, inventory.bindingTerminals["t3"].Labels)
			assert.Empty(t, d.pendingCleanup)
		})
	}
}

// TestDriverSharesTerminalObservation ensures several expired registrations
// in a pass use one Herdr list, even when that list fails.
func TestDriverSharesTerminalObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first := runningBindingTerminal("t1", 11, "agent")
	first.Labels = map[string]string{swarmLabel: "work", handleLabel: "api", boundLabel: "11", processIdentityLabel: "11:start"}
	second := runningBindingTerminal("t2", 22, "agent")
	second.Labels = map[string]string{swarmLabel: "work", handleLabel: "docs", boundLabel: "22", processIdentityLabel: "22:start"}
	legacy := runningBindingTerminal("t3", 33, "agent")
	legacy.Labels = map[string]string{swarmLabel: "work", handleLabel: "legacy", boundLabel: "33"}
	inventory := &unavailableBindingInventory{bindingTerminals: bindingTerminals{"t1": first, "t2": second, "t3": legacy}}
	bindings := NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string { return "start" })
	bus := &testBus{touches: make(chan string, 3), verify: true}
	updates := make(chan Update, 1)
	d := &driver{hc: &testHC{updates: updates}, bus: bus, managed: bus, bindings: bindings, wakes: make(map[string]delivery)}
	ticks := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() { done <- d.runSession(ctx, ticks) }()
	updates <- Update{Snapshot: true, Terminals: []Terminal{first, second, legacy}}
	for pass := int32(1); pass <= 2; pass++ {
		for range 3 {
			select {
			case <-bus.touches:
			case <-ctx.Done():
				t.Fatal("driver did not finish its observations")
			}
		}
		assert.Equal(t, pass, inventory.lists.Load())
		if pass == 1 {
			ticks <- time.Now()
		}
	}
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

// TestDraftWaitDoesNotBlockOtherTerminals holds one send open like a draft in
// hc. Two terminals can submit and both keep refreshing their presence.
func TestDraftWaitDoesNotBlockOtherTerminals(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	updates := make(chan Update, 1)
	started := make(chan string, 2)
	bus := &testBus{sequences: map[string]int{"#review": 1}, touches: make(chan string, 4)}
	hc := &testHC{updates: updates, send: func(ctx context.Context, address, _ string) error {
		select {
		case started <- address:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	d := &driver{bus: bus, hc: hc, wakes: make(map[string]delivery)}
	ticks, done := make(chan time.Time), make(chan error, 1)
	go func() { done <- d.runSession(ctx, ticks) }()
	first, second := trackedTerminal(), trackedTerminal()
	first.Status = &Status{State: "idle"}
	second.Address, second.Status = "t2", &Status{State: "done"}
	second.Labels["chorus.handle"] = "builder"
	updates <- Update{Snapshot: true, Terminals: []Terminal{first, second}}
	startedTerminals := make([]string, 0, 2)
	for range 2 {
		select {
		case address := <-started:
			startedTerminals = append(startedTerminals, address)
		case <-ctx.Done():
			t.Fatal("one terminal's send blocked its sibling")
		}
	}
	assert.ElementsMatch(t, []string{"t1", "t2"}, startedTerminals)
	select {
	case ticks <- time.Now():
	case <-ctx.Done():
		t.Fatal("the send blocked the presence timer")
	}
	touches := make([]string, 0, 4)
	for range 4 {
		select {
		case target := <-bus.touches:
			touches = append(touches, target)
		case <-ctx.Done():
			t.Fatal("the send delayed a presence refresh")
		}
	}
	assert.ElementsMatch(t, []string{"review/guide", "review/builder", "review/guide", "review/builder"}, touches)
	assert.Empty(t, started, "only one send can be in flight per terminal")
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

// TestWakeReplansAfterStatusChanges queues an idle report before returning a
// refusal from a done send. The next send must use idle without a timer tick.
func TestWakeReplansAfterStatusChanges(t *testing.T) {
	for _, failure := range []error{ErrStatusChanged, ErrGuardUnsupported} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			updates, observed := make(chan Update, 2), make(chan struct{}, 2)
			guards, returnDone := make(chan string, 2), make(chan struct{})
			bus := &testBus{sequences: map[string]int{"#review": 1}, touches: make(chan string, 2)}
			hc := &testHC{updates: updates, observed: observed, send: func(ctx context.Context, _, guard string) error {
				select {
				case guards <- guard:
				case <-ctx.Done():
					return ctx.Err()
				}
				if guard == "done" {
					select {
					case <-returnDone:
						return failure
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}}
			d := &driver{bus: bus, hc: hc, wakes: make(map[string]delivery)}
			done := make(chan error, 1)
			go func() { done <- d.runSession(ctx, nil) }()
			term := trackedTerminal()
			term.Status = &Status{State: "done"}
			updates <- Update{Snapshot: true, Terminals: []Terminal{term}}
			receiveObserved(t, ctx, observed)
			require.Equal(t, "done", receiveGuard(t, ctx, guards))
			term.Status = &Status{State: "idle"}
			updates <- Update{Terminals: []Terminal{term}}
			receiveObserved(t, ctx, observed)
			close(returnDone)
			assert.Equal(t, "idle", receiveGuard(t, ctx, guards))
			cancel()
			assert.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

// TestWakeStateAcrossReconnect checks both the lost session's pending outcome
// and the first replacement snapshot's terminal identity.
func TestWakeStateAcrossReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	updates, started := make(chan Update, 1), make(chan string, 1)
	bus := &testBus{sequences: map[string]int{"#review": 2}, touches: make(chan string, 2)}
	hc := &testHC{updates: updates, send: func(ctx context.Context, _, guard string) error {
		select {
		case started <- guard:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ErrWakeNotSubmitted
	}}
	term := trackedTerminal()
	term.Status = &Status{State: "idle"}
	previous := delivery{owner: terminalIdentity(term), turn: 1, sequences: map[string]int{"#review": 1}}
	d := &driver{bus: bus, hc: hc, wakes: map[string]delivery{term.Address: previous}}
	done := make(chan error, 1)
	go func() { done <- d.runSession(ctx, nil) }()
	updates <- Update{Snapshot: true, Terminals: []Terminal{term}}
	require.Equal(t, "idle", receiveGuard(t, ctx, started))
	close(updates)
	select {
	case err := <-done:
		assert.ErrorIs(t, err, io.EOF)
	case <-ctx.Done():
		t.Fatal("session did not finish the unsubmitted wake")
	}
	assert.Equal(t, previous, d.wakes[term.Address])
	newPID := *term.PID + 1
	term.PID = &newPID
	d.applyUpdate(ctx, map[string]Terminal{}, Update{Snapshot: true, Terminals: []Terminal{term}})
	assert.NotContains(t, d.wakes, term.Address)
}

// receiveObserved waits for a test update to enter the session loop.
func receiveObserved(t *testing.T, ctx context.Context, observed <-chan struct{}) {
	t.Helper()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("terminal update did not reach the driver")
	}
}

// receiveGuard reads the exact status that the driver passes to hc.
func receiveGuard(t *testing.T, ctx context.Context, guards <-chan string) string {
	t.Helper()
	select {
	case guard := <-guards:
		return guard
	case <-ctx.Done():
		t.Fatal("the driver did not send the wake")
		return ""
	}
}

// TestRoleRunning protects the shared login-shell predicate.
func TestRoleRunning(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{"unreported", nil, true},
		{"login shell", []string{"-/bin/zsh"}, false},
		{"environment shell", []string{"/opt/bin/myshell", "-l"}, false},
		{"shell command", []string{"/bin/zsh", "-lic", "exec codex"}, true},
		{"second shell flag", []string{"bash", "-l", "-c", "exec codex"}, true},
		{"long flag", []string{"bash", "--norc"}, false},
		{"agent", []string{"codex"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := Terminal{State: "live", Foreground: &Foreground{Argv: tc.argv}}
			assert.Equal(t, tc.want, roleRunning(term, "myshell"))
			term.State = "finished"
			assert.False(t, roleRunning(term, "myshell"))
		})
	}
}

// trackedTerminal is a local, labeled agent with a running process.
func trackedTerminal() Terminal {
	pid := 100
	return Terminal{
		Address: "t1", PID: &pid, State: "live", Turn: 2,
		Labels: map[string]string{"chorus.swarm": "review", "chorus.handle": "guide"},
	}
}

// testHC supplies terminal facts and records guarded sends.
type testHC struct {
	updates  chan Update
	observed chan struct{}
	sendErr  error
	guards   []string
	text     string
	address  string
	send     func(context.Context, string, string) error
}

func (hc *testHC) Subscribe(ctx context.Context, emit func(Update)) error {
	for {
		select {
		case update, ok := <-hc.updates:
			if !ok {
				return io.EOF
			}
			emit(update)
			if hc.observed != nil {
				select {
				case hc.observed <- struct{}{}:
				case <-ctx.Done():
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (hc *testHC) Send(ctx context.Context, address, guard, text string) error {
	if hc.send != nil {
		return hc.send(ctx, address, guard)
	}
	hc.guards = append(hc.guards, guard)
	hc.address, hc.text = address, text
	return hc.sendErr
}

// testBus exposes one recipient's wake sequence and observes presence updates.
type testBus struct {
	sequences map[string]int
	touches   chan string
	// verify models a saved registration that has expired before the touch.
	verify bool
}

func (b *testBus) TouchAgent(ctx context.Context, swarm, handle string) error {
	return b.TouchManagedAgent(ctx, swarm, handle, nil)
}

func (b *testBus) TouchManagedAgent(ctx context.Context, swarm, handle string, check TerminalPresenceCheck) error {
	var err error
	if b.verify && check != nil {
		_, err = check(ctx, swarm, handle)
	}
	select {
	case b.touches <- swarm + "/" + handle:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unavailableBindingInventory counts requests for a Herdr list that fails.
type unavailableBindingInventory struct {
	bindingTerminals
	lists atomic.Int32
}

// orphanLookup observes the work that reached the driver before a label read.
type orphanLookup struct {
	refreshed int
	wait      time.Duration
}

// stalledOrphanReads stops a label lookup until its own context expires.
type stalledOrphanReads struct {
	bindingTerminals
	touches <-chan string
	entered chan<- orphanLookup
}

// retryLabelReads times out on one address a fixed number of times, then
// serves its latest labels. The driver session owns these fixture records.
type retryLabelReads struct {
	bindingTerminals
	stallAddress string
	stallsLeft   int
	lookups      []string
}

func (i *retryLabelReads) Terminal(ctx context.Context, address string) (Terminal, bool, error) {
	i.lookups = append(i.lookups, address)
	if address == i.stallAddress && i.stallsLeft > 0 {
		i.stallsLeft--
		<-ctx.Done()
		return Terminal{}, false, ctx.Err()
	}
	return i.bindingTerminals.Terminal(ctx, address)
}

func (i *stalledOrphanReads) Terminal(ctx context.Context, _ string) (Terminal, bool, error) {
	deadline, _ := ctx.Deadline()
	i.entered <- orphanLookup{refreshed: len(i.touches), wait: time.Until(deadline)}
	<-ctx.Done()
	return Terminal{}, false, ctx.Err()
}

func (i *unavailableBindingInventory) Terminals(context.Context, bool) ([]Terminal, error) {
	i.lists.Add(1)
	return nil, errors.New("Herdr temporarily unavailable")
}

func (b *testBus) AgentWakeSequences(context.Context, string, string) (map[string]int, error) {
	return b.sequences, nil
}

func (b *testBus) WatchSwarm(ctx context.Context, _ string, changed func()) error {
	changed()
	<-ctx.Done()
	return ctx.Err()
}
