// This file counts retained messages addressed to a dashboard viewer and saves
// acknowledgements separately from agent presence, reads, and wake signals.
package chorus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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
	// attention reports the conversation and its exact unseen messages.
	attention *genview.ConversationAttention
	// seenThrough is the legacy watermark if its entry is still in the source.
	seenThrough int
	// seen contains exact entry identifiers acknowledged by the current dashboard.
	seen map[string]struct{}
}

// prefixDashboardSeen identifies the swarm's dashboard acknowledgement fields.
const prefixDashboardSeen = "seen:"

var (
	// errInvalidViewer identifies a reserved or nonhuman dashboard handle.
	errInvalidViewer = fmt.Errorf("%w: viewer must be a person's handle", errInvalidCallerState)
	// errInvalidPosition identifies an inbox or channel inconsistent with the viewer and peer.
	errInvalidPosition = fmt.Errorf("%w: invalid dashboard position", errInvalidCallerState)
)

// Seen acknowledges only the supplied displayed messages for a person, so
// waiting dashboards can update their counts. Stale entries succeed unchanged.
func (v *viewService) Seen(ctx context.Context, p *genview.SeenPayload) error {
	ctx, span := startToolSpan(ctx, v.svc.tracer, "dashboard.seen", p.Swarm, p.Viewer)
	span.SetAttributes(attribute.Int("chorus.conversations", len(p.Conversations)))
	err := v.seen(ctx, p.Swarm, p.Viewer, p.Conversations)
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

// seen checks conversation identity before opening the swarm, then saves each
// group's exact entries under the person's handle lease and the source lease.
// A retry after a partial batch only adds receipts that were not saved.
func (v *viewService) seen(ctx context.Context, swarm, viewer string, groups []*genview.SeenConversation) error {
	if strings.EqualFold(viewer, "all") {
		return errInvalidViewer
	}
	for _, group := range groups {
		dm := strings.HasPrefix(group.Source, "@")
		if dm != (group.Peer != nil) || (dm && (group.Source[1:] != viewer || *group.Peer == viewer)) {
			return errInvalidPosition
		}
	}
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil || sw == nil {
		return err
	}
	ctx, release, err := acquireHandleLease(ctx, sw.rdb, viewer)
	if err != nil {
		return err
	}
	defer release()
	for start := 0; start < len(groups); {
		end := start + 1
		for end < len(groups) && groups[end].Source == groups[start].Source {
			end++
		}
		if err := sw.acknowledgeDashboardMessages(ctx, viewer, groups[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

// dashboardViewerClaimed reports whether a registered agent, reachable or
// dormant, or a reachable local service uses the viewer's name, including a
// case variant of that name. bindings comes from swarmHandle.bindings.
func (sw *swarmHandle) dashboardViewerClaimed(
	ctx context.Context, snap map[string]string, viewer string, now time.Time, bindings map[string]string,
) (bool, error) {
	if err := checkNewParticipantSpelling(ctx, sw.rdb, viewer); err != nil {
		if errors.Is(err, errHandleInUse) {
			return true, nil
		}
		return false, err
	}
	for key, raw := range snap {
		handle, ok := strings.CutPrefix(key, prefixAgent)
		if !ok || !strings.EqualFold(handle, viewer) || participantKind(snap[modelMapKey(handle)]) == humanModel {
			continue
		}
		if _, registered := parseRegisteredRecord(
			now, sw.onlineWindow, raw, snap[modelMapKey(handle)], sw.hasActiveWatch(handle),
			sw.boundElsewhere(bindings, handle),
		); registered {
			return true, nil
		}
	}
	return false, nil
}

// channelAttention counts top-level mentions and replies to the viewer's exact
// handle among messages, the channel's published messages.
func channelAttention(
	ctx context.Context, snap map[string]string, viewer, generation string,
	ch *genview.Channel, messages []storedMessage,
) *genview.ConversationAttention {
	position := &genview.SeenPosition{Source: ch.Name, Generation: generation}
	conversation := dashboardConversation{
		attention:   &genview.ConversationAttention{Position: position},
		seenThrough: retainedSeenThrough(ctx, snap, viewer, position, messages),
		seen:        dashboardSeenEntries(snap, viewer, position),
	}
	pinSeq := 0
	if ch.Pin != nil {
		pinSeq = ch.Pin.Seq
	}
	for _, msg := range messages {
		if channelAddressesViewer(msg.messageEvent, viewer, pinSeq) {
			conversation.countUnseen(msg)
		}
	}
	if conversation.attention.Count == 0 {
		return nil
	}
	return conversation.attention
}

// channelAddressesViewer is the channel's eligibility rule for counting and
// acknowledging messages. A pinned plan and an author's own posts are excluded.
func channelAddressesViewer(msg messageEvent, viewer string, pinSeq int) bool {
	if msg.writtenByChorus() || msg.Sender == viewer || msg.Seq == pinSeq {
		return false
	}
	if msg.ReplyTo > 0 {
		return msg.ReplyToSender == viewer
	}
	if msg.Audience != nil && msg.Audience.Broadcast {
		return true
	}
	return msg.channelAudienceMatches()(viewer)
}

// appendInboxAttention counts the person's incoming messages, the inbox's
// published messages, separately for each exact sender using the viewer's
// saved reads.
func appendInboxAttention(
	ctx context.Context, snap map[string]string, attention []*genview.ConversationAttention,
	viewer, source, generation string, messages []storedMessage,
) []*genview.ConversationAttention {
	byPeer := make(map[string]dashboardConversation)
	for _, msg := range messages {
		if msg.writtenByChorus() || msg.Sender == viewer {
			continue
		}
		conversation, exists := byPeer[msg.Sender]
		if !exists {
			peer := msg.Sender
			position := &genview.SeenPosition{Source: source, Generation: generation, Peer: &peer}
			conversation = dashboardConversation{
				attention:   &genview.ConversationAttention{Position: position},
				seenThrough: retainedSeenThrough(ctx, snap, viewer, position, messages),
				seen:        dashboardSeenEntries(snap, viewer, position),
			}
			byPeer[peer] = conversation
		}
		conversation.countUnseen(msg)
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

// acknowledgeDashboardMessages visits adjacent groups for one source in
// request order. A single lease keeps their shared inbox or channel snapshot
// stable against publishes and removal. Each group sees earlier receipt writes.
func (sw *swarmHandle) acknowledgeDashboardMessages(
	ctx context.Context, viewer string, groups []*genview.SeenConversation,
) error {
	source := groups[0].Source
	ctx, release, err := sw.acquireTargetLease(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	var events []streaming.SnapshotEvent
	var generation, firstID string
	var messages []storedMessage
	var byEntry map[string]int
	for index, group := range groups {
		if err := sw.state.Sync(ctx); err != nil {
			return fmt.Errorf("sync swarm before acknowledging dashboard messages: %w", err)
		}
		snap := sw.state.Map()
		bindings, err := sw.rosterBindings(ctx, snap)
		if err != nil {
			return err
		}
		claimed, err := sw.dashboardViewerClaimed(ctx, snap, viewer, sw.clock(), bindings)
		if err != nil {
			return err
		}
		if claimed {
			return errInvalidViewer
		}
		if index == 0 {
			events, generation, err = sw.snapshotTarget(ctx, source)
			if err != nil {
				return err
			}
			if len(events) != 0 {
				firstID = events[0].ID()
			}
		}
		if firstID == "" || generation != group.Generation {
			continue
		}
		if index > 0 {
			// Redis can expire the stream data while the source lease is held,
			// even when the generation still exists. Check one retained entry.
			live, _, err := sw.replayTargetPosition(ctx, source, firstID)
			if err != nil {
				return err
			}
			if live != generation {
				continue
			}
		}
		if byEntry == nil {
			if group.Peer == nil {
				messages, _, err = channelMessages(ctx, events, source, snap[pinMapKey(source)])
			} else {
				messages, _, err = storedMessages(ctx, events, source)
			}
			if err != nil {
				return err
			}
			events = nil
			byEntry = make(map[string]int, len(messages))
			for i, msg := range messages {
				byEntry[msg.entryID] = i
			}
		}
		if err := sw.saveDashboardReceipts(ctx, viewer, group, snap, messages, byEntry); err != nil {
			return err
		}
	}
	return nil
}

// saveDashboardReceipts checks a group's exact entries against the published
// head and saves the union of valid new and still-retained receipts.
func (sw *swarmHandle) saveDashboardReceipts(
	ctx context.Context, viewer string, group *genview.SeenConversation,
	snap map[string]string, messages []storedMessage, byEntry map[string]int,
) error {
	position := &genview.SeenPosition{Source: group.Source, Peer: group.Peer, Generation: group.Generation}
	head := parseSeq(snap[headMapKey(group.Source)])
	pinSeq := 0
	if pin, ok := readChannelPin(snap[pinMapKey(group.Source)]); ok {
		pinSeq = pin.Seq
	}
	through := retainedSeenThrough(ctx, snap, viewer, position, messages)
	seen := dashboardSeenEntries(snap, viewer, position)
	current := make(map[string]struct{}, len(seen))
	for id := range seen {
		if index, retained := byEntry[id]; retained {
			if seq := messages[index].Seq; seq > through && seq <= head {
				current[id] = struct{}{}
			}
		}
	}
	for _, ref := range group.Messages {
		index, retained := byEntry[ref.Anchor]
		if !retained || messages[index].Seq > head {
			continue
		}
		msg := messages[index]
		if msg.Seq != ref.Seq || group.Peer != nil && msg.Sender != *group.Peer {
			return errInvalidPosition
		}
		addressed := group.Peer == nil && channelAddressesViewer(msg.messageEvent, viewer, pinSeq) ||
			group.Peer != nil && !msg.writtenByChorus() && msg.Sender != viewer
		if addressed && msg.Seq > through {
			current[msg.entryID] = struct{}{}
		}
	}
	if maps.Equal(current, seen) {
		return nil
	}
	value := group.Generation + ":" + strings.Join(slices.Sorted(maps.Keys(current)), " ")
	if _, err := sw.state.SetAndWait(ctx, dashboardSeenEntriesField(viewer, position), value); err != nil {
		return fmt.Errorf("save dashboard message acknowledgements: %w", err)
	}
	return nil
}

// dashboardSeenEntriesField keeps exact receipts separate from the historical
// watermark. Older servers ignore this field and still honor their watermark.
// Both fields end in the channel name so channel removal clears them together.
func dashboardSeenEntriesField(viewer string, position *genview.SeenPosition) string {
	return prefixDashboardSeen + "entries:" + strings.TrimPrefix(dashboardSeenField(viewer, position), prefixDashboardSeen)
}

// dashboardSeenEntries reads exact receipts for this generation. Comparing the
// entry identifier as well as the generation protects against expiry followed by
// a new stream reusing the same message sequence numbers.
func dashboardSeenEntries(snap map[string]string, viewer string, position *genview.SeenPosition) map[string]struct{} {
	return dashboardEntrySet(snap[dashboardSeenEntriesField(viewer, position)], position.Generation)
}

// dashboardEntrySet reads the exact entries stored for one stream generation.
func dashboardEntrySet(value, generation string) map[string]struct{} {
	raw, ok := strings.CutPrefix(value, generation+":")
	if !ok {
		return nil
	}
	ids := strings.Fields(raw)
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		seen[id] = struct{}{}
	}
	return seen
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

// countUnseen makes one exact unacknowledged entry available to the dashboard.
func (c *dashboardConversation) countUnseen(msg storedMessage) {
	if _, seen := c.seen[msg.entryID]; seen || msg.Seq <= c.seenThrough {
		return
	}
	if c.attention.Count == 0 || msg.Seq < c.attention.OldestSeq {
		c.attention.OldestSeq = msg.Seq
	}
	c.attention.Count++
	c.attention.Unseen = append(c.attention.Unseen, &genview.DashboardMessage{Seq: msg.Seq, Anchor: msg.entryID})
}
