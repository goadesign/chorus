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

	"github.com/redis/go-redis/v9"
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

var (
	// errInvalidViewer identifies a reserved or nonhuman dashboard handle.
	errInvalidViewer = fmt.Errorf("%w: viewer must be a person's handle", errInvalidCallerState)
	// errInvalidPosition identifies an inbox or channel inconsistent with the viewer and peer.
	errInvalidPosition = fmt.Errorf("%w: invalid dashboard position", errInvalidCallerState)
)

// Seen acknowledges a displayed conversation for a person without advancing
// agent reads or publishing a swarm change. Stale positions succeed unchanged.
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
	if dm != (position.Peer != nil) || (dm &&
		(!strings.EqualFold(position.Source[1:], viewer) || strings.EqualFold(*position.Peer, viewer))) {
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
		if msg.Seq > head || msg.Gone != "" || msg.sentBy(viewer) {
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

// dashboardAttention loads exactly this viewer's candidate fields in one
// Redis read. Private positions are never part of the swarm's replicated map.
func (sw *swarmHandle) dashboardAttention(
	ctx context.Context, viewer string, candidates []attentionCandidate,
) (*genview.DashboardAttention, error) {
	projection := &genview.DashboardAttention{Viewer: viewer, Conversations: []*genview.ConversationAttention{}}
	if len(candidates) == 0 {
		return projection, nil
	}
	fields := make([]string, len(candidates))
	for i, c := range candidates {
		fields[i] = dashboardSeenField(viewer, &c.position)
	}
	saved, err := sw.rdb.HMGet(ctx, sw.dashboardSeenKey(), fields...).Result()
	if err != nil {
		return nil, fmt.Errorf("read dashboard positions: %w", err)
	}
	for i := range candidates {
		candidate := &candidates[i]
		raw, _ := saved[i].(string)
		through := candidate.retainedSeenThrough(raw)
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
	return projection, nil
}

// retainedSeenThrough checks that the exact acknowledged entry still exists.
// Redis trims oldest first, so a missing entry cannot leave earlier messages
// unseen. A newly created stream may reuse its sequence after swarm expiry.
func (c *attentionCandidate) retainedSeenThrough(raw string) int {
	through, anchor := dashboardSeenPosition(raw, c.position.Generation)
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
	key := sw.dashboardSeenKey()
	field := dashboardSeenField(viewer, position)
	current, err := sw.rdb.HGet(ctx, key, field).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("read saved dashboard position: %w", err)
	}
	through, anchor := dashboardSeenPosition(current, position.Generation)
	if through >= position.Through {
		prior := *position
		prior.Through, prior.Anchor = through, anchor
		if prior.Anchor == position.Anchor && prior.Through == position.Through {
			return nil
		}
		// The previous value may belong to an expired stream that reused
		// both generation and sequence. Keep it only while its entry exists.
		retained, err := sw.hasDashboardAnchor(ctx, &prior)
		if err != nil && !errors.Is(err, errInvalidPosition) {
			return err
		}
		if retained {
			return nil
		}
	}
	_, err = sw.rdb.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		value := position.Generation + ":" + strconv.Itoa(position.Through) + ":" + position.Anchor
		tx.HSet(ctx, key, field, value)
		tx.PExpire(ctx, key, sw.swarmTTL)
		return nil
	})
	if err != nil {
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

// dashboardSeenKey contains every dashboard position in one swarm. Only an
// acknowledgement creates the hash, and reads never refresh its expiration.
func (sw *swarmHandle) dashboardSeenKey() string {
	return "chorus:" + sw.name + ":dashboard:seen"
}

// dashboardSeenField keys by the exact viewer, source and, for DMs, sender.
func dashboardSeenField(viewer string, position *genview.SeenPosition) string {
	key := viewer + ":" + position.Source
	if position.Peer != nil {
		key += ":" + *position.Peer
	}
	return key
}

// dashboardSeenPosition ignores absent or damaged values and positions from a
// stream that was destroyed when its channel closed.
func dashboardSeenPosition(raw, generation string) (int, string) {
	if rest, ok := strings.CutPrefix(raw, generation+":"); ok {
		if seq, anchor, ok := strings.Cut(rest, ":"); ok && anchor != "" {
			return parseSeq(seq), anchor
		}
	}
	return 0, ""
}

// extendDashboardSeen keeps acknowledgements as long as a new stored message
// keeps this swarm's retained history. Losing this separate expiry update must
// not block publishing the message or change the sender's result.
func (sw *swarmHandle) extendDashboardSeen(ctx context.Context) {
	if err := sw.rdb.PExpire(ctx, sw.dashboardSeenKey(), sw.swarmTTL).Err(); err != nil {
		trace.SpanFromContext(ctx).RecordError(fmt.Errorf("extend dashboard position retention: %w", err))
	}
}
