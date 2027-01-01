// This file grants a local watch one attempt to signal retained messages.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goadesign/chorus/chorus/internal/caller"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"go.opentelemetry.io/otel/attribute"
)

type (
	// WatchProcessMatch reports whether a local watch process descends from the
	// registered Herdr terminal program without crossing into another terminal.
	WatchProcessMatch int
)

const (
	// WatchProcessOutsideOwner reports that the watch process does not descend
	// from the registered terminal program, such as a command from a shared
	// background process or a different session.
	WatchProcessOutsideOwner WatchProcessMatch = WatchProcessMatch(caller.ProcessOutsideOwner)
	// WatchProcessDifferentTerminal reports that the watch process descends
	// from the registered terminal program through a separate controlling
	// terminal, such as a command started with tty:true.
	WatchProcessDifferentTerminal WatchProcessMatch = WatchProcessMatch(caller.ProcessDifferentTerminal)
	// WatchProcessMatched reports that the watch process stably descends from
	// the registered terminal program without crossing another controlling
	// terminal.
	WatchProcessMatched WatchProcessMatch = WatchProcessMatch(caller.ProcessMatched)
)

// WithWatchProcessMatcher lets a trusted loopback watch verify that its local
// process descends from the registered terminal program, both when the shell
// omits the terminal address header and when it inherits one. Without a
// matcher, managed watches rely on their explicit terminal header.
func WithWatchProcessMatcher(match func(caller, owner string) WatchProcessMatch) Option {
	return func(s *Service) {
		if match == nil {
			s.watchProcessMatches = nil
			return
		}
		s.watchProcessMatches = func(process, owner string) caller.ProcessMatch {
			return caller.ProcessMatch(match(process, owner))
		}
	}
}

// ClaimWake waits for directed unread work and reserves one offer before it
// allows the local watcher to queue a cue. Chorus never consumes a message or
// claims the coding client accepted the cue.
func (w *watchService) ClaimWake(
	ctx context.Context, p *genwatch.ClaimWakePayload,
) (_ *genwatch.ClaimWakeResult, err error) {
	ctx, span := startToolSpan(ctx, w.svc.tracer, "watch.claim_wake", "", p.Agent)
	var lease watchLease
	defer func() {
		finishSpan(span, err)
		// A failed lookup cannot prove the caller lost ownership. Leave the
		// message unoffered so the next request can verify it before granting.
		if errors.Is(err, errClaimUnverified) && !watchInterruptedByShutdown(ctx, err) {
			err = genwatch.MakeWatchOwnerUnavailable(err)
			return
		}
		err = watchWaitError(ctx, &lease, err)
	}()

	from := ""
	if p.From != nil {
		from = *p.From
	}
	address, err := resolveAgentName(ctx, w.svc.rdb, p.Agent, false)
	if err != nil {
		return nil, err
	}
	ctx = caller.WithWatchProcess(ctx, p.ProcessLifetime)
	sw, registrationID, err := w.wakeRegistration(ctx, address.Key, from, p.ThreadID)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))

	claim := func(ctx context.Context, agent, from string, _ int, _ bool) (unreadBatch, error) {
		return w.collectWakeOffer(ctx, lease, agent, from, p.ThreadID, registrationID)
	}
	batch, err := sw.readOrWait(ctx, address.Key, from, p.WaitSec, defaultReadLimit, true, claim, nil, &lease)
	if err != nil {
		return nil, err
	}
	return &genwatch.ClaimWakeResult{Granted: len(batch.lines) > 0}, nil
}

// wakeRegistration verifies the exact thread before the origin owner may
// bind a Herdr terminal. It releases the registration lease before waiting.
func (w *watchService) wakeRegistration(
	ctx context.Context, agent, from, threadID string,
) (*swarmHandle, string, error) {
	ctx, release, err := acquireHandleLease(ctx, w.svc.rdb, agent)
	if err != nil {
		return nil, "", err
	}
	defer release()
	sw, err := w.svc.resolveMCPAgentSwarm(ctx, agent)
	if err != nil {
		return nil, "", err
	}
	if from != "" {
		if err := sw.requireChannelMember(ctx, agent, from); err != nil {
			return nil, "", err
		}
	}
	id, err := w.svc.enableNativeOrigin(ctx, sw, agent, threadID)
	return sw, id, err
}

// collectWakeOffer finds the first conversation that can justify a cue. A
// later ordinary read can drain every conversation without another grant.
func (w *watchService) collectWakeOffer(
	ctx context.Context, lease watchLease, agent, from, threadID, registrationID string,
) (unreadBatch, error) {
	sw := lease.swarm
	snap := sw.state.Map()
	record, valid := parseAgentRecord(snap[agentMapKey(agent)])
	if !valid || record.ended() || record.RegistrationID != registrationID {
		return unreadBatch{}, terminalRegistrationEnded(sw.name, agent)
	}
	for _, target := range sw.readTargets(agent, from) {
		position, err := sw.wakePosition(ctx, snap, agent, target)
		if err != nil {
			return unreadBatch{}, err
		}
		if position == nil {
			continue
		}
		granted, err := w.claimWakePosition(ctx, lease, threadID, registrationID, *position)
		if err != nil || !granted {
			return unreadBatch{}, err
		}
		return unreadBatch{lines: []string{formatAnnouncedLine(target, 1, 1)}}, nil
	}
	return unreadBatch{}, nil
}

// claimWakePosition takes the registration lease before the conversation lease.
// New registrations, reads, text confirmations and publications then cannot
// change the selected message before Chorus saves the offer.
func (w *watchService) claimWakePosition(
	ctx context.Context, lease watchLease, threadID, registrationID string, position cursorUpdate,
) (bool, error) {
	sw, agent := lease.swarm, lease.agent
	ctx, release, err := acquireHandleLease(ctx, sw.rdb, agent)
	if err != nil {
		return false, err
	}
	defer release()
	currentID, err := w.svc.verifyNativeOrigin(ctx, sw, agent, threadID)
	if err != nil {
		return false, err
	}
	if currentID != registrationID {
		return false, terminalRegistrationEnded(sw.name, agent)
	}

	ctx, unlockTarget, err := sw.acquireTargetLease(ctx, position.target)
	if err != nil {
		return false, err
	}
	defer unlockTarget()
	if err := sw.state.Sync(ctx); err != nil {
		return false, fmt.Errorf("sync %s before claiming a wake: %w", position.target, err)
	}
	if strings.HasPrefix(position.target, "#") {
		subs, _ := sw.state.GetValues(subMapKey(agent))
		if !slices.Contains(subs, position.target) {
			return false, fmt.Errorf("%w: %q is no longer subscribed to %s", errInvalidCallerState, agent, position.target)
		}
	}
	snap := sw.state.Map()
	current, err := sw.wakePosition(ctx, snap, agent, position.target)
	if err != nil || current == nil {
		return false, err
	}
	if current.after != position.after || current.through != position.through ||
		current.generation != position.generation {
		return false, nil
	}
	if err := lease.renew(ctx); err != nil {
		return false, err
	}

	// Save one position. An offer cannot start a new "notified" timer. If a
	// text watcher already printed an earlier unread signal, keep its time.
	key := announcedMapKey(agent, position.target)
	announcement := parseWatchAnnouncement(snap[key])
	read := parseSeq(snap[cursorMapKey(agent, position.target)])
	value := strconv.Itoa(position.through)
	if !announcement.signalledAt.IsZero() && announcement.readAtSignal == read {
		value = fmt.Sprintf("%d:%d:%d", position.through, announcement.signalledAt.Unix(), read)
	}
	if _, err := sw.state.SetAndWait(ctx, key, value); err != nil {
		return false, fmt.Errorf("record wake offer for %s: %w", position.target, err)
	}
	return true, nil
}

// wakePosition selects the latest still-retained published message that wakes
// agent (see wakeReader) after both the read and announcement positions.
// Passive channel traffic cannot offer a wake, including when an older
// mention is no longer retained.
func (s *swarmHandle) wakePosition(
	ctx context.Context, snap map[string]string, agent, target string,
) (*cursorUpdate, error) {
	head := parseSeq(snap[headMapKey(target)])
	read := parseSeq(snap[cursorMapKey(agent, target)])
	announced := parseWatchAnnouncement(snap[announcedMapKey(agent, target)]).sequence
	after := max(read, announced)
	reader := newWakeReader(snap, target, agent)
	if head <= after || !reader.mayWakeAfter(after) {
		return nil, nil
	}
	retained, err := s.readMessages(ctx, snap, target)
	if err != nil {
		return nil, err
	}
	through := reader.latestWake(retained, after, head)
	if through == 0 {
		return nil, nil
	}
	return &cursorUpdate{
		target: target, after: after, through: through, generation: retained[0].generation,
	}, nil
}
