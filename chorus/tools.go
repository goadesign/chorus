// This file implements the MCP tools that register agents and exchange messages.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	genchorus "github.com/goadesign/chorus/gen/chorus"
	"github.com/goadesign/chorus/internal/watchhint"
	"go.opentelemetry.io/otel/attribute"
)

var (
	// errPinRequiresChannel is returned when a caller sets pin=true on a direct
	// message target ("@agent") instead of a channel ("#channel").
	errPinRequiresChannel = errors.New("invalid arguments: pin is only valid for #channel targets")

	// errChannelRequiresDirectMessage refuses channel on a channel post,
	// which already belongs to its channel.
	errChannelRequiresDirectMessage = errors.New("invalid arguments: channel is only valid for @agent targets")
)

// Who reads a swarm's roster and channels without registering a caller or
// saving any read positions.
func (s *Service) Who(ctx context.Context, p *genchorus.WhoPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "who", p.Swarm, "")
	defer func() { finishSpan(span, err) }()
	// An open handle includes the blocking watchers served by this process.
	// A read of an unopened swarm should not open it for the service lifetime.
	s.mu.Lock()
	sw, closed := s.swarms[p.Swarm], s.closed
	s.mu.Unlock()
	if closed {
		return nil, errors.New("chorus: service is closed")
	}
	if sw == nil {
		sw, err = openSwarm(ctx, s.rdb, p.Swarm, s.swarmTTL, s.streamMaxLen, s.onlineWindow,
			s.clock, s.releaseTerminal, s.verifyBoundProcess, s.ownerIdentity)
		if err != nil {
			return nil, err
		}
		defer sw.close()
	} else if err := sw.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync roster for %q: %w", p.Swarm, err)
	}
	directory, err := sw.directory(ctx)
	if err != nil {
		return nil, err
	}
	return textResult(directory), nil
}

// Leave unsubscribes the calling agent from one or more channels and removes
// their server-side read watermarks.
func (s *Service) Leave(ctx context.Context, p *genchorus.LeavePayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "leave", "", p.Agent)
	defer func() {
		finishSpan(span, err)
	}()
	address, err := resolveAgentName(ctx, s.rdb, p.Agent, false)
	if err != nil {
		return nil, err
	}
	agent := address.Key

	// Leave holds the handle's registration lease from the first check to the
	// last write, as a join of the same handle does. Without it a join could
	// register and subscribe between leaving the last channel and recording
	// the departure, and would then be recorded as left and lose its binding.
	ctx, release, err := acquireHandleLease(ctx, s.rdb, agent)
	if err != nil {
		return nil, err
	}
	defer release()
	sw, err := s.resolveMCPAgentSwarm(ctx, agent)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	raw, _ := sw.state.Get(agentMapKey(agent))
	record, _ := parseAgentRecord(raw)
	if err := s.checkRegistrationOrigin(ctx, sw, agent, record.Origin); err != nil {
		return nil, terminalRetryError(err, "subscriptions unchanged by this call", "leave")
	}
	if err := s.checkTerminalLeave(ctx, sw.name, agent); err != nil {
		return nil, err
	}
	out, err := sw.leaveChannels(ctx, agent, p.Channels)
	if err != nil {
		return nil, err
	}
	return textResult(out), nil
}

// Send publishes a message to a channel ("#channel") or direct recipient
// ("@agent"), optionally pinning it as the channel's collaboration manifest,
// piggybacks any unread messages waiting for the caller, and optionally blocks
// up to WaitSec seconds waiting for a reply.
func (s *Service) Send(ctx context.Context, p *genchorus.SendPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "send", "", p.Agent)
	span.SetAttributes(attribute.String("chorus.to", p.To))
	defer func() {
		// A terminal check can refuse entry or stop publication before the
		// append. After publication, unread failures accompany the sent line.
		err = terminalRetryError(err, "message not sent", "send")
		finishSpan(span, err)
	}()

	if p.Pin && !strings.HasPrefix(p.To, "#") {
		return nil, errPinRequiresChannel
	}
	channel := ""
	if p.Channel != nil {
		if strings.HasPrefix(p.To, "#") {
			return nil, errChannelRequiresDirectMessage
		}
		channel = *p.Channel
	}

	address, err := resolveAgentName(ctx, s.rdb, p.Agent, false)
	if err != nil {
		return nil, err
	}
	caller, err := s.resolveTerminalReader(ctx, address.Key, p.WaitSec > 0)
	if err != nil {
		return nil, err
	}
	sw := caller.swarm
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	replyTo := 0
	if p.ReplyTo != nil {
		replyTo = *p.ReplyTo
	}
	out, err := sw.publish(
		ctx, address.Key, p.To, p.Text, replyTo, p.Pin, channel, p.WaitSec, caller.watch, caller.commit, caller.advanceOwnSend,
	)
	if err != nil {
		return nil, err
	}
	return sw.withWatchHint(ctx, address.Key, out, ""), nil
}

// Read drains unread messages across the caller's direct messages and
// subscribed channels, optionally blocking up to WaitSec seconds when no
// matching unread messages are immediately available. The result ends with
// one watch reminder even when no messages are unread.
func (s *Service) Read(ctx context.Context, p *genchorus.ReadPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "read", "", p.Agent)
	defer func() {
		err = terminalRetryError(err, "nothing was read", "read")
		finishSpan(span, err)
	}()

	address, err := resolveAgentName(ctx, s.rdb, p.Agent, false)
	if err != nil {
		return nil, err
	}
	caller, err := s.resolveTerminalReader(ctx, address.Key, p.WaitSec > 0)
	if err != nil {
		return nil, err
	}
	sw := caller.swarm
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	from := ""
	if p.From != nil {
		from = *p.From
	}
	out, err := sw.readUnread(ctx, address.Key, from, p.WaitSec, p.Limit, p.MentionsOnly, caller.watch, caller.commit)
	if err != nil {
		return nil, err
	}
	return sw.withWatchHint(ctx, address.Key, out, watchhint.KeepWatching), nil
}

// terminalRetryError reports the outcome and safe next action when a
// temporary terminal check prevented the requested action from taking effect.
func terminalRetryError(err error, outcome, tool string) error {
	if errors.Is(err, errClaimUnverified) {
		return fmt.Errorf("%s: %w. Retry %s.", outcome, err, tool)
	}
	return err
}
