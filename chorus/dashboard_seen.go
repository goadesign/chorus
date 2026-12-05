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

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/streaming"

	genview "github.com/goadesign/chorus/gen/view"
)

// attentionCandidate contains only the published sequence numbers needed to
// count one conversation after loading the person's saved position.
type attentionCandidate struct {
	// position names the stream and latest message displayed in the conversation.
	position genview.SeenPosition
	// messages is the source's existing retained history, shared across an inbox's peers.
	messages []storedMessage
	// addressed lists the retained message numbers that address the viewer.
	addressed []int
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
	dm := strings.HasPrefix(position.Source, "@")
	if dm != (position.Peer != nil) || (dm && (position.Source[1:] != viewer || *position.Peer == viewer)) {
		return errInvalidPosition
	}
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil {
		return err
	}
	if sw == nil {
		return validateDashboardViewer(nil, viewer)
	}
	ctx, release, err := acquireHandleLease(ctx, sw.rdb, viewer)
	if err != nil {
		return err
	}
	defer release()
	return sw.acknowledgeDashboardPosition(ctx, viewer, position)
}

// validateDashboardViewer allows an unregistered person to read what was sent
// to them. A reserved broadcast name or a name already known as an agent or
// service is unavailable, including another spelling of the same name.
func validateDashboardViewer(snap map[string]string, viewer string) error {
	if strings.EqualFold(viewer, "all") {
		return errInvalidViewer
	}
	for key, value := range snap {
		if handle, ok := strings.CutPrefix(key, prefixModel); ok &&
			strings.EqualFold(handle, viewer) && participantKind(value) != humanModel {
			return errInvalidViewer
		}
		if handle, ok := strings.CutPrefix(key, prefixAgent); ok &&
			strings.EqualFold(handle, viewer) && snap[modelMapKey(handle)] == "" {
			return errInvalidViewer
		}
	}
	return nil
}

// channelAttention uses the same addressing rules as agent reads and ignores
// the active pin and departure lines, as the dashboard does.
func channelAttention(
	viewer, generation string, ch *genview.Channel, messages []storedMessage,
) attentionCandidate {
	candidate := attentionCandidate{
		position: genview.SeenPosition{Source: ch.Name, Generation: generation},
		messages: messages,
	}
	for _, msg := range messages {
		if msg.Seq > ch.HeadSeq {
			continue
		}
		candidate.include(msg)
		if msg.Gone != "" || msg.sentBy(viewer) || (ch.Pin != nil && ch.Pin.Seq == msg.Seq) {
			continue
		}
		if addressed(extractMentionedHandles(msg.Text), msg.ReplyToSender, viewer) {
			candidate.addressed = append(candidate.addressed, msg.Seq)
		}
	}
	return candidate
}

// include records the last published entry displayed for an acknowledgement.
func (c *attentionCandidate) include(message storedMessage) {
	if message.Seq >= c.position.Through {
		c.position.Through = message.Seq
		c.position.Anchor = message.entryID
	}
}

// appendInboxAttention groups the person's published incoming messages by
// exact sender. A watermark for one sender cannot clear another sender in
// the same inbox, even when their handles differ only by case.
func appendInboxAttention(
	attention []attentionCandidate, viewer, source, generation string, head int, messages []storedMessage,
) []attentionCandidate {
	byPeer := make(map[string]int)
	for _, msg := range messages {
		if msg.Seq > head || msg.Gone != "" || msg.Sender == viewer {
			continue
		}
		idx, ok := byPeer[msg.Sender]
		if !ok {
			idx = len(attention)
			byPeer[msg.Sender] = idx
			peer := msg.Sender
			attention = append(attention, attentionCandidate{
				position: genview.SeenPosition{Source: source, Generation: generation, Peer: &peer},
				messages: messages,
			})
		}
		entry := &attention[idx]
		entry.include(msg)
		entry.addressed = append(entry.addressed, msg.Seq)
	}
	return attention
}

// dashboardAttention uses the same swarm snapshot as the view to count
// addressed messages beyond the viewer's saved positions.
func dashboardAttention(
	ctx context.Context, snap map[string]string, viewer string, candidates []attentionCandidate,
) *genview.DashboardAttention {
	projection := &genview.DashboardAttention{Viewer: viewer, Conversations: []*genview.ConversationAttention{}}
	for i := range candidates {
		candidate := &candidates[i]
		field := dashboardSeenField(viewer, &candidate.position)
		through := candidate.retainedSeenThrough(ctx, snap, field)
		entry := genview.ConversationAttention{Position: &candidate.position}
		for _, seq := range candidate.addressed {
			if seq <= through {
				continue
			}
			if entry.Count == 0 || seq < entry.OldestSeq {
				entry.OldestSeq = seq
			}
			entry.Count++
		}
		if entry.Count > 0 {
			projection.Conversations = append(projection.Conversations, &entry)
		}
	}
	slices.SortFunc(projection.Conversations, func(a, b *genview.ConversationAttention) int {
		if cmp := strings.Compare(a.Position.Source, b.Position.Source); cmp != 0 {
			return cmp
		}
		if a.Position.Peer == nil {
			return 0
		}
		return strings.Compare(*a.Position.Peer, *b.Position.Peer)
	})
	return projection
}

// retainedSeenThrough checks that the exact acknowledged entry still exists.
// Redis trims oldest first, so removal of the acknowledged entry also removes
// earlier messages. A newly created stream may reuse sequences after expiry.
func (c *attentionCandidate) retainedSeenThrough(ctx context.Context, snap map[string]string, field string) int {
	through, anchor := dashboardSeenPosition(ctx, snap, field, c.position.Generation)
	if through == 0 {
		return 0
	}
	i, found := slices.BinarySearchFunc(c.messages, through, func(msg storedMessage, seq int) int {
		return cmp.Compare(msg.Seq, seq)
	})
	if !found || c.messages[i].entryID != anchor {
		return 0
	}
	if c.position.Peer != nil && c.messages[i].Sender != *c.position.Peer {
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
	if err := validateDashboardViewer(snap, viewer); err != nil {
		return err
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
