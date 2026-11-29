// This file implements workspace reset: the dashboard action that clears a
// swarm's conversation so the same repository workspace can start a new
// project without stale plans, history, or direct messages.

package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"goa.design/pulse/semaphore"
	"goa.design/pulse/streaming"
)

// resetNoteText is the note a reset posts in every channel, signed by the
// person who reset the workspace, so an agent that wakes later learns why the
// earlier plan and history are gone instead of restoring them from memory.
const resetNoteText = "Workspace reset: earlier messages, pinned plans, and direct messages were cleared. Wait for the next goal before resuming work."

// resetContent clears every channel and direct-message inbox in s and then
// posts resetNoteText from sender in each channel. For each channel it deletes
// the retained messages, the pinned plan, the topic, and the mention records;
// for each inbox it deletes the retained messages. Every member's read position
// moves to the current head, so nothing cleared is reported as unread.
// Sequence numbers are kept, so read positions held by agents that stay joined
// remain valid and the next message continues the numbering.
//
// Each target is cleared while holding its publication lock, so a concurrent
// send either lands before the reset and is cleared, or after it and is kept.
// resetContent returns the channels and inboxes it cleared.
func (s *swarmHandle) resetContent(ctx context.Context, sender string) (channels, inboxes []string, err error) {
	if err := s.state.Sync(ctx); err != nil {
		return nil, nil, fmt.Errorf("sync swarm state before reset: %w", err)
	}
	for key := range s.state.Map() {
		if name, ok := strings.CutPrefix(key, prefixChannel); ok {
			channels = append(channels, name)
		} else if recipient, ok := strings.CutPrefix(key, prefixHead+"@"); ok {
			inboxes = append(inboxes, "@"+recipient)
		}
	}
	slices.Sort(channels)
	slices.Sort(inboxes)

	for _, target := range slices.Concat(channels, inboxes) {
		if err := s.clearTarget(ctx, target); err != nil {
			return nil, nil, err
		}
	}
	for _, ch := range channels {
		if err := s.subscribePoster(ctx, sender, ch); err != nil {
			return nil, nil, err
		}
		if _, err := s.appendUnderSemaphore(ctx, sender, ch, resetNoteText, 0, false, "human"); err != nil {
			return nil, nil, err
		}
	}
	return channels, inboxes, nil
}

// clearTarget deletes target's retained messages and, for a channel, its pin,
// topic, and mention records, then moves every read position on target to its
// head. It holds target's publication lock for the whole operation.
func (s *swarmHandle) clearTarget(ctx context.Context, target string) (err error) {
	release, err := s.acquirePublishLease(ctx, target)
	if err != nil {
		return err
	}
	defer func() {
		if releaseErr := release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before clearing %s: %w", target, err)
	}

	stream, err := s.openStream(target)
	if err != nil {
		return err
	}
	if err := stream.Destroy(ctx); err != nil &&
		!errors.Is(err, streaming.ErrStreamNotFound) &&
		!errors.Is(err, streaming.ErrStreamDestroyed) {
		return fmt.Errorf("delete messages in %s: %w", target, err)
	}

	snap := s.state.Map()
	head := strconv.Itoa(parseSeq(snap[headMapKey(target)]))
	readers := map[string]struct{}{}
	cursorSuffix := ":" + target
	for key := range snap {
		if rest, ok := strings.CutPrefix(key, prefixCursor); ok && strings.HasSuffix(rest, cursorSuffix) {
			readers[strings.TrimSuffix(rest, cursorSuffix)] = struct{}{}
		}
	}
	if recipient, ok := strings.CutPrefix(target, "@"); ok {
		readers[recipient] = struct{}{}
	} else {
		for key := range snap {
			handle, ok := strings.CutPrefix(key, prefixSub)
			if !ok {
				continue
			}
			if subs, _ := s.state.GetValues(key); slices.Contains(subs, target) {
				readers[handle] = struct{}{}
			}
		}
		if err := s.clearChannelMetadata(ctx, target, snap); err != nil {
			return err
		}
	}
	for handle := range readers {
		if _, err := s.state.Set(ctx, cursorMapKey(handle, target), head); err != nil {
			return fmt.Errorf("move read position of %q on %s: %w", handle, target, err)
		}
	}
	return nil
}

// clearChannelMetadata removes channel's pinned plan and mention records and
// empties its topic, keeping the channel itself registered for its members.
func (s *swarmHandle) clearChannelMetadata(ctx context.Context, channel string, snap map[string]string) error {
	if _, err := s.state.Delete(ctx, pinMapKey(channel)); err != nil {
		return fmt.Errorf("delete pin in %s: %w", channel, err)
	}
	mentionSuffix := ":" + channel
	for key := range snap {
		if strings.HasPrefix(key, prefixMention) && strings.HasSuffix(key, mentionSuffix) {
			if _, err := s.state.Delete(ctx, key); err != nil {
				return fmt.Errorf("delete %s: %w", key, err)
			}
		}
	}
	if _, err := s.state.Set(ctx, channelMapKey(channel), ""); err != nil {
		return fmt.Errorf("clear topic of %s: %w", channel, err)
	}
	return nil
}

// acquirePublishLease takes target's one-slot publication lock, the same lock
// every send holds while it numbers and stores a message, and returns the
// function that releases it.
func (s *swarmHandle) acquirePublishLease(ctx context.Context, target string) (func() error, error) {
	sem, err := semaphore.New(
		s.rdb,
		semaphoreName(s.name, target),
		1,
		semaphore.WithLeaseTTL(publishLeaseTTL),
		semaphore.WithHeartbeatInterval(publishHeartbeatInterval),
	)
	if err != nil {
		return nil, fmt.Errorf("create semaphore for %s: %w", target, err)
	}
	lease, err := sem.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire publish lease for %s: %w", target, err)
	}
	return func() error {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishHeartbeatInterval)
		defer cancel()
		if err := lease.Release(releaseCtx); err != nil {
			return fmt.Errorf("release publish lease for %s: %w", target, err)
		}
		return nil
	}, nil
}
