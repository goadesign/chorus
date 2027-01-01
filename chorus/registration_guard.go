// This file rechecks the current registration before saving a message or reading position.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/goadesign/chorus/chorus/internal/caller"
)

// resolvedTerminalAgent pairs a live registration with what Chorus verified
// for this request. A handle may have a labeled terminal while this request
// comes from a different session.
type resolvedTerminalAgent struct {
	swarm *swarmHandle
	// watch identifies a blocking caller whose terminal this request can verify.
	watch *watchProgram
	// commit saves the request's read positions only while the registration
	// and any terminal or thread restrictions still hold. Watch requests do
	// not save read positions.
	commit commitGuard
	// advanceOwnSend preserves the caught-up cursor shortcut for a plain
	// sender. Sends with a verified origin save positions through their drain.
	advanceOwnSend bool
}

// watchProgram holds the local terminal identity for one blocking request.
// When Herdr is temporarily unreachable, the wait can discover its owner later.
type watchProgram struct {
	// bound is the exact assigned program and is concurrently read by replacements.
	bound atomic.Pointer[hcdriver.AssignedTerminal]
	// retry is used only by the waiting request while a claim is unverified.
	retry func(context.Context) (*hcdriver.AssignedTerminal, bool, error)
}

// errReadRegistrationChanged tells a caller to recover unread messages from
// the session now registered for the handle.
var errReadRegistrationChanged = errors.New("the original registration ended or changed")

// resolveTerminalAgent uses the ordinary lookup for unclaimed requests. A
// terminal claim holds the handle lease through validation and binding, so a
// reader cannot put labels back after the participant has left.
func (s *Service) resolveTerminalAgent(
	ctx context.Context, handle string, blocking bool,
) (resolvedTerminalAgent, error) {
	return s.resolveTerminalCaller(ctx, handle, blocking, nil)
}

// resolveTerminalReader captures the registration and any terminal proof for
// Read and Send. Ordinary readers can still refresh presence without waiting
// for the registration lease. Watch collection only announces messages.
func (s *Service) resolveTerminalReader(
	ctx context.Context, handle string, blocking bool,
) (resolvedTerminalAgent, error) {
	return s.resolveTerminalCaller(ctx, handle, blocking, s.verifiedClaimGuard)
}

// resolveTerminalCaller resolves the registration and obtains the terminal
// claim. A caller that saves read positions captures its commit proof before
// the lease is released.
func (s *Service) resolveTerminalCaller(
	ctx context.Context, handle string, blocking bool,
	capture func(context.Context, *swarmHandle, string, terminalClaim) commitGuard,
) (resolvedTerminalAgent, error) {
	if (s.terminalBindings == nil || caller.Terminal(ctx) == "") &&
		(capture == nil || caller.Thread(ctx) == "") {
		sw, err := s.resolveMCPAgentSwarm(ctx, handle)
		if err != nil || capture == nil {
			return resolvedTerminalAgent{swarm: sw}, err
		}
		// Let an ordinary reader resume presence while expiry is deciding
		// whether it won the conditional write. Hold the lease at commit,
		// when the registration may already belong to a different caller.
		raw, _ := sw.state.Get(agentMapKey(handle))
		record, valid := parseAgentRecord(raw)
		if !valid || record.ended() {
			return resolvedTerminalAgent{}, terminalRegistrationEnded(sw.name, handle)
		}
		if !record.Origin.correlatesConversation() {
			return resolvedTerminalAgent{
				swarm:          sw,
				commit:         s.claimedCommit(sw, "", handle, "", record.RegistrationID),
				advanceOwnSend: true,
			}, nil
		}
	}
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return resolvedTerminalAgent{}, err
	}
	defer release()
	sw, err := s.resolveMCPAgentSwarm(ctx, handle)
	if err != nil {
		return resolvedTerminalAgent{}, err
	}
	var origin *registrationOrigin
	if capture != nil {
		raw, _ := sw.state.Get(agentMapKey(handle))
		record, _ := parseAgentRecord(raw)
		origin = record.Origin
		if err := s.checkRegistrationOrigin(ctx, sw, handle, &record); err != nil {
			return resolvedTerminalAgent{}, err
		}
	}
	claim, err := s.bindCallingTerminal(ctx, sw.name, handle)
	if err != nil {
		return resolvedTerminalAgent{}, err
	}
	resolved := resolvedTerminalAgent{swarm: sw}
	if capture != nil {
		resolved.commit = capture(ctx, sw, handle, claim)
		resolved.advanceOwnSend = !claim.labeled && caller.Thread(ctx) == "" && !origin.correlatesConversation()
	}
	if !blocking || claim.assigned == nil && !claim.unavailable {
		return resolved, nil
	}
	resolved.watch = &watchProgram{}
	if claim.assigned != nil {
		resolved.watch.bound.Store(claim.assigned)
	} else {
		resolved.watch.retry = func(ctx context.Context) (*hcdriver.AssignedTerminal, bool, error) {
			return s.retryWatchProgram(ctx, sw, handle)
		}
	}
	return resolved, nil
}

// retryWatchProgram checks Herdr again on the presence heartbeat. It cannot
// bind a terminal for a registration that left or moved to another swarm.
func (s *Service) retryWatchProgram(
	ctx context.Context, swarm *swarmHandle, handle string,
) (*hcdriver.AssignedTerminal, bool, error) {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return nil, false, err
	}
	defer release()
	current, err := s.resolveMCPAgentSwarm(ctx, handle)
	if err != nil {
		return nil, false, err
	}
	if current.name != swarm.name {
		return nil, false, errWatchProgramEnded
	}
	claim, err := s.bindCallingTerminal(ctx, swarm.name, handle)
	return claim.assigned, claim.unavailable, err
}

// verifiedClaimGuard captures the existing registration and verified terminal
// program before releasing the lease. An older registration can have an
// empty identity. A replacement always receives a new identity.
// The caller holds handle's registration lease.
func (s *Service) verifiedClaimGuard(
	ctx context.Context, sw *swarmHandle, handle string, claim terminalClaim,
) commitGuard {
	address, owner := caller.Terminal(ctx), ""
	raw, _ := sw.state.Get(agentMapKey(handle))
	record, valid := parseAgentRecord(raw)
	if !valid || record.ended() {
		return unavailableReadCommit(terminalRegistrationEnded(sw.name, handle))
	}
	if claim.labeled {
		if origin := record.Origin; origin != nil && origin.NativeWake && origin.Terminal == address {
			owner = origin.Owner
		} else {
			var matched bool
			var err error
			owner, matched, err = s.ownerIdentity(ctx, address, sw.name, handle)
			if err != nil {
				return unavailableReadCommit(fmt.Errorf("%w: %w", errClaimUnverified, err))
			}
			if !matched {
				return unavailableReadCommit(terminalRegistrationEnded(sw.name, handle))
			}
		}
	}
	id := record.RegistrationID
	if id == "" && (claim.labeled || caller.Thread(ctx) != "" || record.Origin.correlatesConversation()) {
		var err error
		id, err = sw.registrationIdentity(ctx, handle)
		if err != nil {
			return unavailableReadCommit(err)
		}
	}
	return s.claimedCommit(sw, address, handle, owner, id)
}

// unavailableReadCommit reports a failed registration check without saving
// read positions or exposing the selected messages.
func unavailableReadCommit(err error) commitGuard {
	return func(context.Context, []cursorUpdate, func(context.Context) error) error {
		return fmt.Errorf("%w: %w", errReadNotDelivered, err)
	}
}

// claimedCommit guards cursor saves and publication for the registration that
// admitted the request. It holds the same lease as join and leave from the
// current ownership check through the write. Selection and waits do not
// need this lease.
func (s *Service) claimedCommit(
	sw *swarmHandle, address, handle, owner, id string,
) commitGuard {
	return func(ctx context.Context, positions []cursorUpdate, commit func(context.Context) error) error {
		ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
		if err != nil {
			return fmt.Errorf("%w: %w", errReadNotDelivered, err)
		}
		defer release()
		bound, err := agentBinding(ctx, s.rdb, handle)
		if err != nil {
			return fmt.Errorf("%w: %w", errReadNotDelivered, err)
		}
		if bound != sw.name {
			return terminalRegistrationEnded(sw.name, handle)
		}
		if err := sw.state.Sync(ctx); err != nil {
			return fmt.Errorf("%w: sync before committing read positions: %w", errReadNotDelivered, err)
		}
		raw, _ := sw.state.Get(agentMapKey(handle))
		model, _ := sw.state.Get(modelMapKey(handle))
		record, valid := parseAgentRecord(raw)
		if !valid || record.ended() || record.RegistrationID != id || isHTTPParticipant(model) {
			return terminalRegistrationEnded(sw.name, handle)
		}
		origin := record.Origin
		if err := record.checkThread(handle, caller.Thread(ctx)); err != nil {
			return fmt.Errorf("%w: %w", errReadNotDelivered, err)
		}
		native := origin != nil && origin.NativeWake
		terminalOwner := owner
		if native && origin.Terminal != "" {
			if address != origin.Terminal || owner != "" && owner != origin.Owner {
				return terminalRegistrationEnded(sw.name, handle)
			}
			terminalOwner = origin.Owner
		}
		if terminalOwner != "" {
			current, err := s.managedOriginOwner(ctx, sw, handle, address)
			if err != nil {
				return fmt.Errorf("%w: %w", errReadNotDelivered, err)
			}
			if current != terminalOwner {
				return terminalRegistrationEnded(sw.name, handle)
			}
		}
		if len(positions) > 0 {
			if err := sw.verifyReadTargets(ctx, handle, positions); err != nil {
				return fmt.Errorf("%w: %w", errReadNotDelivered, err)
			}
		}
		return commit(ctx)
	}
}

// terminalRegistrationEnded refuses the old request without directing it to
// read messages from a replacement registration.
func terminalRegistrationEnded(swarm, handle string) error {
	return fmt.Errorf("%w: %w: %w for %q in swarm %q",
		errReadNotDelivered, errInvalidCallerState, errReadRegistrationChanged, handle, swarm)
}

// verifyReadTargets checks that every selected stream and starting read
// position still belongs to the current subscription or inbox. The caller
// holds the handle lease, so a join or leave cannot change the subscription
// while these positions are checked and saved.
func (s *swarmHandle) verifyReadTargets(ctx context.Context, handle string, positions []cursorUpdate) error {
	subs, _ := s.state.GetValues(subMapKey(handle))
	for _, position := range positions {
		if strings.HasPrefix(position.target, "#") && !slices.Contains(subs, position.target) {
			return fmt.Errorf("%w: %q is no longer subscribed to %s", errInvalidCallerState, handle, position.target)
		}
		generation, _, err := s.replayTargetPosition(ctx, position.target, "0-0")
		if err != nil {
			return err
		}
		if generation != position.generation {
			return fmt.Errorf("%w: %s changed while selecting its unread messages", errInvalidCallerState, position.target)
		}
		read, _ := s.state.Get(cursorMapKey(handle, position.target))
		if parseSeq(read) != position.after {
			return fmt.Errorf("%w: %w for %s. Call read again", errInvalidCallerState, errReadPositionChanged, position.target)
		}
	}
	return nil
}
