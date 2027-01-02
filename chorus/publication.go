// This file publishes messages and advances their stored sequence positions.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

type (
	// messageTarget keeps the public address separate from its stream key.
	messageTarget struct {
		Key  string
		Text string
		Name agentNames
	}

	// publishedMessage pairs the stored message with its position in the stream.
	publishedMessage struct {
		// event is the model and content saved in the stream.
		event messageEvent
		// position identifies the accepted entry and supplies its storage time.
		position messagePosition
		// reachabilityNotices describe recipients immediately before an agent send.
		reachabilityNotices []string
		// pinFailure is set when the message was published with pin but
		// Chorus could not confirm that it replaced the channel's pinned
		// message. Its text says what is known and how to check.
		pinFailure error
	}
)

// publish appends a message from sender to target ("#channel" or "@agent") under
// a per-target leased semaphore, optionally pins it as the channel's active
// collaboration manifest, commits the new head sequence to rmap via SetAndWait,
// releases the semaphore, drains any unread messages waiting for sender across
// all subscribed channels and direct messages, and—when no unread messages are
// immediately present and waitSec > 0—waits up to waitSec seconds for a reply,
// mention, or direct message. The result includes recipient reachability
// observed just before the message was posted. Publication proceeds even
// when those status checks fail.
func (s *swarmHandle) publish(
	ctx context.Context,
	sender string,
	target string,
	text string,
	replyTo int,
	pin bool,
	channel string,
	waitSec int,
	owner *watchProgram,
	guard commitGuard,
	advanceOwnSend bool,
) (string, error) {
	if strings.HasPrefix(target, "#") {
		if err := s.requireChannelMember(ctx, sender, target); err != nil {
			return "", err
		}
	}
	waitCtx := ctx
	drain := s.drainUnread(ctx, guard)
	if waitSec > 0 {
		claimed, release, err := s.acquireWatch(ctx, sender, owner)
		if err != nil {
			return "", err
		}
		defer release()
		// Losing the optional reply wait must never cancel the publication.
		waitCtx = claimed
	}
	if err := s.touchAgent(ctx, sender, s.clock(), false); err != nil {
		return "", err
	}

	var readErr error
	var unread unreadBatch
	var sent *publishedMessage
	var reportNote string
	var placement directPlacement
	var receiptTarget string
	if err := guard(ctx, nil, func(ctx context.Context) error {
		ctx, destination, releaseSpelling, err := s.claimMessageTarget(ctx, target)
		if err != nil {
			return err
		}
		defer releaseSpelling()
		receiptTarget = destination.Text
		if strings.HasPrefix(destination.Key, "#") {
			if err := s.requireChannelMember(ctx, sender, destination.Key); err != nil {
				return err
			}
		} else {
			// The guard holds sender's registration lease, so a channel
			// sender is subscribed to now cannot be removed before the
			// message is stored.
			placement, err = s.placeDirectMessage(ctx, sender, destination, channel)
			if err != nil {
				return err
			}
		}
		// With the sender's registration held, a concurrent read cannot
		// advance the positions we select before publication trims the stream.
		// A failed snapshot or changed stream affects only unread delivery.
		var pending unreadBatch
		pending, readErr = s.collectUnread(ctx, sender, "", defaultReadLimit, false)
		if readErr == nil && len(pending.cursors) > 0 {
			readErr = s.verifyReadTargets(ctx, sender, pending.cursors)
		}
		// Acquire a DM's optional channel lease before its inbox. Release
		// both before saving any unread positions or reading a reply.
		event := messageEvent{Sender: sender, Text: text, ReplyTo: replyTo}
		leaseCtx, unlock, association, notice, err := s.lockDirectChannel(
			ctx, placement.channel, "", channel != "" && channel != "none",
		)
		if err != nil {
			return err
		}
		event.Channel = association
		if notice != "" {
			placement.notice = notice
		}
		var appendErr error
		sent, appendErr = s.appendUnderSemaphore(leaseCtx, destination, event, nil, pin, "agent", advanceOwnSend)
		unlock()
		if appendErr != nil {
			return appendErr
		}
		// The message is published, so a failure to record it as a handoff
		// report changes only that note; the agent can reply again.
		var reportErr error
		if reportNote, reportErr = s.recordDepartureReport(ctx, sender, destination.Key, sent); reportErr != nil {
			recordDepartureError(ctx, reportErr)
			reportNote = fmt.Sprintf("! %s#%d: your handoff report could not be recorded. Reply again.", target, replyTo)
		}
		if readErr == nil && len(pending.cursors) > 0 {
			// When the selected batch reached the message just before this
			// post, the ordinary sender can advance over its own post too.
			if advanceOwnSend {
				for i := range pending.cursors {
					position := &pending.cursors[i]
					if position.target == destination.Key && position.through == sent.event.Seq-1 {
						position.through = sent.event.Seq
						break
					}
				}
			}
			unread, readErr = s.commitReadPositions(ctx, sender, pending)
		}
		return nil
	}); err != nil {
		return "", err
	}

	// Publication succeeded. A later read failure can change only the read
	// part of the result, and the optional wait holds no registration lease.
	if remaining := defaultReadLimit - len(unread.lines); readErr == nil && remaining > 0 {
		var later unreadBatch
		later, readErr = drain(ctx, sender, "", remaining, false)
		// The follow-up reads every target again from the saved positions.
		unread.lines = append(unread.lines, later.lines...)
		unread.more = later.more
	}
	if readErr == nil && len(unread.lines) == 0 && !unread.more && waitSec > 0 {
		unread, readErr = s.waitForUnread(waitCtx, sender, "", waitSec, defaultReadLimit, true, drain, owner, nil)
	}
	absent := sent.reachabilityNotices
	if sent.pinFailure != nil {
		absent = append(absent, "! "+sent.pinFailure.Error())
	}
	if reportNote != "" {
		absent = append(absent, reportNote)
	}
	if readErr != nil && !errors.Is(readErr, errWatchReplaced) && !errors.Is(readErr, errWatchProgramEnded) {
		absent = append(absent, readingUnavailableLine(ctx, readErr))
	}
	if placement.notice != "" {
		absent = append(absent, placement.notice)
	}
	return formatSendOutput(receiptTarget, sent.event.Seq, sent.event.Channel, absent, unread), nil
}

// claimMessageTarget holds the addressed spelling while the caller stores a
// direct message. A rename cannot claim that spelling while a sender writes
// into its earlier inbox. A channel pin saves the lead its lookup identified
// at publication, and does not block names still being assigned.
func (s *swarmHandle) claimMessageTarget(ctx context.Context, target string) (context.Context, messageTarget, func(), error) {
	destination := messageTarget{Key: target, Text: target}
	name, direct := strings.CutPrefix(target, "@")
	if !direct {
		return ctx, destination, func() {}, nil
	}
	ctx, release, err := acquireSpellingLease(ctx, s.rdb, name)
	if err != nil {
		return nil, messageTarget{}, nil, err
	}
	address, err := resolveAgentName(ctx, s.rdb, name, false)
	if err != nil {
		release()
		return nil, messageTarget{}, nil, err
	}
	destination.Key, destination.Name = "@"+address.Key, address.Names
	if address.Names.Swarm == s.name {
		destination.Text = "@" + address.Names.Current
	}
	return ctx, destination, release, nil
}

// appendUnderSemaphore acquires the 1-slot publication semaphore for target,
// increments the target sequence number, appends the message event to the
// target's Pulse stream, advances a plain sender's own cursor when caught
// up, records any channel @mentions and reply targets in rmap, and commits
// the updated head sequence to rmap via SetAndWait. Only then, still under the
// semaphore, does a pinned message replace the channel's pin, so the pin
// always names a published message and a send that fails before publication
// keeps the previous pin. A failure to replace the pin after publication is
// returned in the receipt's pinFailure, not as an error: the message is
// already visible.
func (s *swarmHandle) appendUnderSemaphore(
	ctx context.Context,
	destination messageTarget,
	event messageEvent,
	parent *messagePosition,
	pin bool,
	kind string,
	advanceSender bool,
) (*publishedMessage, error) {
	target := destination.Key
	ctx, release, err := s.acquireTargetLease(ctx, target)
	if err != nil {
		return nil, err
	}
	defer release()

	// The sender's declared model at publication time decides, once and for
	// good, whether this message came from a person; the role is free text and
	// never decides it. Sync first brings this server's copy up to date with
	// every write that completed before the send, so a who or join that just
	// finished through another server is included. It runs before the sequence
	// number is taken, so a failure leaves no gap in the numbering.
	if err := s.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync swarm state before publishing to %s: %w", target, err)
	}
	senderModel, _ := s.state.Get(modelMapKey(event.Sender))
	if participantKind(senderModel) != kind {
		return nil, fmt.Errorf("%w: %q belongs to a different participant kind", errHandleInUse, event.Sender)
	}
	event.Model = senderModel
	event.Human = senderModel == humanModel
	if err := s.nameSender(ctx, &event); err != nil {
		return nil, err
	}

	channel := strings.HasPrefix(target, "#")
	if channel {
		if err := s.requireOpenChannel(ctx, target); err != nil {
			return nil, err
		}
		if lead, ok := declaredLead(event.Text); pin && ok {
			address, err := resolveAgentName(ctx, s.rdb, lead, false)
			if err != nil {
				return nil, err
			}
			issued, err := s.acceptIssuedRecipient(ctx, address.Key, target)
			if err != nil {
				return nil, err
			}
			if address.Names.FirstID != "" {
				if address.Names.Swarm != s.name || !s.isRegistered(address.Key) {
					return nil, fmt.Errorf("%w: %q has no active registration here", errInvalidCallerState, lead)
				}
				if err := s.requireChannelMember(ctx, address.Key, target); err != nil {
					return nil, err
				}
			}
			if issued || address.Names.FirstID != "" {
				event.IssuedLead = address.Key
			}
		}
	} else {
		if err := s.acceptDirectRecipient(ctx, destination); err != nil {
			return nil, err
		}
		event.Audience = &messageAudience{Recipients: []string{strings.TrimPrefix(target, "@")}}
	}
	if parent != nil {
		event.Reply, _, err = s.resolveDashboardReply(ctx, event.Sender, target, *parent)
		if err != nil {
			return nil, err
		}
		event.ReplyTo = event.Reply.Seq
		event.ReplyToSender = event.Reply.Sender
	}

	var named sendMentions
	if channel {
		if kind != "agent" {
			if err := s.subscribePoster(ctx, event.Sender, target); err != nil {
				return nil, err
			}
		}
		// Pinning adds no wake of its own. A pinned message wakes the same
		// watchers as any channel message: the handles it mentions and the
		// author of the message it replies to. Replacing the board does not by
		// itself cost every member a model turn.
		if parent == nil && event.ReplyTo > 0 {
			event.ReplyToSender, err = s.findMessageSender(ctx, target, event.ReplyTo)
			if err != nil {
				return nil, err
			}
		}
		named, err = s.resolveMentions(ctx, &event)
		if err != nil {
			return nil, err
		}
	}
	// Observe reachability before storing the message. Publishing the head
	// can finish a waiting watch, even before the sender starts its reply wait.
	var notices []string
	if kind == "agent" {
		notices, err = s.absentLines(ctx, s.clock(), destination, &event, named)
		if err != nil {
			notices = append(notices, watchStatusUnavailable(ctx, err))
		}
	}
	payload, position, err := s.storeMessage(ctx, target, &event)
	if err != nil {
		return nil, err
	}
	seq := event.Seq
	// Publishing a message to an inbox also publishes every message stored
	// there before it, so the saved answers are matched to the stored replies
	// that remain, after this append and before the head moves.
	if !channel {
		if err := s.saveUnpublishedAnswers(ctx, target, event); err != nil {
			return nil, err
		}
	}

	// Mark a local poster or caught-up ordinary agent through its own post.
	if advanceSender && (channel || target == "@"+event.Sender) {
		curRaw, _ := s.state.Get(cursorMapKey(event.Sender, target))
		if kind != "agent" || parseSeq(curRaw) == seq-1 {
			if _, err := s.state.Set(ctx, cursorMapKey(event.Sender, target), strconv.Itoa(seq)); err != nil {
				return nil, fmt.Errorf("advance sender cursor for %s: %w", target, err)
			}
		}
	}

	var wake []string
	if channel {
		wake = event.wakes()
	}
	pinned := pin && channel
	if err := s.commitMessage(ctx, target, seq, wake); err != nil {
		if pinned {
			// The pin is written only after publication, so it still names
			// the previous message. The stored message can be published
			// already, when only the reply was lost, or with the next
			// message in target.
			return nil, fmt.Errorf("%w; the pinned message of %s was not replaced, and %s#%d is stored "+
				"and may appear there as an ordinary message; to replace the pinned message, send it again with pin",
				err, target, target, seq)
		}
		return nil, err
	}
	published := &publishedMessage{
		event: event, position: position, reachabilityNotices: notices,
	}
	if pinned {
		// Waiting until this server reads the pin back lets the sender's next
		// join through it show the new pin. A failure here can follow a write
		// that took effect, so the receipt asks the sender to check.
		if _, err := s.state.SetAndWait(ctx, pinMapKey(target), string(payload)); err != nil {
			published.pinFailure = fmt.Errorf("%s#%d is published, but Chorus could not confirm that it replaced "+
				"the pinned message of %s (%w); check the pin that join and the dashboard show: "+
				"if it is not %s#%d, send the message again with pin",
				target, seq, target, err, target, seq)
		}
	}
	return published, nil
}

// nameSender saves the name shown at publication on both posts and notices.
// Sender remains the registration key for replies, delivery and retention.
func (s *swarmHandle) nameSender(ctx context.Context, event *messageEvent) error {
	name, err := s.publicName(ctx, event.Sender)
	if err != nil {
		return err
	}
	if name != event.Sender {
		event.SenderName = name
	}
	return nil
}

// acceptDirectRecipient checks a renamed destination under its inbox lease.
// It cannot silently retarget a direct message if the name's history ended
// after resolution. Older addresses keep the normal issued-name rules.
func (s *swarmHandle) acceptDirectRecipient(ctx context.Context, to messageTarget) error {
	key := strings.TrimPrefix(to.Key, "@")
	if to.Name.FirstID == "" {
		_, err := s.acceptIssuedRecipient(ctx, key, "")
		return err
	}
	current, err := namesOf(ctx, s.rdb, key)
	if err != nil {
		return err
	}
	bound, err := agentBinding(ctx, s.rdb, key)
	if err != nil {
		return err
	}
	if current.FirstID != to.Name.FirstID || current.Swarm != s.name || bound != s.name || !s.isRegistered(key) {
		return fmt.Errorf("%w: %s cannot receive messages here. Check who for an agent to contact", errInvalidCallerState, to.Text)
	}
	_, err = s.acceptIssuedRecipient(ctx, key, "")
	return err
}

// commitMessage publishes message seq of target, already stored by
// storeMessage. It first records seq as the latest message that addresses each
// handle in wake (lowercase handles, or "all"), which is what wakes a reader
// that only listens for messages addressed to it, and then makes seq the
// target's head, which wakes every blocked reader to look. It waits until this
// server sees the new head. The caller holds target's lease and has synced the
// swarm state.
//
// Moving the head also publishes every message stored before seq whose own
// publication was cut short, so their wake records are raised first (see
// coverUnpublished). A record set here is never lowered by that: it names seq,
// the newest stored message.
func (s *swarmHandle) commitMessage(ctx context.Context, target string, seq int, wake []string) error {
	if err := s.coverUnpublished(ctx, target, seq); err != nil {
		return err
	}
	for _, h := range wake {
		if _, err := s.state.Set(ctx, mentionMapKey(h, target), strconv.Itoa(seq)); err != nil {
			return fmt.Errorf("record mention of %q in %s: %w", h, target, err)
		}
	}
	if _, err := s.state.SetAndWait(ctx, headMapKey(target), strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("commit head sequence for %s: %w", target, err)
	}
	return nil
}

// republishMessage finishes the publication of message seq of target when an
// earlier commitMessage for it may have been cut short. It only moves forward:
// a wake record or a head that already names seq or a later message is left as
// it is. So a message published in the meantime is never hidden, a wake record
// set by a later mention is never replaced by an older one, and a handle whose
// wake record was lost is woken unless it has read past seq already. Messages
// stored before seq that this publishes too are covered as in commitMessage.
// The caller holds target's lease and has synced the swarm state.
func (s *swarmHandle) republishMessage(ctx context.Context, target string, seq int, wake []string) error {
	if err := s.coverUnpublished(ctx, target, seq); err != nil {
		return err
	}
	for _, h := range wake {
		if err := s.raiseWakeRecord(ctx, target, h, seq); err != nil {
			return err
		}
	}
	if raw, _ := s.state.Get(headMapKey(target)); parseSeq(raw) >= seq {
		return nil
	}
	if _, err := s.state.SetAndWait(ctx, headMapKey(target), strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("commit head sequence for %s: %w", target, err)
	}
	return nil
}

// coverUnpublished raises, before the head of channel target moves to seq,
// the wake records of the messages that move publishes besides seq: those
// numbered after the current head and before seq. A send, departure line or
// notice stored there was cut short before its head write, and maybe before
// some of its wake records were written. Each handle such a message wakes
// (messageEvent.wakes) gets its record raised to the number of the latest of
// them that wakes it, unless the record is that high already. So when a head
// passes a message, every reader it wakes has a wake record at least as high,
// and a record never moves back. The retained stream is read only when there
// is such a message: a publication right after the head reads nothing. A
// message no longer retained is never read, so it wakes nobody. An inbox has
// no wake records. The caller holds target's lease and has synced the swarm
// state.
func (s *swarmHandle) coverUnpublished(ctx context.Context, target string, seq int) error {
	raw, _ := s.state.Get(headMapKey(target))
	head := parseSeq(raw)
	if !strings.HasPrefix(target, "#") || seq <= head+1 {
		return nil
	}
	events, _, err := s.snapshotTarget(ctx, target)
	if err != nil {
		return err
	}
	// latest is, for each handle, the number of the latest message it wakes.
	latest := map[string]int{}
	for _, event := range events {
		msg, ok := decodeStoredEntry(ctx, event, target)
		if !ok || msg.Seq <= head || msg.Seq >= seq {
			continue
		}
		for _, h := range msg.wakes() {
			latest[h] = max(latest[h], msg.Seq)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(latest)) {
		if err := s.raiseWakeRecord(ctx, target, h, latest[h]); err != nil {
			return err
		}
	}
	return nil
}

// raiseWakeRecord records seq as the latest message of channel target that
// wakes handle h, unless the record already names seq or a later message.
func (s *swarmHandle) raiseWakeRecord(ctx context.Context, target, h string, seq int) error {
	key := mentionMapKey(h, target)
	if raw, _ := s.state.Get(key); parseSeq(raw) >= seq {
		return nil
	}
	if _, err := s.state.Set(ctx, key, strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("record mention of %q in %s: %w", h, target, err)
	}
	return nil
}
