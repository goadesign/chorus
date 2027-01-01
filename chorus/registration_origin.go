// This file binds the current conversation and terminal to the saved registration.
package chorus

import (
	"context"
	"fmt"

	"github.com/goadesign/chorus/chorus/internal/caller"
)

type (
	// terminalOwnerCheckError reports an unavailable ownership check at a
	// registration boundary. The caller still lacks proof to proceed.
	terminalOwnerCheckError struct {
		// cause describes the Herdr operation that could not finish.
		cause error
	}
)

// correlatesConversation reports that a plain request can race native activation or
// is already subject to a native registration's stricter read contract.
func (o *registrationOrigin) correlatesConversation() bool {
	return o != nil && (o.ThreadID != "" || o.NativeWake)
}

// checkThread checks the conversation from a tool call or wake request.
// Only native wake requires a thread on every call. A saved owner identifies
// the original program. Join checks whether that program still runs.
func (r *agentRecord) checkThread(handle, thread string) error {
	o := r.Origin
	if o == nil || thread == "" && !o.NativeWake {
		return nil
	}
	if thread != "" && thread == o.ThreadID {
		return nil
	}
	switch {
	case o.AssignedLaunch || !r.IssuedName && o.Owner != "" && o.ThreadID != "":
		return o.programMismatch(handle)
	case o.NativeWake || r.IssuedName:
		return caller.Refused(handle)
	default:
		return caller.JoinRequired(handle)
	}
}

// programMismatch explains how to recover a name tied to a verified program.
// A dashboard launch always needs the original program. For other launches,
// Join can recover an issued name only from the conversation that received it.
func (o *registrationOrigin) programMismatch(handle string) error {
	if o.AssignedLaunch {
		return caller.LaunchRequired(handle)
	}
	return caller.RejoinAfterStop(handle)
}

// prepareRegistrationOrigin allows Join to take over a plain
// registration from another local conversation. A live managed owner still requires
// the same terminal. A native owner can be replaced only after its verified
// process stops or it releases the handle. The caller holds the registration
// lease before binding Herdr and gives a replacement a fresh registration ID.
func (s *Service) prepareRegistrationOrigin(
	ctx context.Context, sw *swarmHandle, handle string, record *agentRecord, registered bool,
) (bool, error) {
	thread := caller.Thread(ctx)
	if record.Origin != nil && record.Origin.AssignedLaunch && (registered || record.InitialChannel != nil) {
		if err := s.checkLaunchedTerminal(ctx, sw.name, handle, record.Origin); err != nil {
			return false, err
		}
		if !registered {
			record.Origin.ThreadID = thread
		}
		return false, record.checkThread(handle, thread)
	}
	if !registered || record.Origin == nil {
		record.Origin = &registrationOrigin{ThreadID: thread}
		return false, nil
	}
	origin := record.Origin
	changesThread := thread != "" && thread != origin.ThreadID
	if origin.Owner != "" {
		if !caller.Local(ctx) {
			return false, caller.Refused(handle)
		}
		owner, err := s.managedOriginOwner(ctx, sw, handle, origin.Terminal)
		if err != nil {
			return false, err
		}
		if owner != origin.Owner {
			if record.IssuedName && origin.ThreadID != thread {
				return false, caller.Refused(handle)
			}
			stopped, err := s.terminalBindings.ProgramStopped(origin.Owner)
			if err != nil {
				return false, terminalOwnerCheckError{cause: err}
			}
			if !stopped {
				return false, caller.Refused(handle)
			}
			record.Origin = &registrationOrigin{ThreadID: thread}
			return true, nil
		}
		if (origin.NativeWake || changesThread || record.IssuedName) && caller.Terminal(ctx) != origin.Terminal {
			return false, caller.Refused(handle)
		}
		if changesThread && origin.ThreadID != "" {
			return false, caller.TerminalAlreadyJoined(handle)
		}
		if origin.NativeWake {
			return false, record.checkThread(handle, thread)
		}
		if record.IssuedName {
			return false, nil
		}
	}
	// Without terminal proof, preserve the exact conversation that received
	// an issued name. Explicit legacy names still permit ordinary rejoining.
	if record.IssuedName {
		if origin.ThreadID != "" && origin.ThreadID != thread {
			return false, caller.Refused(handle)
		}
		if origin.NativeWake {
			return false, s.checkRegistrationOrigin(ctx, sw, handle, record)
		}
		return false, nil
	}
	if !origin.NativeWake && changesThread {
		record.Origin = &registrationOrigin{ThreadID: thread}
		return true, nil
	}
	return false, s.checkRegistrationOrigin(ctx, sw, handle, record)
}

// rememberOriginTerminal stores the original terminal and its verified program
// for a local conversation or a terminal that joined with an assigned name.
func rememberOriginTerminal(ctx context.Context, origin *registrationOrigin, owner string, issued bool) {
	address := caller.Terminal(ctx)
	if origin == nil || (origin.ThreadID == "" && (!issued || owner == "")) || origin.ThreadID != caller.Thread(ctx) ||
		origin.NativeWake || origin.Owner != "" || address == "" ||
		origin.Terminal != "" && origin.Terminal != address {
		return
	}
	origin.Terminal = address
	origin.Owner = owner
}

// checkRegistrationOrigin verifies the thread and, for a managed native
// registration, the terminal program that enabled its watch.
func (s *Service) checkRegistrationOrigin(
	ctx context.Context, sw *swarmHandle, handle string, record *agentRecord,
) error {
	if err := record.checkThread(handle, caller.Thread(ctx)); err != nil {
		return err
	}
	origin := record.Origin
	if origin != nil && origin.AssignedLaunch {
		return s.checkLaunchedTerminal(ctx, sw.name, handle, origin)
	}
	if origin == nil || !origin.NativeWake {
		return nil
	}
	return s.checkNativeTerminal(ctx, sw, handle, origin)
}

// checkNativeTerminal rejects a watch or tool call when its managed program
// no longer owns the same terminal. A manual local registration has no Herdr
// program to check.
func (s *Service) checkNativeTerminal(
	ctx context.Context, sw *swarmHandle, handle string, origin *registrationOrigin,
) error {
	if origin.Terminal != "" && caller.Terminal(ctx) != origin.Terminal {
		return origin.programMismatch(handle)
	}
	return s.checkNativeTerminalOwner(ctx, sw, handle, origin)
}

// checkNativeTerminalOwner verifies that the managed terminal still runs the
// registered program. Local registrations without a managed terminal need no check.
func (s *Service) checkNativeTerminalOwner(
	ctx context.Context, sw *swarmHandle, handle string, origin *registrationOrigin,
) error {
	if origin.Terminal == "" {
		return nil
	}
	owner, err := s.managedOriginOwner(ctx, sw, handle, origin.Terminal)
	if err != nil {
		return err
	}
	if owner != origin.Owner {
		return origin.programMismatch(handle)
	}
	return nil
}

// managedOriginOwner distinguishes a stopped terminal from one Chorus cannot
// verify. Only a definitive ownership change permits automatic reclaim.
func (s *Service) managedOriginOwner(ctx context.Context, sw *swarmHandle, handle, address string) (string, error) {
	if s.terminalBindings == nil {
		return "", fmt.Errorf("%w: cannot verify the managed Chorus terminal", errInvalidCallerState)
	}
	owner, _, err := s.ownerIdentity(ctx, address, sw.name, handle)
	if err != nil {
		return "", terminalOwnerCheckError{cause: err}
	}
	return owner, nil
}

// enableNativeOrigin opts a local registration into automatic wake. The
// matching thread comes from an earlier Join and cannot be created or
// changed by the watch. The caller holds the registration lease.
func (s *Service) enableNativeOrigin(ctx context.Context, sw *swarmHandle, handle, threadID string) (string, error) {
	for {
		record, raw, err := nativeOriginRecord(ctx, sw, handle, threadID)
		if err != nil {
			return "", err
		}
		origin := *record.Origin
		address := caller.Terminal(ctx)
		if origin.Terminal != "" && origin.Owner == "" && (address == "" || address == origin.Terminal) {
			return "", caller.UnverifiedOwner(handle)
		}
		claimCtx, match := caller.VerifyWatchTerminal(
			ctx, record.Origin.Terminal, record.Origin.Owner, s.watchProcessMatches,
		)
		if match != caller.ProcessMatched {
			process := caller.WatchProcess(ctx)
			if caller.Terminal(ctx) == "" && process == "" {
				return "", caller.Refused(handle)
			}
			if match == caller.ProcessDifferentTerminal {
				return "", caller.DifferentTerminal(handle)
			}
			return "", caller.OutsideTerminal(handle, threadID)
		}
		address = caller.Terminal(claimCtx)
		if record.Origin.NativeWake {
			if err := s.checkNativeTerminalOwner(claimCtx, sw, handle, record.Origin); err != nil {
				return "", err
			}
			return record.RegistrationID, nil
		}
		origin.NativeWake = true
		if address != "" {
			process := caller.WatchProcess(ctx)
			owner, err := s.bindWatchTerminal(claimCtx, sw.name, handle, func(candidate string) error {
				if candidate == "" || origin.Owner != "" && origin.Owner != candidate {
					return caller.Refused(handle)
				}
				if process != "" && s.watchProcessMatches != nil {
					switch s.watchProcessMatches(process, candidate) {
					case caller.ProcessMatched:
					case caller.ProcessDifferentTerminal:
						return caller.DifferentTerminal(handle)
					default:
						return caller.OutsideTerminal(handle, threadID)
					}
				}
				return nil
			})
			if err != nil {
				return "", err
			}
			origin.Terminal, origin.Owner = address, owner
		}
		record.Origin = &origin
		_, _, updated, err := sw.updatePresence(ctx, handle, raw, record)
		if err != nil {
			return "", err
		}
		if updated {
			return record.RegistrationID, nil
		}
	}
}

// verifyNativeOrigin checks the opted-in registration before granting a wake.
// The caller holds the registration lease and compares the ID to the one
// captured when its wait began.
func (s *Service) verifyNativeOrigin(ctx context.Context, sw *swarmHandle, handle, threadID string) (string, error) {
	record, _, err := nativeOriginRecord(ctx, sw, handle, threadID)
	if err != nil {
		return "", err
	}
	if !record.Origin.NativeWake {
		return "", caller.Refused(handle)
	}
	claimCtx, match := caller.VerifyWatchTerminal(
		ctx, record.Origin.Terminal, record.Origin.Owner, s.watchProcessMatches,
	)
	if match != caller.ProcessMatched {
		return "", caller.Refused(handle)
	}
	if err := s.checkNativeTerminal(claimCtx, sw, handle, record.Origin); err != nil {
		return "", err
	}
	return record.RegistrationID, nil
}

// nativeOriginRecord selects the exact local registration eligible to opt in
// or receive a native grant. It never establishes a thread binding.
func nativeOriginRecord(ctx context.Context, sw *swarmHandle, handle, threadID string) (agentRecord, string, error) {
	if !caller.Local(ctx) || !caller.CanonicalThreadID(threadID) {
		return agentRecord{}, "", caller.Refused(handle)
	}
	bound, err := agentBinding(ctx, sw.rdb, handle)
	if err != nil {
		return agentRecord{}, "", err
	}
	if bound != sw.name {
		return agentRecord{}, "", caller.Refused(handle)
	}
	if err := sw.state.Sync(ctx); err != nil {
		return agentRecord{}, "", err
	}
	raw, _ := sw.state.Get(agentMapKey(handle))
	record, valid := parseAgentRecord(raw)
	if !valid || record.ended() || record.RegistrationID == "" || record.Origin == nil {
		return agentRecord{}, "", caller.JoinRequired(handle)
	}
	if err := record.checkThread(handle, threadID); err != nil {
		return agentRecord{}, "", err
	}
	return record, raw, nil
}

// Error explains what happened to the caller without implying a wrong terminal.
func (e terminalOwnerCheckError) Error() string {
	return fmt.Sprintf("%s: %v", errClaimUnverified, e.cause)
}

// Unwrap keeps the caller refusal, the retry signal, and the original cause.
func (e terminalOwnerCheckError) Unwrap() []error {
	return []error{errInvalidCallerState, errClaimUnverified, e.cause}
}
