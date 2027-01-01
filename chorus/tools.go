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

// SwarmDirectory reads the established roster for a caller who has not
// registered. The temporary view never binds a handle or saves read positions.
func (s *Service) SwarmDirectory(ctx context.Context, p *genchorus.SwarmDirectoryPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "swarm_directory", p.Swarm, "")
	defer func() { finishSpan(span, err) }()
	sw, err := openSwarm(ctx, s.rdb, p.Swarm, s.swarmTTL, s.streamMaxLen, s.onlineWindow,
		s.clock, s.releaseTerminal, s.verifyBoundProcess, s.ownerIdentity)
	if err != nil {
		return nil, err
	}
	defer sw.close()
	directory, err := sw.directory(ctx, "")
	if err != nil {
		return nil, err
	}
	return textResult(directory), nil
}

// Who lists all participants, channels, subscriptions, and unread counts in the
// caller's swarm from the local in-memory Pulse replicated map.
func (s *Service) Who(ctx context.Context, p *genchorus.WhoPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "who", p.Swarm, p.Agent)
	defer func() {
		finishSpan(span, err)
	}()

	sw, err := s.registerMCPAgent(ctx, p.Agent, p.Swarm, p.Model, p.Role, nil)
	if err != nil {
		return nil, terminalRetryError(err, "swarm not listed and profile unchanged", "who")
	}
	directory, err := sw.directory(ctx, p.Agent)
	if err != nil {
		return nil, err
	}
	return textResult(directory), nil
}

// Join creates or subscribes the calling agent to one or more channels,
// returning a compact summary and the most recent tail messages.
func (s *Service) Join(ctx context.Context, p *genchorus.JoinPayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "join", p.Swarm, p.Agent)
	defer func() {
		finishSpan(span, err)
	}()

	topic := ""
	if p.Topic != nil {
		topic = *p.Topic
	}
	// The subscriptions are written under the same registration lease as the
	// registration itself; see registerParticipant. The terminal claim this
	// join verified is recorded under that lease too, so its backlog is
	// committed only while that claim still holds.
	var out string
	var guard commitGuard
	subscribe := func(ctx context.Context, sw *swarmHandle, claim terminalClaim) (err error) {
		if out, err = sw.joinChannels(ctx, p.Agent, p.Channels, topic, p.Tail, claim); err != nil {
			return err
		}
		guard = s.verifiedClaimGuard(ctx, sw, p.Agent, claim)
		return nil
	}
	sw, err := s.registerMCPAgent(ctx, p.Agent, p.Swarm, p.Model, p.Role, subscribe)
	if err != nil {
		return nil, terminalRetryError(err, "no channels joined by this call", "join")
	}
	// Drain only after registration and subscriptions have succeeded. The
	// ordinary read path owns the limit and the positions it delivers. The
	// join has already subscribed, so a claim that stops holding leaves its
	// answer and says that reading is unavailable.
	backlog, err := sw.drainUnread(ctx, guard)(ctx, p.Agent, "", defaultReadLimit, false)
	if err != nil {
		out += "\n" + readingUnavailableLine(ctx, err)
	}
	return sw.withWatchHint(ctx, p.Agent, formatJoinOutput(out, backlog), ""), nil
}

// Leave unsubscribes the calling agent from one or more channels and removes
// their server-side read watermarks.
func (s *Service) Leave(ctx context.Context, p *genchorus.LeavePayload) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "leave", "", p.Agent)
	defer func() {
		finishSpan(span, err)
	}()

	// Leave holds the handle's registration lease from the first check to the
	// last write, as a join of the same handle does. Without it a join could
	// register and subscribe between leaving the last channel and recording
	// the departure, and would then be recorded as left and lose its binding.
	ctx, release, err := acquireHandleLease(ctx, s.rdb, p.Agent)
	if err != nil {
		return nil, err
	}
	defer release()
	sw, err := s.resolveMCPAgentSwarm(ctx, p.Agent)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	raw, _ := sw.state.Get(agentMapKey(p.Agent))
	record, _ := parseAgentRecord(raw)
	if err := s.checkRegistrationOrigin(ctx, sw, p.Agent, record.Origin); err != nil {
		return nil, terminalRetryError(err, "subscriptions unchanged by this call", "leave")
	}
	if err := s.checkTerminalLeave(ctx, sw.name, p.Agent); err != nil {
		return nil, err
	}
	out, err := sw.leaveChannels(ctx, p.Agent, p.Channels)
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

	caller, err := s.resolveTerminalReader(ctx, p.Agent, p.WaitSec > 0)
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
		ctx, p.Agent, p.To, p.Text, replyTo, p.Pin, channel, p.WaitSec, caller.watch, caller.commit, caller.advanceOwnSend,
	)
	if err != nil {
		return nil, err
	}
	return sw.withWatchHint(ctx, p.Agent, out, ""), nil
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

	caller, err := s.resolveTerminalReader(ctx, p.Agent, p.WaitSec > 0)
	if err != nil {
		return nil, err
	}
	sw := caller.swarm
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	from := ""
	if p.From != nil {
		from = *p.From
	}
	out, err := sw.readUnread(ctx, p.Agent, from, p.WaitSec, p.Limit, p.MentionsOnly, caller.watch, caller.commit)
	if err != nil {
		return nil, err
	}
	return sw.withWatchHint(ctx, p.Agent, out, watchhint.KeepWatching), nil
}

// terminalRetryError reports the outcome and safe next action when a
// temporary terminal check prevented the requested action from taking effect.
func terminalRetryError(err error, outcome, tool string) error {
	if errors.Is(err, errClaimUnverified) {
		return fmt.Errorf("%s: %w. Retry %s.", outcome, err, tool)
	}
	return err
}
