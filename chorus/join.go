// This file assigns or recovers the calling agent's name and joins its channels.
package chorus

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/goadesign/chorus/chorus/internal/caller"
	genchorus "github.com/goadesign/chorus/gen/chorus"
	"github.com/goadesign/chorus/internal/watchhint"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Join assigns a name or uses the verified caller's existing name, subscribes
// a new registration, and returns the current channel context and unread count.
func (s *Service) Join(ctx context.Context, p *genchorus.JoinPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "join", joinText(p.Swarm), joinText(p.Agent))
	defer func() {
		err = terminalRetryError(err, "no channels joined by this call", "join")
		finishSpan(span, err)
	}()
	if isHTTPParticipant(p.Model) {
		return nil, fmt.Errorf("%w: model %q is reserved for HTTP message senders", errInvalidCallerState, p.Model)
	}
	// The generated minimum rejects an omitted optional array too. A caller
	// that supplies channels must name at least one.
	if p.Channels != nil && len(p.Channels) == 0 {
		return nil, fmt.Errorf("%w: supply at least one channel or omit channels from a terminal opened with Add agent", errInvalidCallerState)
	}
	if p.Agent != nil {
		address, err := resolveAgentName(ctx, s.rdb, *p.Agent, false)
		if err != nil {
			return nil, err
		}
		if address.Key != *p.Agent {
			bound, err := agentBinding(ctx, s.rdb, address.Key)
			if err != nil {
				return nil, err
			}
			// A live registration can be reopened through any of its names.
			// An unbound name is a new claim. Its spelling lease decides
			// whether the former registration still reserves that spelling.
			if bound != "" {
				resolved := *p
				resolved.Agent = &address.Key
				p = &resolved
			}
		}
	}

	// Two replicas handling the same caller must finish the first assignment
	// before the other can decide whether to recover it. Take the conversation
	// lease before the terminal lease when both claims accompany the call.
	if thread := caller.Thread(ctx); thread != "" {
		leaseCtx, release, err := acquireLease(ctx, s.rdb, "chorus:join:conversation:"+thread)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = leaseCtx
	}
	var terminal *hcdriver.TerminalRegistration
	if address := caller.Terminal(ctx); address != "" && s.terminalBindings != nil {
		leaseCtx, release, err := acquireLease(ctx, s.rdb, "chorus:join:terminal:"+address)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = leaseCtx
		proofCtx, proofSpan := s.tracer.Start(ctx, "chorus.hc.join_registration")
		terminal, err = s.terminalBindings.RegisteredProgram(proofCtx, address)
		finishSpan(proofSpan, err)
		// A fully specified identity can still use the ordinary registration
		// checks during a terminal outage. An unnamed caller must not get a
		// fresh name just because its earlier registration was unreadable.
		if err != nil && (p.Agent == nil || p.Swarm == nil || len(p.Channels) == 0) {
			return nil, terminalOwnerCheckError{cause: err}
		}
	}

	if terminal != nil {
		result, err := s.joinFromTerminal(ctx, p, terminal)
		if result != nil || err != nil {
			return result, err
		}
	}
	swarm, handle := joinText(p.Swarm), joinText(p.Agent)
	if swarm == "" || len(p.Channels) == 0 {
		return nil, fmt.Errorf("%w: supply the swarm and selected channels, or join from the terminal opened with Add agent", errInvalidCallerState)
	}
	span.SetAttributes(attribute.String("chorus.swarm", swarm))
	if caller.Thread(ctx) != "" {
		result, err := s.joinFromConversation(ctx, p, swarm, handle)
		if result != nil || err != nil {
			return result, err
		}
	}
	name := participantName{handle: handle}
	if handle == "" {
		if err := s.checkFirstJoinChannels(ctx, swarm, p.Channels); err != nil {
			return nil, err
		}
		handle, err = s.reserveAgentName(ctx, agentNameStem(joinText(p.Role)), swarm, nil)
		if err != nil {
			return nil, err
		}
		name = participantName{handle: handle, firstJoin: true}
	}
	return s.joinParticipant(ctx, p, swarm, name)
}

// joinFromTerminal uses existing labels only when the terminal still runs the
// program that registered there. It never moves a helper to another identity.
func (s *Service) joinFromTerminal(
	ctx context.Context, p *genchorus.JoinPayload, terminal *hcdriver.TerminalRegistration,
) (*genchorus.TextResult, error) {
	sw, err := s.swarm(ctx, terminal.Swarm)
	if err != nil {
		return nil, err
	}
	if err := sw.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync the calling terminal's registration: %w", err)
	}
	handle := terminal.Handle
	raw, _ := sw.state.Get(agentMapKey(handle))
	if raw == "" && !terminal.Assigned && p.Swarm != nil && *p.Swarm == sw.name &&
		(p.Agent == nil || *p.Agent == handle) && len(p.Channels) > 0 {
		// Herdr may have saved the verified label without returning a reply,
		// leaving an issued name without a registration record.
		return s.resumeJoin(ctx, p, sw, handle, nil, terminal)
	}
	record, valid := parseAgentRecord(raw)
	if !valid || record.ended() && record.InitialChannel == nil || record.Forgetting {
		return nil, nil
	}
	origin := record.Origin
	if origin != nil && origin.Owner != "" && (origin.Owner != terminal.Owner || origin.Terminal != caller.Terminal(ctx)) {
		return nil, nil
	}
	if origin != nil && origin.ThreadID != "" {
		if thread := caller.Thread(ctx); thread != "" && thread != origin.ThreadID {
			return nil, caller.TerminalAlreadyJoined(handle)
		}
	}
	assigned := origin != nil && origin.AssignedLaunch
	if (p.Swarm != nil && *p.Swarm != sw.name) || (p.Agent != nil && *p.Agent != handle) {
		if assigned || p.Agent == nil || record.IssuedName {
			return nil, fmt.Errorf("%w: this terminal joined @%s in %q; use those values or open a new terminal",
				errInvalidCallerState, handle, sw.name)
		}
		return nil, nil
	}
	if !assigned && (p.Swarm == nil || len(p.Channels) == 0) {
		return nil, nil
	}
	return s.resumeJoin(ctx, p, sw, handle, &record, terminal)
}

// joinFromConversation recovers the one registration that saved this local
// conversation. Explicit handles select their own record; an unnamed request
// with several earlier matches must name the intended handle.
func (s *Service) joinFromConversation(
	ctx context.Context, p *genchorus.JoinPayload, swarm, handle string,
) (*genchorus.TextResult, error) {
	sw, err := s.swarm(ctx, swarm)
	if err != nil {
		return nil, err
	}
	if err := sw.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync conversation registrations: %w", err)
	}
	thread := caller.Thread(ctx)
	var selected agentRecord
	for key, raw := range sw.state.Map() {
		candidate, ok := strings.CutPrefix(key, prefixAgent)
		if !ok || (p.Agent != nil && candidate != handle) {
			continue
		}
		record, valid := parseAgentRecord(raw)
		if !valid || record.Forgetting || (record.ended() && record.InitialChannel == nil) ||
			record.Origin == nil || record.Origin.ThreadID != thread {
			continue
		}
		bound, err := agentBinding(ctx, s.rdb, candidate)
		if err != nil {
			return nil, err
		}
		if bound != swarm {
			continue
		}
		if handle != "" && handle != candidate {
			return nil, fmt.Errorf("%w: this conversation joined with multiple names in %q; supply the handle to recover", errInvalidCallerState, swarm)
		}
		handle, selected = candidate, record
	}
	if selected.Origin == nil {
		return nil, nil
	}
	return s.resumeJoin(ctx, p, sw, handle, &selected, nil)
}

// resumeJoin finishes an interrupted assignment or reads a completed one
// without changing its profile, subscriptions, or message positions. An
// explicit request by its caller can still change the profile or channels.
// Only a verified terminal label can reach this decision without a record.
func (s *Service) resumeJoin(
	ctx context.Context, p *genchorus.JoinPayload, sw *swarmHandle, handle string,
	record *agentRecord, terminal *hcdriver.TerminalRegistration,
) (*genchorus.TextResult, error) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("chorus.swarm", sw.name), attribute.String("chorus.agent", handle),
	)
	if record != nil && record.InitialChannel != nil {
		// Check the launch proof and the original channel generation under
		// the registration and channel leases before subscribing.
		return s.joinParticipant(ctx, p, sw.name, participantName{handle: handle})
	}
	if record == nil || record.IssuedName {
		state, err := readIssuedName(ctx, s.rdb, handle)
		if err != nil {
			return nil, err
		}
		if state == awaitingFirstJoin {
			return s.joinParticipant(ctx, p, sw.name, participantName{handle: handle, firstJoin: true})
		}
		if record == nil {
			return nil, nil
		}
	}
	if terminal == nil && record.Origin != nil && record.Origin.Terminal != "" {
		// Reclaim a stopped program before reading the saved subscriptions.
		name := participantName{handle: handle}
		if p.Agent == nil {
			name.resumeRegistration = record.RegistrationID
		}
		return s.joinParticipant(ctx, p, sw.name, name)
	}
	// An explicit legacy registration may still have unfinished departure
	// work or need to establish proof after an earlier terminal outage.
	if p.Agent != nil && !record.IssuedName && (record.Origin == nil || !record.Origin.AssignedLaunch) {
		return s.joinParticipant(ctx, p, sw.name, participantName{handle: handle})
	}
	channels, _ := sw.state.GetValues(subMapKey(handle))
	canUpdate := terminal == nil || record.Origin == nil || record.Origin.ThreadID == "" || caller.Thread(ctx) != ""
	if p.Agent != nil && p.Swarm != nil && len(p.Channels) != 0 && canUpdate && sw.joinChanges(p, handle, channels) {
		return s.joinParticipant(ctx, p, sw.name, participantName{handle: handle})
	}
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := sw.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync registration for %q: %w", handle, err)
	}
	current, _ := sw.state.Get(agentMapKey(handle))
	saved, valid := parseAgentRecord(current)
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil {
		return nil, err
	}
	if !valid || saved.ended() || saved.RegistrationID != record.RegistrationID || bound != sw.name {
		return nil, fmt.Errorf("%w: @%s's registration changed; call join again", errInvalidCallerState, handle)
	}
	if terminal != nil {
		owner, matched, err := s.ownerIdentity(ctx, caller.Terminal(ctx), sw.name, handle)
		if err != nil {
			return nil, terminalOwnerCheckError{cause: err}
		}
		if !matched || owner != terminal.Owner {
			return nil, fmt.Errorf("%w: @%s's terminal changed; call join again", errInvalidCallerState, handle)
		}
	}
	output, err := sw.existingJoinContext(ctx, handle, p.Channels, p.Tail)
	if err != nil {
		return nil, err
	}
	if terminal != nil {
		names, err := namesOf(ctx, sw.rdb, handle)
		if err != nil {
			return nil, err
		}
		output += fmt.Sprintf("\nIf you share another agent's terminal, report your work through @%s. It reads and watches for this handle.", names.Current)
	}
	return sw.withWatchHint(ctx, handle, output, watchhint.KeepWatching), nil
}

// joinChanges distinguishes a repeated explicit Join from an explicit
// change to the caller's profile, subscriptions, or channel topics.
func (s *swarmHandle) joinChanges(p *genchorus.JoinPayload, handle string, subscriptions []string) bool {
	model, _ := s.state.Get(modelMapKey(handle))
	role, _ := s.state.Get(roleMapKey(handle))
	if model != p.Model || (p.Role != nil && role != *p.Role) {
		return true
	}
	for _, channel := range p.Channels {
		topic, _ := s.state.Get(channelMapKey(channel))
		if !slices.Contains(subscriptions, channel) || (p.Topic != nil && *p.Topic != "" && topic != *p.Topic) {
			return true
		}
	}
	return false
}

// joinParticipant saves subscriptions under the same lease as registration.
func (s *Service) joinParticipant(
	ctx context.Context, p *genchorus.JoinPayload, swarm string, name participantName,
) (*genchorus.TextResult, error) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("chorus.swarm", swarm), attribute.String("chorus.agent", name.handle),
	)
	var output string
	subscribe := func(ctx context.Context, sw *swarmHandle, claim terminalClaim) error {
		var err error
		if name.resumeRegistration != "" {
			output, err = sw.existingJoinContext(ctx, name.handle, p.Channels, p.Tail)
			return err
		}
		output, err = sw.joinChannels(ctx, name.handle, p.Channels, joinText(p.Topic), p.Tail, claim)
		if err != nil {
			return err
		}
		if name.firstJoin {
			if err := s.rdb.HDel(ctx, nameExceptions, name.handle).Err(); err != nil {
				return fmt.Errorf("record the first join of %q: %w", name.handle, err)
			}
		}
		return nil
	}
	sw, err := s.registerParticipant(ctx, name, swarm, p.Model, p.Role, subscribe)
	if err != nil {
		return nil, err
	}
	return sw.withWatchHint(ctx, name.handle, output, watchhint.KeepWatching), nil
}

// joinText turns omitted optional text into the empty value used by Join.
func joinText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
