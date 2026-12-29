// A closing subscription uses the ordinary durable leave record, with a
// close reference and an optional final update to finish after removal.
package chorus

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type channelCloseLeave struct {
	// Generation prevents retries from publishing into a future channel.
	Generation string `json:"generation"`
	// Reference identifies one removal across a crash between writes.
	Reference string `json:"reference"`
	// Note is the departing agent's optional update, or empty.
	Note string `json:"note,omitempty"`
	// RemovedBy is set only when a person removed the subscription.
	RemovedBy string `json:"removed_by,omitempty"`
}

// leaveClosingChannel verifies the active request and exact registration under
// the ordinary locks, removes membership, and then finishes the durable leave.
// The caller holds the member's registration lease.
func (s *swarmHandle) leaveClosingChannel(
	ctx context.Context, agent, channel, reference, viewer string, note *string,
) error {
	remaining, leftAt, err := s.removeClosingSubscription(ctx, agent, channel, reference, viewer, note)
	if err != nil {
		return err
	}
	if len(remaining) == 0 {
		if err := s.recordLeft(ctx, agent, leftAt); err != nil {
			return err
		}
	} else if viewer == "" {
		if err := s.touchAgent(ctx, agent, s.clock(), true); err != nil {
			return err
		}
	}
	return s.closeLeave(ctx, agent, channel)
}

// removeClosingSubscription holds the channel lease until membership removal
// and its channel effects have completed.
func (s *swarmHandle) removeClosingSubscription(
	ctx context.Context, agent, channel, reference, viewer string, note *string,
) ([]string, int64, error) {
	ctx, unlock, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	generation, close, err := s.currentChannelClose(ctx, channel)
	if err != nil {
		return nil, 0, err
	}
	if viewer != "" {
		if err := s.checkChannelCloseViewer(ctx, viewer); err != nil {
			return nil, 0, err
		}
	}
	snap := s.state.Map()
	agentRec, registered := parseAgentRecord(snap[agentMapKey(agent)])
	if reference != close.reference(agent, agentRec.RegistrationID) ||
		!registered || agentRec.ended() || isHTTPParticipant(snap[modelMapKey(agent)]) {
		return nil, 0, errChannelChanged
	}
	raw, _ := s.state.Get(leavingMapKey(agent, channel))
	leave := parseLeaveRecord(raw)
	subs, _ := s.state.GetValues(subMapKey(agent))
	if !slices.Contains(subs, channel) {
		if leave.Close == nil || leave.Close.Reference != reference {
			return nil, 0, errChannelChanged
		}
		return subs, leave.LeftUnix, s.finishClosingLeave(ctx, agent, channel, leave)
	}
	if !close.closing() {
		return nil, 0, errChannelChanged
	}
	if generation == "" && note != nil {
		return nil, 0, fmt.Errorf("%w: the channel history expired; finish leaving without a final note", errInvalidCallerState)
	}
	leave = s.closingLeaveRecord(snap, agent, channel, close, viewer, note)
	if err := s.setLeaveRecord(ctx, agent, channel, leave); err != nil {
		return nil, 0, err
	}
	remaining, _, err := s.state.RemoveValues(ctx, subMapKey(agent), channel)
	if err != nil {
		return nil, 0, fmt.Errorf("remove %q from closing %s: %w", agent, channel, err)
	}
	return remaining, leave.LeftUnix, s.finishClosingLeave(ctx, agent, channel, leave)
}

// closingLeaveRecord retains any earlier individual request only long enough
// to end it once this subscription has left.
func (s *swarmHandle) closingLeaveRecord(
	snap map[string]string, agent, channel string, close channelClose, viewer string, note *string,
) leaveRecord {
	member, _ := parseAgentRecord(snap[agentMapKey(agent)])
	individual, _ := pendingDeparture(snap, agent, channel)
	leave := leaveRecord{
		LeftUnix: s.clock().Unix(), RequestID: individual.ID,
		Close: &channelCloseLeave{
			Generation: close.Generation,
			Reference:  close.reference(agent, member.RegistrationID), RemovedBy: viewer,
		},
	}
	if note != nil {
		leave.Close.Note = *note
	}
	return leave
}

// finishClosingLeave delivers the optional note and ends the former
// subscription's individual request. It is safe to run after cancellation
// because removal already committed under the close's channel lease.
func (s *swarmHandle) finishClosingLeave(
	ctx context.Context, agent, channel string, leave leaveRecord,
) error {
	close, err := s.channelClose(channel)
	if err != nil {
		return err
	}
	if !leave.ChannelDone && leave.Close.Generation == close.Generation {
		// Publish the close before any final notes, even if the caller found
		// an interrupted close after the notice had not yet been delivered.
		if _, err := s.settleChannelClose(ctx, channel, close); err != nil {
			return err
		}
		generation, err := s.currentChannelGeneration(ctx, channel)
		if err != nil {
			return err
		}
		if generation == leave.Close.Generation {
			if err := s.publishClosingLeave(ctx, agent, channel, leave); err != nil {
				return err
			}
		}
		if err := s.recordChannelDone(ctx, agent, channel, leave); err != nil {
			return err
		}
	}
	_, err = s.settleChannelClose(ctx, channel, close)
	return err
}

// recordChannelDone ends the departure request that agent's leave completes
// and records that a closing channel has been told about the leave. The caller
// decides next whether the channel can be archived, from this server's copy of
// the swarm state. So recordChannelDone returns only once that copy shows the
// removed subscription and this record. Without the wait, the copy could still
// show the leave as unfinished, and the last removal would answer "closing"
// until the next periodic check. The caller holds agent's registration lease
// and channel's lease.
func (s *swarmHandle) recordChannelDone(
	ctx context.Context, agent, channel string, leave leaveRecord,
) error {
	if err := s.endCompletedDeparture(ctx, agent, channel, leave.RequestID); err != nil {
		return err
	}
	leave.ChannelDone = true
	if leave.Close != nil {
		leave.Close.Note = ""
	}
	if err := s.setLeaveRecord(ctx, agent, channel, leave); err != nil {
		return err
	}
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync the finished leave of %s: %w", channel, err)
	}
	return nil
}

// publishClosingLeave finishes the note and departure in the retained generation.
func (s *swarmHandle) publishClosingLeave(
	ctx context.Context, agent, channel string, leave leaveRecord,
) error {
	if leave.Close.Note != "" {
		model, _ := s.state.Get(modelMapKey(agent))
		event := messageEvent{
			Sender: agent, Model: model, Text: leave.Close.Note, CloseRemoval: leave.Close.Reference,
		}
		if err := s.publishCloseEvent(ctx, channel, leave.Close.Generation, event); err != nil {
			return err
		}
	}
	if leave.Close.RemovedBy == "" {
		if err := s.appendDeparture(ctx, agent, channel, goneLeft, leave.LeftUnix, ""); err != nil {
			return err
		}
	} else {
		event := messageEvent{
			Sender: agent, Gone: goneLeft, LastSeenUnix: leave.LeftUnix,
			Text:         fmt.Sprintf("@%s removed @%s from %s.", leave.Close.RemovedBy, agent, channel),
			CloseRemoval: leave.Close.Reference,
		}
		if err := s.publishCloseEvent(ctx, channel, leave.Close.Generation, event); err != nil {
			return err
		}
	}
	return nil
}

// channelCloseInstruction tells a current subscriber how to finish after its
// active work. The reference comes from this registration's authenticated read.
func channelCloseInstruction(snap map[string]string, agent, channel string, rec channelClose) string {
	member, _ := parseAgentRecord(snap[agentMapKey(agent)])
	return fmt.Sprintf(
		"! %s is closing. Finish your active work, then call complete_channel_close with channel %q and request %q. You can include a final note.",
		channel, channel, rec.reference(agent, member.RegistrationID),
	)
}

// closeInstructions adds outstanding actions even after their notice was
// read or trimmed. Only a current channel subscription can receive one.
func (s *swarmHandle) closeInstructions(snap map[string]string, agent, from string) ([]string, error) {
	subs, _ := s.state.GetValues(subMapKey(agent))
	var lines []string
	for _, target := range subs {
		if !strings.HasPrefix(target, "#") || from != "" && from != target {
			continue
		}
		rec, err := readChannelClose(snap[channelCloseKey(target)])
		if err != nil {
			return nil, err
		}
		if rec.closing() {
			lines = append(lines, channelCloseInstruction(snap, agent, target, rec))
		}
	}
	return lines, nil
}
