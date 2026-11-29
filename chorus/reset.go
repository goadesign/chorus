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
// person who reset the workspace, so an agent that wakes later learns the
// earlier project is over and drops prior tasks instead of restoring them from
// memory.
const resetNoteText = "Workspace reset: the previous project is over and earlier messages, pinned plans, and direct messages were cleared. Drop earlier tasks and assumptions from prior context and wait for the next goal."

// resetContent clears every direct-message inbox and channel in s and posts
// resetNoteText from sender in each channel. Inboxes are cleared first so
// watchers woken by channel updates never observe stale direct messages. For
// each channel, deleting the retained messages, clearing the pinned plan,
// topic, and mention records, moving read positions to the head, and posting
// resetNoteText all run under one publication lock, so a concurrent send lands
// either before the reset (and is cleared) or after the reset note (and is
// kept). Sequence numbers are kept so read positions held by agents that stay
// joined remain valid and the next message continues the numbering.
// resetContent returns the channels and inboxes it cleared.
func (s *swarmHandle) resetContent(ctx context.Context, sender string) (channels, inboxes []string, err error) {
	if err := s.state.Sync(ctx); err != nil {
		return nil, nil, fmt.Errorf("sync swarm state before reset: %w", err)
	}
	inboxSet := map[string]struct{}{}
	for key := range s.state.Map() {
		if name, ok := strings.CutPrefix(key, prefixChannel); ok {
			channels = append(channels, name)
		} else if recipient, ok := strings.CutPrefix(key, prefixHead+"@"); ok {
			inboxSet["@"+recipient] = struct{}{}
		} else if recipient, ok := strings.CutPrefix(key, prefixSeq+"@"); ok {
			// Also check seq:@<recipient> so an inbox whose first DM stopped
			// between stream.Add and head commit is still wiped.
			inboxSet["@"+recipient] = struct{}{}
		}
	}
	for inbox := range inboxSet {
		inboxes = append(inboxes, inbox)
	}
	slices.Sort(channels)
	slices.Sort(inboxes)

	for _, inbox := range inboxes {
		if err := s.clearInbox(ctx, inbox); err != nil {
			return nil, nil, err
		}
	}
	for _, ch := range channels {
		if err := s.resetChannel(ctx, sender, ch); err != nil {
			return nil, nil, err
		}
	}
	return channels, inboxes, nil
}

// clearInbox deletes a direct-message inbox's retained messages and moves every
// read position on target to its highest sequence number under target's
// publication lock.
func (s *swarmHandle) clearInbox(ctx context.Context, target string) (err error) {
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
	if err := s.destroyStream(ctx, target); err != nil {
		return err
	}

	snap := s.state.Map()
	head := strconv.Itoa(max(parseSeq(snap[headMapKey(target)]), parseSeq(snap[seqMapKey(target)])))
	recipient := strings.TrimPrefix(target, "@")
	cursorSuffix := ":" + target
	for key := range snap {
		if rest, ok := strings.CutPrefix(key, prefixCursor); ok && strings.HasSuffix(rest, cursorSuffix) {
			handle := strings.TrimSuffix(rest, cursorSuffix)
			if handle == recipient {
				continue
			}
			if _, err := s.state.Set(ctx, cursorMapKey(handle, target), head); err != nil {
				return fmt.Errorf("move read position of %q on %s: %w", handle, target, err)
			}
		}
	}
	if _, err := s.state.SetAndWait(ctx, cursorMapKey(recipient, target), head); err != nil {
		return fmt.Errorf("move read position of %q on %s: %w", recipient, target, err)
	}
	return nil
}

// resetChannel subscribes sender to channel, then under channel's single
// publication lock destroys retained messages, removes the pin, mentions, and
// topic, moves every reader's cursor to the current head, and appends
// resetNoteText. Holding one lease across the wipe and note prevents a
// concurrent send from landing between them and surviving with an old pin.
func (s *swarmHandle) resetChannel(ctx context.Context, sender, channel string) (err error) {
	if err := s.subscribePoster(ctx, sender, channel); err != nil {
		return err
	}
	release, err := s.acquirePublishLease(ctx, channel)
	if err != nil {
		return err
	}
	defer func() {
		if releaseErr := release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before resetting %s: %w", channel, err)
	}
	senderModel, _ := s.state.Get(modelMapKey(sender))
	if participantKind(senderModel) != "human" {
		return fmt.Errorf("%w: %q belongs to a different participant kind", errHandleInUse, sender)
	}
	if err := s.destroyStream(ctx, channel); err != nil {
		return err
	}

	snap := s.state.Map()
	head := strconv.Itoa(max(parseSeq(snap[headMapKey(channel)]), parseSeq(snap[seqMapKey(channel)])))
	if err := s.clearChannelMetadata(ctx, channel, snap); err != nil {
		return err
	}
	readers := map[string]struct{}{}
	cursorSuffix := ":" + channel
	for key := range snap {
		if rest, ok := strings.CutPrefix(key, prefixCursor); ok && strings.HasSuffix(rest, cursorSuffix) {
			readers[strings.TrimSuffix(rest, cursorSuffix)] = struct{}{}
		}
		if handle, ok := strings.CutPrefix(key, prefixSub); ok {
			if subs, _ := s.state.GetValues(key); slices.Contains(subs, channel) {
				readers[handle] = struct{}{}
			}
		}
	}
	for handle := range readers {
		if _, err := s.state.Set(ctx, cursorMapKey(handle, channel), head); err != nil {
			return fmt.Errorf("move read position of %q on %s: %w", handle, channel, err)
		}
	}
	if _, err := s.appendLocked(ctx, sender, channel, resetNoteText, 0, false, "human"); err != nil {
		return err
	}
	return nil
}

// destroyStream deletes target's Pulse message stream, treating an already
// absent or destroyed stream as cleared.
func (s *swarmHandle) destroyStream(ctx context.Context, target string) error {
	stream, err := s.openStream(target)
	if err != nil {
		return err
	}
	if err := stream.Destroy(ctx); err != nil &&
		!errors.Is(err, streaming.ErrStreamNotFound) &&
		!errors.Is(err, streaming.ErrStreamDestroyed) {
		return fmt.Errorf("delete messages in %s: %w", target, err)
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
