// This file binds handles to swarms and manages participant registration.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/goadesign/chorus/chorus/internal/caller"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"goa.design/pulse/rmap"
)

type (
	// participantName names the handle to register. Join sets firstJoin only
	// after allocating the name or verifying its unfinished registration.
	participantName struct {
		handle    string
		firstJoin bool
		// resumeRegistration is the exact retained registration an unnamed caller found.
		resumeRegistration string
	}

	// commitGuard writes only while the request's registration still owns
	// the handle. If ownership cannot be verified, it runs no write and
	// returns an error that wraps errReadNotDelivered.
	commitGuard func(ctx context.Context, positions []cursorUpdate, commit func(context.Context) error) error
)

// serviceModel identifies a local service in profiles and saved messages.
const serviceModel = "service"

var (
	// errInvalidCallerState marks caller precondition errors (unregistered agent
	// handle, unjoined channel target, or duplicate concurrent watch) so spans
	// are not marked with codes.Error.
	errInvalidCallerState = caller.ErrInvalidState

	// errHandleInUse marks a registration that conflicts with a live participant.
	errHandleInUse = fmt.Errorf("%w: handle in use", errInvalidCallerState)

	// deleteBinding removes a handle only while it belongs to the swarm that
	// is removing its profile. Expiration and reassignment can overlap.
	deleteBinding = redis.NewScript(`if redis.call('HGET', KEYS[1], ARGV[1]) == ARGV[2] then
		return redis.call('HDEL', KEYS[1], ARGV[1])
	end
	return 0`)
)

// errClaimUnverified marks a temporary loss of terminal proof at an operation
// guarded by the caller's registration. The operation owns the retry advice.
var errClaimUnverified = errors.New("could not verify the calling terminal")

// committedRegistrations reads each of agents' record and model from swarm
// name's committed map, in one Redis call, without opening a replica or
// reloading unrelated state. It returns them by map key, with registered,
// which decides from them, as parseRegisteredRecord does for the swarm's own
// copy, whether an agent is registered there. Only a handle already open in
// this process can hold an agent's active watch.
func (s *Service) committedRegistrations(
	ctx context.Context, name string, agents []string,
) (state map[string]string, registered func(agent string) bool, err error) {
	fields := make([]string, 0, len(agents)*2)
	for _, agent := range agents {
		fields = append(fields, agentMapKey(agent), modelMapKey(agent))
	}
	state, err = rmap.ReadFields(ctx, swarmStateMapName(name), s.rdb, fields...)
	if err != nil {
		return nil, nil, fmt.Errorf("read swarm %q registrations: %w", name, err)
	}

	s.mu.Lock()
	sw := s.swarms[name]
	s.mu.Unlock()
	now := s.clock()
	return state, func(agent string) bool {
		model := state[modelMapKey(agent)]
		watching := sw != nil && isHTTPParticipant(model) && sw.hasActiveWatch(agent)
		_, registered := parseRegisteredRecord(now, s.onlineWindow, state[agentMapKey(agent)], model, watching, false)
		return registered
	}, nil
}

// checkAgentSwarmAvailable verifies that agent is not registered in a
// different swarm and returns the swarmHandle for swarmName. A dormant agent
// is still registered (see parseRegisteredRecord), so its handle moves to
// another swarm only after it leaves or the swarm forgets it: a stale client
// of the earlier session can then never find its calls answered by another
// swarm while the earlier registration is kept. The other swarm is read, not
// opened (see committedRegistrations), so a handle moving out of a swarm
// neither keeps that swarm open nor waits for its first open.
func (s *Service) checkAgentSwarmAvailable(
	ctx context.Context, agent, swarmName, boundSwarm string,
) (*swarmHandle, error) {
	if boundSwarm != "" && boundSwarm != swarmName {
		state, registered, err := s.committedRegistrations(ctx, boundSwarm, []string{agent})
		if err != nil {
			return nil, err
		}
		record, _ := parseAgentRecord(state[agentMapKey(agent)])
		if record.InitialChannel != nil || registered(agent) {
			return nil, fmt.Errorf(
				"%w: agent %q is already registered in swarm %q; choose a distinct handle or leave %q first",
				errHandleInUse, agent, boundSwarm, boundSwarm,
			)
		}
	}
	return s.swarm(ctx, swarmName)
}

// recordAgentSwarm writes the binding before making the participant visible.
// An explicit claim to a numbered spelling must still be valid when this
// write commits, even if an allocation raced a caller whose lease was lost.
func (s *Service) recordAgentSwarm(ctx context.Context, agent, swarmName string, issued, newRegistration bool) error {
	write := func(pipe redis.Pipeliner) error {
		pipe.HSet(ctx, agentSwarmHashKey, agent, swarmName)
		pipe.Expire(ctx, agentSwarmHashKey, s.swarmTTL)
		return nil
	}
	stem, _, numbered := numberedAgentName(agent)
	checkIssued := numbered && !issued
	var keys []string
	if checkIssued {
		keys = append(keys, nameCounterPrefix+stem)
	}
	if newRegistration {
		keys = append(keys, agentNamesHash)
	}
	var err error
	if len(keys) == 0 {
		_, err = s.rdb.TxPipelined(ctx, write)
	} else {
		for {
			err = s.rdb.Watch(ctx, func(tx *redis.Tx) error {
				if newRegistration {
					if err := checkNewParticipantSpelling(ctx, tx, agent); err != nil {
						return err
					}
				}
				if checkIssued {
					state, err := readIssuedName(ctx, s.rdb, agent)
					if err != nil {
						return err
					}
					if state != unissuedName {
						return fmt.Errorf("%w: %q is a name issued by Chorus; use your own assigned name", errHandleInUse, agent)
					}
				}
				_, err = tx.TxPipelined(ctx, write)
				return err
			}, keys...)
			if !errors.Is(err, redis.TxFailedErr) {
				break
			}
		}
	}
	if err != nil {
		return fmt.Errorf("bind agent %q to swarm %q: %w", agent, swarmName, err)
	}
	return nil
}

// resolveAgentSwarm returns the swarmHandle in which agent is registered,
// reachable or dormant, or an errInvalidCallerState error when agent is
// unknown, left, or was forgotten. A dormant caller is accepted: the call
// itself resumes it (see swarmHandle.touchAgent).
func (s *Service) resolveAgentSwarm(ctx context.Context, agent string) (*swarmHandle, error) {
	bound, err := agentBinding(ctx, s.rdb, agent)
	if err != nil {
		return nil, err
	}
	if bound != "" {
		sw, err := s.swarm(ctx, bound)
		if err != nil {
			return nil, err
		}
		if err := sw.state.Sync(ctx); err != nil {
			return nil, fmt.Errorf("sync participant %q: %w", agent, err)
		}
		current, err := agentBinding(ctx, s.rdb, agent)
		if err != nil {
			return nil, err
		}
		if current == bound && sw.isRegistered(agent) {
			return sw, nil
		}
		name, registered, err := sw.membershipNames(ctx, agent, sw.registeredHandles())
		if err != nil {
			return nil, err
		}
		if registered != "" {
			return nil, fmt.Errorf(
				"%w: unknown or departed agent %q in swarm %q (registered: %s); call join to register",
				errInvalidCallerState, name, sw.name, registered,
			)
		}
		return nil, fmt.Errorf(
			"%w: unknown or departed agent %q in swarm %q; call join to register",
			errInvalidCallerState, name, sw.name,
		)
	}

	open := s.openSwarms()
	if len(open) == 1 {
		sw := open[0]
		name, registered, err := sw.membershipNames(ctx, agent, sw.registeredHandles())
		if err != nil {
			return nil, err
		}
		if registered != "" {
			return nil, fmt.Errorf(
				"%w: unknown agent %q in swarm %q (registered: %s); call join to register or use your joined handle",
				errInvalidCallerState, name, sw.name, registered,
			)
		}
	}
	return nil, fmt.Errorf(
		"%w: unknown agent %q; call join to register",
		errInvalidCallerState, agent,
	)
}

// agentBinding reads the shared swarm index. An unbound handle is expected.
func agentBinding(ctx context.Context, rdb *redis.Client, handle string) (string, error) {
	bound, err := rdb.HGet(ctx, agentSwarmHashKey, handle).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return "", fmt.Errorf("read swarm binding for %q: %w", handle, err)
	}
	return bound, nil
}

// unbindParticipant clears a registration left behind in the named swarm.
func unbindParticipant(ctx context.Context, rdb *redis.Client, handle, swarm string) error {
	if err := deleteBinding.Run(ctx, rdb, []string{agentSwarmHashKey}, handle, swarm).Err(); err != nil {
		return fmt.Errorf("unbind %q from swarm %q: %w", handle, swarm, err)
	}
	return nil
}

// acquireHandleLease gives a caller exclusive use of handle's registration
// across server replicas while it registers the handle, records that its
// registration ran out, or forgets it. Use the returned context for the work
// and defer release as soon as acquisition succeeds (see acquireLease). A
// caller may take a channel or inbox lease while holding this one, never the
// other way round, and never a second handle lease.
func acquireHandleLease(ctx context.Context, rdb *redis.Client, handle string) (context.Context, func(), error) {
	if _, _, numbered := numberedAgentName(handle); numbered {
		handle = strings.ToLower(handle)
	}
	return acquireLease(ctx, rdb, "chorus:participant:"+handle)
}

// participantKind groups opaque MCP model identifiers into the agent kind.
func participantKind(model string) string {
	model = strings.TrimSpace(model)
	switch {
	case strings.EqualFold(model, humanModel):
		return humanModel
	case strings.EqualFold(model, serviceModel):
		return serviceModel
	default:
		return "agent"
	}
}

// isHTTPParticipant reports whether a name is reserved for local HTTP senders.
func isHTTPParticipant(model string) bool {
	return participantKind(model) != "agent"
}

// registerParticipant registers handle in swarm and then brings the swarm's
// records in line with who is still registered (see swarmHandle.sweep).
//
// The registration runs under the handle's registration lease, which
// serializes claims for one handle across server replicas. enter, when not
// nil, runs after registration under the same lease. Join passes its channel
// subscriptions here.
// A leave of the same handle holds that lease
// too, so it runs entirely before or entirely after: it can never record as
// left a handle that has just registered and is about to subscribe. For the
// same reason the registration finishes, still under the lease, any earlier
// leave of the handle that stopped partway (see swarmHandle.supersedeLeaves):
// otherwise a later periodic check would finish that leave and record the
// newly registered handle as left. The sweep runs after the lease is released,
// because it takes the lease of each other handle it settles and no caller may
// hold two.
func (s *Service) registerParticipant(
	ctx context.Context, name participantName, swarm, model string, role *string,
	enter func(context.Context, *swarmHandle, terminalClaim) error,
) (*swarmHandle, error) {
	handle := name.handle
	leaseCtx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return nil, err
	}
	sw, claim, err := s.claimParticipant(leaseCtx, name, swarm, model, role, enter != nil)
	if err == nil {
		// A request made for an earlier registration of this handle never
		// reaches the session that registered now. It ends before a join
		// reads the channel, so the join shows the request with its end.
		err = sw.endDepartures(leaseCtx, handle, "another session registered "+handle)
	}
	if err == nil && enter != nil {
		err = enter(leaseCtx, sw, claim)
	}
	if err == nil {
		err = sw.supersedeLeaves(leaseCtx, handle, s.clock())
	}
	if err == nil && enter != nil && claim.firstTitle {
		s.refreshTerminalTitle(leaseCtx, sw, handle, handle, caller.Terminal(leaseCtx), claim.owner)
	}
	release()
	if err != nil {
		return nil, err
	}
	if err := sw.sweep(ctx, s.clock()); err != nil {
		return nil, err
	}
	return sw, nil
}

// claimParticipant gives handle a live registration in swarm. An active handle
// retains its swarm and participant kind; a returning agent may still update
// its model and role. The stored model also owns provenance for messages later
// sent by the participant. A dormant agent is still registered and keeps its
// subscriptions and read positions; its join refreshes the registration. A
// handle that left, or a person or local service that stopped posting, gets a
// fresh registration. The caller holds the handle's registration lease.
func (s *Service) claimParticipant(
	ctx context.Context, name participantName, swarm, model string, role *string, joining bool,
) (*swarmHandle, terminalClaim, error) {
	handle := name.handle
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil {
		return nil, terminalClaim{}, err
	}
	sw, err := s.checkAgentSwarmAvailable(ctx, handle, swarm, bound)
	if err != nil {
		return nil, terminalClaim{}, err
	}
	if err := sw.state.Sync(ctx); err != nil {
		return nil, terminalClaim{}, fmt.Errorf("sync registration for %q: %w", handle, err)
	}
	// A deletion of an earlier registration that stopped partway is finished
	// before the handle registers again, so nothing it was deleting survives
	// into the new registration.
	raw, _ := sw.state.Get(agentMapKey(handle))
	record, _ := parseAgentRecord(raw)
	if record.InitialChannel != nil && !record.Forgetting && !joining {
		return nil, terminalClaim{}, fmt.Errorf("%w: the agent prepared for %s must call join first",
			errInvalidCallerState, record.InitialChannel.Name)
	}
	registered := bound == swarm && sw.isRegistered(handle)
	newRegistration := !registered
	if newRegistration {
		leaseCtx, release, err := acquireSpellingLease(ctx, s.rdb, handle)
		if err != nil {
			return nil, terminalClaim{}, err
		}
		defer release()
		ctx = leaseCtx
		if err := checkNewParticipantSpelling(ctx, s.rdb, handle); err != nil {
			if !errors.Is(err, errHandleInUse) {
				return nil, terminalClaim{}, err
			}
			if err := s.releaseUnusedNames(ctx, handle); err != nil {
				return nil, terminalClaim{}, err
			}
			if err := checkNewParticipantSpelling(ctx, s.rdb, handle); err != nil {
				return nil, terminalClaim{}, err
			}
		}
	}
	issued, err := s.admitName(ctx, name, model, record)
	if err != nil {
		return nil, terminalClaim{}, err
	}
	if record.Forgetting {
		if err := sw.dropRegistration(ctx, handle, raw); err != nil {
			return nil, terminalClaim{}, err
		}
		record.InitialChannel = nil
	}
	current, _ := sw.state.Get(modelMapKey(handle))
	if name.resumeRegistration != "" && (!registered || record.RegistrationID != name.resumeRegistration) {
		return nil, terminalClaim{}, fmt.Errorf("%w: @%s's registration changed; call join again", errInvalidCallerState, handle)
	}
	if registered && participantKind(current) != participantKind(model) {
		return nil, terminalClaim{}, fmt.Errorf("%w: %q belongs to a different participant kind in swarm %q", errHandleInUse, handle, swarm)
	}
	// Resolve the calling conversation before it can update the profile and
	// subscriptions. Replacements get a new registration without dropping
	// the same kind of participant's membership or read positions.
	if !isHTTPParticipant(model) {
		reclaim, err := s.prepareRegistrationOrigin(ctx, sw, handle, &record, registered)
		if err != nil {
			return nil, terminalClaim{}, err
		}
		registered = registered && !reclaim
	}
	// Check the terminal's claim before changing the participant's profile.
	verifyTerminal := (issued || name.resumeRegistration != "") && caller.Terminal(ctx) != "" &&
		(record.Origin == nil || !record.Origin.AssignedLaunch)
	claim, err := s.bindTerminal(ctx, sw.name, handle, verifyTerminal)
	if err != nil {
		return nil, terminalClaim{}, err
	}
	claim.initialChannel = record.InitialChannel
	claim.issuedName = issued
	claim.firstTitle = name.firstJoin || record.InitialChannel != nil || (newRegistration && raw == "")
	rememberOriginTerminal(ctx, record.Origin, claim.owner, issued)
	if !registered {
		if _, err := sw.changeWatch(ctx, handle, "forget"); err != nil {
			return nil, terminalClaim{}, err
		}
		// An interrupted dashboard join is still the original registration.
		if record.InitialChannel == nil {
			record.RegistrationID = ""
		}
		if isHTTPParticipant(model) {
			record.Origin = nil
		}
	}
	now := s.clock()
	// A repeat post from the same local sender only refreshes presence.
	if registered && isHTTPParticipant(model) && current == model && role == nil {
		return sw, claim, sw.touchAgent(ctx, handle, now, false)
	}
	// A handle that returns as a different kind of participant (an agent
	// taking a name a person last posted under, or the reverse) starts with
	// none of the subscriptions and read positions kept for the earlier one.
	if !registered && current != "" && participantKind(current) != participantKind(model) {
		if err := sw.dropMembership(ctx, handle); err != nil {
			return nil, terminalClaim{}, err
		}
	}
	var roleText string
	if role != nil {
		roleText = *role
	}
	if err := s.recordAgentSwarm(ctx, handle, swarm, issued, newRegistration); err != nil {
		return nil, terminalClaim{}, err
	}
	if name.resumeRegistration == "" {
		if err := sw.declareProfile(ctx, handle, roleText, model); err != nil {
			return nil, terminalClaim{}, err
		}
	}
	record.IssuedName = issued && record.InitialChannel == nil
	if err := sw.registerPresence(ctx, handle, record, now); err != nil {
		return nil, terminalClaim{}, err
	}
	return sw, claim, nil
}

// resolveMCPAgentSwarm checks the live profile of the handle given to send,
// read, or leave. People and services use the local HTTP interface.
func (s *Service) resolveMCPAgentSwarm(ctx context.Context, handle string) (*swarmHandle, error) {
	sw, err := s.resolveAgentSwarm(ctx, handle)
	if err != nil {
		return nil, err
	}
	model, _ := sw.state.Get(modelMapKey(handle))
	if isHTTPParticipant(model) {
		return nil, fmt.Errorf("%w: %q uses the local HTTP interface", errInvalidCallerState, handle)
	}
	return sw, nil
}

// registrationIdentity reads the ID of a registered agent under its handle
// lease. A legacy record acquires an ID before a verified caller can depend
// on it. The conditional write preserves a concurrent presence refresh.
func (s *swarmHandle) registrationIdentity(ctx context.Context, agent string) (string, error) {
	key := agentMapKey(agent)
	raw, _ := s.state.Get(key)
	for {
		record, valid := parseAgentRecord(raw)
		if !valid || record.ended() {
			return "", fmt.Errorf("%w: %q has no registration in swarm %q", errInvalidCallerState, agent, s.name)
		}
		if record.RegistrationID != "" {
			return record.RegistrationID, nil
		}
		record.RegistrationID = uuid.NewString()
		encoded, err := encodeAgentRecord(record)
		if err != nil {
			return "", err
		}
		current, _, updated, err := s.state.TestAndSetEx(ctx, key, raw, encoded)
		if err != nil {
			return "", fmt.Errorf("save registration identity for %q: %w", agent, err)
		}
		if updated {
			return record.RegistrationID, nil
		}
		raw = current
	}
}
