// This file applies local Herdr claims to the participant they accompany.
package chorus

import (
	"context"
	"errors"
	"fmt"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/goadesign/chorus/chorus/internal/caller"
	"go.opentelemetry.io/otel/trace"
)

// terminalClaim records what Herdr verified for the terminal making the call.
type terminalClaim struct {
	// assigned identifies the launcher's exact process when one was assigned.
	assigned *hcdriver.AssignedTerminal
	// owner is the process lifetime proved by a registration claim.
	owner string
	// launchRow ties a prepared terminal to the Start that reserved its name.
	launchRow string
	// unavailable leaves a blocking watch eligible to verify its owner later.
	unavailable bool
	// labeled reports that Herdr verified the request's terminal as the
	// running owner of the labels for the request's swarm and handle.
	labeled bool
	// initialChannel is the saved choice for a verified pending launch.
	initialChannel *ChannelLifetime
	// issuedName reports whether Chorus issued this terminal's agent name.
	issuedName bool
	// firstTitle reports that Join is assigning this program its first name.
	firstTitle bool
}

// TerminalHeader identifies the claiming terminal on a loopback HTTP request.
const TerminalHeader = caller.TerminalHeader

// WithTerminalBindings enables Herdr label management on the running daemon.
// Services without a driver leave terminal labels under their current owner.
func WithTerminalBindings(bindings *hcdriver.Bindings) Option {
	return func(s *Service) {
		s.terminalBindings = bindings
	}
}

// bindTerminal asks Herdr to verify and, when allowed, label the calling
// terminal for a registration Join accepted (see Bindings.Claim). The
// caller holds the participant lease while Herdr applies labels.
func (s *Service) bindTerminal(
	ctx context.Context, swarm, handle string, verifyProgram bool,
) (terminalClaim, error) {
	proof, err := s.claimTerminal(ctx, func(ctx context.Context, address string) (terminalClaim, error) {
		claimRegistration := s.terminalBindings.ClaimRegistration
		if verifyProgram {
			claimRegistration = s.terminalBindings.ClaimVerifiedRegistration
		}
		claim, err := claimRegistration(ctx, address, swarm, handle)
		return terminalClaim{assigned: claim.Assigned, labeled: claim.Labeled, owner: claim.Owner, launchRow: claim.LaunchRow}, err
	})
	if err == nil && verifyProgram && proof.owner == "" {
		return terminalClaim{}, terminalOwnerCheckError{cause: errors.New("the terminal did not verify the calling program")}
	}
	return proof, err
}

// bindCallingTerminal is bindTerminal for any other call, which is refused
// when the calling terminal's program registered handle in another swarm
// (see Bindings.ClaimCall).
func (s *Service) bindCallingTerminal(
	ctx context.Context, swarm, handle string,
) (terminalClaim, error) {
	return s.claimTerminal(ctx, func(ctx context.Context, address string) (terminalClaim, error) {
		assigned, labeled, err := s.terminalBindings.ClaimCall(ctx, address, swarm, handle)
		return terminalClaim{assigned: assigned, labeled: labeled}, err
	})
}

// bindWatchTerminal verifies and binds the calling terminal for a native idle
// watch, returning the verified owner identity. Refusals from verify or Herdr
// leave terminal labels unchanged; transient Herdr failures report
// errClaimUnverified so the watch can retry until Herdr recovers.
func (s *Service) bindWatchTerminal(
	ctx context.Context, swarm, handle string, verify func(owner string) error,
) (string, error) {
	address := caller.Terminal(ctx)
	if s.terminalBindings == nil {
		return "", caller.Refused(handle)
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.bind")
	claim, err := s.terminalBindings.ClaimWatch(ctx, address, swarm, handle, verify)
	if err != nil {
		if errors.Is(err, errInvalidCallerState) {
			span.End()
			return "", err
		}
		if refusal := finishTerminalClaim(span, err); refusal != nil {
			return "", refusal
		}
		return "", fmt.Errorf("%w: %w: verify the managed Chorus terminal: %w",
			errInvalidCallerState, errClaimUnverified, err)
	}
	span.End()
	if !claim.Labeled || claim.Owner == "" {
		return "", caller.Refused(handle)
	}
	return claim.Owner, nil
}

// claimTerminal runs the Herdr claim for the request's terminal and turns its
// refusals into caller errors. Ordinary callers can continue when Herdr is unavailable.
func (s *Service) claimTerminal(
	ctx context.Context, claim func(ctx context.Context, address string) (terminalClaim, error),
) (terminalClaim, error) {
	address := caller.Terminal(ctx)
	if s.terminalBindings == nil || address == "" {
		return terminalClaim{}, nil
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.bind")
	proof, err := claim(ctx, address)
	if refusal := finishTerminalClaim(span, err); refusal != nil {
		return terminalClaim{}, refusal
	}
	if err != nil {
		return terminalClaim{unavailable: true}, nil
	}
	return proof, nil
}

// checkTerminalLeave protects the live terminal's subscription from another
// terminal using the same handle. The caller holds the handle lease.
func (s *Service) checkTerminalLeave(ctx context.Context, swarm, handle string) error {
	address := caller.Terminal(ctx)
	if s.terminalBindings == nil || address == "" {
		return nil
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.check_leave")
	return finishTerminalClaim(span, s.terminalBindings.CheckLeave(ctx, address, swarm, handle))
}

// ownerIdentity asks Herdr which program owns the labels for swarm and handle
// in the terminal at address. Herdr failures are recorded on the span and
// returned.
func (s *Service) ownerIdentity(ctx context.Context, address, swarm, handle string) (string, bool, error) {
	if s.terminalBindings == nil {
		return "", false, errTerminalBindingsUnavailable
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.owner_identity")
	owner, matched, err := s.terminalBindings.OwnerIdentity(ctx, address, swarm, handle)
	finishSpan(span, err)
	return owner, matched, err
}

// errTerminalBindingsUnavailable distinguishes a replica that cannot examine
// the running Herdr program from one that confirmed it ended.
var errTerminalBindingsUnavailable = errors.New("Herdr terminal bindings are unavailable")

// releaseTerminal cleans up daemon-made bindings after a final departure is
// saved. The caller still holds the handle lease, so a rejoin has to wait for
// the cleanup attempt. A Herdr failure cannot undo the departure.
func (s *Service) releaseTerminal(ctx context.Context, swarm, handle string) {
	if s.terminalBindings == nil {
		return
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.release_binding")
	finishSpan(span, s.terminalBindings.Release(ctx, swarm, handle))
}

// finishTerminalClaim reports confirmed invalid claims to the caller and
// records Herdr failures on the operation span.
func finishTerminalClaim(span trace.Span, err error) error {
	if errors.Is(err, hcdriver.ErrHandleBound) || errors.Is(err, hcdriver.ErrAssignedIdentity) ||
		errors.Is(err, hcdriver.ErrSwarmChanged) {
		span.End()
		return fmt.Errorf("%w: %w", errInvalidCallerState, err)
	}
	finishSpan(span, err)
	return nil
}
