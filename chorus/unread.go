// This file selects unread messages and advances verified read positions.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type (
	// unreadBatch holds the text of one read and the positions it reached.
	unreadBatch struct {
		// lines are the messages in wire order.
		lines []string
		// cursors contain the positions reached, even over skipped self messages.
		cursors []cursorUpdate
		// more means a target had another deliverable message past the limit.
		more bool
	}

	// cursorUpdate identifies a read through one generation of a target stream.
	cursorUpdate struct {
		// target identifies the channel or direct-message inbox.
		target string
		// after is the position the reader started from.
		after int
		// through is the last sequence reached.
		through int
		// generation identifies the stream incarnation that owns those sequences.
		generation string
		// lineEnd is the batch's line count once this target's lines were added.
		lineEnd int
	}

	// getUnread either collects a batch or reads and consumes it in one call.
	getUnread func(ctx context.Context, agent, from string, limit int, mentionsOnly bool) (unreadBatch, error)
)

const (
	// defaultReadLimit is the maximum number of unread messages returned by read
	// or piggybacked on send when the caller omits limit.
	defaultReadLimit = 20
)

// errReadNotDelivered marks a read whose positions were not saved because the
// request's terminal claim no longer holds or could not be checked (see
// Service.claimedCommit). No collected message was returned.
var errReadNotDelivered = errors.New("reading unavailable")

// errReadPositionChanged means a read selected messages that another request
// has since delivered. A blocking read can keep waiting from the new position.
var errReadPositionChanged = errors.New("the starting read position changed")

// readUnread drains unread messages for agent from the specified channel (or
// across direct messages and all subscribed channels when from is empty). When
// mentionsOnly is true, readUnread only drains targets that contain a direct
// message to agent, a case-insensitive @<agent> or @all mention, or a reply to
// an earlier message sent by agent. When no matching unread messages are
// immediately available and waitSec > 0, readUnread blocks on the swarm's
// replicated map notification channel (refreshing agent online presence
// periodically) until a matching message arrives or waitSec elapses.
func (s *swarmHandle) readUnread(
	ctx context.Context,
	agent string,
	from string,
	waitSec int,
	limit int,
	mentionsOnly bool,
	owner *watchProgram,
	guard commitGuard,
) (string, error) {
	batch, err := s.readOrWait(ctx, agent, from, waitSec, limit, mentionsOnly, s.drainUnread(ctx, guard), owner, nil)
	if err != nil {
		return "", err
	}
	return formatReadOutput(batch), nil
}

// readOrWait validates the subscription and holds the blocking-watch slot while
// the caller collects messages using its own read-position policy.
func (s *swarmHandle) readOrWait(
	ctx context.Context,
	agent, from string,
	waitSec, limit int,
	mentionsOnly bool,
	get getUnread,
	owner *watchProgram,
	lease *watchLease,
) (batch unreadBatch, err error) {
	if from != "" {
		if err := s.requireChannelMember(ctx, agent, from); err != nil {
			return unreadBatch{}, err
		}
	}
	if waitSec > 0 {
		watchCtx, release, watchErr := s.acquireWatch(ctx, agent, owner)
		if watchErr != nil {
			return unreadBatch{}, watchErr
		}
		defer release()
		ctx = watchCtx
		defer func() {
			if cause := context.Cause(watchCtx); len(batch.lines) == 0 && errors.Is(cause, errInvalidCallerState) {
				batch, err = unreadBatch{}, cause
			}
		}()
		if lease != nil {
			*lease, err = s.startWatchLease(ctx, agent)
			if err != nil && !watchInterruptedByShutdown(ctx, err) {
				return unreadBatch{}, err
			}
			defer func() {
				outcome, closeErr := lease.close(ctx)
				if closeErr != nil {
					err = errors.Join(err, closeErr)
					return
				}
				if len(batch.lines) > 0 && err == nil {
					switch outcome {
					case leaseHeldElsewhere:
						err = errWatchReplaced
					case leaseLost:
						err = lease.lost(ctx)
					}
				}
				// Report a restart only after this request's lease is gone.
				if watchInterruptedByShutdown(ctx, err) {
					if outcome == leaseHeldElsewhere {
						err = errWatchReplaced
					} else {
						err = errWatchServerStopped
					}
				}
			}()
			if err != nil {
				return unreadBatch{}, err
			}
		}
	}
	if err := s.touchAgent(ctx, agent, s.clock(), false); err != nil {
		return unreadBatch{}, err
	}
	if limit <= 0 {
		limit = defaultReadLimit
	}

	batch, err = get(ctx, agent, from, limit, mentionsOnly)
	if len(batch.lines) > 0 || batch.more || waitSec <= 0 || err != nil && !errors.Is(err, errReadPositionChanged) {
		return batch, err
	}
	return s.waitForUnread(ctx, agent, from, waitSec, limit, mentionsOnly, get, owner, lease)
}

// drainUnread selects messages for an MCP Join, Read, or Send. The guard saves
// positions and returns the selected lines only while the registration that
// admitted the request still owns the handle.
//
// A failed save can still have reached Redis before its reply was lost, so
// the result holds every target's messages up to and including the first
// target whose position failed to save; later targets stay unread for the
// next read, and the failure is recorded on the request's span. The failed
// target's messages may repeat on the next read, but no message is skipped.
// An error means this call saved no read positions.
func (s *swarmHandle) drainUnread(requestCtx context.Context, guard commitGuard) getUnread {
	return func(ctx context.Context, agent, from string, limit int, mentionsOnly bool) (unreadBatch, error) {
		batch, err := s.collectUnread(ctx, agent, from, limit, mentionsOnly)
		if err != nil || len(batch.cursors) == 0 && len(batch.lines) == 0 {
			return batch, err
		}
		var committed unreadBatch
		if err := guard(requestCtx, batch.cursors, func(ctx context.Context) error {
			var saveErr error
			committed, saveErr = s.commitReadPositions(ctx, agent, batch)
			if saveErr != nil {
				recordReadFailure(ctx, saveErr)
			}
			return nil
		}); err != nil {
			return unreadBatch{}, err
		}
		return committed, nil
	}
}

// commitReadPositions saves the read positions batch reached for agent. On a
// failed save it returns the delivered prefix, including the messages whose
// position may have saved before its reply was lost.
func (s *swarmHandle) commitReadPositions(ctx context.Context, agent string, batch unreadBatch) (unreadBatch, error) {
	for i, position := range batch.cursors {
		key := cursorMapKey(agent, position.target)
		if err := s.advanceReadPosition(ctx, key, position.through); err != nil {
			return batch.through(i + 1), fmt.Errorf("commit cursor %s: %w", key, err)
		}
	}
	// Every position is already saved in Redis. If this replica's copy
	// cannot catch up, a later read here may repeat these messages, but none
	// can be lost.
	if err := s.state.Sync(ctx); err != nil {
		return batch, fmt.Errorf("sync committed read positions: %w", err)
	}
	return batch, nil
}

// through keeps the first n targets' positions and the lines they delivered.
// Later targets add to more only when they contributed lines to this batch.
func (b unreadBatch) through(n int) unreadBatch {
	lineEnd := b.cursors[n-1].lineEnd
	return unreadBatch{
		lines:   b.lines[:lineEnd],
		cursors: b.cursors[:n],
		more:    b.more || b.cursors[len(b.cursors)-1].lineEnd > lineEnd,
	}
}

// recordReadFailure marks the request's span failed when the response still
// carries a receipt or messages that were already delivered.
func recordReadFailure(ctx context.Context, err error) {
	span := trace.SpanFromContext(ctx)
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// advanceReadPosition ensures a join cannot overwrite a newer position
// committed while it was selecting its backlog.
func (s *swarmHandle) advanceReadPosition(ctx context.Context, key string, through int) error {
	value := strconv.Itoa(through)
	before, present := s.state.Get(key)
	for parseSeq(before) < through {
		if present {
			previous, exists, updated, err := s.state.TestAndSetEx(ctx, key, before, value)
			if err != nil || updated {
				return err
			}
			before, present = previous, exists
			continue
		}
		inserted, err := s.state.SetIfNotExists(ctx, key, value)
		if err != nil || inserted {
			return err
		}
		if err := s.state.Sync(ctx); err != nil {
			return err
		}
		before, present = s.state.Get(key)
	}
	return nil
}

// collectUnread compares agent's watermarks against head sequence numbers in the
// in-memory replicated map and reads only targets where headSeq > curSeq. When
// mentionsOnly is true, channel targets where neither mention:<agent>:<ch> nor
// mention:all:<ch> exceeds curSeq are skipped in local memory without reading
// Redis or advancing watermarks.
func (s *swarmHandle) collectUnread(
	ctx context.Context,
	agent string,
	from string,
	limit int,
	mentionsOnly bool,
) (unreadBatch, error) {
	snap := s.state.Map()
	instructions, err := s.closeInstructions(snap, agent, from)
	if err != nil {
		return unreadBatch{}, err
	}
	targets := s.readTargets(agent, from)

	var batch unreadBatch
	channels := newCurrentChannels(s)

	for _, target := range targets {
		headSeq := parseSeq(snap[headMapKey(target)])
		if headSeq <= 0 {
			continue
		}
		curSeq := parseSeq(snap[cursorMapKey(agent, target)])
		if headSeq <= curSeq {
			continue
		}
		// A reader of messages addressed to it reads a channel only when a
		// published, retained message there wakes it. The wake records
		// only rule a channel out: the latest one can name a message that
		// is not published yet, or no longer retained.
		reader := newWakeReader(snap, target, agent)
		filtered := mentionsOnly && strings.HasPrefix(target, "#")
		if filtered && !reader.mayWakeAfter(curSeq) {
			continue
		}

		retained, err := s.readMessages(ctx, snap, target)
		if err != nil {
			return unreadBatch{}, err
		}
		if filtered && reader.latestWake(retained, curSeq, headSeq) == 0 {
			continue
		}
		msgs, newSeq, more := deltaMessages(reader, curSeq, headSeq, 0, limit, retained)
		for _, msg := range msgs {
			batch.lines = append(batch.lines, formatMessageLine(target, agent, channels.name(ctx, msg.Channel), msg))
			instruction, err := s.departureInstruction(ctx, snap, agent, target, msg)
			if err != nil {
				return unreadBatch{}, err
			}
			if instruction != "" {
				batch.lines = append(batch.lines, instruction)
			}
		}
		batch.more = batch.more || more
		if newSeq > curSeq {
			batch.cursors = append(batch.cursors, cursorUpdate{
				target:     target,
				after:      curSeq,
				through:    newSeq,
				generation: retained[0].generation,
				lineEnd:    len(batch.lines),
			})
		}
	}
	batch.lines = append(batch.lines, instructions...)
	return batch, nil
}

// collectAnnounced selects targets with messages the CLI should signal.
// A fresh command can signal unread addressed work again.
// Unlike collectUnread it never moves the read position, so signalled
// messages stay unread until the agent reads them; each batch line is one
// summary ("#arch: 3 new, 1 mentions you. Call read."). The batch cursors
// carry the announced positions the command confirms after printing.
func (s *swarmHandle) collectAnnounced(
	ctx context.Context,
	agent string,
	from string,
	limit int,
	mentionsOnly, fresh bool,
) (unreadBatch, error) {
	snap := s.state.Map()
	targets := s.readTargets(agent, from)

	var batch unreadBatch
	for _, target := range targets {
		headSeq := parseSeq(snap[headMapKey(target)])
		if headSeq <= 0 {
			continue
		}
		read := parseSeq(snap[cursorMapKey(agent, target)])
		announced := parseWatchAnnouncement(snap[announcedMapKey(agent, target)]).sequence
		after := max(read, announced)
		addressedThrough := 0
		reader := newWakeReader(snap, target, agent)
		channel := strings.HasPrefix(target, "#")
		// latest is the number of the newest unread message that wakes the
		// reader: every direct message wakes its recipient. In a channel the
		// stream is read for it only when a fresh command or a reader of
		// messages addressed to it needs it and a wake record allows one.
		latest := headSeq
		var retained []storedMessage
		loaded := false
		if channel {
			latest = 0
			position := after
			if fresh {
				position = read
			}
			if (fresh || mentionsOnly) && reader.mayWakeAfter(position) {
				var err error
				if retained, err = s.readMessages(ctx, snap, target); err != nil {
					return unreadBatch{}, err
				}
				loaded = true
				latest = reader.latestWake(retained, position, headSeq)
			}
		}
		if fresh && latest > read {
			after = read
			addressedThrough = announced
			if mentionsOnly && latest <= announced {
				addressedThrough = headSeq
			}
		}
		if headSeq <= after {
			continue
		}
		if mentionsOnly && channel && latest <= after {
			continue
		}
		if !loaded {
			var err error
			if retained, err = s.readMessages(ctx, snap, target); err != nil {
				return unreadBatch{}, err
			}
		}
		msgs, lastSeq, _ := deltaMessages(reader, after, headSeq, addressedThrough, limit, retained)
		if len(msgs) == 0 {
			continue
		}
		batch.lines = append(batch.lines, formatAnnouncedLine(target, len(msgs), countAddressed(msgs, target, agent)))
		batch.cursors = append(batch.cursors, cursorUpdate{
			target:     target,
			after:      after,
			through:    lastSeq,
			generation: retained[0].generation,
			lineEnd:    len(batch.lines),
		})
	}
	return batch, nil
}

// readTargets returns the ordered list of target streams to check for unread
// messages. When from is empty, direct messages ("@<agent>") are checked first,
// followed by subscribed channels in deterministic sorted order.
func (s *swarmHandle) readTargets(agent, from string) []string {
	if from != "" {
		return []string{from}
	}
	subs, _ := s.state.GetValues(subMapKey(agent))
	sortedSubs := slices.Clone(subs)
	slices.Sort(sortedSubs)
	targets := make([]string, 0, 1+len(sortedSubs))
	targets = append(targets, "@"+agent)
	targets = append(targets, sortedSubs...)
	return targets
}
