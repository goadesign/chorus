// This file records departure and removes subscriptions and empty channels.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/streaming"
)

type (
	// pendingLeave names a leave in progress found in the swarm state: handle
	// was leaving channel and the record of it (see leavingMapKey) is still
	// there.
	pendingLeave struct {
		// handle is the member that was leaving.
		handle string
		// channel is the channel it was leaving.
		channel string
	}
)

// announceDeparture reserves channel and appends handle's departure line to
// it; see appendDeparture. The caller holds handle's registration lease.
func (s *swarmHandle) announceDeparture(ctx context.Context, handle, channel, gone string, lastSeen int64) error {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before announcing in %s: %w", channel, err)
	}
	// A call resumes a dormant agent without this lease, so the agent may
	// have resumed while this waited for the channel. Only a dormancy that
	// still stands is announced.
	if gone == goneExpired {
		raw, _ := s.state.Get(agentMapKey(handle))
		if rec, valid := parseAgentRecord(raw); !valid || rec.Gone != goneExpired || rec.Forgetting {
			return nil
		}
	}
	return s.appendDeparture(ctx, handle, channel, gone, lastSeen, "")
}

// appendDeparture tells channel that handle is gone: it appends one departure
// line (see messageEvent.Gone) and wakes the two parties most likely to be
// waiting on handle, as a mention would: the author of the channel's pin, who
// keeps the task board, and every sender of a message that addresses handle
// (a mention, "@all", or a reply to one of its messages) and that handle has
// not read. Chorus only reports: it never changes the pin or anyone's tasks.
//
// A channel is told once per absence that matters. No line is added while
// handle's latest departure line is of the same kind and newer than
// everything handle sent there and everything that addresses it, so a member
// that comes and goes without a word, or a departure repeated after a
// failure, adds no second line. A leave is always told, even right after the
// line that said the member was not reachable. The
// repeat still finishes what the first attempt may have left undone (see
// republishMessage).
//
// The line is about exactly this handle: "API" and "api" are two members and
// each gets its own line. Mentions are matched without regard to letter case,
// as everywhere else, so the wake records are keyed by lowercase handle.
//
// The caller holds handle's registration lease and channel's lease, and has
// synced the swarm state.
func (s *swarmHandle) appendDeparture(
	ctx context.Context, handle, channel, gone string, lastSeen int64, requestID string,
) error {
	if _, exists := s.state.Get(channelMapKey(channel)); !exists {
		return nil
	}
	close, err := s.channelClose(channel)
	if err != nil || close.ArchivedAt != 0 {
		return err
	}
	events, generation, err := s.snapshotTarget(ctx, channel)
	if err != nil || close.closing() && generation != close.Generation {
		return err
	}
	// read is the last message of channel that handle read.
	rawRead, _ := s.state.Get(cursorMapKey(handle, channel))
	read := parseSeq(rawRead)
	rawPin, _ := s.state.Get(pinMapKey(channel))
	// A pin or a message that cannot be decoded names nobody to wake. The
	// departure is recorded without it, so that damaged data in one channel
	// cannot stop Join, which settles waiting departures.
	var pin messageEvent
	if rawPin != "" {
		if err := json.Unmarshal([]byte(rawPin), &pin); err != nil {
			trace.SpanFromContext(ctx).RecordError(fmt.Errorf("decode pin of %s: %w", channel, err))
			// A failed decode can leave some fields filled; none is used.
			pin = messageEvent{}
		}
	}
	msgs, _, err := channelMessages(ctx, events, channel, rawPin)
	if err != nil {
		return err
	}
	// announced is the sequence number of handle's latest departure line when
	// that line is of the same kind as this departure, and since reports
	// whether handle sent or was addressed by a later message. own is the
	// line of this very departure, known by its kind and time, when an
	// earlier attempt already wrote it.
	var announced, own int
	var since bool
	var wake []string
	for _, msg := range msgs {
		switch {
		case msg.Gone != "":
			if msg.Sender == handle {
				announced, since = 0, false
				if msg.Gone == gone {
					announced = msg.Seq
				}
				if msg.Gone == gone && msg.LastSeenUnix == lastSeen {
					own = msg.Seq
				}
			}
			continue
		case msg.writtenByChorus():
			continue
		case msg.Sender == handle:
			since = true
		case messageAddresses(msg.messageEvent, channel, handle):
			since = true
			if sender := strings.ToLower(msg.Sender); msg.Seq > read && !slices.Contains(wake, sender) {
				wake = append(wake, sender)
			}
		}
	}
	if pin.Sender != "" && pin.Sender != handle {
		if author := strings.ToLower(pin.Sender); !slices.Contains(wake, author) {
			wake = append(wake, author)
		}
	}

	// One departure gets one line, however often it is attempted and whatever
	// was written in between. A member that departs again without having sent
	// or been addressed since its last line gets no new line either.
	if own > 0 {
		return s.republishMessage(ctx, channel, own, wake)
	}
	if announced > 0 && !since {
		return s.republishMessage(ctx, channel, announced, wake)
	}
	model, _ := s.state.Get(modelMapKey(handle))
	// The line saves whom it wakes, because its text addresses nobody. A
	// line published again above wakes the handles found now through their
	// wake records only; see wakeReader.wokenBy.
	event := messageEvent{
		Sender:       handle,
		Model:        model,
		Gone:         gone,
		LastSeenUnix: lastSeen,
		Woke:         wake,
	}
	if err := s.nameSender(ctx, &event); err != nil {
		return err
	}
	event.Text = formatDepartureText(event.displaySender(), gone, channel)
	if requestID != "" {
		event.Departure = &departureLine{RequestID: requestID, Handle: handle, State: departureCompleted}
	}
	if saved, err := s.storeDepartureMessage(ctx, channel, &event, close); err != nil || !saved {
		return err
	}
	return s.commitMessage(ctx, channel, event.Seq, wake)
}

// dropSubscription removes handle's subscription to channel under the
// channel's lease, the lease join and leave hold. When no other registered
// handle is subscribed, it removes the channel with its messages and pin, as
// the leave of its last member would; nobody is told, since nobody is left.
// A dormant member keeps a channel alive, so without this its forget would
// leave a channel nobody can read until the whole swarm expires.
func (s *swarmHandle) dropSubscription(ctx context.Context, handle, channel string) error {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before unsubscribing %q from %s: %w", handle, channel, err)
	}
	close, err := s.channelClose(channel)
	if err != nil {
		return err
	}
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	subsByAgent := s.channelSubscriptions(snap, s.clock(), bindings)
	delete(subsByAgent, handle)
	if !close.readOnly() && !hasChannelSubscribers(channel, subsByAgent) {
		// handle's own subscription is removed only after the channel is,
		// so a purge that fails partway is found and finished by the next
		// attempt. Purging a channel that is already gone changes nothing.
		others := maps.Clone(snap)
		delete(others, subMapKey(handle))
		if err := s.purgeChannel(ctx, channel, others); err != nil {
			return err
		}
	}
	if _, _, err := s.state.RemoveValues(ctx, subMapKey(handle), channel); err != nil {
		return fmt.Errorf("unsubscribe %q from %s: %w", handle, channel, err)
	}
	if close.closing() {
		_, err = s.settleChannelClose(ctx, channel, close)
	}
	return err
}

// dropMembership deletes the role, model, subscriptions and channel read
// positions stored for handle. The read position in the handle's own inbox
// stays: direct messages are kept as long as the swarm, and a handle that
// registers again must not be shown the ones it already read. The caller holds
// the handle's registration lease.
func (s *swarmHandle) dropMembership(ctx context.Context, handle string) error {
	keys := []string{subMapKey(handle), roleMapKey(handle), modelMapKey(handle), announcedMapKey(handle, "@"+handle)}
	channelCursors := prefixCursor + handle + ":#"
	channelAnnouncements := prefixAnnounced + handle + ":#"
	for k := range s.state.Map() {
		if strings.HasPrefix(k, channelCursors) || strings.HasPrefix(k, channelAnnouncements) {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		if _, err := s.state.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}

// leaveChannels unsubscribes agent from one or more channels. In each channel
// the present members that stay are told that agent left; a channel in which
// none stays is removed with its topic, pin, messages and counters, and with
// the read positions and subscriptions that expired members still held for it.
// When agent has no subscribed channel left, leaveChannels records it as a
// handle that left (see recordLeft). The caller holds agent's registration
// lease, which keeps a join of the same handle from landing between these
// steps and being recorded as left.
//
// Each channel's leave keeps a record of itself (see leavingMapKey) until the
// whole call is done, including the step for a handle with no channel left. A
// call that stops partway therefore leaves a record behind, and the member's
// retry or the next periodic check (see resumeLeave) does what is missing.
func (s *swarmHandle) leaveChannels(ctx context.Context, agent string, channels []string) (string, error) {
	now := s.clock()
	unique := deduplicateStrings(channels)
	var remaining []string
	for _, ch := range unique {
		subs, err := s.leaveChannel(ctx, agent, ch, now)
		if err != nil {
			return "", err
		}
		remaining = subs
	}
	if len(remaining) > 0 {
		if err := s.touchAgent(ctx, agent, now, true); err != nil {
			return "", err
		}
	} else if err := s.recordLeft(ctx, agent, now.Unix()); err != nil {
		return "", err
	}
	for _, ch := range unique {
		if err := s.closeLeave(ctx, agent, ch); err != nil {
			return "", err
		}
	}
	return "left " + strings.Join(unique, ", "), nil
}

// leaveChannel removes agent's subscription to one channel and returns the
// channels agent is still subscribed to. When present members remain in the
// channel it tells them agent left (see appendDeparture); when none remains it
// removes the channel. It holds the channel's lease for the whole decision,
// the same lease joinChannel holds, so a member that joins at the same moment
// is either counted here or creates the channel anew afterwards. The caller
// holds agent's registration lease and calls closeLeave once the whole leave
// is done.
//
// The steps are ordered so that a failure never shows a leave that did not
// happen and never hides one that did. A record that the leave is in progress
// is written first (see leavingMapKey) and the subscription is removed second.
// If the leave stops in between, the record is found with the subscription
// still there: agent is still a member and was told the leave failed, so
// nothing is announced. If it stops later, the record is found with the
// subscription gone, and agent's retry or the next periodic check finishes
// the leave. A channel agent was not subscribed to gets no record and no line.
func (s *swarmHandle) leaveChannel(
	ctx context.Context, agent, channel string, now time.Time,
) (remaining []string, err error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync swarm state before leaving %s: %w", channel, err)
	}
	// An earlier attempt that removed the subscription left its record: keep
	// it, so the line it may have written is recognized by its time.
	raw, leaving := s.state.Get(leavingMapKey(agent, channel))
	rec := parseLeaveRecord(raw)
	if subs, _ := s.state.GetValues(subMapKey(agent)); slices.Contains(subs, channel) {
		close, err := s.channelClose(channel)
		if err != nil {
			return nil, err
		}
		if close.closing() {
			rec = s.closingLeaveRecord(s.state.Map(), agent, channel, close, "", nil)
		} else {
			requestID, err := s.checkRequestedLeave(ctx, agent, channel)
			if err != nil {
				return nil, err
			}
			rec = leaveRecord{LeftUnix: now.Unix(), RequestID: requestID}
		}
		leaving = true
		if err := s.setLeaveRecord(ctx, agent, channel, rec); err != nil {
			return nil, err
		}
	}
	remaining, _, err = s.state.RemoveValues(ctx, subMapKey(agent), channel)
	if err != nil {
		return nil, fmt.Errorf("unsubscribe %q from %s: %w", agent, channel, err)
	}
	return remaining, s.finishLeave(ctx, agent, channel, rec, leaving, now)
}

// resumeLeave settles a leave that stopped partway, found by its record (see
// leavingMapKey), on behalf of the periodic check. If the subscription is gone
// the rest is owed: the channel is told, a handle with no channel left is
// recorded as left, and the record is removed last. Nothing has registered
// handle again since the leave began: a registration settles the handle's
// unfinished leaves itself (see supersedeLeaves), under the same lease.
func (s *swarmHandle) resumeLeave(
	ctx context.Context, handle, channel string, now time.Time,
) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	rec, left, err := s.tellLeave(ctx, handle, channel, now)
	if err != nil || !left {
		return err
	}
	if subs, _ := s.state.GetValues(subMapKey(handle)); len(subs) == 0 {
		if err := s.recordLeft(ctx, handle, rec.LeftUnix); err != nil {
			return err
		}
	}
	return s.closeLeave(ctx, handle, channel)
}

// supersedeLeaves settles the leaves of handle that stopped partway, on behalf
// of a registration of handle that has just been accepted. A channel handle
// has left and not joined again is still told. Handle itself is not recorded
// as left, whatever its subscriptions: the new registration is the later
// decision and stands. Afterwards no record of an older leave remains that a
// periodic check could act on. The caller holds handle's registration lease
// and has synced the swarm state under it.
func (s *swarmHandle) supersedeLeaves(ctx context.Context, handle string, now time.Time) error {
	var channels []string
	for _, k := range s.state.Keys() {
		if channel, ok := strings.CutPrefix(k, prefixLeaving+handle+":"); ok {
			channels = append(channels, channel)
		}
	}
	slices.Sort(channels)
	for _, channel := range channels {
		_, left, err := s.tellLeave(ctx, handle, channel, now)
		if err != nil {
			return err
		}
		if !left {
			continue
		}
		if err := s.closeLeave(ctx, handle, channel); err != nil {
			return err
		}
	}
	return nil
}

// tellLeave does the channel's part of a leave that stopped partway, under the
// channel's lease. It returns left false when there is nothing to finish:
// the record is gone, or handle is subscribed to channel, in which case the
// leave never took effect or handle has joined again, and the record is
// dropped without a line. Otherwise the subscription is gone: the members that
// stay are told (see finishLeave), and tellLeave returns the record with left
// true. The caller then finishes the leave and calls closeLeave. The caller
// holds handle's registration lease.
func (s *swarmHandle) tellLeave(
	ctx context.Context, handle, channel string, now time.Time,
) (rec leaveRecord, left bool, err error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return leaveRecord{}, false, err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return leaveRecord{}, false, fmt.Errorf("sync swarm state before finishing a leave of %s: %w", channel, err)
	}
	raw, pending := s.state.Get(leavingMapKey(handle, channel))
	if !pending {
		return leaveRecord{}, false, nil
	}
	if subs, _ := s.state.GetValues(subMapKey(handle)); slices.Contains(subs, channel) {
		if _, err := s.state.Delete(ctx, leavingMapKey(handle, channel)); err != nil {
			return leaveRecord{}, false, fmt.Errorf("delete the record of an abandoned leave of %s: %w", channel, err)
		}
		return leaveRecord{}, false, nil
	}
	rec = parseLeaveRecord(raw)
	return rec, true, s.finishLeave(ctx, handle, channel, rec, true, now)
}

// finishLeave does for channel what follows the removal of agent's
// subscription: it tells the present members that stay, or removes the channel
// when none stays. It can be repeated: appendDeparture recognizes a line it
// already wrote, and a removed channel is marked in the record so that a later
// channel of the same name is left alone.
//
// pending says whether agent was a member when the leave began, that is,
// whether rec is the record of this leave; a leave of a channel agent never
// joined announces nothing. The caller holds agent's registration lease and
// channel's lease, and has synced the swarm state.
func (s *swarmHandle) finishLeave(
	ctx context.Context, agent, channel string, rec leaveRecord, pending bool, now time.Time,
) error {
	if rec.ChannelRemoved {
		return nil
	}
	if rec.Close != nil {
		return s.finishClosingLeave(ctx, agent, channel, rec)
	}
	close, err := s.channelClose(channel)
	if err != nil {
		return err
	}
	if close.readOnly() {
		if pending && !rec.ChannelDone {
			if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
				return err
			}
			if err := s.recordChannelDone(ctx, agent, channel, rec); err != nil {
				return err
			}
		}
		_, err := s.settleChannelClose(ctx, channel, close)
		return err
	}
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	// This server's copy may not show the removed subscription yet, so agent
	// is left out of the count explicitly.
	subsByAgent := s.channelSubscriptions(snap, now, bindings)
	subsByAgent[agent] = slices.DeleteFunc(slices.Clone(subsByAgent[agent]), func(c string) bool {
		return c == channel
	})
	if hasChannelSubscribers(channel, subsByAgent) {
		if !pending {
			return nil
		}
		if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
			return err
		}
		return s.endCompletedDeparture(ctx, agent, channel, rec.RequestID)
	}
	if rec.RequestID != "" {
		// A person asked for this departure, so it removes nobody's history:
		// the channel keeps its messages and loses only its pin, which can
		// then no longer direct a member who joins later.
		if !pending {
			return nil
		}
		if _, err := s.state.Delete(ctx, pinMapKey(channel)); err != nil {
			return fmt.Errorf("retire the pin of %s: %w", channel, err)
		}
		if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
			return err
		}
		return s.endCompletedDeparture(ctx, agent, channel, rec.RequestID)
	}
	if err := s.purgeChannel(ctx, channel, snap); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	// purgeChannel marks the records it finds in snap, which may not hold the
	// one this leave has just written.
	rec.ChannelRemoved = true
	return s.setLeaveRecord(ctx, agent, channel, rec)
}

// recordLeft finishes the departure of a handle that has no subscribed channel
// left: it deletes the role and model the handle declared, records the handle
// as one that left at the Unix time left, so the swarm can still tell a sender
// that mentions it when it went, and then removes the binding of the handle
// to this swarm. Every step can be repeated. A failure before the record is
// written leaves a handle that still reads as registered, and the record of
// the leave in progress makes the next periodic check run recordLeft again.
// The binding goes after the record because a registered handle is always
// bound (see parseRegisteredRecord); a failure in between leaves a binding to
// a handle that left, which no caller counts. The caller holds the handle's
// registration lease. The inbox lease orders retirement with direct sends.
func (s *swarmHandle) recordLeft(ctx context.Context, agent string, left int64) error {
	ctx, release, err := s.acquireTargetLease(ctx, "@"+agent)
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.changeWatch(ctx, agent, "forget"); err != nil {
		return err
	}
	if _, err := s.state.Delete(ctx, roleMapKey(agent)); err != nil {
		return fmt.Errorf("delete role of departed agent %q: %w", agent, err)
	}
	if _, err := s.state.Delete(ctx, modelMapKey(agent)); err != nil {
		return fmt.Errorf("delete model of departed agent %q: %w", agent, err)
	}
	raw, _ := s.state.Get(agentMapKey(agent))
	previous, _ := parseAgentRecord(raw)
	encoded, err := encodeAgentRecord(agentRecord{LastSeenUnix: left, Gone: goneLeft, IssuedName: previous.IssuedName})
	if err != nil {
		return err
	}
	// SetAndWait makes this server see the departure before it checks the
	// handle's next call.
	if _, err := s.state.SetAndWait(ctx, agentMapKey(agent), encoded); err != nil {
		return fmt.Errorf("record departure of %q: %w", agent, err)
	}
	if err := unbindParticipant(ctx, s.rdb, agent, s.name); err != nil {
		return err
	}
	s.onLeft(ctx, s.name, agent)
	return nil
}

// setLeaveRecord stores rec as the record of agent's leave of channel.
func (s *swarmHandle) setLeaveRecord(
	ctx context.Context, agent, channel string, rec leaveRecord,
) error {
	encoded, err := encodeLeaveRecord(rec)
	if err != nil {
		return err
	}
	if _, err := s.state.Set(ctx, leavingMapKey(agent, channel), encoded); err != nil {
		return fmt.Errorf("record that %q is leaving %s: %w", agent, channel, err)
	}
	return nil
}

// closeLeave removes agent's read position in channel and then the record of
// the leave, the two things a leave keeps until everything else is done: the
// read position because a repeated departure line wakes by what agent had not
// read, the record because it is what makes the leave resumable. The caller
// holds agent's registration lease but not the channel's, which is why a
// channel removal marks leave records with a conditional write (see
// purgeChannel).
func (s *swarmHandle) closeLeave(ctx context.Context, agent, channel string) error {
	if _, err := s.state.Delete(ctx, cursorMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete cursor for %s: %w", channel, err)
	}
	if _, err := s.state.Delete(ctx, announcedMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete announced position for %s: %w", channel, err)
	}
	if _, err := s.state.Delete(ctx, leavingMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete the record of the leave of %s: %w", channel, err)
	}
	return nil
}

// purgeChannel destroys a channel's Pulse stream and deletes its metadata,
// pinned manifest, sequence counters, mention watermarks and dashboard
// acknowledgements after the last present subscriber leaves. It also deletes
// read positions and subscriptions left by expired members. A later channel of
// the same name starts numbering messages again, and an old position would
// hide its first messages.
// The records of leaves in progress are marked (see leaveRecord): a channel
// that no longer exists owes nobody a departure line, and a later channel of
// the same name must not receive one. The caller holds the channel's lease.
func (s *swarmHandle) purgeChannel(ctx context.Context, channel string, snap map[string]string) error {
	if stream, err := s.openStream(channel); err == nil {
		if err := stream.Destroy(ctx); err != nil &&
			!errors.Is(err, streaming.ErrStreamNotFound) &&
			!errors.Is(err, streaming.ErrStreamDestroyed) {
			return fmt.Errorf("destroy stream for %s: %w", channel, err)
		}
	}
	keys := []string{
		pinMapKey(channel),
		channelMapKey(channel),
		headMapKey(channel),
		seqMapKey(channel),
		channelCloseKey(channel),
		launchEpochKey(channel),
	}
	channelSuffix := ":" + channel
	for k := range snap {
		switch {
		case strings.HasSuffix(k, channelSuffix) &&
			(strings.HasPrefix(k, prefixMention) || strings.HasPrefix(k, prefixCursor) ||
				strings.HasPrefix(k, prefixAnnounced) ||
				strings.HasPrefix(k, prefixDashboardSeen) || strings.HasPrefix(k, prefixQuestionDismissals) ||
				strings.HasPrefix(k, prefixDeparture)):
			keys = append(keys, k)
		case strings.HasSuffix(k, channelSuffix) && strings.HasPrefix(k, prefixLeaving):
			rec := parseLeaveRecord(snap[k])
			rec.ChannelRemoved = true
			encoded, err := encodeLeaveRecord(rec)
			if err != nil {
				return err
			}
			// The member's own leave deletes this record without holding
			// the channel's lease. The write applies only to the value read
			// above, so a record deleted in the meantime stays deleted.
			if _, _, _, err := s.state.TestAndSetEx(ctx, k, snap[k], encoded); err != nil {
				return fmt.Errorf("mark %s after removing %s: %w", k, channel, err)
			}
		case strings.HasPrefix(k, prefixSub):
			if subs, _ := s.state.GetValues(k); !slices.Contains(subs, channel) {
				continue
			}
			if _, _, err := s.state.RemoveValues(ctx, k, channel); err != nil {
				return fmt.Errorf("unsubscribe %s from removed %s: %w", k, channel, err)
			}
		}
	}
	for _, k := range keys {
		if _, err := s.state.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}
