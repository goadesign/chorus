// This file counts retained messages addressed to a dashboard viewer and saves
// acknowledgements separately from agent presence, reads, and wake signals.
package chorus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/streaming"

	genview "github.com/goadesign/chorus/gen/view"
)

// dashboardConversation counts unseen messages while one source is read.
type dashboardConversation struct {
	// attention reports the count, oldest unseen message and displayed position.
	attention *genview.ConversationAttention
	// seenThrough is the saved sequence if its entry is still in the source.
	seenThrough int
}

// prefixDashboardSeen identifies the swarm's dashboard acknowledgement fields.
const prefixDashboardSeen = "seen:"

var (
	// errInvalidViewer identifies a reserved or nonhuman dashboard handle.
	errInvalidViewer = fmt.Errorf("%w: viewer must be a person's handle", errInvalidCallerState)
	// errInvalidPosition identifies an inbox or channel inconsistent with the viewer and peer.
	errInvalidPosition = fmt.Errorf("%w: invalid dashboard position", errInvalidCallerState)
)

// Seen acknowledges a displayed conversation for a person, so waiting
// dashboards can update their counts. Stale positions succeed unchanged.
func (v *viewService) Seen(ctx context.Context, p *genview.SeenPayload) error {
	ctx, span := startToolSpan(ctx, v.svc.tracer, "dashboard.seen", p.Swarm, p.Viewer)
	span.SetAttributes(attribute.String("chorus.source", p.Position.Source), attribute.Int("chorus.through", p.Position.Through))
	err := v.seen(ctx, p.Swarm, p.Viewer, p.Position)
	finishSpan(span, err)
	switch {
	case errors.Is(err, errInvalidViewer):
		return genview.MakeInvalidViewer(err)
	case errors.Is(err, errInvalidPosition):
		return genview.MakeInvalidPosition(err)
	default:
		return err
	}
}

// seen verifies the source and sender relationship before opening the swarm.
// The handle lease keeps registration from changing the viewer's kind during
// an acknowledgement. The target lease comes next, as for a join or leave.
func (v *viewService) seen(
	ctx context.Context, swarm, viewer string, position *genview.SeenPosition,
) error {
	if strings.EqualFold(viewer, "all") {
		return errInvalidViewer
	}
	dm := strings.HasPrefix(position.Source, "@")
	if dm != (position.Peer != nil) || (dm && (position.Source[1:] != viewer || *position.Peer == viewer)) {
		return errInvalidPosition
	}
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil {
		return err
	}
	if sw == nil {
		return nil
	}
	ctx, release, err := acquireHandleLease(ctx, sw.rdb, viewer)
	if err != nil {
		return err
	}
	defer release()
	return sw.acknowledgeDashboardPosition(ctx, viewer, position)
}

// dashboardViewerClaimed reports whether an active agent or local service
// currently uses the viewer's name, including a case variant of that name.
func (sw *swarmHandle) dashboardViewerClaimed(snap map[string]string, viewer string, now time.Time) bool {
	for key, raw := range snap {
		handle, ok := strings.CutPrefix(key, prefixAgent)
		if !ok || !strings.EqualFold(handle, viewer) || participantKind(snap[modelMapKey(handle)]) == humanModel {
			continue
		}
		if _, live := parseLiveAgentRecord(now, sw.onlineWindow, raw, sw.hasActiveWatch(handle)); live {
			return true
		}
	}
	return false
}

// channelAttention counts top-level mentions and replies to the viewer's exact
// handle. The viewer's own posts, departure lines and active pin still
// contribute to the last displayed position.
func channelAttention(
	ctx context.Context, snap map[string]string, viewer, generation string,
	ch *genview.Channel, messages []storedMessage,
) *genview.ConversationAttention {
	position := &genview.SeenPosition{Source: ch.Name, Generation: generation}
	conversation := dashboardConversation{
		attention:   &genview.ConversationAttention{Position: position},
		seenThrough: retainedSeenThrough(ctx, snap, viewer, position, messages),
	}
	for _, msg := range messages {
		if msg.Seq > ch.HeadSeq {
			continue
		}
		conversation.includePublished(msg)
		if msg.Seq <= conversation.seenThrough || msg.Gone != "" ||
			msg.Sender == viewer || (ch.Pin != nil && ch.Pin.Seq == msg.Seq) {
			continue
		}
		if msg.ReplyTo > 0 {
			if msg.ReplyToSender == viewer {
				conversation.countUnseen(msg.Seq)
			}
			continue
		}
		if mentionsHandle(extractMentionedHandles(msg.Text), viewer) {
			conversation.countUnseen(msg.Seq)
		}
	}
	if conversation.attention.Count == 0 {
		return nil
	}
	return conversation.attention
}

// appendInboxAttention counts the person's published incoming messages
// separately for each exact sender using that sender's saved position.
func appendInboxAttention(
	ctx context.Context, snap map[string]string, attention []*genview.ConversationAttention,
	viewer, source, generation string, head int, messages []storedMessage,
) []*genview.ConversationAttention {
	byPeer := make(map[string]dashboardConversation)
	for _, msg := range messages {
		if msg.Seq > head || msg.Gone != "" || msg.Sender == viewer {
			continue
		}
		conversation, exists := byPeer[msg.Sender]
		if !exists {
			peer := msg.Sender
			position := &genview.SeenPosition{Source: source, Generation: generation, Peer: &peer}
			conversation = dashboardConversation{
				attention:   &genview.ConversationAttention{Position: position},
				seenThrough: retainedSeenThrough(ctx, snap, viewer, position, messages),
			}
			byPeer[peer] = conversation
		}
		conversation.includePublished(msg)
		if msg.Seq > conversation.seenThrough {
			conversation.countUnseen(msg.Seq)
		}
	}
	for _, conversation := range byPeer {
		if conversation.attention.Count > 0 {
			attention = append(attention, conversation.attention)
		}
	}
	return attention
}

// retainedSeenThrough checks that the exact acknowledged entry still exists.
// Redis trims oldest first, so removal of the acknowledged entry also removes
// earlier messages. A newly created stream may reuse sequences after expiry.
func retainedSeenThrough(
	ctx context.Context, snap map[string]string, viewer string,
	position *genview.SeenPosition, messages []storedMessage,
) int {
	field := dashboardSeenField(viewer, position)
	through, anchor := dashboardSeenPosition(ctx, snap, field, position.Generation)
	if through == 0 {
		return 0
	}
	i, found := slices.BinarySearchFunc(messages, through, func(msg storedMessage, seq int) int {
		return cmp.Compare(msg.Seq, seq)
	})
	if !found || messages[i].entryID != anchor {
		return 0
	}
	if position.Peer != nil && messages[i].Sender != *position.Peer {
		trace.SpanFromContext(ctx).RecordError(fmt.Errorf("saved dashboard position %s names a different sender", field))
		return 0
	}
	return through
}

// acknowledgeDashboardPosition checks the committed head and current stream
// generation under the target lease, then advances only this person's field.
// The caller also holds the person's handle lease.
func (sw *swarmHandle) acknowledgeDashboardPosition(
	ctx context.Context, viewer string, position *genview.SeenPosition,
) error {
	ctx, release, err := sw.acquireTargetLease(ctx, position.Source)
	if err != nil {
		return err
	}
	defer release()
	if err := sw.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm before acknowledging dashboard position: %w", err)
	}
	snap := sw.state.Map()
	if sw.dashboardViewerClaimed(snap, viewer, sw.clock()) {
		return errInvalidViewer
	}
	if position.Through > parseSeq(snap[headMapKey(position.Source)]) {
		return nil
	}
	currentAnchor, err := sw.hasDashboardAnchor(ctx, position)
	if err != nil {
		return err
	}
	if !currentAnchor {
		return nil
	}
	field := dashboardSeenField(viewer, position)
	through, anchor := dashboardSeenPosition(ctx, snap, field, position.Generation)
	if through >= position.Through {
		prior := *position
		prior.Through, prior.Anchor = through, anchor
		if prior.Anchor == position.Anchor && prior.Through == position.Through {
			return nil
		}
		// The previous value may belong to an expired stream that reused
		// both generation and sequence. Keep it only while its entry exists.
		retained, err := sw.hasDashboardAnchor(ctx, &prior)
		if err != nil {
			if !errors.Is(err, errInvalidPosition) {
				return err
			}
			trace.SpanFromContext(ctx).RecordError(fmt.Errorf("verify saved dashboard position %s: %w", field, err))
		}
		if retained {
			return nil
		}
	}
	value := position.Generation + ":" + strconv.Itoa(position.Through) + ":" + position.Anchor
	if _, err := sw.state.SetAndWait(ctx, field, value); err != nil {
		return fmt.Errorf("save dashboard position: %w", err)
	}
	return nil
}

// hasDashboardAnchor verifies that an exact displayed message is still in
// this stream and matches the position. The target lease serializes this
// check with publishing and channel destruction.
func (sw *swarmHandle) hasDashboardAnchor(ctx context.Context, position *genview.SeenPosition) (bool, error) {
	generation, entry, err := sw.replayTargetPosition(ctx, position.Source, position.Anchor)
	if errors.Is(err, streaming.ErrInvalidReplayPosition) {
		return false, errInvalidPosition
	}
	if err != nil {
		return false, err
	}
	if generation != position.Generation || entry.ID() == "" {
		return false, nil
	}
	msg, ok := decodeStoredEntry(ctx, entry, position.Source)
	if !ok {
		return false, nil
	}
	if msg.Seq != position.Through || (position.Peer != nil && msg.Sender != *position.Peer) {
		return false, errInvalidPosition
	}
	return true, nil
}

// dashboardSeenField identifies one viewer's conversation in the swarm map.
// Channel fields end in the source so channel removal can delete them.
func dashboardSeenField(viewer string, position *genview.SeenPosition) string {
	key := prefixDashboardSeen + viewer + ":" + position.Source
	if position.Peer != nil {
		key += ":" + *position.Peer
	}
	return key
}

// dashboardSeenPosition reads a saved sequence and entry ID from the swarm
// snapshot. A malformed value is recorded and treated as absent. A value
// from an older stream generation is ignored.
func dashboardSeenPosition(ctx context.Context, snap map[string]string, field, generation string) (int, string) {
	raw, exists := snap[field]
	if !exists {
		return 0, ""
	}
	savedGeneration, rest, hasGeneration := strings.Cut(raw, ":")
	seq, anchor, hasAnchor := strings.Cut(rest, ":")
	through := parseSeq(seq)
	if !hasGeneration || savedGeneration == "" || !hasAnchor || through == 0 || !validDashboardAnchor(anchor) {
		trace.SpanFromContext(ctx).RecordError(fmt.Errorf("decode saved dashboard position %s", field))
		return 0, ""
	}
	if savedGeneration != generation {
		return 0, ""
	}
	return through, anchor
}

// validDashboardAnchor checks the two Redis stream ID numbers before a
// saved position can be used to search this stream.
func validDashboardAnchor(anchor string) bool {
	millis, ordinal, ok := strings.Cut(anchor, "-")
	if !ok || millis == "" || millis[0] == '0' || (len(ordinal) > 1 && ordinal[0] == '0') {
		return false
	}
	_, millisErr := strconv.ParseUint(millis, 10, 64)
	_, ordinalErr := strconv.ParseUint(ordinal, 10, 64)
	return millisErr == nil && ordinalErr == nil
}

// includePublished records the last displayed entry in the conversation.
func (c *dashboardConversation) includePublished(msg storedMessage) {
	position := c.attention.Position
	if msg.Seq >= position.Through {
		position.Through = msg.Seq
		position.Anchor = msg.entryID
	}
}

// countUnseen includes an unseen addressed sequence and identifies the oldest.
func (c *dashboardConversation) countUnseen(seq int) {
	if c.attention.Count == 0 || seq < c.attention.OldestSeq {
		c.attention.OldestSeq = seq
	}
	c.attention.Count++
}
