// This file carries the local Codex thread that made an MCP call to Chorus's
// registration, without making the thread a model-supplied tool argument.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	"github.com/google/uuid"
	goa "goa.design/goa/v3/pkg"
)

type (
	// localPeerContextKey records the immediate loopback peer checked by HTTP middleware.
	localPeerContextKey struct{}
	// codexThreadContextKey records the originating thread of the current MCP call.
	codexThreadContextKey struct{}
	// registrationOrigin is set on a registration created by the MCP service.
	// The origin checks outlive an individual watch, which might leave a cue
	// queued in the originating Codex thread.
	registrationOrigin struct {
		// ThreadID is empty for a registration created without local Codex metadata.
		ThreadID string `json:"thread_id,omitempty"`
		// NativeWake is set only by an explicit watch from this thread.
		NativeWake bool `json:"native_wake,omitempty"`
		// AssignedLaunch requires the owner and terminal verified by the native
		// Add agent launcher on calls for this registration.
		AssignedLaunch bool `json:"assigned_launch,omitempty"`
		// LaunchAttempt ties an issued public name to the dashboard start that
		// the local terminal was verified against before its first Join.
		LaunchAttempt string `json:"launch_attempt,omitempty"`
		// Terminal is the Herdr address supplied when this thread joined or opted in.
		Terminal string `json:"terminal,omitempty"`
		// Owner is the program identity verified for Terminal when available.
		Owner string `json:"owner,omitempty"`
	}
	// terminalOwnerCheckError reports an unavailable ownership check at a
	// registration boundary. The caller still lacks proof to proceed.
	terminalOwnerCheckError struct {
		// cause describes the Herdr operation that could not finish.
		cause error
	}
)

// errOriginChanged identifies a request that does not belong to the registered thread.
var errOriginChanged = errors.New("this Chorus registration belongs to a different thread or terminal")

// withMCPOrigin reads Codex's request metadata before the generated adapter
// decodes the tool arguments. A thread ID correlates local requests and
// never grants caller authority by itself.
func withMCPOrigin(next goa.Endpoint) goa.Endpoint {
	return func(ctx context.Context, request any) (any, error) {
		if localPeer(ctx) {
			var meta struct {
				ThreadID string `json:"threadId"`
			}
			if err := json.Unmarshal(request.(*genmcpchorus.ToolsCallPayload).Meta, &meta); err == nil &&
				canonicalThreadID(meta.ThreadID) {
				ctx = context.WithValue(ctx, codexThreadContextKey{}, meta.ThreadID)
			}
		}
		return next(ctx, request)
	}
}

// localPeer reports whether the HTTP adapter verified a loopback TCP peer.
func localPeer(ctx context.Context) bool {
	local, _ := ctx.Value(localPeerContextKey{}).(bool)
	return local
}

// requestCodexThread gives the exact local thread that made the current MCP call.
func requestCodexThread(ctx context.Context) string {
	threadID, _ := ctx.Value(codexThreadContextKey{}).(string)
	return threadID
}

// canonicalThreadID accepts only the lowercase UUID form emitted by Codex.
func canonicalThreadID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// originRefused leaves the current registration unchanged and names a safe
// recovery without exposing either thread ID.
func originRefused(handle string) error {
	return fmt.Errorf("%w: %w for %q; resume the owning Codex conversation or join with a different Chorus handle",
		errInvalidCallerState, errOriginChanged, handle)
}

// originJoinRequired tells a conversation how to take over a plain
// registration before it tries to read, send or leave again.
func originJoinRequired(handle string) error {
	return fmt.Errorf("%w: %w for %q; call Chorus join from this Codex conversation before retrying",
		errInvalidCallerState, errOriginChanged, handle)
}

// originDifferentTerminal tells the owning conversation to rerun the watch
// without allocating a separate controlling terminal.
func originDifferentTerminal(handle string) error {
	return fmt.Errorf("%w: %w for %q; if this command used a separate terminal, "+
		"rerun the same command in this Codex conversation with tty omitted or set to false",
		errInvalidCallerState, errOriginChanged, handle)
}

// originOutsideTerminal explains that the watch ran outside the registered
// Herdr terminal process (for example, inside Codex's shared background server)
// and gives the exact --no-daemon resume recovery alongside the plain-watch fallback.
func originOutsideTerminal(handle, threadID string) error {
	return fmt.Errorf("%w: %w for %q; this command ran outside the registered Herdr terminal "+
		"(for example, in Codex's shared background server). "+
		"Restart this conversation with `codex --no-daemon resume %s` and call Chorus join again, "+
		"or keep this turn active on one plain watch",
		errInvalidCallerState, errOriginChanged, handle, threadID)
}

// correlatesCodex reports that a plain request can race native activation or
// is already subject to a native registration's stricter read contract.
func (o *registrationOrigin) correlatesCodex() bool {
	return o != nil && (o.ThreadID != "" || o.NativeWake)
}

// checkThread accepts absent metadata for an ordinary registration. A local
// Codex thread must match its recorded origin, including after a new Join by
// a non-Codex client. Old records lack an origin until their next registration.
func (o *registrationOrigin) checkThread(ctx context.Context, handle string) error {
	if o == nil {
		return nil
	}
	thread := requestCodexThread(ctx)
	if o.NativeWake {
		if thread == "" || thread != o.ThreadID {
			return originRefused(handle)
		}
	} else if thread != "" && thread != o.ThreadID {
		return originJoinRequired(handle)
	}
	return nil
}

// prepareRegistrationOrigin allows Join or Who to take over a plain
// registration from another Codex thread. A live managed owner still requires
// the same terminal. A native owner can be replaced only after its verified
// process stops or it releases the handle. The caller holds the registration
// lease before binding Herdr and gives a replacement a fresh registration ID.
func (s *Service) prepareRegistrationOrigin(
	ctx context.Context, sw *swarmHandle, handle string, record *agentRecord, registered bool,
) (bool, error) {
	thread := requestCodexThread(ctx)
	if record.Origin != nil && record.Origin.AssignedLaunch && (registered || record.InitialChannel != nil) {
		if err := s.checkLaunchedTerminal(ctx, sw.name, handle, record.Origin); err != nil {
			return false, err
		}
		if !registered {
			record.Origin.ThreadID = thread
		}
		return false, record.Origin.checkThread(ctx, handle)
	}
	if !registered || record.Origin == nil {
		record.Origin = &registrationOrigin{ThreadID: thread}
		return false, nil
	}
	origin := record.Origin
	changesThread := thread != "" && thread != origin.ThreadID
	if origin.Owner != "" && localPeer(ctx) {
		owner, err := s.managedOriginOwner(ctx, sw, handle, origin.Terminal)
		if err != nil {
			return false, err
		}
		if owner != origin.Owner {
			record.Origin = &registrationOrigin{ThreadID: thread}
			return true, nil
		}
		if (origin.NativeWake || changesThread) && requestTerminal(ctx) != origin.Terminal {
			return false, originRefused(handle)
		}
		if origin.NativeWake {
			return false, origin.checkThread(ctx, handle)
		}
	}
	if !origin.NativeWake && changesThread {
		record.Origin = &registrationOrigin{ThreadID: thread}
		return true, nil
	}
	return false, s.checkRegistrationOrigin(ctx, sw, handle, origin)
}

// rememberOriginTerminal saves the initial terminal and the proof from its
// registration claim. A missing owner still permits ordinary participation.
func rememberOriginTerminal(ctx context.Context, origin *registrationOrigin, owner string) {
	address := requestTerminal(ctx)
	if origin == nil || origin.ThreadID == "" || origin.ThreadID != requestCodexThread(ctx) ||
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
	ctx context.Context, sw *swarmHandle, handle string, origin *registrationOrigin,
) error {
	if err := origin.checkThread(ctx, handle); err != nil {
		return err
	}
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
	if origin.Terminal != "" && requestTerminal(ctx) != origin.Terminal {
		return originRefused(handle)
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
		return originRefused(handle)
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

// enableNativeOrigin opts a local Codex registration into native wake. The
// matching thread comes from an earlier Join or Who and cannot be created or
// changed by the watch. The caller holds the registration lease.
func (s *Service) enableNativeOrigin(ctx context.Context, sw *swarmHandle, handle, threadID string) (string, error) {
	for {
		record, raw, err := nativeOriginRecord(ctx, sw, handle, threadID)
		if err != nil {
			return "", err
		}
		origin := *record.Origin
		address := requestTerminal(ctx)
		if origin.Terminal != "" && origin.Owner == "" && (address == "" || address == origin.Terminal) {
			return "", fmt.Errorf("%w: Chorus could not verify the registered process for %q. "+
				"Join again from the same Codex conversation on the original Herdr terminal, "+
				"then call read and rearm one native watch. "+
				"If verification is still unavailable, keep this turn active on one plain watch",
				errInvalidCallerState, handle)
		}
		claimCtx, match := s.verifyWatchTerminal(ctx, record.Origin)
		if match != WatchProcessMatched {
			process, _ := ctx.Value(watchProcessContextKey{}).(string)
			if requestTerminal(ctx) == "" && process == "" {
				return "", originRefused(handle)
			}
			if match == WatchProcessDifferentTerminal {
				return "", originDifferentTerminal(handle)
			}
			return "", originOutsideTerminal(handle, threadID)
		}
		address = requestTerminal(claimCtx)
		if record.Origin.NativeWake {
			if err := s.checkNativeTerminalOwner(claimCtx, sw, handle, record.Origin); err != nil {
				return "", err
			}
			return record.RegistrationID, nil
		}
		origin.NativeWake = true
		if address != "" {
			caller, _ := ctx.Value(watchProcessContextKey{}).(string)
			owner, err := s.bindWatchTerminal(claimCtx, sw.name, handle, func(candidate string) error {
				if candidate == "" || origin.Owner != "" && origin.Owner != candidate {
					return originRefused(handle)
				}
				if caller != "" && s.watchProcessMatches != nil {
					switch s.watchProcessMatches(caller, candidate) {
					case WatchProcessMatched:
					case WatchProcessDifferentTerminal:
						return originDifferentTerminal(handle)
					default:
						return originOutsideTerminal(handle, threadID)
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
		return "", originRefused(handle)
	}
	claimCtx, match := s.verifyWatchTerminal(ctx, record.Origin)
	if match != WatchProcessMatched {
		return "", originRefused(handle)
	}
	if err := s.checkNativeTerminal(claimCtx, sw, handle, record.Origin); err != nil {
		return "", err
	}
	return record.RegistrationID, nil
}

// verifyWatchTerminal checks whether a native watch belongs to the saved Herdr
// terminal. When a terminal header is absent, the saved terminal is supplied
// only while the local watch descends from the saved program. When a matching
// terminal header and a process claim are both present, ancestry is still
// verified so an inherited terminal address cannot hide a detached runner.
func (s *Service) verifyWatchTerminal(ctx context.Context, origin *registrationOrigin) (context.Context, WatchProcessMatch) {
	if origin.Terminal == "" {
		return ctx, WatchProcessMatched
	}
	address := requestTerminal(ctx)
	caller, _ := ctx.Value(watchProcessContextKey{}).(string)
	if address != "" {
		if address != origin.Terminal {
			return ctx, WatchProcessOutsideOwner
		}
		if caller != "" && origin.Owner != "" && s.watchProcessMatches != nil {
			if match := s.watchProcessMatches(caller, origin.Owner); match != WatchProcessMatched {
				return ctx, match
			}
		}
		return ctx, WatchProcessMatched
	}
	if caller == "" || origin.Owner == "" || s.watchProcessMatches == nil {
		return ctx, WatchProcessOutsideOwner
	}
	match := s.watchProcessMatches(caller, origin.Owner)
	if match != WatchProcessMatched {
		return ctx, match
	}
	return context.WithValue(ctx, terminalContextKey{}, origin.Terminal), WatchProcessMatched
}

// nativeOriginRecord selects the exact local registration eligible to opt in
// or receive a native grant. It never establishes a thread binding.
func nativeOriginRecord(ctx context.Context, sw *swarmHandle, handle, threadID string) (agentRecord, string, error) {
	if !localPeer(ctx) || !canonicalThreadID(threadID) {
		return agentRecord{}, "", originRefused(handle)
	}
	bound, err := agentBinding(ctx, sw.rdb, handle)
	if err != nil {
		return agentRecord{}, "", err
	}
	if bound != sw.name {
		return agentRecord{}, "", originRefused(handle)
	}
	if err := sw.state.Sync(ctx); err != nil {
		return agentRecord{}, "", err
	}
	raw, _ := sw.state.Get(agentMapKey(handle))
	record, valid := parseAgentRecord(raw)
	if !valid || record.ended() || record.RegistrationID == "" || record.Origin == nil {
		return agentRecord{}, "", originJoinRequired(handle)
	}
	if record.Origin.ThreadID != threadID {
		if record.Origin.NativeWake {
			return agentRecord{}, "", originRefused(handle)
		}
		return agentRecord{}, "", originJoinRequired(handle)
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
