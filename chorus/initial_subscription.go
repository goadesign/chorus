// This file prepares a dashboard agent and saves its selected first subscription.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/goadesign/chorus/chorus/internal/caller"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/redis/go-redis/v9"
)

// PrepareAgentJoin accepts the choice only from the new local terminal, while
// it still belongs to a live assigned program. It writes no participant profile.
func (v *viewService) PrepareAgentJoin(ctx context.Context, p *genview.PrepareAgentJoinPayload) error {
	address := caller.Terminal(ctx)
	if !v.agentLaunchAvailable() || address == "" {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new local Herdr terminal."))
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ctx, release, err := acquireHandleLease(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	defer release()
	sw, err := v.openBoundSwarm(ctx, p.Swarm)
	if err != nil {
		return err
	}
	if sw == nil {
		return genview.MakeNotFound(errors.New("This channel is no longer available."))
	}

	// The new terminal already carries the launcher's assigned swarm and
	// handle. Only this call binds it before the chosen client is executed.
	ctx, releaseSpelling, err := acquireSpellingLease(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	defer releaseSpelling()
	if err := checkNewParticipantSpelling(ctx, v.svc.rdb, p.Agent); err != nil {
		return genview.MakeConflict(err)
	}
	claim, err := v.svc.bindTerminal(ctx, p.Swarm, p.Agent, false)
	if err != nil {
		return genview.MakeConflict(err)
	}
	if claim.assigned == nil {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new assigned Herdr terminal."))
	}
	process := claim.owner
	if process == "" {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new process lifetime."))
	}
	channel := ChannelLifetime{Name: "#" + p.Channel, Generation: p.Generation}
	ctx, releaseChannel, err := sw.acquireTargetLease(ctx, channel.Name)
	if err != nil {
		return err
	}
	defer releaseChannel()
	if _, _, err := sw.launchChannelState(ctx, channel.Name, channel.Generation); err != nil {
		return err
	}
	origin := registrationOrigin{Terminal: address, Owner: process, AssignedLaunch: true}
	nameState, err := readIssuedName(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	issued := nameState != unissuedName
	bound, err := agentBinding(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	if bound != "" && bound != p.Swarm {
		return genview.MakeConflict(errors.New("This agent handle already belongs to a different swarm."))
	}
	if raw, exists := sw.state.Get(agentMapKey(p.Agent)); exists {
		record, _ := parseAgentRecord(raw)
		if record.InitialChannel != nil && *record.InitialChannel == channel && !record.Forgetting && record.Origin != nil &&
			record.Origin.AssignedLaunch && record.Origin.Terminal == address && record.Origin.Owner == process {
			if issued && (record.Origin.LaunchAttempt == "" || claim.launchRow != "peer-"+record.Origin.LaunchAttempt) {
				return genview.MakeConflict(errors.New("This terminal does not belong to the start that reserved its name."))
			}
			if bound == p.Swarm {
				return nil
			}
			// The earlier preparation saved the selection but did not bind it.
			return v.svc.recordAgentSwarm(ctx, p.Agent, p.Swarm, issued, true)
		}
		return genview.MakeConflict(errors.New("This agent handle already has a registration."))
	}
	if bound != "" {
		return genview.MakeConflict(errors.New("This agent handle already has a registration."))
	}
	if issued {
		if nameState != awaitingFirstJoin {
			return genview.MakeConflict(errors.New("This agent name has already joined. Rejoin from its terminal."))
		}
		reserved, err := readNameReservation(ctx, v.svc.rdb, p.Agent)
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if strings.ToLower(p.Agent) != p.Agent || reserved.Attempt == "" || reserved.Swarm != p.Swarm ||
			claim.launchRow != "peer-"+reserved.Attempt {
			return genview.MakeConflict(errors.New("This terminal does not belong to the start that reserved its name."))
		}
		origin.LaunchAttempt = reserved.Attempt
	}
	record, err := encodeAgentRecord(agentRecord{
		LastSeenUnix: sw.clock().Unix(), Gone: goneLeft, InitialChannel: &channel, Origin: &origin,
	})
	if err != nil {
		return err
	}
	if _, err := sw.state.SetAndWait(ctx, agentMapKey(p.Agent), record); err != nil {
		return fmt.Errorf("save the agent's first channel: %w", err)
	}
	return v.svc.recordAgentSwarm(ctx, p.Agent, p.Swarm, issued, true)
}

// checkLaunchedTerminal relies on Chorus's existing loopback caller trust
// boundary. It verifies that the terminal named by the caller still holds
// the process prepared by the launcher.
func (s *Service) checkLaunchedTerminal(
	ctx context.Context, swarm, handle string, origin *registrationOrigin,
) error {
	if !caller.Local(ctx) || !localTerminalRequest(ctx) || s.terminalBindings == nil {
		return fmt.Errorf("%w: reconnect this terminal to its local Chorus server, then retry",
			errInvalidCallerState)
	}
	if caller.Terminal(ctx) != origin.Terminal {
		return fmt.Errorf("%w: retry from the Herdr terminal opened for @%s", errInvalidCallerState, handle)
	}
	owner, matched, err := s.ownerIdentity(ctx, origin.Terminal, swarm, handle)
	if err != nil {
		return terminalOwnerCheckError{cause: err}
	}
	if !matched || owner != origin.Owner {
		return fmt.Errorf("%w: the Herdr launch for @%s ended. Reopen Add agent to start a new terminal",
			errInvalidCallerState, handle)
	}
	return nil
}

// completeInitialJoin makes the agent visible only after the selected
// subscription is saved. The caller holds the agent's registration lease.
func (s *swarmHandle) completeInitialJoin(ctx context.Context, agent string, issued bool) error {
	key := agentMapKey(agent)
	raw, _ := s.state.Get(key)
	record, valid := parseAgentRecord(raw)
	if !valid || record.InitialChannel == nil {
		return fmt.Errorf("complete initial join for %q: pending registration missing", agent)
	}
	if issued {
		ctx, release, err := s.acquireTargetLease(ctx, "@"+agent)
		if err != nil {
			return err
		}
		defer release()
		if err := s.state.Sync(ctx); err != nil {
			return err
		}
		// Mail written before this name joined was never addressed to this
		// participant. Start its inbox at the published head under the same
		// lease that guards inbound delivery.
		head, _ := s.state.Get(headMapKey("@" + agent))
		if seq := parseSeq(head); seq > 0 {
			if _, err := s.state.SetAndWait(ctx, cursorMapKey(agent, "@"+agent), strconv.Itoa(seq)); err != nil {
				return err
			}
		}
		// The proof and subscriptions are saved. Consume the durable exception
		// first, so a return can finish publishing even if the profile write fails.
		if err := s.rdb.HDel(ctx, nameExceptions, agent).Err(); err != nil {
			return fmt.Errorf("record the first join of %q: %w", agent, err)
		}
		record.IssuedName = true
	}
	record.InitialChannel, record.Gone = nil, ""
	encoded, err := encodeAgentRecord(record)
	if err != nil {
		return err
	}
	if _, err := s.state.SetAndWait(ctx, key, encoded); err != nil {
		return fmt.Errorf("complete initial join for %q: %w", agent, err)
	}
	return nil
}

// initialChannelClosed directs the agent to a new consent step after the
// original channel disappeared or was replaced.
func initialChannelClosed(channel string) error {
	return fmt.Errorf("%w: %s closed after this launch was prepared. Reopen Add agent in the current channel",
		errInvalidCallerState, channel)
}

// launchChannelState reads the channel under its lease. A new selection may
// establish the stream for an empty channel. A confirmation only reads its
// existing generation and rejects a different lifetime.
func (s *swarmHandle) launchChannelState(
	ctx context.Context, channel, expected string,
) (map[string]string, string, error) {
	if err := s.state.Sync(ctx); err != nil {
		return nil, "", fmt.Errorf("read selected channel: %w", err)
	}
	snap := s.state.Map()
	close, err := readChannelClose(snap[channelCloseKey(channel)])
	if err != nil {
		return nil, "", err
	}
	if close.readOnly() {
		return nil, "", genview.MakeConflict(errChannelClosed)
	}
	if _, exists := snap[channelMapKey(channel)]; !exists {
		return nil, "", genview.MakeNotFound(errors.New("This channel is no longer available."))
	}
	if expected == "" {
		generation, err := s.openChannelGeneration(ctx, channel)
		return snap, generation, err
	}
	generation, err := s.currentChannelGeneration(ctx, channel)
	if err != nil {
		return nil, "", err
	}
	if generation != expected {
		return nil, "", genview.MakeConflict(errors.New("This channel closed after Add agent opened. Choose Add agent from the current channel."))
	}
	return snap, generation, nil
}
