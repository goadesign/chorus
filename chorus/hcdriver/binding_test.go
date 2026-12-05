package hcdriver

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bindingTerminals supplies fresh records and applies the same label updates
// as Herdr without requiring an OS process for each lifecycle case.
type bindingTerminals map[string]Terminal

// TestTerminalBindingLifecycle verifies what survives an editor, a competing
// claim, and a final leave or process exit.
func TestTerminalBindingLifecycle(t *testing.T) {
	ctx := t.Context()
	terminals := bindingTerminals{
		"t1": runningBindingTerminal("t1", 11, "agent"),
		"t2": runningBindingTerminal("t2", 22, "agent"),
		"t3": runningBindingTerminal("t3", 33, "chorus"),
		"t4": runningBindingTerminal("t4", 44, "zsh"),
	}
	alive := map[int]bool{11: true, 22: true, 33: true, 44: true, 55: true}
	bind := NewBindings(terminals, "zsh", func(pid int) bool { return alive[pid] })

	require.NoError(t, bind.Bind(ctx, "t1", "work", "api"))
	assert.Equal(t, "work", terminals["t1"].Labels[swarmLabel])
	assert.Equal(t, "api", terminals["t1"].Labels[handleLabel])
	assert.Equal(t, "11", terminals["t1"].Labels[boundLabel])
	require.NoError(t, bind.Bind(ctx, "t1", "work", "api-helper"))
	assert.Equal(t, "api", terminals["t1"].Labels[handleLabel], "a second handle cannot replace the running owner")
	require.NoError(t, bind.Release(ctx, "work", "api-helper"))
	assert.Equal(t, "11", terminals["t1"].Labels[boundLabel], "the second handle's leave preserves the owner's binding")
	err := bind.Bind(ctx, "t2", "work", "api")
	require.ErrorIs(t, err, ErrHandleBound)
	assert.Equal(t, `handle in use: @api is already bound to terminal t1 in swarm "work"; choose a distinct handle (do not call leave on @api)`, err.Error())
	assert.Empty(t, terminals["t2"].Labels)

	// A concurrent editor does not replace the agent already associated with
	// the terminal. A dead agent still loses its claim while the editor lives.
	withEditor := terminals["t1"]
	withEditor.Foreground = &Foreground{PID: 55, Argv: []string{"vim"}}
	terminals["t1"] = withEditor
	require.NoError(t, bind.prune(ctx, withEditor))
	assert.Equal(t, "11", terminals["t1"].Labels[boundLabel])
	delete(alive, 11)
	require.NoError(t, bind.prune(ctx, withEditor))
	assert.Empty(t, terminals["t1"].Labels)
	require.NoError(t, bind.Bind(ctx, "t2", "work", "api"))
	require.NoError(t, bind.Release(ctx, "work", "api"))
	assert.Empty(t, terminals["t2"].Labels)

	require.NoError(t, bind.Bind(ctx, "t3", "work", "manual"))
	require.NoError(t, bind.Bind(ctx, "t4", "work", "idle"))
	assert.Empty(t, terminals["t3"].Labels)
	assert.Empty(t, terminals["t4"].Labels)
}

// TestLauncherLabelsRemainOwnedByHerdr verifies that Chorus can recognize a
// launcher's binding without making those labels its own.
func TestLauncherLabelsRemainOwnedByHerdr(t *testing.T) {
	term := runningBindingTerminal("t1", 11, "agent")
	term.Labels = map[string]string{swarmLabel: "work", handleLabel: "api"}
	terminals := bindingTerminals{"t1": term}
	bind := NewBindings(terminals, "zsh", func(int) bool { return true })
	ctx := t.Context()
	require.NoError(t, bind.Bind(ctx, "t1", "work", "api"))
	require.NoError(t, bind.Bind(ctx, "t1", "work", "other"))
	require.NoError(t, bind.Release(ctx, "work", "api"))
	assert.Equal(t, term.Labels, terminals["t1"].Labels)
}

// TestLauncherSwarmAcceptsAJoin verifies that a pane opened without a roster
// gains a handle when it joins and retains the launcher's labels afterward.
func TestLauncherSwarmAcceptsAJoin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		swarm  string
		labels bool
		prune  bool
	}{
		{name: "release after leave", swarm: "work", labels: true},
		{name: "prune after exit", swarm: "work", labels: true, prune: true},
		{name: "different swarm", swarm: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			term := runningBindingTerminal("t1", 11, "agent")
			term.Labels = map[string]string{swarmLabel: "work", "chorus.project": "/work"}
			terminals := bindingTerminals{"t1": term}
			alive := true
			bindings := NewBindings(terminals, "zsh", func(int) bool { return alive })
			require.NoError(t, bindings.Bind(ctx, "t1", tc.swarm, "api"))
			bound := terminals["t1"]
			if tc.labels {
				assert.Equal(t, "api", bound.Labels[handleLabel])
				assert.NotEmpty(t, bound.Labels[boundLabel])
				assert.True(t, bindings.running(bound))
				require.NoError(t, bindings.Bind(ctx, "t1", "other", "api"))
				assert.Equal(t, bound.Labels, terminals["t1"].Labels, "a launcher-owned swarm label is fixed")
			} else {
				assert.Equal(t, term.Labels, bound.Labels)
			}
			if tc.prune {
				alive = false
				require.NoError(t, bindings.prune(ctx, bound))
			} else {
				require.NoError(t, bindings.Release(ctx, tc.swarm, "api"))
			}
			assert.Equal(t, term.Labels, terminals["t1"].Labels)
		})
	}
}

// runningBindingTerminal models a local program in the foreground.
func runningBindingTerminal(address string, pid int, program string) Terminal {
	return Terminal{
		Address:    address,
		State:      "live",
		PID:        &pid,
		Foreground: &Foreground{PID: pid, Argv: []string{program}},
	}
}

// Terminal returns the named record or an absence.
func (f bindingTerminals) Terminal(_ context.Context, address string) (Terminal, bool, error) {
	record, found := f[address]
	return record, found, nil
}

// Terminals returns all records in the fixture.
func (f bindingTerminals) Terminals(_ context.Context, _ bool) ([]Terminal, error) {
	return slices.Collect(maps.Values(f)), nil
}

// SetLabels preserves labels outside the requested update.
func (f bindingTerminals) SetLabels(_ context.Context, address string, labels map[string]string) error {
	record := f[address]
	record.Labels = maps.Clone(record.Labels)
	if record.Labels == nil {
		record.Labels = make(map[string]string)
	}
	for key, value := range labels {
		if value == "" {
			delete(record.Labels, key)
		} else {
			record.Labels[key] = value
		}
	}
	f[address] = record
	return nil
}
