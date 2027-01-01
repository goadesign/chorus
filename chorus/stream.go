// This file reads and writes message streams and owns their generations.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/streaming"
	"goa.design/pulse/streaming/options"
)

const (
	// eventTypeMessage is the Pulse stream event name used for all Chorus messages.
	eventTypeMessage = "msg"
)

// storeMessage gives event the next sequence number of target and appends it
// to target's stream, returning the stored payload and its stream position. The
// message is not yet published: commitMessage must follow. The caller holds
// target's lease.
func (s *swarmHandle) storeMessage(
	ctx context.Context, target string, event *messageEvent,
) ([]byte, messagePosition, error) {
	stream, err := s.openStream(target)
	if err != nil {
		return nil, messagePosition{}, err
	}
	return s.storeMessageOnStream(ctx, target, event, stream)
}

// storeMessageOnStream allocates a Chorus sequence and appends the event
// using the stream lifetime and options selected by its caller.
func (s *swarmHandle) storeMessageOnStream(
	ctx context.Context, target string, event *messageEvent, stream *streaming.Stream,
	opts ...options.AddEvent,
) ([]byte, messagePosition, error) {
	seq, err := s.state.Inc(ctx, seqMapKey(target), 1)
	if err != nil {
		return nil, messagePosition{}, fmt.Errorf("increment sequence for %s: %w", target, err)
	}
	event.Seq = seq
	payload, err := json.Marshal(event)
	if err != nil {
		return nil, messagePosition{}, fmt.Errorf("encode message payload: %w", err)
	}
	entryID, err := stream.Add(ctx, eventTypeMessage, payload, opts...)
	if err != nil {
		return nil, messagePosition{}, fmt.Errorf("append message to %s stream: %w", target, err)
	}
	return payload, messagePosition{Anchor: entryID, Generation: stream.Generation()}, nil
}

// findMessageSender returns the sender handle of the message with sequence
// number seq in target (checking the in-memory pinned manifest first, then the
// retained stream history), or "" if not found. A retained entry that cannot
// be decoded is passed over (see decodeStoredEntry): a reply to the number
// it held addresses nobody.
func (s *swarmHandle) findMessageSender(ctx context.Context, target string, seq int) (string, error) {
	if rawPin, ok := s.state.Get(pinMapKey(target)); ok && rawPin != "" {
		var pinMsg messageEvent
		if err := json.Unmarshal([]byte(rawPin), &pinMsg); err == nil && pinMsg.Seq == seq {
			return pinMsg.Sender, nil
		}
	}
	events, _, err := s.snapshotTarget(ctx, target)
	if err != nil {
		return "", err
	}
	for _, ev := range slices.Backward(events) {
		msg, ok := decodeStoredEntry(ctx, ev, target)
		if !ok {
			continue
		}
		if msg.Seq == seq {
			// Nobody sent a departure line, so a reply to one addresses
			// nobody.
			if msg.Gone != "" {
				return "", nil
			}
			return msg.Sender, nil
		}
		if msg.Seq < seq {
			break
		}
	}
	return "", nil
}

// snapshotTarget reads the bounded event history of target using Pulse's
// generation-fenced Stream.Snapshot and returns that generation even when
// the stream has no posts. A missing or destroyed stream has no generation.
func (s *swarmHandle) snapshotTarget(ctx context.Context, target string) ([]streaming.SnapshotEvent, string, error) {
	stream, err := s.openStream(target)
	if err != nil {
		return nil, "", err
	}
	events, err := stream.Snapshot(ctx)
	if errors.Is(err, streaming.ErrStreamNotFound) || errors.Is(err, streaming.ErrStreamDestroyed) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("snapshot stream %s: %w", target, err)
	}
	return events, stream.Generation(), nil
}

// readMessages returns the retained messages of target, oldest first, as its
// readers receive them: the read, the text watch and the native wake. They are
// decoded by channelMessages, as the dashboard and who decode them, so a reply
// an older server stored is addressed alike on every path. An inbox has no
// pin, and every message there addresses its recipient anyway. snap is the
// swarm state the caller read the head from.
func (s *swarmHandle) readMessages(
	ctx context.Context, snap map[string]string, target string,
) ([]storedMessage, error) {
	events, _, err := s.snapshotTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	msgs, _, err := channelMessages(ctx, events, target, snap[pinMapKey(target)])
	return msgs, err
}

// openChannelGeneration establishes a generation for an existing channel
// with no posts, or adopts its current one. Callers verify the channel under a
// guard that keeps it from being removed: the channel's lease, or the
// registration lease of a subscriber whose subscription they just checked.
// Opening a removed channel's stream starts the next generation, which a
// channel created later under the same name would adopt.
func (s *swarmHandle) openChannelGeneration(ctx context.Context, channel string) (string, error) {
	stream, err := s.openStream(channel)
	if err != nil {
		return "", err
	}
	if err := stream.Open(ctx); err != nil {
		return "", fmt.Errorf("open the stream for %s: %w", channel, err)
	}
	return stream.Generation(), nil
}

// currentChannelGeneration reads the generation without opening a missing or
// destroyed stream. It also works when the channel has no posts.
func (s *swarmHandle) currentChannelGeneration(ctx context.Context, channel string) (string, error) {
	generation, _, err := s.replayTargetPosition(ctx, channel, "0-0")
	return generation, err
}

// replayTargetPosition reads a stream's current generation and a specific
// entry without creating a missing stream. The special ID "0-0" asks for
// just the generation. If the position is no longer available, both results
// are empty. Callers hold the target lease while validating acknowledgements.
func (s *swarmHandle) replayTargetPosition(ctx context.Context, target, id string) (
	string, streaming.SnapshotEvent, error,
) {
	stream, err := s.openStream(target)
	if err != nil {
		return "", streaming.SnapshotEvent{}, err
	}
	reader, err := stream.NewReplayReader(ctx, id, streaming.ReplayReaderOptions{
		MaxEvents:     1,
		MaxBytes:      math.MaxInt64,
		BlockDuration: time.Millisecond,
	})
	if errors.Is(err, streaming.ErrReplayPositionUnavailable) || errors.Is(err, streaming.ErrStreamNotFound) {
		return "", streaming.SnapshotEvent{}, nil
	}
	if err != nil {
		return "", streaming.SnapshotEvent{}, fmt.Errorf("open stream to confirm %s: %w", target, err)
	}
	anchor, _ := reader.Anchor()
	reader.Close()
	return stream.Generation(), anchor, nil
}

// openStream constructs a local Pulse stream handle configured with the swarm's
// bounded retention and sliding TTL.
func (s *swarmHandle) openStream(target string) (*streaming.Stream, error) {
	stream, err := streaming.NewStream(
		streamName(s.name, target),
		s.rdb,
		options.WithStreamMaxLen(s.streamMaxLen),
		options.WithStreamSlidingTTL(s.swarmTTL),
	)
	if err != nil {
		return nil, fmt.Errorf("open stream for %s: %w", target, err)
	}
	return stream, nil
}

// parseSeq parses a positive integer sequence number. An empty or
// uninitialized position is zero.
func parseSeq(raw string) int {
	if raw == "" {
		return 0
	}
	seq, err := strconv.Atoi(raw)
	if err != nil || seq <= 0 {
		return 0
	}
	return seq
}

// decodeStoredEntry decodes ev, one retained entry of the stream of target
// ("#channel" or "@agent"). Chorus stores nothing but messages there, so an
// entry that does not decode is damaged data. One damaged entry must not stop
// a swarm: every reader of a stream decodes its entries here and passes over
// such an entry (ok is false and msg is empty), and the span of ctx records
// the entry with the cause. The call that passes over it succeeds, so the
// span keeps the evidence without an error status. A read, a count or a wake
// decided without the entry can miss that one message.
func decodeStoredEntry(
	ctx context.Context, ev streaming.SnapshotEvent, target string,
) (msg messageEvent, ok bool) {
	if err := json.Unmarshal(ev.Payload(), &msg); err != nil {
		trace.SpanFromContext(ctx).RecordError(
			fmt.Errorf("decode message event %s in %s: %w", ev.ID(), target, err),
		)
		// A failed decode can leave some fields filled; none is used.
		return messageEvent{}, false
	}
	return msg, true
}

// storedMessages decodes events, the retained entries of the stream of target
// ("#channel" or "@agent"), oldest first, with the time each was stored, and
// counts in undecoded the entries that were passed over (see
// decodeStoredEntry); who and the dashboard say how many. A send stores its
// message before it advances the target's head, so the result can end with a
// message that is not published yet.
func storedMessages(
	ctx context.Context, events []streaming.SnapshotEvent, target string,
) (msgs []storedMessage, undecoded int, err error) {
	msgs = make([]storedMessage, 0, len(events))
	for _, ev := range events {
		msg, ok := decodeStoredEntry(ctx, ev, target)
		if !ok {
			undecoded++
			continue
		}
		// An entry without a sequence number can never be read or listed.
		if msg.Seq <= 0 {
			continue
		}
		sent, err := sentAtMs(ev.ID())
		if err != nil {
			return nil, 0, err
		}
		msgs = append(msgs, storedMessage{
			messageEvent: msg, entryID: ev.ID(), generation: ev.StreamGeneration(), sentAtMs: sent,
		})
	}
	return msgs, undecoded, nil
}

// channelMessages decodes the retained messages of channel, oldest first, and
// counts the entries that do not decode, like storedMessages. It completes
// the replies among the messages that were stored
// without ReplyToSender, which a server older than that field wrote. It looks
// the answered message up among the retained messages and, for a pinned
// message that was trimmed, in rawPin, the channel's stored pin, as
// publication does now. A reply to a departure line, or to a message that is
// neither retained nor pinned, stays addressed to nobody. So does a reply that
// names a number no message had yet when it was sent: the message stored
// later under that number is not what the reply answered. This lookup can be
// deleted once no channel can still hold a reply from such a server.
func channelMessages(
	ctx context.Context, events []streaming.SnapshotEvent, channel, rawPin string,
) (msgs []storedMessage, undecoded int, err error) {
	msgs, undecoded, err = storedMessages(ctx, events, channel)
	if err != nil {
		return nil, 0, err
	}
	incomplete := func(m storedMessage) bool {
		return m.ReplyTo > 0 && m.ReplyTo < m.Seq && m.ReplyToSender == ""
	}
	if !slices.ContainsFunc(msgs, incomplete) {
		return msgs, undecoded, nil
	}
	senders := make(map[int]string, len(msgs))
	if rawPin != "" {
		var pin messageEvent
		// An unreadable pin names no author, as for join and the dashboard.
		if err := json.Unmarshal([]byte(rawPin), &pin); err == nil {
			senders[pin.Seq] = pin.Sender
		}
	}
	for i := range msgs {
		if incomplete(msgs[i]) {
			msgs[i].ReplyToSender = senders[msgs[i].ReplyTo]
		}
		if !msgs[i].writtenByChorus() {
			senders[msgs[i].Seq] = msgs[i].Sender
		}
	}
	return msgs, undecoded, nil
}

// deltaMessages returns the messages after afterSeq through the published
// head that a read would deliver to the reader, skipping the reader's own
// messages while advancing over them, at most maxMessages of them. The second
// result is the last delivered sequence number, or zero when it does not
// move. Departure lines about the reader share the service's account of its
// absence and are included in the delivery. The last result reports another
// deliverable message beyond the limit.
// A fresh watch scans previously announced positions for messages that wake
// the reader through addressedThrough, skipping other posts in that interval.
//
// retained are the target's messages as readMessages decodes them, oldest
// first. An entry that cannot be decoded is not among them (see
// decodeStoredEntry). Read positions are message numbers and such an entry
// yields none, so the same messages are delivered as without it, and the
// position only ever moves to the number of a decoded message. headSeq is not
// such a number: it was read before the stream and can belong to a channel
// that was removed and created again since. A channel whose newest entries
// cannot be decoded can therefore count as unread until a later message is
// read.
func deltaMessages(
	reader wakeReader,
	afterSeq, headSeq, addressedThrough, maxMessages int,
	retained []storedMessage,
) ([]messageEvent, int, bool) {
	var msgs []messageEvent
	var lastSeq int
	for _, stored := range retained {
		msg := stored.messageEvent
		if msg.Seq <= afterSeq {
			continue
		}
		if msg.Seq > headSeq {
			break
		}
		if msg.sentBy(reader.handle) || msg.Seq <= addressedThrough && !reader.wokenBy(msg) {
			lastSeq = msg.Seq
			continue
		}
		if len(msgs) >= maxMessages {
			return msgs, lastSeq, true
		}
		msgs = append(msgs, msg)
		lastSeq = msg.Seq
	}
	return msgs, lastSeq, false
}
