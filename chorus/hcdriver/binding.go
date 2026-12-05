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

	// TerminalPresenceCheck verifies a swarm and handle at the time Chorus is
	// deciding whether to refresh its saved registration. Checks within one
	// driver pass or departure sweep share a single Herdr observation.
	TerminalPresenceCheck func(ctx context.Context, swarm, handle string) (bool, error)

	// Bindings serializes Chorus label changes. Herdr holds the only records of
	// which terminal and process are assigned to a participant.
	Bindings struct {
		// hc owns the terminal inventory and label writes.
		hc LabelClient
		// shell identifies the interactive shell to which a terminal returns.
		shell string
		// processAlive checks local process IDs reported by Herdr.
		processAlive func(int) bool
		// processIdentity identifies one lifetime of a local process for recovery.
		processIdentity func(int) string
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
	// processIdentityLabel ties the bound PID to its original process.
	processIdentityLabel = "chorus.process-start"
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
// process checks refer to PIDs on the Herdr core's local machine. Identity
// returns an empty string when the system cannot verify a process lifetime.
func NewBindings(
	hc LabelClient, shell string, processAlive func(int) bool, processIdentity func(int) string,
) *Bindings {
	return &Bindings{
		hc:              hc,
		shell:           shellName(shell),
		processAlive:    processAlive,
		processIdentity: processIdentity,
		changing:        make(chan struct{}, 1),
		changeTimeout:   labelChangeTimeout,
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
		// A matching request can establish the missing identity of a PID-only
		// binding. A child in the foreground cannot attest to its parent.
		if pid := boundPID(term); pid > 0 && boundProcessIdentity(term) == "" &&
			term.Foreground != nil && term.Foreground.PID == pid {
			if identity := b.processLabel(pid); identity != "" {
				return b.hc.SetLabels(ctx, address, map[string]string{processIdentityLabel: identity})
			}
		}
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
		handleLabel:          handle,
		boundLabel:           strconv.Itoa(term.Foreground.PID),
		processIdentityLabel: b.processLabel(term.Foreground.PID),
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

// ManagedTerminalCheck returns the check used for one sweep or driver pass.
// Its first call reads Herdr's labels. Each call checks that exactly one
// matching pane was live and that the original process still owns its PID.
// A failed read is returned once so the pass can report it and continue.
func (b *Bindings) ManagedTerminalCheck() TerminalPresenceCheck {
	var observed bool
	var check func(string, string) bool
	return func(ctx context.Context, swarm, handle string) (bool, error) {
		if !observed {
			observed = true
			var err error
			check, err = b.observeManagedTerminals(ctx)
			if err != nil {
				return false, err
			}
		}
		return check != nil && check(swarm, handle), nil
	}
}

// observeManagedTerminals bounds the shared Herdr read. Each match is checked
// against the OS again when a caller is ready to refresh its registration.
func (b *Bindings) observeManagedTerminals(ctx context.Context) (func(swarm, handle string) bool, error) {
	ctx, cancel := context.WithTimeout(ctx, b.changeTimeout)
	defer cancel()
	release, err := b.beginChange(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	terminals, err := b.hc.Terminals(ctx, false)
	if err != nil {
		return nil, err
	}
	type process struct {
		pid      int
		identity string
	}
	byHandle := make(map[[2]string]process)
	for _, term := range terminals {
		swarm, handle := term.Labels[swarmLabel], term.Labels[handleLabel]
		if !swarmName.MatchString(swarm) || !handleName.MatchString(handle) || !b.running(term) {
			continue
		}
		key := [2]string{swarm, handle}
		if _, seen := byHandle[key]; seen {
			byHandle[key] = process{}
			continue
		}
		byHandle[key] = process{pid: boundPID(term), identity: boundProcessIdentity(term)}
	}
	return func(swarm, handle string) bool {
		p := byHandle[[2]string{swarm, handle}]
		return p.pid > 0 && p.identity != "" && b.processIdentity(p.pid) == p.identity
	}, nil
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
	if strings.Contains(observed.Address, "/") {
		return nil
	}
	bound := observed.Labels[boundLabel]
	if !hasUnattachedProcessIdentity(observed) && (bound == "" || b.running(observed)) {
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
	if bound != "" && term.Labels[boundLabel] == bound &&
		labelsMatch(term, observed.Labels[swarmLabel], observed.Labels[handleLabel]) && !b.running(term) {
		return b.clear(ctx, term)
	}
	if term.Labels[boundLabel] == bound &&
		term.Labels[processIdentityLabel] == observed.Labels[processIdentityLabel] && hasUnattachedProcessIdentity(term) {
		return b.hc.SetLabels(ctx, term.Address, map[string]string{processIdentityLabel: ""})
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
	pid := boundPID(term)
	if pid <= 0 {
		return false
	}
	if identity := boundProcessIdentity(term); identity != "" {
		if current := b.processIdentity(pid); current != "" {
			return current == identity
		}
	}
	// An unavailable identity cannot prove recovery or invalidate a live PID.
	return b.processAlive(pid)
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
		handleLabel:          "",
		boundLabel:           "",
		processIdentityLabel: "",
	}
	if !strings.HasSuffix(term.Labels[boundLabel], borrowedSwarmSuffix) {
		labels[swarmLabel] = ""
	}
	return b.hc.SetLabels(ctx, term.Address, labels)
}

// boundPID returns a positive PID for a Chorus-owned label and zero otherwise.
func boundPID(term Terminal) int {
	value, _ := strings.CutSuffix(term.Labels[boundLabel], borrowedSwarmSuffix)
	pid, err := strconv.Atoi(value)
	if err != nil || pid < 1 {
		return 0
	}
	return pid
}

// processLabel identifies which bound PID the starting process belongs to.
// Older servers may change the PID and leave this label alone on rollback.
func (b *Bindings) processLabel(pid int) string {
	identity := b.processIdentity(pid)
	if identity == "" {
		return ""
	}
	return strconv.Itoa(pid) + ":" + identity
}

// boundProcessIdentity reads only evidence that belongs to the bound PID.
func boundProcessIdentity(term Terminal) string {
	pid, identity, ok := strings.Cut(term.Labels[processIdentityLabel], ":")
	if !ok || pid != strconv.Itoa(boundPID(term)) || pid == "0" {
		return ""
	}
	return identity
}

// hasUnattachedProcessIdentity finds evidence left by a different binding.
func hasUnattachedProcessIdentity(term Terminal) bool {
	return term.Labels[processIdentityLabel] != "" && boundProcessIdentity(term) == ""
}

// labelsMatch checks that a terminal's claims refer to this participant.
func labelsMatch(term Terminal, swarm, handle string) bool {
	return term.Labels[swarmLabel] == swarm && term.Labels[handleLabel] == handle
}
