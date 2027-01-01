// Package chorus implements the Chorus multi-agent coordination service backed
// by Pulse replicated maps, bounded Redis streams, and leased semaphores.
//
// This file owns per-swarm coordination state, atomic publication across Pulse
// streams and replicated maps, and watermark-driven unread message draining.
package chorus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/rmap"
	"goa.design/pulse/semaphore"
	"goa.design/pulse/streaming"
	"goa.design/pulse/streaming/options"
)

type (
	// swarmHandle encapsulates the Pulse replicated map and Redis stream/semaphore
	// naming conventions for a single isolated agent swarm.
	swarmHandle struct {
		// name is the URL-safe swarm identifier.
		name string
		// rdb is the shared Redis client used for streams and semaphores.
		rdb *redis.Client
		// state is the in-memory replicated map ("chorus:<swarm>:state").
		state *rmap.Map
		// swarmTTL is the sliding expiration applied to state and message streams.
		swarmTTL time.Duration
		// streamMaxLen is the maximum messages retained per channel or DM stream.
		streamMaxLen int
		// onlineWindow is the duration since last activity within which a handle remains reachable.
		onlineWindow time.Duration
		// clock returns the current time for presence timestamps and heartbeats.
		clock func() time.Time
		// onLeft lets the daemon release a terminal after a final leave is saved.
		onLeft func(context.Context, string, string)
		// verifyTerminal asks Herdr whether the process bound to a handle's
		// terminal still runs, before that handle's expiry is recorded.
		verifyTerminal func(context.Context, string, string) (bool, error)
		// ownerIdentity checks the particular Herdr program a pending join names.
		ownerIdentity func(context.Context, string, string, string) (string, bool, error)
		// watchMu guards watching.
		watchMu sync.Mutex
		// watching tracks agent handles with an active blocking watch on this swarm handle.
		watching map[string]*activeWatch
	}

	// activeWatch holds one read until it exits. An assigned terminal identifies
	// the exact program whose end permits a replacement to read.
	activeWatch struct {
		program  *watchProgram
		cancel   context.CancelCauseFunc
		finished chan struct{}
	}

	// unreadBatch holds the text of one read and the positions it reached.
	unreadBatch struct {
		// lines are the messages in wire order.
		lines []string
		// cursors contain the positions reached, even over skipped self messages.
		cursors []cursorUpdate
		// more means a target had another deliverable message past the limit.
		more bool
	}

	// pendingLeave names a leave in progress found in the swarm state: handle
	// was leaving channel and the record of it (see leavingMapKey) is still
	// there.
	pendingLeave struct {
		// handle is the member that was leaving.
		handle string
		// channel is the channel it was leaving.
		channel string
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

	// commitGuard writes only while the request's registration still owns
	// the handle. If ownership cannot be verified, it runs no write and
	// returns an error that wraps errReadNotDelivered.
	commitGuard func(ctx context.Context, positions []cursorUpdate, commit func(context.Context) error) error

	// joinedChannel buffers per-channel tail state during a multi-channel join
	// before the caller's subscription and presence updates are committed to rmap.
	joinedChannel struct {
		// name is the channel name ("#channel").
		name string
		// headSeq is the latest sequence number observed in the channel stream.
		headSeq int
		// unread counts the messages after the read position the agent kept
		// from an earlier subscription. It is zero for a first subscription,
		// which starts at headSeq.
		unread int
		// lines holds the active pinned manifest line (if any), the recent
		// tail messages and, when stored entries of the channel could not be
		// decoded, the closing note that says how many.
		lines []string
	}

	// publishedMessage pairs the stored message with its position in the stream.
	publishedMessage struct {
		// event is the model and content saved in the stream.
		event messageEvent
		// position identifies the accepted entry and supplies its storage time.
		position messagePosition
		// addressed lists, in lowercase, the handles a channel message is meant
		// to wake: every @handle in its text and the author of the message it
		// replies to. It is empty for a direct message.
		addressed []string
		// reachabilityNotices describe recipients immediately before an agent send.
		reachabilityNotices []string
		// pinFailure is set when the message was published with pin but
		// Chorus could not confirm that it replaced the channel's pinned
		// message. Its text says what is known and how to check.
		pinFailure error
	}

	// handleState is what a swarm knows about one handle at one instant. send
	// and who use it to tell a present member from one that expired, left, or
	// never registered.
	handleState struct {
		// handle is the spelling the participant registered with.
		handle string
		// agent is true for an MCP agent and false for a person or local
		// service, whose presence only reflects when they last posted.
		agent bool
		// present reports a registered handle that is reachable.
		present bool
		// gone is goneExpired or goneLeft when present is false. For an
		// agent, goneExpired means dormant (see handleState.dormant).
		gone string
		// lastSeen is the participant's last call or presence refresh.
		lastSeen time.Time
		// wakeProblem reports why a present agent may miss its next wake.
		wakeProblem string
		// watchRemaining is the remaining time on the shared CLI watch lease.
		watchRemaining time.Duration
	}
)

const (
	// eventTypeMessage is the Pulse stream event name used for all Chorus messages.
	eventTypeMessage = "msg"

	// humanModel identifies a person in profiles and saved messages.
	humanModel = "human"

	// touchInterval throttles background agent LastSeenUnix updates in rmap so
	// high-frequency tool calls do not write to Redis on every invocation.
	touchInterval = 15 * time.Second

	// publishLeaseTTL bounds how long a crashed replica can hold a target's
	// 1-slot publication semaphore before Redis automatically reclaims it.
	publishLeaseTTL = 15 * time.Second

	// publishHeartbeatInterval sets how often an active publication lease renews
	// its expiry in Redis.
	publishHeartbeatInterval = 5 * time.Second

	// defaultReadLimit is the maximum number of unread messages returned by read
	// or piggybacked on send when the caller omits limit.
	defaultReadLimit = 20

	// goneExpired marks a handle the departure check found unreachable: no
	// call and no blocking read for longer than the online window, and no
	// running terminal program. An agent marked with it is dormant and stays
	// registered and subscribed; a person or local service is no longer
	// registered. The stored value predates dormancy and stays "expired" so
	// that records and departure lines written by older servers keep their
	// meaning.
	goneExpired = "expired"

	// goneLeft marks a handle that left its last channel.
	goneLeft = "left"

	// signalledNotReadingAfter is how long chorus watch may signal new
	// messages to an agent before the agent counts as signalled but not
	// reading: long enough for an agent that was told to read to finish its
	// current step.
	signalledNotReadingAfter = 2 * time.Minute

	// signalledNotReading identifies a confirmed watch signal without a read.
	signalledNotReading = "signalled_not_reading"
	// noWakeRoute identifies an agent with no active CLI watch.
	noWakeRoute = "no_wake_route"
)

// openSwarm joins the Pulse replicated map backing the named swarm and returns
// its handle.
func openSwarm(
	ctx context.Context,
	rdb *redis.Client,
	name string,
	swarmTTL time.Duration,
	streamMaxLen int,
	onlineWindow time.Duration,
	clock func() time.Time,
	onLeft func(context.Context, string, string),
	verifyTerminal func(context.Context, string, string) (bool, error),
	ownerIdentity func(context.Context, string, string, string) (string, bool, error),
) (*swarmHandle, error) {
	state, err := rmap.Join(ctx, swarmStateMapName(name), rdb, rmap.WithSlidingTTL(swarmTTL))
	if err != nil {
		return nil, fmt.Errorf("join swarm %q state map: %w", name, err)
	}
	return &swarmHandle{
		name:           name,
		rdb:            rdb,
		state:          state,
		swarmTTL:       swarmTTL,
		streamMaxLen:   streamMaxLen,
		onlineWindow:   onlineWindow,
		clock:          clock,
		onLeft:         onLeft,
		verifyTerminal: verifyTerminal,
		ownerIdentity:  ownerIdentity,
		watching:       make(map[string]*activeWatch),
	}, nil
}

// acquireLease waits for the single-holder Redis lease called name and returns
// a context that is cancelled if the lease is lost, plus the function that
// gives the lease back. A server that stops while holding the lease loses it
// after publishLeaseTTL. Use the returned context for the work done under the
// lease and defer release as soon as acquisition succeeds.
func acquireLease(ctx context.Context, rdb *redis.Client, name string) (context.Context, func(), error) {
	sem, err := semaphore.New(
		rdb,
		name,
		1,
		semaphore.WithLeaseTTL(publishLeaseTTL),
		semaphore.WithHeartbeatInterval(publishHeartbeatInterval),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create lease %s: %w", name, err)
	}
	lease, err := sem.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire lease %s: %w", name, err)
	}
	release := func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishHeartbeatInterval)
		defer cancel()
		if err := lease.Release(releaseCtx); err != nil {
			// The lease expires on its own if Redis cannot release it. A result
			// already saved under the lease remains valid.
			trace.SpanFromContext(ctx).RecordError(fmt.Errorf("release lease %s: %w", name, err))
		}
	}
	return lease.Context(), release, nil
}

// mentionsHandle reports whether mentions, lowercase handles as the text
// parser and messageEvent.addressees supply them, include handle or "all".
// Handles are compared without regard to letter case.
func mentionsHandle(mentions []string, handle string) bool {
	return slices.Contains(mentions, strings.ToLower(handle)) || slices.Contains(mentions, "all")
}

// addUnreadMentions adds to backlogs (keyed by handle) the messages of one
// channel that each of its readers has been addressed with and has not read.
// msgs are the channel's retained messages, head its latest published
// sequence number, and readers the read position of each handle to count for.
// A message counts for a reader when it was sent after the reader's position
// and is published (no later than head), another participant wrote it, and it
// addresses the reader (messageEvent.addressees). A read of the channel
// returns every such message to the reader, so the count never includes one
// the reader cannot obtain. A line Chorus wrote about a member expiring or
// leaving addresses nobody: it names the member without "@" and replies to
// nothing. A message trimmed from the channel is not counted.
func addUnreadMentions(
	backlogs map[string]mentionBacklog, msgs []storedMessage, head int, readers map[string]int,
) {
	for _, msg := range msgs {
		if msg.Seq > head {
			break
		}
		// The text is searched for mentions once, and only for a message at
		// least one reader has not read.
		var addressees []string
		searched := false
		for handle, read := range readers {
			if msg.Seq <= read || msg.sentBy(handle) {
				continue
			}
			if !searched {
				addressees, searched = msg.addressees(), true
			}
			if !mentionsHandle(addressees, handle) {
				continue
			}
			backlog := backlogs[handle]
			backlog.count++
			if backlog.oldestMs == 0 || msg.sentAtMs < backlog.oldestMs {
				backlog.oldestMs = msg.sentAtMs
			}
			backlogs[handle] = backlog
		}
	}
}

// swarmStateMapName returns the name of the Pulse replicated map that holds
// the named swarm's agents, subscriptions, read positions, and pins.
func swarmStateMapName(name string) string {
	return fmt.Sprintf("chorus:%s:state", name)
}

// close stops the swarm's replicated map subscription.
func (s *swarmHandle) close() {
	s.state.Close()
}

// isRegistered reports whether handle is registered in s (see
// parseRegisteredRecord): a reachable or dormant agent, or a reachable person
// or local service. Its callers ask about the swarm the handle is bound to,
// or about the swarm a join is about to bind it to, so a binding to another
// swarm is not in question.
func (s *swarmHandle) isRegistered(handle string) bool {
	raw, ok := s.state.Get(agentMapKey(handle))
	if !ok {
		return false
	}
	model, _ := s.state.Get(modelMapKey(handle))
	_, registered := parseRegisteredRecord(s.clock(), s.onlineWindow, raw, model, s.hasActiveWatch(handle), false)
	return registered
}

// bindings reads, in one Redis call, the swarm each of handles is bound to; a
// handle that is not bound has no entry. A caller that interprets the records
// of other handles passes the result to channelSubscriptions, handleState, or
// dashboardViewerClaimed, so a record an older server left behind after moving
// a handle is not taken for a member (see parseRegisteredRecord).
func (s *swarmHandle) bindings(ctx context.Context, handles []string) (map[string]string, error) {
	bindings := make(map[string]string, len(handles))
	if len(handles) == 0 {
		return bindings, nil
	}
	values, err := s.rdb.HMGet(ctx, agentSwarmHashKey, handles...).Result()
	if err != nil {
		return nil, fmt.Errorf("read swarm bindings: %w", err)
	}
	for i, value := range values {
		if bound, ok := value.(string); ok {
			bindings[handles[i]] = bound
		}
	}
	return bindings, nil
}

// rosterBindings is bindings for every handle snap holds a record for: the
// swarm's own roster, never every handle in Redis.
func (s *swarmHandle) rosterBindings(ctx context.Context, snap map[string]string) (map[string]string, error) {
	var handles []string
	for k := range snap {
		if handle, ok := strings.CutPrefix(k, prefixAgent); ok {
			handles = append(handles, handle)
		}
	}
	return s.bindings(ctx, handles)
}

// boundElsewhere reports whether bindings, read for handle, binds it to a
// swarm other than s or to none.
func (s *swarmHandle) boundElsewhere(bindings map[string]string, handle string) bool {
	return bindings[handle] != s.name
}

// registeredHandles returns the handles registered in s, in no order.
func (s *swarmHandle) registeredHandles() []string {
	now := s.clock()
	snap := s.state.Map()
	var handles []string
	for k, v := range snap {
		handle, ok := strings.CutPrefix(k, prefixAgent)
		if !ok {
			continue
		}
		if _, registered := parseRegisteredRecord(
			now, s.onlineWindow, v, snap[modelMapKey(handle)], s.hasActiveWatch(handle), false,
		); registered {
			handles = append(handles, handle)
		}
	}
	return handles
}

// requireChannelMember verifies that agent has joined channel, returning a
// caller precondition error (errInvalidCallerState) listing the channel's
// current members when not subscribed.
func (s *swarmHandle) requireChannelMember(ctx context.Context, agent, channel string) error {
	subs, _ := s.state.GetValues(subMapKey(agent))
	if slices.Contains(subs, channel) {
		return nil
	}
	now := s.clock()
	snap := s.state.Map()
	if _, exists := snap[channelMapKey(channel)]; !exists {
		return fmt.Errorf(
			"%w: channel %s does not exist in swarm %q; call join first",
			errInvalidCallerState, channel, s.name,
		)
	}
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	subsByAgent := s.channelSubscriptions(snap, now, bindings)
	var members []string
	for h, chs := range subsByAgent {
		if slices.Contains(chs, channel) {
			members = append(members, h)
		}
	}
	if len(members) == 0 {
		return fmt.Errorf(
			"%w: agent %q has not joined %s in swarm %q; call join first",
			errInvalidCallerState, agent, channel, s.name,
		)
	}
	return fmt.Errorf(
		"%w: agent %q has not joined %s in swarm %q (members: %s); call join first or use your joined handle",
		errInvalidCallerState, agent, channel, s.name, formatHandleList(members),
	)
}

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

// errReadNotDelivered marks a read whose positions were not saved because the
// request's terminal claim no longer holds or could not be checked (see
// Service.claimedCommit). No collected message was returned.
var errReadNotDelivered = errors.New("reading unavailable")

// errReadPositionChanged means a read selected messages that another request
// has since delivered. A blocking read can keep waiting from the new position.
var errReadPositionChanged = errors.New("the starting read position changed")

// errClaimUnverified marks a temporary loss of terminal proof at an operation
// guarded by the caller's registration. The operation owns the retry advice.
var errClaimUnverified = errors.New("could not verify the calling terminal")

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

// touchAgent refreshes the record of a registered handle (see
// parseRegisteredRecord). A dormant agent resumes at once: its call, its
// watch heartbeat, or its verified terminal program clears the dormant mark,
// while an ordinary refresh is written at most once per presence interval. A
// compare-and-set keeps an older replica from restoring a registration
// removed during a tool call; a refresh that loses that race to the departure
// check leaves the agent dormant until its next call.
func (s *swarmHandle) touchAgent(ctx context.Context, agent string, now time.Time, forceSync bool) error {
	raw, _ := s.state.Get(agentMapKey(agent))
	model, _ := s.state.Get(modelMapKey(agent))
	rec, registered := parseRegisteredRecord(now, s.onlineWindow, raw, model, s.hasActiveWatch(agent), false)
	if !registered {
		return fmt.Errorf("%w: %q has no presence in swarm %q", errInvalidCallerState, agent, s.name)
	}
	dormant := rec.Gone != ""
	if dormant || now.Unix()-rec.LastSeenUnix >= int64(s.presenceInterval().Seconds()) {
		rec.LastSeenUnix = now.Unix()
		rec.Gone, rec.Untold = "", false
		current, exists, updated, err := s.updatePresence(ctx, agent, raw, rec)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %q left swarm %q", errInvalidCallerState, agent, s.name)
		}
		// The swarm decided to forget the dormant agent first (see
		// dropRegistration): the call does not resume it.
		if rec, _ := parseAgentRecord(current); !updated && rec.ended() {
			return fmt.Errorf("%w: %q left swarm %q", errInvalidCallerState, agent, s.name)
		}
		if dormant && updated {
			trace.SpanFromContext(ctx).AddEvent("registration resumed", trace.WithAttributes(
				attribute.String("chorus.agent", agent),
			))
		}
	}
	if forceSync {
		return s.state.Sync(ctx)
	}
	return nil
}

// updatePresence replaces the saved agent record only while it still matches
// before and keeps the shared swarm binding alive when the update succeeds.
// current is the record found when the update did not apply.
func (s *swarmHandle) updatePresence(
	ctx context.Context, agent, before string, rec agentRecord,
) (current string, exists, updated bool, err error) {
	encoded, err := encodeAgentRecord(rec)
	if err != nil {
		return "", false, false, err
	}
	current, exists, updated, err = s.state.TestAndSetEx(ctx, agentMapKey(agent), before, encoded)
	if err != nil {
		return "", false, false, fmt.Errorf("update agent %q presence: %w", agent, err)
	}
	if updated {
		if err := s.rdb.Expire(ctx, agentSwarmHashKey, s.swarmTTL).Err(); err != nil {
			return current, exists, updated, fmt.Errorf("refresh participant bindings: %w", err)
		}
	}
	return current, exists, updated, nil
}

// registerPresence makes a declared participant visible to other callers.
// A record without an ID starts a new registration. A repeat join preserves
// the identity and origin while making the registered participant reachable.
func (s *swarmHandle) registerPresence(ctx context.Context, agent string, record agentRecord, now time.Time) error {
	if record.RegistrationID == "" {
		record.RegistrationID = uuid.NewString()
	}
	next := agentRecord{
		LastSeenUnix:    now.Unix(),
		RegistrationID:  record.RegistrationID,
		Origin:          record.Origin,
		InitialChannel:  record.InitialChannel,
		IssuedName:      record.IssuedName,
		NameJoinPending: record.NameJoinPending,
	}
	if next.InitialChannel != nil || next.NameJoinPending {
		next.Gone = goneLeft
	}
	encoded, err := encodeAgentRecord(next)
	if err != nil {
		return err
	}
	if _, err := s.state.SetAndWait(ctx, agentMapKey(agent), encoded); err != nil {
		return fmt.Errorf("register presence for %q: %w", agent, err)
	}
	return nil
}

// registrationIdentity reads the ID of a registered agent under its handle
// lease. A legacy record acquires an ID before a verified caller can depend
// on it. The conditional write preserves a concurrent presence refresh.
func (s *swarmHandle) registrationIdentity(ctx context.Context, agent string) (string, error) {
	key := agentMapKey(agent)
	raw, _ := s.state.Get(key)
	for {
		record, valid := parseAgentRecord(raw)
		if !valid || record.ended() {
			return "", fmt.Errorf("%w: %q has no registration in swarm %q", errInvalidCallerState, agent, s.name)
		}
		if record.RegistrationID != "" {
			return record.RegistrationID, nil
		}
		record.RegistrationID = uuid.NewString()
		encoded, err := encodeAgentRecord(record)
		if err != nil {
			return "", err
		}
		current, _, updated, err := s.state.TestAndSetEx(ctx, key, raw, encoded)
		if err != nil {
			return "", fmt.Errorf("save registration identity for %q: %w", agent, err)
		}
		if updated {
			return record.RegistrationID, nil
		}
		raw = current
	}
}

// presenceInterval keeps presence fresh even with a shorter online window.
func (s *swarmHandle) presenceInterval() time.Duration {
	return min(touchInterval, max(time.Second, s.onlineWindow/2))
}

// declareProfile saves what agent declared on join or who. The model is
// always saved; the role is saved only when one is given, so an omitted role
// leaves the stored one alone. Each value has its own key, so no declaration
// reads and rewrites another one. Writing the model with SetAndWait also makes
// this server's copy catch up with every earlier write, including a role saved
// through another server, before the caller's response is built.
func (s *swarmHandle) declareProfile(ctx context.Context, agent, role, model string) error {
	if role != "" {
		if _, err := s.state.Set(ctx, roleMapKey(agent), role); err != nil {
			return fmt.Errorf("save role for %q: %w", agent, err)
		}
	}
	if _, err := s.state.SetAndWait(ctx, modelMapKey(agent), model); err != nil {
		return fmt.Errorf("save model for %q: %w", agent, err)
	}
	return nil
}

// directory lists a swarm's channels and participants. A registered caller
// also sees its own subscription and inbox counts. It reads channel messages
// when a listed agent has been addressed there after its read position, to count
// those messages and date the oldest. A stored entry that cannot be decoded
// is passed over and the answer says so for its channel.
func (s *swarmHandle) directory(ctx context.Context, caller string) (string, error) {
	now := s.clock()
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return "", err
	}
	present, departed, err := s.members(ctx, snap, now, bindings)
	if err != nil {
		return "", err
	}
	readers := s.mentionReaders(snap, slices.Concat(present, departed))
	backlogs := make(map[string]mentionBacklog)
	undecoded := make(map[string]int)
	for _, channel := range slices.Sorted(maps.Keys(readers)) {
		events, _, err := s.snapshotTarget(ctx, channel)
		if err != nil {
			return "", err
		}
		msgs, skipped, err := channelMessages(ctx, events, channel, snap[pinMapKey(channel)])
		if err != nil {
			return "", err
		}
		if skipped > 0 {
			undecoded[channel] = skipped
		}
		addUnreadMentions(backlogs, msgs, parseSeq(snap[headMapKey(channel)]), readers[channel])
	}
	var subs []string
	if caller != "" {
		subs, _ = s.state.GetValues(subMapKey(caller))
	}
	return formatDirectory(now, caller, present, departed, backlogs, undecoded, snap, subs), nil
}

// members returns every handle snap holds a record for in two lists, each
// sorted by handle: the participants that are present, and the agents that
// are not, because they are dormant (see handleState.dormant) or left. A
// person or a local service that is no longer present is in neither list: it
// is registered only while it posts, so its absence is not a departure.
func (s *swarmHandle) members(
	ctx context.Context, snap map[string]string, now time.Time, bindings map[string]string,
) (present, departed []handleState, err error) {
	var agents []string
	for key := range snap {
		handle, ok := strings.CutPrefix(key, prefixAgent)
		if !ok {
			continue
		}
		member, known := s.handleState(now, handle, bindings)
		switch {
		case !known:
		case member.present:
			present = append(present, member)
			if member.agent {
				agents = append(agents, handle)
			}
		case member.agent:
			departed = append(departed, member)
		}
	}
	leases, err := s.watchLeases(ctx, agents)
	if err != nil {
		return nil, nil, err
	}
	for i := range present {
		member := &present[i]
		if member.agent {
			member.watchRemaining = leases[member.handle]
			// A one-shot watch can exit after signalling while the agent is
			// still responding to that signal. Keep its lease status separate.
			due := s.firstUnreadSignalDeadline(snap, member.handle)
			switch {
			case !due.IsZero() && !now.Before(due):
				member.wakeProblem = signalledNotReading
			case due.IsZero() && member.watchRemaining == 0:
				member.wakeProblem = noWakeRoute
			}
		}
	}
	byHandle := func(a, b handleState) int { return strings.Compare(a.handle, b.handle) }
	slices.SortFunc(present, byHandle)
	slices.SortFunc(departed, byHandle)
	return present, departed, nil
}

// firstUnreadSignalDeadline finds the first confirmed watch signal due for a
// read in the inbox or joined channels. A cursor advance drops only that
// conversation's deadline.
func (s *swarmHandle) firstUnreadSignalDeadline(snap map[string]string, handle string) time.Time {
	subs, _ := s.state.GetValues(subMapKey(handle))
	var first time.Time
	for _, target := range append([]string{"@" + handle}, subs...) {
		read := parseSeq(snap[cursorMapKey(handle, target)])
		announcement := parseWatchAnnouncement(snap[announcedMapKey(handle, target)])
		due := unreadSignalDeadline(announcement, read, parseSeq(snap[headMapKey(target)]))
		if !due.IsZero() && (first.IsZero() || due.Before(first)) {
			first = due
		}
	}
	return first
}

// reachabilityLine formats the send's observation of an older unread signal
// or a missing CLI watch immediately before publication.
func (s *swarmHandle) reachabilityLine(
	snap map[string]string, handle string, now time.Time, watching bool,
) string {
	due := s.firstUnreadSignalDeadline(snap, handle)
	switch {
	case !due.IsZero() && !now.Before(due):
		return formatSignalledNotReadingLine(handle)
	case !watching:
		return formatUnreachableLine(handle)
	default:
		return ""
	}
}

// mentionReaders finds where unread mentions have to be counted. It returns,
// for each channel, the read position of every agent among members that is
// subscribed to it and has been addressed there after that position. The swarm
// records only the latest message that addresses a handle, so this decides
// which channels to read, not how many messages there are: addUnreadMentions
// counts them. A person or a local service is never included: Chorus does not
// record what it reads on the dashboard.
func (s *swarmHandle) mentionReaders(
	snap map[string]string, members []handleState,
) map[string]map[string]int {
	readers := make(map[string]map[string]int)
	for _, member := range members {
		if !member.agent {
			continue
		}
		lower := strings.ToLower(member.handle)
		subs, _ := s.state.GetValues(subMapKey(member.handle))
		for _, channel := range subs {
			read := parseSeq(snap[cursorMapKey(member.handle, channel)])
			addressed := max(
				parseSeq(snap[mentionMapKey(lower, channel)]),
				parseSeq(snap[mentionMapKey("all", channel)]),
			)
			if addressed <= read {
				continue
			}
			if readers[channel] == nil {
				readers[channel] = make(map[string]int)
			}
			readers[channel][member.handle] = read
		}
	}
	return readers
}

// subscribePoster gives a local sender its first subscription to a channel.
// Existing subscriptions keep their read positions. The caller holds the
// channel lease when a post may create the channel.
func (s *swarmHandle) subscribePoster(ctx context.Context, sender, channel string) error {
	subs, _ := s.state.GetValues(subMapKey(sender))
	if slices.Contains(subs, channel) {
		return nil
	}
	if _, exists := s.state.Get(channelMapKey(channel)); !exists {
		if _, err := s.openChannelGeneration(ctx, channel); err != nil {
			return err
		}
		if _, err := s.state.SetIfNotExists(ctx, channelMapKey(channel), ""); err != nil {
			return fmt.Errorf("register channel %s: %w", channel, err)
		}
	}
	if _, err := s.state.AppendUniqueValues(ctx, subMapKey(sender), channel); err != nil {
		return fmt.Errorf("subscribe %q to %s: %w", sender, channel, err)
	}
	return nil
}

// joinChannels subscribes agent to one or more channels, creating any that do
// not yet exist, and returns the formatted join summary (channel topic,
// subscribed members, active pinned manifest, and up to tail recent messages)
// per channel. A channel the agent is not yet subscribed to starts at the
// current stream head. A channel it is already subscribed to keeps its read
// position, so an agent that returns after its registration expired still
// reads what was sent meanwhile. The caller holds agent's registration lease
// (see Service.registerParticipant).
func (s *swarmHandle) joinChannels(
	ctx context.Context,
	agent string,
	channels []string,
	topic string,
	tail int,
	claim terminalClaim,
) (string, error) {
	initialChannel := claim.initialChannel
	if initialChannel != nil {
		channels = []string{initialChannel.Name}
		topic = ""
	}
	now := s.clock()
	unique := deduplicateStrings(channels)
	joined := make([]joinedChannel, 0, len(unique))
	for _, ch := range unique {
		jc, err := s.joinChannel(ctx, agent, ch, topic, tail, initialChannel)
		if err != nil {
			return "", err
		}
		joined = append(joined, jc)
	}
	if initialChannel != nil || claim.name.firstJoin {
		if err := s.completeInitialJoin(ctx, agent, claim.name); err != nil {
			return "", err
		}
	}
	if err := s.state.Sync(ctx); err != nil {
		return "", fmt.Errorf("sync channels for %q: %w", agent, err)
	}
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return "", err
	}
	subsByAgent := s.channelSubscriptions(snap, now, bindings)
	// Joining is the session start: everything already published is backlog
	// this answer (and the next read) delivers, so chorus watch signals only
	// what arrives after the join. Mark every subscribed channel and the
	// direct-message inbox announced through its current head.
	for _, target := range append([]string{"@" + agent}, subsByAgent[agent]...) {
		if err := s.anchorWatch(ctx, agent, target); err != nil {
			return "", err
		}
	}
	sections := make([]string, 0, len(joined))

	for _, ch := range joined {
		effectiveTopic := topic
		if effectiveTopic == "" {
			effectiveTopic = snap[channelMapKey(ch.name)]
		}
		header := formatJoinHeader(ch.name, ch.headSeq, ch.unread)
		if effectiveTopic != "" {
			header += " - " + effectiveTopic
		}
		header += "\n" + formatChannelMembers(ch.name, snap, subsByAgent)
		if len(ch.lines) > 0 {
			header += "\n" + strings.Join(ch.lines, "\n")
		}
		sections = append(sections, header)
	}
	return strings.Join(sections, "\n"), nil
}

// joinChannel subscribes agent to one channel while holding that channel's
// lease, the same lease leaveChannel holds while it decides whether the channel
// has lost its last member. A join therefore either lands before that decision,
// and keeps the channel, or after the channel was removed, and creates it anew;
// it can never be written into a channel that is being removed.
func (s *swarmHandle) joinChannel(
	ctx context.Context, agent, channel, topic string, tail int, initial *ChannelLifetime,
) (joinedChannel, error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return joinedChannel{}, err
	}
	defer release()
	// Another server may have changed the channel under this lease a moment
	// ago; read its writes before deciding anything.
	if err := s.state.Sync(ctx); err != nil {
		return joinedChannel{}, fmt.Errorf("sync swarm state before joining %s: %w", channel, err)
	}

	chKey := channelMapKey(channel)
	subs, _ := s.state.GetValues(subMapKey(agent))
	close, err := s.channelClose(channel)
	if err != nil {
		return joinedChannel{}, err
	}
	if close.readOnly() && (!close.closing() || initial != nil || !slices.Contains(subs, channel)) {
		return joinedChannel{}, errChannelClosed
	}
	if close.readOnly() {
		// A returning subscriber can still read its closing channel,
		// but its Join cannot rewrite the topic or establish a new lifetime.
		topic = ""
	}
	if initial != nil {
		if _, exists := s.state.Get(chKey); !exists {
			return joinedChannel{}, initialChannelClosed(channel)
		}
	} else if topic != "" {
		if _, err := s.state.Set(ctx, chKey, topic); err != nil {
			return joinedChannel{}, fmt.Errorf("set topic for %s: %w", channel, err)
		}
	} else {
		if _, err := s.state.SetIfNotExists(ctx, chKey, ""); err != nil {
			return joinedChannel{}, fmt.Errorf("register channel %s: %w", channel, err)
		}
	}

	events, generation, err := s.snapshotTarget(ctx, channel)
	if err != nil {
		return joinedChannel{}, err
	}
	if initial != nil && generation != initial.Generation {
		return joinedChannel{}, initialChannelClosed(channel)
	}
	if generation == "" && !close.readOnly() {
		// A channel has a lifetime before its first post. On rejoin this
		// also initializes channels created before the stream was required.
		if _, err := s.openChannelGeneration(ctx, channel); err != nil {
			return joinedChannel{}, err
		}
	}
	snap := s.state.Map()
	lines, headSeq, undecoded := formatTailLines(
		ctx, channel, agent, tail, snap[headMapKey(channel)], snap[pinMapKey(channel)], events,
	)
	if undecoded > 0 {
		lines = append(lines, formatUndecodedNote(channel, undecoded))
	}
	jc := joinedChannel{name: channel, headSeq: headSeq, lines: lines}

	if slices.Contains(subs, channel) {
		jc.unread = max(0, headSeq-parseSeq(snap[cursorMapKey(agent, channel)]))
		return jc, nil
	}
	if headSeq > 0 {
		if _, err := s.state.Set(ctx, cursorMapKey(agent, channel), strconv.Itoa(headSeq)); err != nil {
			return joinedChannel{}, fmt.Errorf("set cursor for %s: %w", channel, err)
		}
	}
	if _, err := s.state.AppendUniqueValues(ctx, subMapKey(agent), channel); err != nil {
		return joinedChannel{}, fmt.Errorf("subscribe %q to %s: %w", agent, channel, err)
	}
	return jc, nil
}

// channelSubscriptions extracts the subscribed channel list of every
// registered handle ("sub:<agent>") present in snap. A dormant agent keeps
// its subscriptions, so it counts as a member of its channels: it keeps its
// read position, and a channel it is still subscribed to is not removed when
// another member leaves. bindings comes from swarmHandle.bindings, read for
// the swarm's roster.
func (s *swarmHandle) channelSubscriptions(
	snap map[string]string, now time.Time, bindings map[string]string,
) map[string][]string {
	subsByAgent := make(map[string][]string)
	for k := range snap {
		handle, ok := strings.CutPrefix(k, prefixSub)
		if !ok {
			continue
		}
		if _, registered := parseRegisteredRecord(
			now, s.onlineWindow, snap[agentMapKey(handle)], snap[modelMapKey(handle)], s.hasActiveWatch(handle),
			s.boundElsewhere(bindings, handle),
		); !registered {
			continue
		}
		subs, _ := s.state.GetValues(k)
		if len(subs) > 0 {
			subsByAgent[handle] = subs
		}
	}
	return subsByAgent
}

// sweep brings the stored records in line with who is reachable and who is
// still registered. A handle that stopped being reachable (no call and no
// blocking read for longer than the online window) stays reachable if its
// original terminal program still runs. Otherwise it is marked unreachable:
// an agent becomes dormant, and each channel it is subscribed to is told; it
// keeps its role, model, subscriptions and read positions, and its next call
// resumes it where it stopped. A person or local service is no longer
// registered. A leave that stopped partway is finished. A dormant or departed
// handle last seen longer ago than the swarm TTL is forgotten entirely, and so
// is an agent whose handle has since been registered in another swarm (see
// dropSuperseded). join and who run sweep after registering their caller, and
// Service.CheckDepartures does the same work for every open swarm. Each handle
// is settled on its own; sweep returns the joined errors of the handles it
// could not settle.
func (s *swarmHandle) sweep(ctx context.Context, now time.Time) error {
	superseded := s.dropSuperseded(ctx)
	expired, leaving, forgotten := s.departuresDue(now)
	return errors.Join(superseded, s.settleDepartures(ctx, now, expired, leaving, forgotten))
}

// dropSuperseded forgets every agent in s whose handle is bound to another
// swarm. Chorus moves a handle to another swarm only once its registration
// here has ended, but a server older than dormancy moved the handle of an
// agent that had expired here and left its record and subscriptions behind.
// Such a record must not count as a member of its channels, and a message to
// it must not be promised for its next read, since every call under that
// handle now reaches the other swarm. Readers already ignore such a record
// (see swarmHandle.bindings); this removes it, with any channel only it kept.
// Every sweep runs this, including the one join and who run before they
// answer, and so does Service.CheckDepartures. People and local services are
// left alone: they are registered only while they post, so a person posting
// in another swarm is no reason to touch what they posted here.
func (s *swarmHandle) dropSuperseded(ctx context.Context) error {
	bindings, err := s.rosterBindings(ctx, s.state.Map())
	if err != nil {
		return err
	}
	return s.forgetSupersededHandles(ctx, s.supersededHandles(bindings))
}

// supersededHandles returns, sorted, the agents in s that have not ended
// and whose binding in bindings names another swarm or none. An agent that
// left keeps its record, unbound, until the swarm TTL, so the swarm can still
// say when it left.
func (s *swarmHandle) supersededHandles(bindings map[string]string) []string {
	var superseded []string
	for _, k := range s.state.Keys() {
		handle, ok := strings.CutPrefix(k, prefixAgent)
		if !ok || !s.boundElsewhere(bindings, handle) {
			continue
		}
		raw, _ := s.state.Get(k)
		if rec, valid := parseAgentRecord(raw); !valid || rec.ended() {
			continue
		}
		if model, _ := s.state.Get(modelMapKey(handle)); !isHTTPParticipant(model) {
			superseded = append(superseded, handle)
		}
	}
	slices.Sort(superseded)
	return superseded
}

// forgetSupersededHandles forgets each handle in superseded on its own and
// returns the joined errors of those it could not forget.
func (s *swarmHandle) forgetSupersededHandles(ctx context.Context, superseded []string) error {
	var errs []error
	for _, handle := range superseded {
		errs = append(errs, s.forgetSuperseded(ctx, handle))
	}
	return errors.Join(errs...)
}

// forgetSuperseded forgets handle, whose binding names another swarm or none,
// under the handle's registration lease. It checks the binding again under that
// lease, so a handle that registers here again in the meantime is kept.
func (s *swarmHandle) forgetSuperseded(ctx context.Context, handle string) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil || bound == s.name {
		return err
	}
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before forgetting %q: %w", handle, err)
	}
	raw, ok := s.state.Get(agentMapKey(handle))
	if !ok {
		return nil
	}
	trace.SpanFromContext(ctx).AddEvent("registration superseded", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.bound_swarm", bound),
	))
	return s.dropRegistration(ctx, handle, raw)
}

// settleDepartures records expiry and finishes each
// leave in leaving and forgets each handle in forgotten, the three lists
// departuresDue returns. Every entry is judged again under the handle's
// registration lease, so a list that is no longer current does no harm.
func (s *swarmHandle) settleDepartures(
	ctx context.Context, now time.Time, expired []string, leaving []pendingLeave, forgotten []string,
) error {
	var errs []error
	for _, handle := range expired {
		errs = append(errs, s.expire(ctx, handle, now))
	}
	for _, l := range leaving {
		errs = append(errs, s.resumeLeave(ctx, l.handle, l.channel, now))
	}
	for _, handle := range forgotten {
		errs = append(errs, s.forget(ctx, handle, now))
	}
	return errors.Join(errs...)
}

// departuresDue reads this server's copy of the swarm state, without calling
// Redis, and returns what sweep has to settle: expired lists the unmarked
// handles that are no longer reachable and the marked ones whose channels have
// not all been told, leaving the leaves in progress, and forgotten the dormant
// and departed handles last seen longer ago than the swarm TTL. Each list is sorted so that
// a sweep announces departures in the same order on every server.
func (s *swarmHandle) departuresDue(
	now time.Time,
) (expired []string, leaving []pendingLeave, forgotten []string) {
	for _, k := range s.state.Keys() {
		if rest, ok := strings.CutPrefix(k, prefixLeaving); ok {
			if handle, channel, ok := strings.Cut(rest, ":"); ok {
				leaving = append(leaving, pendingLeave{handle: handle, channel: channel})
			}
			continue
		}
		handle, ok := strings.CutPrefix(k, prefixAgent)
		if !ok {
			continue
		}
		raw, _ := s.state.Get(k)
		rec, valid := parseAgentRecord(raw)
		if !valid {
			continue
		}
		switch {
		case (rec.InitialChannel != nil || rec.NameJoinPending) && !rec.Forgetting:
			if now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.onlineWindow {
				forgotten = append(forgotten, handle)
			}
		case rec.Gone == "":
			if _, live := parseLiveAgentRecord(now, s.onlineWindow, raw, s.hasActiveWatch(handle)); !live {
				expired = append(expired, handle)
			}
		case rec.Forgetting, now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL && !rec.Untold:
			forgotten = append(forgotten, handle)
		case rec.Untold:
			expired = append(expired, handle)
		}
	}
	slices.Sort(expired)
	slices.Sort(forgotten)
	slices.SortFunc(leaving, func(a, b pendingLeave) int {
		return cmp.Or(strings.Compare(a.handle, b.handle), strings.Compare(a.channel, b.channel))
	})
	return expired, leaving, forgotten
}

// expire records that handle is no longer reachable and tells its channels:
// an agent becomes dormant and stays registered, while a person or local
// service stops being registered. It holds the handle's registration lease,
// the one join and who hold while they register, so it never marks a handle
// that is registering at the same moment. A handle whose bound terminal process Herdr
// still verifies is refreshed instead (see keepRunningTerminal).
//
// The expiry is decided first and announced second. One conditional write
// replaces the record that was judged with one that says "expired, channels
// not yet told". It takes effect only if the record still holds the value that
// was judged: a registration that a blocking read refreshed through another
// server in the meantime wins, and nothing is announced. From that write on
// the handle is unreachable for every server, so a line is never published
// about a member that is still reachable. The channels are told next, and a last
// write clears "not yet told". If the server stops before that, the next check
// on any server resumes here; appendDeparture then finds the lines already
// written and adds no second one. People and local services get no line: they
// read on the dashboard and are registered only while they post.
func (s *swarmHandle) expire(
	ctx context.Context, handle string, now time.Time,
) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before expiring %q: %w", handle, err)
	}
	key := agentMapKey(handle)
	raw, _ := s.state.Get(key)
	rec, valid := parseAgentRecord(raw)
	switch {
	case !valid:
		return nil
	case rec.Gone == "":
		if _, live := parseLiveAgentRecord(now, s.onlineWindow, raw, s.hasActiveWatch(handle)); live {
			return nil
		}
		if kept, err := s.keepRunningTerminal(ctx, handle, now); err != nil || kept {
			return err
		}
		model, _ := s.state.Get(modelMapKey(handle))
		rec.Gone, rec.Untold = goneExpired, !isHTTPParticipant(model)
		encoded, err := encodeAgentRecord(rec)
		if err != nil {
			return err
		}
		_, _, updated, err := s.state.TestAndSetEx(ctx, key, raw, encoded)
		if err != nil {
			return fmt.Errorf("record expiry of %q: %w", handle, err)
		}
		if updated && rec.Untold {
			trace.SpanFromContext(ctx).AddEvent("registration dormant", trace.WithAttributes(
				attribute.String("chorus.agent", handle),
			))
		}
		if !updated || !rec.Untold {
			return nil
		}
		raw = encoded
	case !rec.Untold:
		return nil
	}
	if _, err := s.changeWatch(ctx, handle, "forget"); err != nil {
		return err
	}

	channels, _ := s.state.GetValues(subMapKey(handle))
	slices.Sort(channels)
	for _, channel := range channels {
		if err := s.announceDeparture(ctx, handle, channel, goneExpired, rec.LastSeenUnix); err != nil {
			return err
		}
	}
	rec.Untold = false
	encoded, err := encodeAgentRecord(rec)
	if err != nil {
		return err
	}
	if _, _, _, err := s.state.TestAndSetEx(ctx, key, raw, encoded); err != nil {
		return fmt.Errorf("record that the channels of %q were told: %w", handle, err)
	}
	return nil
}

// announceDeparture reserves channel and appends handle's departure line to
// it; see appendDeparture. The caller holds handle's registration lease.
func (s *swarmHandle) announceDeparture(ctx context.Context, handle, channel, gone string, lastSeen int64) error {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before announcing in %s: %w", channel, err)
	}
	// A call resumes a dormant agent without this lease, so the agent may
	// have resumed while this waited for the channel. Only a dormancy that
	// still stands is announced.
	if gone == goneExpired {
		raw, _ := s.state.Get(agentMapKey(handle))
		if rec, valid := parseAgentRecord(raw); !valid || rec.Gone != goneExpired || rec.Forgetting {
			return nil
		}
	}
	return s.appendDeparture(ctx, handle, channel, gone, lastSeen, "")
}

// appendDeparture tells channel that handle is gone: it appends one departure
// line (see messageEvent.Gone) and wakes the two parties most likely to be
// waiting on handle, as a mention would: the author of the channel's pin, who
// keeps the task board, and every sender of a message that addresses handle
// (a mention, "@all", or a reply to one of its messages) and that handle has
// not read. Chorus only reports: it never changes the pin or anyone's tasks.
//
// A channel is told once per absence that matters. No line is added while
// handle's latest departure line is of the same kind and newer than
// everything handle sent there and everything that addresses it, so a member
// that comes and goes without a word, or a departure repeated after a
// failure, adds no second line. A leave is always told, even right after the
// line that said the member was not reachable. The
// repeat still finishes what the first attempt may have left undone (see
// republishMessage).
//
// The line is about exactly this handle: "API" and "api" are two members and
// each gets its own line. Mentions are matched without regard to letter case,
// as everywhere else, so the wake records are keyed by lowercase handle.
//
// The caller holds handle's registration lease and channel's lease, and has
// synced the swarm state.
func (s *swarmHandle) appendDeparture(
	ctx context.Context, handle, channel, gone string, lastSeen int64, requestID string,
) error {
	if _, exists := s.state.Get(channelMapKey(channel)); !exists {
		return nil
	}
	close, err := s.channelClose(channel)
	if err != nil || close.ArchivedAt != 0 {
		return err
	}
	events, generation, err := s.snapshotTarget(ctx, channel)
	if err != nil || close.closing() && generation != close.Generation {
		return err
	}
	// read is the last message of channel that handle read.
	rawRead, _ := s.state.Get(cursorMapKey(handle, channel))
	read := parseSeq(rawRead)
	rawPin, _ := s.state.Get(pinMapKey(channel))
	// A pin or a message that cannot be decoded names nobody to wake. The
	// departure is recorded without it, so that damaged data in one channel
	// cannot stop join and who, which settle waiting departures.
	var pin messageEvent
	if rawPin != "" {
		if err := json.Unmarshal([]byte(rawPin), &pin); err != nil {
			trace.SpanFromContext(ctx).RecordError(fmt.Errorf("decode pin of %s: %w", channel, err))
			// A failed decode can leave some fields filled; none is used.
			pin = messageEvent{}
		}
	}
	msgs, _, err := channelMessages(ctx, events, channel, rawPin)
	if err != nil {
		return err
	}
	// announced is the sequence number of handle's latest departure line when
	// that line is of the same kind as this departure, and since reports
	// whether handle sent or was addressed by a later message. own is the
	// line of this very departure, known by its kind and time, when an
	// earlier attempt already wrote it.
	var announced, own int
	var since bool
	var wake []string
	for _, msg := range msgs {
		switch {
		case msg.Gone != "":
			if msg.Sender == handle {
				announced, since = 0, false
				if msg.Gone == gone {
					announced = msg.Seq
				}
				if msg.Gone == gone && msg.LastSeenUnix == lastSeen {
					own = msg.Seq
				}
			}
			continue
		case msg.writtenByChorus():
			continue
		case msg.Sender == handle:
			since = true
		case mentionsHandle(msg.addressees(), handle):
			since = true
			if sender := strings.ToLower(msg.Sender); msg.Seq > read && !slices.Contains(wake, sender) {
				wake = append(wake, sender)
			}
		}
	}
	if pin.Sender != "" && pin.Sender != handle {
		if author := strings.ToLower(pin.Sender); !slices.Contains(wake, author) {
			wake = append(wake, author)
		}
	}

	// One departure gets one line, however often it is attempted and whatever
	// was written in between. A member that departs again without having sent
	// or been addressed since its last line gets no new line either.
	if own > 0 {
		return s.republishMessage(ctx, channel, own, wake)
	}
	if announced > 0 && !since {
		return s.republishMessage(ctx, channel, announced, wake)
	}
	model, _ := s.state.Get(modelMapKey(handle))
	// The line saves whom it wakes, because its text addresses nobody. A
	// line published again above wakes the handles found now through their
	// wake records only; see wakeReader.wokenBy.
	event := messageEvent{
		Sender:       handle,
		Model:        model,
		Text:         formatDepartureText(handle, gone, channel),
		Gone:         gone,
		LastSeenUnix: lastSeen,
		Woke:         wake,
	}
	if requestID != "" {
		event.Departure = &departureLine{RequestID: requestID, Handle: handle, State: departureCompleted}
	}
	if saved, err := s.storeDepartureMessage(ctx, channel, &event, close); err != nil || !saved {
		return err
	}
	return s.commitMessage(ctx, channel, event.Seq, wake)
}

// forget deletes what the swarm kept about a dormant or departed handle last
// seen longer ago than the swarm TTL, or finishes a deletion that stopped
// partway (see dropRegistration). forget holds the
// handle's registration lease, so the handle cannot register again while it
// runs, and it does nothing when the record is no longer the one it was
// called for.
func (s *swarmHandle) forget(ctx context.Context, handle string, now time.Time) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before forgetting %q: %w", handle, err)
	}
	key := agentMapKey(handle)
	raw, _ := s.state.Get(key)
	rec, valid := parseAgentRecord(raw)
	if valid && rec.InitialChannel != nil && !rec.Forgetting {
		if now.Sub(time.Unix(rec.LastSeenUnix, 0)) <= s.onlineWindow {
			return nil
		}
		owner, matched, err := s.ownerIdentity(ctx, rec.Origin.Terminal, s.name, handle)
		if err != nil || matched && owner == rec.Origin.Owner {
			return nil
		}
		return s.dropRegistration(ctx, handle, raw)
	}
	if valid && rec.NameJoinPending && !rec.Forgetting && now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.onlineWindow {
		return s.dropRegistration(ctx, handle, raw)
	}
	due := rec.Gone != "" && now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL
	if !valid || !due && !rec.Forgetting {
		return nil
	}
	return s.dropRegistration(ctx, handle, raw)
}

// dropRegistration deletes what the swarm kept about handle, whose record
// reads raw. One conditional write decides first: it marks the record as
// being forgotten (agentRecord.Forgetting) only while it still reads raw. A call that resumes the dormant agent at the
// same moment either lands before that write, and nothing is dropped, or
// after it, and is refused (see touchAgent), so no call is answered for a
// registration whose read positions are being deleted. Then it removes each
// channel subscription, removing a channel that no other registered handle
// is subscribed to (see dropSubscription), then the role, model and channel
// read positions, the binding to this swarm when it still names this swarm,
// and last the record. The record goes last because it is what sweep looks
// for: if a step fails, the next sweep, or a join of the handle, finds the
// marked record and finishes. The caller holds handle's registration lease
// with synchronized state.
func (s *swarmHandle) dropRegistration(ctx context.Context, handle, raw string) error {
	if rec, _ := parseAgentRecord(raw); !rec.Forgetting {
		rec.Gone, rec.Untold, rec.Forgetting = cmp.Or(rec.Gone, goneExpired), false, true
		encoded, err := encodeAgentRecord(rec)
		if err != nil {
			return err
		}
		_, _, updated, err := s.state.TestAndSetEx(ctx, agentMapKey(handle), raw, encoded)
		if err != nil {
			return fmt.Errorf("mark %q as being forgotten: %w", handle, err)
		}
		if !updated {
			return nil
		}
		raw = encoded
	}
	if err := s.endDepartures(ctx, handle, handle+" was forgotten"); err != nil {
		return err
	}
	channels, _ := s.state.GetValues(subMapKey(handle))
	for _, channel := range slices.Sorted(slices.Values(channels)) {
		if err := s.dropSubscription(ctx, handle, channel); err != nil {
			return err
		}
	}
	if err := s.dropMembership(ctx, handle); err != nil {
		return err
	}
	if err := unbindParticipant(ctx, s.rdb, handle, s.name); err != nil {
		return err
	}
	if _, err := s.state.TestAndDelete(ctx, agentMapKey(handle), raw); err != nil {
		return fmt.Errorf("forget agent %q: %w", handle, err)
	}
	return nil
}

// dropSubscription removes handle's subscription to channel under the
// channel's lease, the lease join and leave hold. When no other registered
// handle is subscribed, it removes the channel with its messages and pin, as
// the leave of its last member would; nobody is told, since nobody is left.
// A dormant member keeps a channel alive, so without this its forget would
// leave a channel nobody can read until the whole swarm expires.
func (s *swarmHandle) dropSubscription(ctx context.Context, handle, channel string) error {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before unsubscribing %q from %s: %w", handle, channel, err)
	}
	close, err := s.channelClose(channel)
	if err != nil {
		return err
	}
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	subsByAgent := s.channelSubscriptions(snap, s.clock(), bindings)
	delete(subsByAgent, handle)
	if !close.readOnly() && !hasChannelSubscribers(channel, subsByAgent) {
		// handle's own subscription is removed only after the channel is,
		// so a purge that fails partway is found and finished by the next
		// attempt. Purging a channel that is already gone changes nothing.
		others := maps.Clone(snap)
		delete(others, subMapKey(handle))
		if err := s.purgeChannel(ctx, channel, others); err != nil {
			return err
		}
	}
	if _, _, err := s.state.RemoveValues(ctx, subMapKey(handle), channel); err != nil {
		return fmt.Errorf("unsubscribe %q from %s: %w", handle, channel, err)
	}
	if close.closing() {
		_, err = s.settleChannelClose(ctx, channel, close)
	}
	return err
}

// dropMembership deletes the role, model, subscriptions and channel read
// positions stored for handle. The read position in the handle's own inbox
// stays: direct messages are kept as long as the swarm, and a handle that
// registers again must not be shown the ones it already read. The caller holds
// the handle's registration lease.
func (s *swarmHandle) dropMembership(ctx context.Context, handle string) error {
	keys := []string{subMapKey(handle), roleMapKey(handle), modelMapKey(handle), announcedMapKey(handle, "@"+handle)}
	channelCursors := prefixCursor + handle + ":#"
	channelAnnouncements := prefixAnnounced + handle + ":#"
	for k := range s.state.Map() {
		if strings.HasPrefix(k, channelCursors) || strings.HasPrefix(k, channelAnnouncements) {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		if _, err := s.state.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}

// leaveChannels unsubscribes agent from one or more channels. In each channel
// the present members that stay are told that agent left; a channel in which
// none stays is removed with its topic, pin, messages and counters, and with
// the read positions and subscriptions that expired members still held for it.
// When agent has no subscribed channel left, leaveChannels records it as a
// handle that left (see recordLeft). The caller holds agent's registration
// lease, which keeps a join of the same handle from landing between these
// steps and being recorded as left.
//
// Each channel's leave keeps a record of itself (see leavingMapKey) until the
// whole call is done, including the step for a handle with no channel left. A
// call that stops partway therefore leaves a record behind, and the member's
// retry or the next periodic check (see resumeLeave) does what is missing.
func (s *swarmHandle) leaveChannels(ctx context.Context, agent string, channels []string) (string, error) {
	now := s.clock()
	unique := deduplicateStrings(channels)
	var remaining []string
	for _, ch := range unique {
		subs, err := s.leaveChannel(ctx, agent, ch, now)
		if err != nil {
			return "", err
		}
		remaining = subs
	}
	if len(remaining) > 0 {
		if err := s.touchAgent(ctx, agent, now, true); err != nil {
			return "", err
		}
	} else if err := s.recordLeft(ctx, agent, now.Unix()); err != nil {
		return "", err
	}
	for _, ch := range unique {
		if err := s.closeLeave(ctx, agent, ch); err != nil {
			return "", err
		}
	}
	return "left " + strings.Join(unique, ", "), nil
}

// leaveChannel removes agent's subscription to one channel and returns the
// channels agent is still subscribed to. When present members remain in the
// channel it tells them agent left (see appendDeparture); when none remains it
// removes the channel. It holds the channel's lease for the whole decision,
// the same lease joinChannel holds, so a member that joins at the same moment
// is either counted here or creates the channel anew afterwards. The caller
// holds agent's registration lease and calls closeLeave once the whole leave
// is done.
//
// The steps are ordered so that a failure never shows a leave that did not
// happen and never hides one that did. A record that the leave is in progress
// is written first (see leavingMapKey) and the subscription is removed second.
// If the leave stops in between, the record is found with the subscription
// still there: agent is still a member and was told the leave failed, so
// nothing is announced. If it stops later, the record is found with the
// subscription gone, and agent's retry or the next periodic check finishes
// the leave. A channel agent was not subscribed to gets no record and no line.
func (s *swarmHandle) leaveChannel(
	ctx context.Context, agent, channel string, now time.Time,
) (remaining []string, err error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync swarm state before leaving %s: %w", channel, err)
	}
	// An earlier attempt that removed the subscription left its record: keep
	// it, so the line it may have written is recognized by its time.
	raw, leaving := s.state.Get(leavingMapKey(agent, channel))
	rec := parseLeaveRecord(raw)
	if subs, _ := s.state.GetValues(subMapKey(agent)); slices.Contains(subs, channel) {
		close, err := s.channelClose(channel)
		if err != nil {
			return nil, err
		}
		if close.closing() {
			rec = s.closingLeaveRecord(s.state.Map(), agent, channel, close, "", nil)
		} else {
			requestID, err := s.checkRequestedLeave(ctx, agent, channel)
			if err != nil {
				return nil, err
			}
			rec = leaveRecord{LeftUnix: now.Unix(), RequestID: requestID}
		}
		leaving = true
		if err := s.setLeaveRecord(ctx, agent, channel, rec); err != nil {
			return nil, err
		}
	}
	remaining, _, err = s.state.RemoveValues(ctx, subMapKey(agent), channel)
	if err != nil {
		return nil, fmt.Errorf("unsubscribe %q from %s: %w", agent, channel, err)
	}
	return remaining, s.finishLeave(ctx, agent, channel, rec, leaving, now)
}

// resumeLeave settles a leave that stopped partway, found by its record (see
// leavingMapKey), on behalf of the periodic check. If the subscription is gone
// the rest is owed: the channel is told, a handle with no channel left is
// recorded as left, and the record is removed last. Nothing has registered
// handle again since the leave began: a registration settles the handle's
// unfinished leaves itself (see supersedeLeaves), under the same lease.
func (s *swarmHandle) resumeLeave(
	ctx context.Context, handle, channel string, now time.Time,
) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	rec, left, err := s.tellLeave(ctx, handle, channel, now)
	if err != nil || !left {
		return err
	}
	if subs, _ := s.state.GetValues(subMapKey(handle)); len(subs) == 0 {
		if err := s.recordLeft(ctx, handle, rec.LeftUnix); err != nil {
			return err
		}
	}
	return s.closeLeave(ctx, handle, channel)
}

// supersedeLeaves settles the leaves of handle that stopped partway, on behalf
// of a registration of handle that has just been accepted. A channel handle
// has left and not joined again is still told. Handle itself is not recorded
// as left, whatever its subscriptions: the new registration is the later
// decision and stands. Afterwards no record of an older leave remains that a
// periodic check could act on. The caller holds handle's registration lease
// and has synced the swarm state under it.
func (s *swarmHandle) supersedeLeaves(ctx context.Context, handle string, now time.Time) error {
	var channels []string
	for _, k := range s.state.Keys() {
		if channel, ok := strings.CutPrefix(k, prefixLeaving+handle+":"); ok {
			channels = append(channels, channel)
		}
	}
	slices.Sort(channels)
	for _, channel := range channels {
		_, left, err := s.tellLeave(ctx, handle, channel, now)
		if err != nil {
			return err
		}
		if !left {
			continue
		}
		if err := s.closeLeave(ctx, handle, channel); err != nil {
			return err
		}
	}
	return nil
}

// tellLeave does the channel's part of a leave that stopped partway, under the
// channel's lease. It returns left false when there is nothing to finish:
// the record is gone, or handle is subscribed to channel, in which case the
// leave never took effect or handle has joined again, and the record is
// dropped without a line. Otherwise the subscription is gone: the members that
// stay are told (see finishLeave), and tellLeave returns the record with left
// true. The caller then finishes the leave and calls closeLeave. The caller
// holds handle's registration lease.
func (s *swarmHandle) tellLeave(
	ctx context.Context, handle, channel string, now time.Time,
) (rec leaveRecord, left bool, err error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return leaveRecord{}, false, err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return leaveRecord{}, false, fmt.Errorf("sync swarm state before finishing a leave of %s: %w", channel, err)
	}
	raw, pending := s.state.Get(leavingMapKey(handle, channel))
	if !pending {
		return leaveRecord{}, false, nil
	}
	if subs, _ := s.state.GetValues(subMapKey(handle)); slices.Contains(subs, channel) {
		if _, err := s.state.Delete(ctx, leavingMapKey(handle, channel)); err != nil {
			return leaveRecord{}, false, fmt.Errorf("delete the record of an abandoned leave of %s: %w", channel, err)
		}
		return leaveRecord{}, false, nil
	}
	rec = parseLeaveRecord(raw)
	return rec, true, s.finishLeave(ctx, handle, channel, rec, true, now)
}

// finishLeave does for channel what follows the removal of agent's
// subscription: it tells the present members that stay, or removes the channel
// when none stays. It can be repeated: appendDeparture recognizes a line it
// already wrote, and a removed channel is marked in the record so that a later
// channel of the same name is left alone.
//
// pending says whether agent was a member when the leave began, that is,
// whether rec is the record of this leave; a leave of a channel agent never
// joined announces nothing. The caller holds agent's registration lease and
// channel's lease, and has synced the swarm state.
func (s *swarmHandle) finishLeave(
	ctx context.Context, agent, channel string, rec leaveRecord, pending bool, now time.Time,
) error {
	if rec.ChannelRemoved {
		return nil
	}
	if rec.Close != nil {
		return s.finishClosingLeave(ctx, agent, channel, rec)
	}
	close, err := s.channelClose(channel)
	if err != nil {
		return err
	}
	if close.readOnly() {
		if pending && !rec.ChannelDone {
			if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
				return err
			}
			if err := s.recordChannelDone(ctx, agent, channel, rec); err != nil {
				return err
			}
		}
		_, err := s.settleChannelClose(ctx, channel, close)
		return err
	}
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	// This server's copy may not show the removed subscription yet, so agent
	// is left out of the count explicitly.
	subsByAgent := s.channelSubscriptions(snap, now, bindings)
	subsByAgent[agent] = slices.DeleteFunc(slices.Clone(subsByAgent[agent]), func(c string) bool {
		return c == channel
	})
	if hasChannelSubscribers(channel, subsByAgent) {
		if !pending {
			return nil
		}
		if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
			return err
		}
		return s.endCompletedDeparture(ctx, agent, channel, rec.RequestID)
	}
	if rec.RequestID != "" {
		// A person asked for this departure, so it removes nobody's history:
		// the channel keeps its messages and loses only its pin, which can
		// then no longer direct a member who joins later.
		if !pending {
			return nil
		}
		if _, err := s.state.Delete(ctx, pinMapKey(channel)); err != nil {
			return fmt.Errorf("retire the pin of %s: %w", channel, err)
		}
		if err := s.appendDeparture(ctx, agent, channel, goneLeft, rec.LeftUnix, rec.RequestID); err != nil {
			return err
		}
		return s.endCompletedDeparture(ctx, agent, channel, rec.RequestID)
	}
	if err := s.purgeChannel(ctx, channel, snap); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	// purgeChannel marks the records it finds in snap, which may not hold the
	// one this leave has just written.
	rec.ChannelRemoved = true
	return s.setLeaveRecord(ctx, agent, channel, rec)
}

// recordLeft finishes the departure of a handle that has no subscribed channel
// left: it deletes the role and model the handle declared, records the handle
// as one that left at the Unix time left, so the swarm can still tell a sender
// that mentions it when it went, and then removes the binding of the handle
// to this swarm. Every step can be repeated. A failure before the record is
// written leaves a handle that still reads as registered, and the record of
// the leave in progress makes the next periodic check run recordLeft again.
// The binding goes after the record because a registered handle is always
// bound (see parseRegisteredRecord); a failure in between leaves a binding to
// a handle that left, which no caller counts. The caller holds the handle's
// registration lease.
func (s *swarmHandle) recordLeft(ctx context.Context, agent string, left int64) error {
	if _, err := s.changeWatch(ctx, agent, "forget"); err != nil {
		return err
	}
	if _, err := s.state.Delete(ctx, roleMapKey(agent)); err != nil {
		return fmt.Errorf("delete role of departed agent %q: %w", agent, err)
	}
	if _, err := s.state.Delete(ctx, modelMapKey(agent)); err != nil {
		return fmt.Errorf("delete model of departed agent %q: %w", agent, err)
	}
	raw, _ := s.state.Get(agentMapKey(agent))
	previous, _ := parseAgentRecord(raw)
	encoded, err := encodeAgentRecord(agentRecord{LastSeenUnix: left, Gone: goneLeft, IssuedName: previous.IssuedName})
	if err != nil {
		return err
	}
	// SetAndWait makes this server see the departure before it checks the
	// handle's next call.
	if _, err := s.state.SetAndWait(ctx, agentMapKey(agent), encoded); err != nil {
		return fmt.Errorf("record departure of %q: %w", agent, err)
	}
	if err := unbindParticipant(ctx, s.rdb, agent, s.name); err != nil {
		return err
	}
	s.onLeft(ctx, s.name, agent)
	return nil
}

// setLeaveRecord stores rec as the record of agent's leave of channel.
func (s *swarmHandle) setLeaveRecord(
	ctx context.Context, agent, channel string, rec leaveRecord,
) error {
	encoded, err := encodeLeaveRecord(rec)
	if err != nil {
		return err
	}
	if _, err := s.state.Set(ctx, leavingMapKey(agent, channel), encoded); err != nil {
		return fmt.Errorf("record that %q is leaving %s: %w", agent, channel, err)
	}
	return nil
}

// closeLeave removes agent's read position in channel and then the record of
// the leave, the two things a leave keeps until everything else is done: the
// read position because a repeated departure line wakes by what agent had not
// read, the record because it is what makes the leave resumable. The caller
// holds agent's registration lease but not the channel's, which is why a
// channel removal marks leave records with a conditional write (see
// purgeChannel).
func (s *swarmHandle) closeLeave(ctx context.Context, agent, channel string) error {
	if _, err := s.state.Delete(ctx, cursorMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete cursor for %s: %w", channel, err)
	}
	if _, err := s.state.Delete(ctx, announcedMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete announced position for %s: %w", channel, err)
	}
	if _, err := s.state.Delete(ctx, leavingMapKey(agent, channel)); err != nil {
		return fmt.Errorf("delete the record of the leave of %s: %w", channel, err)
	}
	return nil
}

// purgeChannel destroys a channel's Pulse stream and deletes its metadata,
// pinned manifest, sequence counters, mention watermarks and dashboard
// acknowledgements after the last present subscriber leaves. It also deletes
// read positions and subscriptions left by expired members. A later channel of
// the same name starts numbering messages again, and an old position would
// hide its first messages.
// The records of leaves in progress are marked (see leaveRecord): a channel
// that no longer exists owes nobody a departure line, and a later channel of
// the same name must not receive one. The caller holds the channel's lease.
func (s *swarmHandle) purgeChannel(ctx context.Context, channel string, snap map[string]string) error {
	if stream, err := s.openStream(channel); err == nil {
		if err := stream.Destroy(ctx); err != nil &&
			!errors.Is(err, streaming.ErrStreamNotFound) &&
			!errors.Is(err, streaming.ErrStreamDestroyed) {
			return fmt.Errorf("destroy stream for %s: %w", channel, err)
		}
	}
	keys := []string{
		pinMapKey(channel),
		channelMapKey(channel),
		headMapKey(channel),
		seqMapKey(channel),
		channelCloseKey(channel),
		launchEpochKey(channel),
	}
	channelSuffix := ":" + channel
	for k := range snap {
		switch {
		case strings.HasSuffix(k, channelSuffix) &&
			(strings.HasPrefix(k, prefixMention) || strings.HasPrefix(k, prefixCursor) ||
				strings.HasPrefix(k, prefixAnnounced) ||
				strings.HasPrefix(k, prefixDashboardSeen) || strings.HasPrefix(k, prefixQuestionDismissals) ||
				strings.HasPrefix(k, prefixDeparture)):
			keys = append(keys, k)
		case strings.HasSuffix(k, channelSuffix) && strings.HasPrefix(k, prefixLeaving):
			rec := parseLeaveRecord(snap[k])
			rec.ChannelRemoved = true
			encoded, err := encodeLeaveRecord(rec)
			if err != nil {
				return err
			}
			// The member's own leave deletes this record without holding
			// the channel's lease. The write applies only to the value read
			// above, so a record deleted in the meantime stays deleted.
			if _, _, _, err := s.state.TestAndSetEx(ctx, k, snap[k], encoded); err != nil {
				return fmt.Errorf("mark %s after removing %s: %w", k, channel, err)
			}
		case strings.HasPrefix(k, prefixSub):
			if subs, _ := s.state.GetValues(k); !slices.Contains(subs, channel) {
				continue
			}
			if _, _, err := s.state.RemoveValues(ctx, k, channel); err != nil {
				return fmt.Errorf("unsubscribe %s from removed %s: %w", k, channel, err)
			}
		}
	}
	for _, k := range keys {
		if _, err := s.state.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}

// publish appends a message from sender to target ("#channel" or "@agent") under
// a per-target leased semaphore, optionally pins it as the channel's active
// collaboration manifest, commits the new head sequence to rmap via SetAndWait,
// releases the semaphore, drains any unread messages waiting for sender across
// all subscribed channels and direct messages, and—when no unread messages are
// immediately present and waitSec > 0—waits up to waitSec seconds for a reply,
// mention, or direct message. The result includes recipient reachability
// observed just before the message was posted. Publication proceeds even
// when those status checks fail.
func (s *swarmHandle) publish(
	ctx context.Context,
	sender string,
	target string,
	text string,
	replyTo int,
	pin bool,
	channel string,
	waitSec int,
	owner *watchProgram,
	guard commitGuard,
	advanceOwnSend bool,
) (string, error) {
	if strings.HasPrefix(target, "#") {
		if err := s.requireChannelMember(ctx, sender, target); err != nil {
			return "", err
		}
	}
	waitCtx := ctx
	drain := s.drainUnread(ctx, guard)
	if waitSec > 0 {
		claimed, release, err := s.acquireWatch(ctx, sender, owner)
		if err != nil {
			return "", err
		}
		defer release()
		// Losing the optional reply wait must never cancel the publication.
		waitCtx = claimed
	}
	if err := s.touchAgent(ctx, sender, s.clock(), false); err != nil {
		return "", err
	}

	var readErr error
	var unread unreadBatch
	var sent *publishedMessage
	var reportNote string
	var placement directPlacement
	if err := guard(ctx, nil, func(ctx context.Context) error {
		if strings.HasPrefix(target, "#") {
			if err := s.requireChannelMember(ctx, sender, target); err != nil {
				return err
			}
		} else {
			// The guard holds sender's registration lease, so a channel
			// sender is subscribed to now cannot be removed before the
			// message is stored.
			var err error
			placement, err = s.placeDirectMessage(ctx, sender, strings.TrimPrefix(target, "@"), channel)
			if err != nil {
				return err
			}
		}
		// With the sender's registration held, a concurrent read cannot
		// advance the positions we select before publication trims the stream.
		// A failed snapshot or changed stream affects only unread delivery.
		var pending unreadBatch
		pending, readErr = s.collectUnread(ctx, sender, "", defaultReadLimit, false)
		if readErr == nil && len(pending.cursors) > 0 {
			readErr = s.verifyReadTargets(ctx, sender, pending.cursors)
		}
		// Acquire a DM's optional channel lease before its inbox. Release
		// both before saving any unread positions or reading a reply.
		event := messageEvent{Sender: sender, Text: text, ReplyTo: replyTo}
		leaseCtx, unlock, association, notice, err := s.lockDirectChannel(
			ctx, placement.channel, "", channel != "" && channel != "none",
		)
		if err != nil {
			return err
		}
		event.Channel = association
		if notice != "" {
			placement.notice = notice
		}
		var appendErr error
		sent, appendErr = s.appendUnderSemaphore(leaseCtx, target, event, nil, pin, "agent", advanceOwnSend)
		unlock()
		if appendErr != nil {
			return appendErr
		}
		// The message is published, so a failure to record it as a handoff
		// report changes only that note; the agent can reply again.
		var reportErr error
		if reportNote, reportErr = s.recordDepartureReport(ctx, sender, target, sent); reportErr != nil {
			recordDepartureError(ctx, reportErr)
			reportNote = fmt.Sprintf("! %s#%d: your handoff report could not be recorded. Reply again.", target, replyTo)
		}
		if readErr == nil && len(pending.cursors) > 0 {
			// When the selected batch reached the message just before this
			// post, the ordinary sender can advance over its own post too.
			if advanceOwnSend {
				for i := range pending.cursors {
					position := &pending.cursors[i]
					if position.target == target && position.through == sent.event.Seq-1 {
						position.through = sent.event.Seq
						break
					}
				}
			}
			unread, readErr = s.commitReadPositions(ctx, sender, pending)
		}
		return nil
	}); err != nil {
		return "", err
	}

	// Publication succeeded. A later read failure can change only the read
	// part of the result, and the optional wait holds no registration lease.
	if remaining := defaultReadLimit - len(unread.lines); readErr == nil && remaining > 0 {
		var later unreadBatch
		later, readErr = drain(ctx, sender, "", remaining, false)
		// The follow-up reads every target again from the saved positions.
		unread.lines = append(unread.lines, later.lines...)
		unread.more = later.more
	}
	if readErr == nil && len(unread.lines) == 0 && !unread.more && waitSec > 0 {
		unread, readErr = s.waitForUnread(waitCtx, sender, "", waitSec, defaultReadLimit, true, drain, owner, nil)
	}
	absent := sent.reachabilityNotices
	if sent.pinFailure != nil {
		absent = append(absent, "! "+sent.pinFailure.Error())
	}
	if reportNote != "" {
		absent = append(absent, reportNote)
	}
	if readErr != nil && !errors.Is(readErr, errWatchReplaced) && !errors.Is(readErr, errWatchProgramEnded) {
		absent = append(absent, readingUnavailableLine(ctx, readErr))
	}
	if placement.notice != "" {
		absent = append(absent, placement.notice)
	}
	return formatSendOutput(target, sent.event.Seq, sent.event.Channel, absent, unread), nil
}

// appendUnderSemaphore acquires the 1-slot publication semaphore for target,
// increments the target sequence number, appends the message event to the
// target's Pulse stream, advances a plain sender's own cursor when caught
// up, records any channel @mentions and reply targets in rmap, and commits
// the updated head sequence to rmap via SetAndWait. Only then, still under the
// semaphore, does a pinned message replace the channel's pin, so the pin
// always names a published message and a send that fails before publication
// keeps the previous pin. A failure to replace the pin after publication is
// returned in the receipt's pinFailure, not as an error: the message is
// already visible.
func (s *swarmHandle) appendUnderSemaphore(
	ctx context.Context,
	target string,
	event messageEvent,
	parent *messagePosition,
	pin bool,
	kind string,
	advanceSender bool,
) (*publishedMessage, error) {
	ctx, release, err := s.acquireTargetLease(ctx, target)
	if err != nil {
		return nil, err
	}
	defer release()

	// The sender's declared model at publication time decides, once and for
	// good, whether this message came from a person; the role is free text and
	// never decides it. Sync first brings this server's copy up to date with
	// every write that completed before the send, so a who or join that just
	// finished through another server is included. It runs before the sequence
	// number is taken, so a failure leaves no gap in the numbering.
	if err := s.state.Sync(ctx); err != nil {
		return nil, fmt.Errorf("sync swarm state before publishing to %s: %w", target, err)
	}
	senderModel, _ := s.state.Get(modelMapKey(event.Sender))
	if participantKind(senderModel) != kind {
		return nil, fmt.Errorf("%w: %q belongs to a different participant kind", errHandleInUse, event.Sender)
	}
	event.Model = senderModel
	event.Human = senderModel == humanModel

	channel := strings.HasPrefix(target, "#")
	if channel {
		if err := s.requireOpenChannel(ctx, target); err != nil {
			return nil, err
		}
		if lead, ok := declaredLead(event.Text); pin && ok {
			issued, err := s.acceptIssuedRecipient(ctx, lead, target)
			if err != nil {
				return nil, err
			}
			if issued {
				event.IssuedLead = lead
			}
		}
	} else if _, err := s.acceptIssuedRecipient(ctx, strings.TrimPrefix(target, "@"), ""); err != nil {
		return nil, err
	}
	if parent != nil {
		event.Reply, _, err = s.resolveDashboardReply(ctx, event.Sender, target, *parent)
		if err != nil {
			return nil, err
		}
		event.ReplyTo = event.Reply.Seq
		event.ReplyToSender = event.Reply.Sender
	}

	var mentions []string
	if channel {
		if kind != "agent" {
			if err := s.subscribePoster(ctx, event.Sender, target); err != nil {
				return nil, err
			}
		}
		// Pinning adds no wake of its own. A pinned message wakes the same
		// watchers as any channel message: the handles it mentions and the
		// author of the message it replies to. Replacing the board does not by
		// itself cost every member a model turn.
		if parent == nil && event.ReplyTo > 0 {
			event.ReplyToSender, err = s.findMessageSender(ctx, target, event.ReplyTo)
			if err != nil {
				return nil, err
			}
		}
		mentions = event.addressees()
	}
	// Observe reachability before storing the message. Publishing the head
	// can finish a waiting watch, even before the sender starts its reply wait.
	var notices []string
	if kind == "agent" {
		notices, err = s.absentLines(ctx, s.clock(), event.Sender, target, mentions)
		if err != nil {
			notices = append(notices, watchStatusUnavailable(ctx, err))
		}
	}
	payload, position, err := s.storeMessage(ctx, target, &event)
	if err != nil {
		return nil, err
	}
	seq := event.Seq
	// Publishing a message to an inbox also publishes every message stored
	// there before it, so the saved answers are matched to the stored replies
	// that remain, after this append and before the head moves.
	if !channel {
		if err := s.saveUnpublishedAnswers(ctx, target, event); err != nil {
			return nil, err
		}
	}

	// Mark a local poster or caught-up ordinary agent through its own post.
	if advanceSender && (channel || strings.EqualFold(target, "@"+event.Sender)) {
		curRaw, _ := s.state.Get(cursorMapKey(event.Sender, target))
		if kind != "agent" || parseSeq(curRaw) == seq-1 {
			if _, err := s.state.Set(ctx, cursorMapKey(event.Sender, target), strconv.Itoa(seq)); err != nil {
				return nil, fmt.Errorf("advance sender cursor for %s: %w", target, err)
			}
		}
	}

	var wake []string
	if channel {
		wake = event.wakes()
	}
	pinned := pin && channel
	if err := s.commitMessage(ctx, target, seq, wake); err != nil {
		if pinned {
			// The pin is written only after publication, so it still names
			// the previous message. The stored message can be published
			// already, when only the reply was lost, or with the next
			// message in target.
			return nil, fmt.Errorf("%w; the pinned message of %s was not replaced, and %s#%d is stored "+
				"and may appear there as an ordinary message; to replace the pinned message, send it again with pin",
				err, target, target, seq)
		}
		return nil, err
	}
	published := &publishedMessage{
		event: event, position: position, addressed: mentions, reachabilityNotices: notices,
	}
	if pinned {
		// Waiting until this server reads the pin back lets the sender's next
		// join through it show the new pin. A failure here can follow a write
		// that took effect, so the receipt asks the sender to check.
		if _, err := s.state.SetAndWait(ctx, pinMapKey(target), string(payload)); err != nil {
			published.pinFailure = fmt.Errorf("%s#%d is published, but Chorus could not confirm that it replaced "+
				"the pinned message of %s (%w); check the pin that join and the dashboard show: "+
				"if it is not %s#%d, send the message again with pin",
				target, seq, target, err, target, seq)
		}
	}
	return published, nil
}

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

// commitMessage publishes message seq of target, already stored by
// storeMessage. It first records seq as the latest message that addresses each
// handle in wake (lowercase handles, or "all"), which is what wakes a reader
// that only listens for messages addressed to it, and then makes seq the
// target's head, which wakes every blocked reader to look. It waits until this
// server sees the new head. The caller holds target's lease and has synced the
// swarm state.
//
// Moving the head also publishes every message stored before seq whose own
// publication was cut short, so their wake records are raised first (see
// coverUnpublished). A record set here is never lowered by that: it names seq,
// the newest stored message.
func (s *swarmHandle) commitMessage(ctx context.Context, target string, seq int, wake []string) error {
	if err := s.coverUnpublished(ctx, target, seq); err != nil {
		return err
	}
	for _, h := range wake {
		if _, err := s.state.Set(ctx, mentionMapKey(h, target), strconv.Itoa(seq)); err != nil {
			return fmt.Errorf("record mention of %q in %s: %w", h, target, err)
		}
	}
	if _, err := s.state.SetAndWait(ctx, headMapKey(target), strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("commit head sequence for %s: %w", target, err)
	}
	return nil
}

// republishMessage finishes the publication of message seq of target when an
// earlier commitMessage for it may have been cut short. It only moves forward:
// a wake record or a head that already names seq or a later message is left as
// it is. So a message published in the meantime is never hidden, a wake record
// set by a later mention is never replaced by an older one, and a handle whose
// wake record was lost is woken unless it has read past seq already. Messages
// stored before seq that this publishes too are covered as in commitMessage.
// The caller holds target's lease and has synced the swarm state.
func (s *swarmHandle) republishMessage(ctx context.Context, target string, seq int, wake []string) error {
	if err := s.coverUnpublished(ctx, target, seq); err != nil {
		return err
	}
	for _, h := range wake {
		if err := s.raiseWakeRecord(ctx, target, h, seq); err != nil {
			return err
		}
	}
	if raw, _ := s.state.Get(headMapKey(target)); parseSeq(raw) >= seq {
		return nil
	}
	if _, err := s.state.SetAndWait(ctx, headMapKey(target), strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("commit head sequence for %s: %w", target, err)
	}
	return nil
}

// coverUnpublished raises, before the head of channel target moves to seq,
// the wake records of the messages that move publishes besides seq: those
// numbered after the current head and before seq. A send, departure line or
// notice stored there was cut short before its head write, and maybe before
// some of its wake records were written. Each handle such a message wakes
// (messageEvent.wakes) gets its record raised to the number of the latest of
// them that wakes it, unless the record is that high already. So when a head
// passes a message, every reader it wakes has a wake record at least as high,
// and a record never moves back. The retained stream is read only when there
// is such a message: a publication right after the head reads nothing. A
// message no longer retained is never read, so it wakes nobody. An inbox has
// no wake records. The caller holds target's lease and has synced the swarm
// state.
func (s *swarmHandle) coverUnpublished(ctx context.Context, target string, seq int) error {
	raw, _ := s.state.Get(headMapKey(target))
	head := parseSeq(raw)
	if !strings.HasPrefix(target, "#") || seq <= head+1 {
		return nil
	}
	events, _, err := s.snapshotTarget(ctx, target)
	if err != nil {
		return err
	}
	// latest is, for each handle, the number of the latest message it wakes.
	latest := map[string]int{}
	for _, event := range events {
		msg, ok := decodeStoredEntry(ctx, event, target)
		if !ok || msg.Seq <= head || msg.Seq >= seq {
			continue
		}
		for _, h := range msg.wakes() {
			latest[h] = max(latest[h], msg.Seq)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(latest)) {
		if err := s.raiseWakeRecord(ctx, target, h, latest[h]); err != nil {
			return err
		}
	}
	return nil
}

// raiseWakeRecord records seq as the latest message of channel target that
// wakes handle h, unless the record already names seq or a later message.
func (s *swarmHandle) raiseWakeRecord(ctx context.Context, target, h string, seq int) error {
	key := mentionMapKey(h, target)
	if raw, _ := s.state.Get(key); parseSeq(raw) >= seq {
		return nil
	}
	if _, err := s.state.Set(ctx, key, strconv.Itoa(seq)); err != nil {
		return fmt.Errorf("record mention of %q in %s: %w", h, target, err)
	}
	return nil
}

// acquireTargetLease gives a caller exclusive use of the channel or inbox while
// it checks and updates that target. Use the returned context for the work so a
// lost lease cancels it, and defer release as soon as acquisition succeeds.
func (s *swarmHandle) acquireTargetLease(ctx context.Context, target string) (context.Context, func(), error) {
	return acquireLease(ctx, s.rdb, semaphoreName(s.name, target))
}

// handleState returns what the swarm knows about the handle registered exactly
// as handle; known is false when it holds no record of it. A record that is
// not live and not yet marked gone counts as expired: sweep records that state
// only later. bindings comes from swarmHandle.bindings, read at least for
// handle: a handle that has not left and whose binding does not name this
// swarm is not known here (see parseRegisteredRecord), and neither is one the
// swarm is forgetting.
func (s *swarmHandle) handleState(
	now time.Time, handle string, bindings map[string]string,
) (st handleState, known bool) {
	raw, _ := s.state.Get(agentMapKey(handle))
	rec, valid := parseAgentRecord(raw)
	if !valid {
		return handleState{}, false
	}
	model, _ := s.state.Get(modelMapKey(handle))
	st = handleState{
		handle:   handle,
		agent:    !isHTTPParticipant(model),
		lastSeen: time.Unix(rec.LastSeenUnix, 0),
	}
	if rec.Forgetting || rec.InitialChannel != nil || rec.NameJoinPending ||
		rec.Gone != goneLeft && s.boundElsewhere(bindings, handle) {
		return handleState{}, false
	}
	_, st.present = parseLiveAgentRecord(now, s.onlineWindow, raw, s.hasActiveWatch(handle))
	if !st.present {
		st.gone = cmp.Or(rec.Gone, goneExpired)
	}
	return st, true
}

// dormant reports an agent that is registered but not reachable: it keeps
// its subscriptions and read positions, and its next call resumes it. A
// record that the departure check has not marked yet already counts.
func (st handleState) dormant() bool {
	return st.agent && !st.present && st.gone == goneExpired
}

// absentLines returns the send notices for addressed handles whose watches or
// membership indicate a delivery concern before publication, sorted by handle:
//
//   - a dormant agent, which reads the message with its next call when it is
//     subscribed to the target, or a handle that left the swarm, each with
//     when it was last seen;
//   - a present handle that is not subscribed to the target channel, which
//     never receives the channel's messages;
//   - a present subscribed handle a chorus watch signalled over two minutes
//     ago that still has not read, or a present subscribed handle with no
//     running chorus watch;
//   - a handle the swarm holds no record for, which may be a typo or a
//     person's name.
//
// A direct message addresses exactly the handle it names: its inbox is read
// only by the handle spelled the same way. A channel message addresses the
// handles in addressed (the lowercase handles it mentions or replies to); each
// names every registered handle with that spelling whatever the letter case,
// as the wake markers do. The sender, "all", and people and local services
// (who read on the dashboard and are registered only while they post) get no
// line. Only a channel message that addresses someone reads the member list; a
// direct message looks up its one recipient.
func (s *swarmHandle) absentLines(
	ctx context.Context, now time.Time, sender, target string, addressed []string,
) ([]string, error) {
	if recipient, direct := strings.CutPrefix(target, "@"); direct {
		bindings, err := s.bindings(ctx, []string{recipient})
		if err != nil {
			return nil, err
		}
		st, known := s.handleState(now, recipient, bindings)
		switch {
		case recipient == sender:
		case !known:
			return []string{formatUnknownHandleLine(recipient)}, nil
		case st.dormant():
			return []string{formatNotReachableLine(st.handle, now.Sub(st.lastSeen), true)}, nil
		case st.agent && !st.present:
			// Every handle keeps its inbox read position.
			return []string{formatNotPresentLine(st.handle, now.Sub(st.lastSeen), true)}, nil
		case st.agent:
			leases, err := s.watchLeases(ctx, []string{st.handle})
			if err != nil {
				return nil, err
			}
			if line := s.reachabilityLine(s.state.Map(), st.handle, now, leases[st.handle] > 0); line != "" {
				return []string{line}, nil
			}
		}
		return nil, nil
	}

	senderLower := strings.ToLower(sender)
	named := make(map[string][]handleState, len(addressed))
	for _, lower := range addressed {
		if lower != "all" && lower != senderLower {
			named[lower] = nil
		}
	}
	if len(named) == 0 {
		return nil, nil
	}
	var candidates []string
	for _, k := range s.state.Keys() {
		if handle, ok := strings.CutPrefix(k, prefixAgent); ok {
			if _, addressed := named[strings.ToLower(handle)]; addressed {
				candidates = append(candidates, handle)
			}
		}
	}
	bindings, err := s.bindings(ctx, candidates)
	if err != nil {
		return nil, err
	}
	for _, handle := range candidates {
		if st, known := s.handleState(now, handle, bindings); known {
			lower := strings.ToLower(handle)
			named[lower] = append(named[lower], st)
		}
	}
	lines := make([]string, 0, len(named))
	watchSlots := make(map[string]int)
	for _, lower := range slices.Sorted(maps.Keys(named)) {
		line, watch := s.channelSendRecipient(now, target, lower, named[lower])
		if watch != "" {
			watchSlots[watch] = len(lines)
		}
		lines = append(lines, line)
	}
	if len(watchSlots) > 0 {
		leases, err := s.watchLeases(ctx, slices.Collect(maps.Keys(watchSlots)))
		if err != nil {
			return nil, err
		}
		snap := s.state.Map()
		for handle, slot := range watchSlots {
			lines[slot] = s.reachabilityLine(snap, handle, now, leases[handle] > 0)
		}
	}
	return slices.DeleteFunc(lines, func(line string) bool { return line == "" }), nil
}

// channelSendRecipient picks either a membership notice or the present
// subscribed agent whose watch the send needs to check. named contains all
// registered spellings of lower. A person or local service needs neither.
// Otherwise prefer a dormant subscriber, then a present nonsubscriber, then
// the most recently seen absent agent.
func (s *swarmHandle) channelSendRecipient(
	now time.Time, channel, lower string, named []handleState,
) (notice, watch string) {
	if len(named) == 0 {
		return formatUnknownHandleLine(lower), ""
	}
	// Sorting makes the choice among equals the same on every call.
	slices.SortFunc(named, func(a, b handleState) int { return strings.Compare(a.handle, b.handle) })
	var waiting, outside, departed *handleState
	// saved reports whether departed kept a read position in channel.
	var saved bool
	for i := range named {
		st := &named[i]
		if !st.agent {
			return "", ""
		}
		subs, _ := s.state.GetValues(subMapKey(st.handle))
		subscribed := slices.Contains(subs, channel)
		switch {
		case st.present && subscribed:
			return "", st.handle
		case st.dormant() && subscribed:
			if waiting == nil {
				waiting = st
			}
		case st.present:
			if outside == nil {
				outside = st
			}
		case departed == nil || st.lastSeen.After(departed.lastSeen):
			departed, saved = st, subscribed
		}
	}
	switch {
	case waiting != nil:
		return formatNotReachableLine(waiting.handle, now.Sub(waiting.lastSeen), true), ""
	case outside != nil:
		return formatNotInChannelLine(outside.handle, channel), ""
	case departed.dormant():
		return formatNotReachableLine(departed.handle, now.Sub(departed.lastSeen), false), ""
	default:
		return formatNotPresentLine(departed.handle, now.Sub(departed.lastSeen), saved), ""
	}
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
