// A close is committed to the channel's existing generation and uses the
// ordinary channel and handle leases to order membership and publication.
package chorus

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"goa.design/pulse/rmap"
	"goa.design/pulse/streaming"
	"goa.design/pulse/streaming/options"

	genchorus "github.com/goadesign/chorus/gen/chorus"
	genview "github.com/goadesign/chorus/gen/view"
)

type (
	// channelClose records the current decision and any notice still owed.
	// The stream generation ties all of it to a single channel lifetime.
	channelClose struct {
		Generation  string `json:"generation"`
		Revision    string `json:"revision"`
		RequestID   string `json:"request_id"`
		RequestedBy string `json:"requested_by"`
		RequestedAt int64  `json:"requested_at_ms"`
		CancelledBy string `json:"cancelled_by,omitempty"`
		ArchivedAt  int64  `json:"archived_at_ms,omitempty"`
		// ArchiveAnchor identifies the last retained entry when history
		// became read-only. An empty anchor means history already expired.
		ArchiveAnchor string `json:"archive_anchor,omitempty"`
		NoticeDone    bool   `json:"notice_done,omitempty"`
	}

	// channelCloseLine attributes a system notice to the person who confirmed it.
	channelCloseLine struct {
		RequestID string `json:"request_id"`
		By        string `json:"by"`
		State     string `json:"state"`
	}
)

const prefixChannelClose = "channel-close:"

var (
	errMainChannel         = fmt.Errorf("%w: close is available for extra channels; the channel with the swarm's own name stays open", errInvalidCallerState)
	errChannelChanged      = fmt.Errorf("%w: the channel or selected subscription changed; refresh before trying again", errInvalidCallerState)
	errChannelClosed       = fmt.Errorf("%w: the channel is closing or archived", errInvalidCallerState)
	errCloseChannelMissing = fmt.Errorf("%w: the channel no longer has readable history", errInvalidCallerState)
)

// CompleteChannelClose finishes the exact request for this agent's current
// registration. It uses the same terminal ownership checks as Leave.
func (s *Service) CompleteChannelClose(
	ctx context.Context, p *genchorus.CompleteChannelClosePayload,
) (res *genchorus.TextResult, err error) {
	ctx, span := startToolSpan(ctx, s.tracer, "complete_channel_close", "", p.Agent)
	defer func() { finishSpan(span, err) }()
	address, err := resolveAgentName(ctx, s.rdb, p.Agent, false)
	if err != nil {
		return nil, err
	}
	ctx, unlock, err := acquireHandleLease(ctx, s.rdb, address.Key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	sw, err := s.resolveMCPAgentSwarm(ctx, address.Key)
	if err != nil {
		return nil, err
	}
	raw, _ := sw.state.Get(agentMapKey(address.Key))
	agent, _ := parseAgentRecord(raw)
	if err := s.checkRegistrationOrigin(ctx, sw, address.Key, agent.Origin); err != nil {
		return nil, terminalRetryError(err, "close request not completed by this call", "complete_channel_close")
	}
	if err := s.checkTerminalLeave(ctx, sw.name, address.Key); err != nil {
		return nil, err
	}
	if err := sw.leaveClosingChannel(ctx, address.Key, p.Channel, p.Request, "", p.Note); err != nil {
		return nil, err
	}
	return textResult("left " + p.Channel), nil
}

// channelCloseKey identifies this name's last close or cancellation.
func channelCloseKey(channel string) string { return prefixChannelClose + channel }

// readChannelClose decodes the decision without treating damaged state as open.
func readChannelClose(raw string) (channelClose, error) {
	if raw == "" {
		return channelClose{}, nil
	}
	var rec channelClose
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return channelClose{}, fmt.Errorf("decode channel close: %w", err)
	}
	if rec.Generation == "" || rec.RequestID == "" || rec.Revision == "" {
		return channelClose{}, fmt.Errorf("invalid saved channel close")
	}
	return rec, nil
}

// channelClose returns the committed close decision from the synchronized map.
func (s *swarmHandle) channelClose(channel string) (channelClose, error) {
	raw, _ := s.state.Get(channelCloseKey(channel))
	return readChannelClose(raw)
}

// closing reports whether the request still needs the subscribed agents.
func (r channelClose) closing() bool {
	return r.RequestID != "" && r.CancelledBy == "" && r.ArchivedAt == 0
}

// readOnly reports whether ordinary joins and posts are refused.
func (r channelClose) readOnly() bool { return r.closing() || r.ArchivedAt != 0 }

// allowsJoin lets a returning subscriber read a closing channel while
// refusing a new subscription or a dashboard launch there.
func (r channelClose) allowsJoin(returning bool) bool {
	return !r.readOnly() || (returning && r.closing())
}

// checkFirstJoinChannels avoids issuing a fresh name for a closed channel.
// Joining still checks the current state under each channel's lease.
func (s *Service) checkFirstJoinChannels(ctx context.Context, swarm string, channels []string) error {
	keys := make([]string, 0, len(channels))
	for _, channel := range channels {
		keys = append(keys, channelCloseKey(channel))
	}
	fields, err := rmap.ReadFields(ctx, swarmStateMapName(swarm), s.rdb, keys...)
	if err != nil {
		return fmt.Errorf("read selected channels in %q: %w", swarm, err)
	}
	for _, key := range keys {
		record, err := readChannelClose(fields[key])
		if err != nil {
			return err
		}
		if !record.allowsJoin(false) {
			return errChannelClosed
		}
	}
	return nil
}

// reference binds the request to the registration Chorus is answering.
func (r channelClose) reference(handle, id string) string {
	return channelCloseReference(r.RequestID, handle, id)
}

// channelCloseReference is a stable opaque identifier for the request,
// handle, and registration, including legacy registrations without an ID.
func channelCloseReference(request, handle, registration string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %q", request, handle, registration)))
}

// channelRevision binds a confirmation to a stream lifetime and advances
// after cancellation while retaining that lifetime's history.
func channelRevision(generation string, r channelClose) string {
	if r.Generation == generation && r.CancelledBy != "" {
		return generation + ":" + r.RequestID
	}
	return generation
}

// storeChannelClose writes the channel decision before publishing any notice.
func (s *swarmHandle) storeChannelClose(ctx context.Context, name string, rec channelClose) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode channel close: %w", err)
	}
	if _, err := s.state.SetAndWait(ctx, channelCloseKey(name), string(raw)); err != nil {
		return fmt.Errorf("save channel close: %w", err)
	}
	return nil
}

// startChannelClose accepts a displayed revision once. Repeating the exact
// confirmation can finish publication but cannot create a second request.
func (s *swarmHandle) startChannelClose(
	ctx context.Context, channel, viewer, generation, revision string, rec channelClose,
) (channelClose, error) {
	if !s.canCloseChannel(channel) {
		return channelClose{}, errMainChannel
	}
	if rec.readOnly() {
		if rec.Revision != revision {
			return channelClose{}, errChannelChanged
		}
		return s.settleChannelClose(ctx, channel, rec)
	}
	if revision != channelRevision(generation, rec) {
		return channelClose{}, errChannelChanged
	}
	if rec.CancelledBy != "" && !rec.NoticeDone {
		if _, err := s.settleChannelClose(ctx, channel, rec); err != nil {
			return channelClose{}, err
		}
	}
	rec = channelClose{
		Generation: generation, Revision: revision, RequestID: uuid.NewString(),
		RequestedBy: viewer, RequestedAt: s.clock().UnixMilli(),
	}
	if err := s.indexChannelClose(ctx, channel, generation); err != nil {
		return channelClose{}, err
	}
	if err := s.storeChannelClose(ctx, channel, rec); err != nil {
		return channelClose{}, err
	}
	return s.settleChannelClose(ctx, channel, rec)
}

// cancelChannelClose checks membership under the channel lease. If the last
// agent was already removed, recovery finishes the archive and cancel refuses.
func (s *swarmHandle) cancelChannelClose(
	ctx context.Context, channel, viewer, request string, rec channelClose,
) (channelClose, error) {
	if !rec.closing() || rec.RequestID != request {
		return channelClose{}, errChannelChanged
	}
	rec, err := s.settleChannelClose(ctx, channel, rec)
	if err != nil {
		return channelClose{}, err
	}
	remaining, err := s.channelClosingMembers(ctx, channel)
	if err != nil {
		return channelClose{}, err
	}
	if !rec.closing() || len(remaining) == 0 {
		return channelClose{}, errChannelChanged
	}
	rec.CancelledBy, rec.NoticeDone = viewer, false
	current, err := s.currentChannelGeneration(ctx, channel)
	if err != nil {
		return channelClose{}, err
	}
	// If the old history expired, no notice belongs in the new lifetime.
	// Save the decision before the dashboard or a returning member opens it.
	rec.NoticeDone = current == ""
	if err := s.storeChannelClose(ctx, channel, rec); err != nil {
		return channelClose{}, err
	}
	return s.settleChannelClose(ctx, channel, rec)
}

// settleChannelClose publishes one retained notice and archives when no
// subscribed agent or unfinished removal remains. It holds the channel lease.
func (s *swarmHandle) settleChannelClose(
	ctx context.Context, channel string, rec channelClose,
) (channelClose, error) {
	if rec.RequestID == "" || rec.ArchivedAt != 0 {
		return rec, nil
	}
	if !rec.NoticeDone {
		current, err := s.currentChannelGeneration(ctx, channel)
		if err != nil {
			return channelClose{}, err
		}
		if current == rec.Generation {
			line := channelCloseLine{RequestID: rec.RequestID, By: rec.RequestedBy, State: "requested"}
			body := fmt.Sprintf("@%s started closing %s.", line.By, channel)
			if rec.CancelledBy != "" {
				line.By, line.State = rec.CancelledBy, "cancelled"
				body = fmt.Sprintf("@%s cancelled closing %s.", line.By, channel)
			}
			event := messageEvent{Sender: line.By, Text: body, ChannelClose: &line}
			if err := s.publishCloseEvent(ctx, channel, rec.Generation, event); err != nil {
				return channelClose{}, err
			}
		}
		rec.NoticeDone = true
		if err := s.storeChannelClose(ctx, channel, rec); err != nil {
			return channelClose{}, err
		}
	}
	if !rec.closing() {
		return rec, nil
	}
	members, err := s.channelClosingMembers(ctx, channel)
	if err != nil || len(members) != 0 {
		return rec, err
	}
	snap := s.state.Map()
	for key, raw := range snap {
		if !strings.HasPrefix(key, prefixLeaving) || !strings.HasSuffix(key, ":"+channel) {
			continue
		}
		pending := parseLeaveRecord(raw)
		if pending.LeftUnix != 0 && !pending.ChannelRemoved && !pending.ChannelDone &&
			(pending.Close == nil || pending.Close.Generation == rec.Generation) {
			return rec, nil
		}
	}
	events, generation, err := s.snapshotTarget(ctx, channel)
	if err != nil {
		return channelClose{}, err
	}
	if generation == rec.Generation && len(events) > 0 {
		rec.ArchiveAnchor = events[len(events)-1].ID()
	}
	rec.ArchivedAt = s.clock().UnixMilli()
	return rec, s.storeChannelClose(ctx, channel, rec)
}

// archivedHistoryRetained checks one exact entry without scanning or
// extending the stream. Pulse can retain a generation without messages.
func (s *swarmHandle) archivedHistoryRetained(
	ctx context.Context, channel string, rec channelClose,
) (bool, error) {
	if rec.ArchiveAnchor == "" {
		return false, nil
	}
	generation, event, err := s.replayTargetPosition(ctx, channel, rec.ArchiveAnchor)
	return generation == rec.Generation && event.ID() == rec.ArchiveAnchor, err
}

// publishCloseEvent recovers a stored-but-unpublished lifecycle notice or
// final note by its operation identity, within the retained stream.
func (s *swarmHandle) publishCloseEvent(
	ctx context.Context, channel, generation string, event messageEvent,
) error {
	events, current, err := s.snapshotTarget(ctx, channel)
	if err != nil {
		return err
	}
	if current != generation {
		return nil
	}
	var wake []string
	if event.ChannelClose != nil {
		wake = []string{"all"}
	}
	msgs, _, err := channelMessages(ctx, events, channel, "")
	if err != nil {
		return err
	}
	for _, msg := range slices.Backward(msgs) {
		sameNotice := event.ChannelClose != nil && msg.ChannelClose != nil && *event.ChannelClose == *msg.ChannelClose
		sameRemoval := event.CloseRemoval != "" && event.CloseRemoval == msg.CloseRemoval
		if sameNotice || sameRemoval {
			return s.republishMessage(ctx, channel, msg.Seq, wake)
		}
	}
	head, _ := s.state.Get(headMapKey(channel))
	// A post can already be visible in the snapshot before its head is committed.
	first := len(events) == 0 && parseSeq(head) == 0 &&
		event.ChannelClose != nil && event.ChannelClose.State == "requested"
	if saved, err := s.storeRetainedChannelMessage(ctx, channel, &event, generation, first); err != nil || !saved {
		return err
	}
	return s.commitMessage(ctx, channel, event.Seq, wake)
}

// channelClosingMembers derives the waiting set from the committed roster,
// including dormant agents and excluding people and local service senders.
func (s *swarmHandle) channelClosingMembers(ctx context.Context, channel string) ([]*genview.ChannelClosingMember, error) {
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return nil, err
	}
	return s.closingMembers(snap, s.channelSubscriptions(snap, s.clock(), bindings), channel), nil
}

// closingMembers projects the existing subscription and registration snapshot.
func (s *swarmHandle) closingMembers(
	snap map[string]string, subscriptions map[string][]string, name string,
) []*genview.ChannelClosingMember {
	result := []*genview.ChannelClosingMember{}
	for handle, channels := range subscriptions {
		if !slices.Contains(channels, name) || isHTTPParticipant(snap[modelMapKey(handle)]) {
			continue
		}
		rec, _ := parseAgentRecord(snap[agentMapKey(handle)])
		result = append(result, &genview.ChannelClosingMember{Handle: handle, RegistrationID: rec.RegistrationID})
	}
	slices.SortFunc(result, func(a, b *genview.ChannelClosingMember) int { return strings.Compare(a.Handle, b.Handle) })
	return result
}

// canCloseChannel gives extra channels the Close action. The channel with
// the swarm's exact name stays available for its normal use.
func (s *swarmHandle) canCloseChannel(channel string) bool {
	return channel != "#"+s.name
}

// channelPhase is the common dashboard and command projection of a decision.
func (s *swarmHandle) channelPhase(
	channel, generation string, rec channelClose, remaining []*genview.ChannelClosingMember,
) genview.ChannelPhase {
	switch {
	case rec.closing():
		return genview.NewChannelPhaseClosing(&genview.ClosingChannel{
			RequestID: rec.RequestID, RequestedBy: rec.RequestedBy, RequestedAtMs: rec.RequestedAt, Remaining: remaining,
		})
	case rec.ArchivedAt != 0:
		return genview.NewChannelPhaseArchived(&genview.ArchivedChannel{ArchivedAtMs: rec.ArchivedAt})
	default:
		return genview.NewChannelPhaseOpen(&genview.OpenChannel{
			Revision: channelRevision(generation, rec), CanClose: s.canCloseChannel(channel),
		})
	}
}

// requireOpenChannel fences ordinary writes under the channel's lease. It
// finishes an interrupted cancellation before allowing subsequent messages.
func (s *swarmHandle) requireOpenChannel(ctx context.Context, target string) error {
	rec, err := s.channelClose(target)
	if err != nil {
		return err
	}
	if rec.readOnly() {
		return errChannelClosed
	}
	if rec.CancelledBy != "" && !rec.NoticeDone {
		_, err = s.settleChannelClose(ctx, target, rec)
	}
	return err
}

// storeDepartureMessage keeps internal notices in their channel's original
// history while closing. An ordinary open channel uses its existing writer.
func (s *swarmHandle) storeDepartureMessage(
	ctx context.Context, channel string, event *messageEvent, close channelClose,
) (bool, error) {
	if close.ArchivedAt != 0 {
		return false, nil
	}
	if close.closing() {
		return s.storeRetainedChannelMessage(ctx, channel, event, close.Generation, false)
	}
	_, _, err := s.storeMessage(ctx, channel, event)
	return err == nil, err
}

// storeRetainedChannelMessage binds the handle without opening a generation.
// Pulse checks that same generation and the original event stream at Add.
// The first close notice on a channel with no posts may establish its history
// within the already existing generation.
func (s *swarmHandle) storeRetainedChannelMessage(
	ctx context.Context, channel string, event *messageEvent, generation string, first bool,
) (bool, error) {
	stream, err := s.openStream(channel)
	if err != nil {
		return false, err
	}
	reader, err := stream.NewReplayReader(ctx, "0-0", streaming.ReplayReaderOptions{
		MaxEvents: 1, MaxBytes: math.MaxInt64, BlockDuration: time.Millisecond,
	})
	if errors.Is(err, streaming.ErrStreamNotFound) || errors.Is(err, streaming.ErrStreamDestroyed) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("bind retained channel %s: %w", channel, err)
	}
	reader.Close()
	if stream.Generation() != generation {
		return false, nil
	}
	var opts []options.AddEvent
	if !first {
		opts = []options.AddEvent{options.WithOnlyIfStreamExists()}
	}
	_, pos, err := s.storeMessageOnStream(ctx, channel, event, stream, opts...)
	if errors.Is(err, streaming.ErrStreamNotFound) || errors.Is(err, streaming.ErrStreamDestroyed) {
		return false, nil
	}
	return pos.Anchor != "", err
}
