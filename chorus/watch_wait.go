// This file waits for messages and tracks the local requests still listening.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
)

type (
	// activeWatch holds one read until it exits. An assigned terminal identifies
	// the exact program whose end permits a replacement to read.
	activeWatch struct {
		program  *watchProgram
		cancel   context.CancelCauseFunc
		finished chan struct{}
	}
)

// errWatchProgramEnded ends a wait when the assigned terminal stops.
var errWatchProgramEnded = fmt.Errorf("%w: the assigned watch terminal ended", errInvalidCallerState)

// errWatchReplaced ends an unverified read when the assigned terminal takes over.
var errWatchReplaced = fmt.Errorf("%w: another watch took over for this agent", errInvalidCallerState)

// errWatchLeaseLost ends a wait whose lease lapsed or was removed while no
// other wait held it, as when the host slept longer than the lease time. The
// command starts a new wait, which checks the caller's registration again.
var errWatchLeaseLost = errors.New("the watch no longer owns its lease")

// errWatchInUse identifies a live wait that a reconnecting CLI can wait out.
var errWatchInUse = fmt.Errorf("%w: watch in use", errInvalidCallerState)

// acquireWatch begins a blocking read. An assigned replacement can take over
// after Herdr verifies its ownership and the earlier read has no live owner.
func (s *swarmHandle) acquireWatch(
	ctx context.Context, agent string, program *watchProgram,
) (context.Context, func(), error) {
	for {
		s.watchMu.Lock()
		previous := s.watching[agent]
		if previous == nil {
			watchCtx, cancel := context.WithCancelCause(ctx)
			current := &activeWatch{program: program, cancel: cancel, finished: make(chan struct{})}
			s.watching[agent] = current
			s.watchMu.Unlock()
			return watchCtx, func() { s.releaseWatch(agent, current) }, nil
		}
		s.watchMu.Unlock()
		if program != nil && program.bound.Load() != nil {
			retire := true
			cause := errWatchReplaced
			if previous.program != nil {
				if owner := previous.program.bound.Load(); owner != nil {
					cause = errWatchProgramEnded
					var err error
					retire, err = owner.Ended(ctx)
					if err != nil {
						return nil, nil, err
					}
				}
			}
			if retire {
				previous.cancel(cause)
				select {
				case <-previous.finished:
					continue
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
		}
		return nil, nil, fmt.Errorf(
			"%w: agent %q already has an active watch in swarm %q",
			errWatchInUse, agent, s.name,
		)
	}
}

// releaseWatch frees the active blocking-watch slot for agent on s.
func (s *swarmHandle) releaseWatch(agent string, current *activeWatch) {
	s.watchMu.Lock()
	current.cancel(nil)
	delete(s.watching, agent)
	close(current.finished)
	s.watchMu.Unlock()
}

// hasActiveWatch reports whether agent currently has an active blocking watch
// (read with waitSec > 0) in flight on s.
func (s *swarmHandle) hasActiveWatch(agent string) bool {
	s.watchMu.Lock()
	_, active := s.watching[agent]
	s.watchMu.Unlock()
	return active
}

// waitForUnread subscribes to the swarm's replicated map notification channel
// and blocks for up to waitSec seconds (refreshing agent presence periodically)
// until matching unread messages arrive for agent.
func (s *swarmHandle) waitForUnread(
	ctx context.Context,
	agent string,
	from string,
	waitSec int,
	limit int,
	mentionsOnly bool,
	get getUnread,
	program *watchProgram,
	lease *watchLease,
) (batch unreadBatch, err error) {
	defer func() {
		if cause := context.Cause(ctx); len(batch.lines) == 0 && errors.Is(cause, errInvalidCallerState) {
			batch, err = unreadBatch{}, cause
		}
	}()
	notifyCh := s.state.Subscribe()
	if notifyCh == nil {
		return unreadBatch{}, nil
	}
	defer s.state.Unsubscribe(notifyCh)
	var observed *hcdriver.AssignedTerminal
	var terminalChanged <-chan struct{}
	var stopObserving func()
	defer func() {
		if stopObserving != nil {
			stopObserving()
		}
	}()
	observe := func(owner *hcdriver.AssignedTerminal) error {
		observed = owner
		terminalChanged, stopObserving = owner.Changes()
		// The program could have ended between the claim and subscribing.
		if ended, err := owner.Ended(ctx); err == nil && ended {
			return errWatchProgramEnded
		}
		return nil
	}
	if program != nil {
		if owner := program.bound.Load(); owner != nil {
			if err := observe(owner); err != nil {
				return unreadBatch{}, err
			}
		}
	}

	check := func() (unreadBatch, error) {
		batch, err := get(ctx, agent, from, limit, mentionsOnly)
		if errors.Is(err, errReadPositionChanged) {
			// Another request owns this selection's delivery. Check again
			// on the cursor update or the next publication.
			return unreadBatch{}, nil
		}
		return batch, err
	}
	// Re-check immediately after subscribing so a publication that committed
	// between the first check and Subscribe cannot be missed.
	batch, err = check()
	if err != nil || len(batch.lines) > 0 || batch.more {
		return batch, err
	}

	timer := time.NewTimer(time.Duration(waitSec) * time.Second)
	defer timer.Stop()

	heartbeatInterval := min(time.Minute, max(time.Second, s.onlineWindow/2))
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	var renew <-chan time.Time
	if lease != nil {
		ticker := time.NewTicker(watchRenewInterval)
		defer ticker.Stop()
		renew = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return unreadBatch{}, ctx.Err()
		case <-terminalChanged:
			ended, err := observed.Ended(ctx)
			if err == nil && ended {
				return unreadBatch{}, errWatchProgramEnded
			}
		case <-timer.C:
			return unreadBatch{}, nil
		case <-renew:
			if err := lease.renew(ctx); err != nil {
				return unreadBatch{}, err
			}
		case <-heartbeat.C:
			if !s.isRegistered(agent) {
				return unreadBatch{}, nil
			}
			if err := s.touchAgent(ctx, agent, s.clock(), false); err != nil {
				return unreadBatch{}, err
			}
			if program != nil && program.retry != nil {
				owner, unavailable, err := program.retry(ctx)
				if err != nil {
					return unreadBatch{}, err
				}
				if !unavailable {
					program.retry = nil
					if owner != nil {
						program.bound.Store(owner)
						if err := observe(owner); err != nil {
							return unreadBatch{}, err
						}
					}
				}
			}
		case _, ok := <-notifyCh:
			if !ok || !s.isRegistered(agent) {
				return unreadBatch{}, nil
			}
			batch, err = check()
			if err != nil || len(batch.lines) > 0 || batch.more {
				return batch, err
			}
		}
	}
}
