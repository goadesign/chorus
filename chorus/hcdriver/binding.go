// This file assigns and removes Chorus labels on local Herdr terminals.
package hcdriver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type (
	// LabelClient reads Herdr's terminal records and atomically sets the given
	// labels. An empty label value removes that label.
	LabelClient interface {
		Terminal(ctx context.Context, address string) (Terminal, bool, error)
		Terminals(ctx context.Context, includeFinished bool) ([]Terminal, error)
		SetLabels(ctx context.Context, address string, labels map[string]string) error
	}

	// Bindings serializes Chorus label changes. Herdr holds the only records of
	// which terminal and process are assigned to a participant.
	Bindings struct {
		// hc owns the terminal inventory and label writes.
		hc LabelClient
		// shell identifies the interactive shell to which a terminal returns.
		shell string
		// processAlive checks local process IDs reported by Herdr.
		processAlive func(int) bool
		// changing serializes decisions so claims and cleanup cannot interleave.
		changing chan struct{}
		// changeTimeout bounds a caller's wait for the guard and the Herdr calls.
		changeTimeout time.Duration
	}
)

const (
	swarmLabel  = "chorus.swarm"
	handleLabel = "chorus.handle"
	boundLabel  = "chorus.bound"
	// borrowedSwarmSuffix follows the process ID when Chorus uses a swarm
	// label supplied by the launcher and must keep it after the agent leaves.
	borrowedSwarmSuffix = ":existing-swarm"
	// labelChangeTimeout bounds the whole decision while a Chorus caller waits.
	// A local get, list, and label exchange measured under 85 ms in total. One
	// second allows for scheduling delays and leaves time for the watch request.
	labelChangeTimeout = time.Second
)

// ErrHandleBound means another live terminal already owns this participant.
var ErrHandleBound = errors.New("handle in use")

// NewBindings creates the label owner for one running Chorus daemon. The
// process check refers to PIDs on the Herdr core's local machine.
func NewBindings(hc LabelClient, shell string, processAlive func(int) bool) *Bindings {
	return &Bindings{
		hc:            hc,
		shell:         shellName(shell),
		processAlive:  processAlive,
		changing:      make(chan struct{}, 1),
		changeTimeout: labelChangeTimeout,
	}
}

// Bind assigns a participant to a terminal with a live foreground program.
// An inherited terminal claim cannot replace a running owner. Launcher labels
// remain under the launcher's ownership. A different live terminal with the
// same participant causes an ErrHandleBound error.
func (b *Bindings) Bind(ctx context.Context, address, swarm, handle string) error {
	if strings.Contains(address, "/") {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, b.changeTimeout)
	defer cancel()
	release, err := b.beginChange(ctx)
	if err != nil {
		return err
	}
	defer release()
	term, found, err := b.hc.Terminal(ctx, address)
	if err != nil || !found {
		return err
	}
	if labelsMatch(term, swarm, handle) && b.running(term) {
		return nil
	}
	bound := term.Labels[boundLabel]
	ownerAlive := bound != "" && b.running(term)
	if !ownerAlive && !b.canBind(term) {
		return nil
	}
	_, peer, err := b.liveBinding(ctx, address, swarm, handle)
	if err != nil {
		return err
	}
	if peer != "" {
		return handleBoundError(swarm, handle, peer)
	}
	if bound == "" && term.Labels[handleLabel] != "" {
		return nil
	}
	previousSwarm := term.Labels[swarmLabel]
	keepSwarm := strings.HasSuffix(bound, borrowedSwarmSuffix) || bound == "" && previousSwarm != ""
	if keepSwarm && previousSwarm != swarm {
		return nil
	}
	if ownerAlive {
		// The same handle can register in a new swarm after its first
		// registration expires. Keep the original process ID as the owner.
		if term.Labels[handleLabel] == handle {
			return b.hc.SetLabels(ctx, address, map[string]string{swarmLabel: swarm})
		}
		return nil
	}
	labels := map[string]string{
		handleLabel: handle,
		boundLabel:  strconv.Itoa(term.Foreground.PID),
	}
	if keepSwarm {
		labels[boundLabel] += borrowedSwarmSuffix
	} else {
		labels[swarmLabel] = swarm
	}
	return b.hc.SetLabels(ctx, address, labels)
}

// CheckLeave allows a live terminal to leave for its own participant, even
// when a launcher label caused two terminals to share the registration. An
// unmatched caller is refused if a live peer owns the handle. Labels stay intact.
func (b *Bindings) CheckLeave(ctx context.Context, address, swarm, handle string) error {
	ctx, cancel := context.WithTimeout(ctx, b.changeTimeout)
	defer cancel()
	release, err := b.beginChange(ctx)
	if err != nil {
		return err
	}
	defer release()
	callerMatches, peer, err := b.liveBinding(ctx, address, swarm, handle)
	if err != nil {
		return err
	}
	if !callerMatches && peer != "" {
		return handleBoundError(swarm, handle, peer)
	}
	return nil
}

// Release removes labels Chorus owns for the departed participant, including
// when its final leave came from a different client.
func (b *Bindings) Release(ctx context.Context, swarm, handle string) error {
	ctx, cancel := context.WithTimeout(ctx, b.changeTimeout)
	defer cancel()
	release, err := b.beginChange(ctx)
	if err != nil {
		return err
	}
	defer release()
	terminals, err := b.hc.Terminals(ctx, true)
	if err != nil {
		return err
	}
	for _, term := range terminals {
		if term.Labels[boundLabel] == "" || !labelsMatch(term, swarm, handle) || strings.Contains(term.Address, "/") {
			continue
		}
		if err := b.clear(ctx, term); err != nil {
			return err
		}
	}
	return nil
}

// handleBoundError tells the caller which peer currently holds the handle.
func handleBoundError(swarm, handle, peer string) error {
	return fmt.Errorf(
		"%w: @%s is already bound to terminal %s in swarm %q; choose a distinct handle (do not call leave on @%s)",
		ErrHandleBound, handle, peer, swarm, handle,
	)
}

// liveBinding checks the caller and finds a matching peer in one Herdr snapshot.
// The caller holds the label guard and bounds the Herdr exchange.
func (b *Bindings) liveBinding(
	ctx context.Context, address, swarm, handle string,
) (callerMatches bool, peer string, err error) {
	terminals, err := b.hc.Terminals(ctx, false)
	if err != nil {
		return false, "", err
	}
	for _, term := range terminals {
		if !labelsMatch(term, swarm, handle) || !b.running(term) {
			continue
		}
		if term.Address == address {
			callerMatches = true
		} else if peer == "" {
			peer = term.Address
		}
		if callerMatches && peer != "" {
			break
		}
	}
	return callerMatches, peer, nil
}

// prune removes labels for a process that ended. It checks Herdr again after
// acquiring the label guard because an observation may predate a fresh bind.
func (b *Bindings) prune(ctx context.Context, observed Terminal) error {
	if strings.Contains(observed.Address, "/") || observed.Labels[boundLabel] == "" || b.running(observed) {
		return nil
	}
	release, err := b.beginChange(ctx)
	if err != nil {
		return err
	}
	defer release()
	term, found, err := b.hc.Terminal(ctx, observed.Address)
	if err != nil || !found {
		return err
	}
	if term.Labels[boundLabel] == observed.Labels[boundLabel] &&
		labelsMatch(term, observed.Labels[swarmLabel], observed.Labels[handleLabel]) && !b.running(term) {
		return b.clear(ctx, term)
	}
	return nil
}

// running checks both the terminal and the process that Chorus bound. An
// editor or another child can take the foreground while that process lives.
func (b *Bindings) running(term Terminal) bool {
	if strings.Contains(term.Address, "/") || term.PID == nil || !roleRunning(term, b.shell) {
		return false
	}
	bound := term.Labels[boundLabel]
	if bound == "" {
		return true
	}
	pidText, _ := strings.CutSuffix(bound, borrowedSwarmSuffix)
	pid, err := strconv.Atoi(pidText)
	return err == nil && pid > 0 && b.processAlive(pid)
}

// canBind refuses an idle terminal and a manually invoked Chorus watcher.
func (b *Bindings) canBind(term Terminal) bool {
	return !strings.Contains(term.Address, "/") && term.PID != nil && roleRunning(term, b.shell) &&
		term.Foreground != nil && term.Foreground.PID > 0 && len(term.Foreground.Argv) > 0 &&
		shellName(term.Foreground.Argv[0]) != "chorus" && b.processAlive(term.Foreground.PID)
}

// beginChange serializes read-and-write decisions and respects a caller that
// cancels while another label change is in progress.
func (b *Bindings) beginChange(ctx context.Context) (func(), error) {
	select {
	case b.changing <- struct{}{}:
		return func() { <-b.changing }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// clear removes only the labels managed by this service.
func (b *Bindings) clear(ctx context.Context, term Terminal) error {
	labels := map[string]string{
		handleLabel: "",
		boundLabel:  "",
	}
	if !strings.HasSuffix(term.Labels[boundLabel], borrowedSwarmSuffix) {
		labels[swarmLabel] = ""
	}
	return b.hc.SetLabels(ctx, term.Address, labels)
}

// labelsMatch checks that a terminal's claims refer to this participant.
func labelsMatch(term Terminal, swarm, handle string) bool {
	return term.Labels[swarmLabel] == swarm && term.Labels[handleLabel] == handle
}
