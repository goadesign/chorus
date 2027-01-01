// This file describes the participants and channels visible in a swarm.
package chorus

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type (
	// handleState is what a swarm knows about one handle at one instant. send
	// and who use it to tell a present member from one that expired, left, or
	// never registered.
	handleState struct {
		// handle is the spelling the participant registered with.
		handle string
		// name is the participant's current public name if it has changed.
		name string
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

// directory lists a swarm's channels and participants. It reads messages
// when a listed agent has been addressed there after its read position, to count
// those messages and date the oldest. A stored entry that cannot be decoded
// is passed over and the answer says so for its channel.
func (s *swarmHandle) directory(ctx context.Context) (string, error) {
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
	return formatDirectory(now, present, departed, backlogs, undecoded, snap), nil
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
	var named []string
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
				named = append(named, handle)
			}
		case member.agent:
			departed = append(departed, member)
			named = append(named, handle)
		}
	}
	leases, err := s.watchLeases(ctx, agents)
	if err != nil {
		return nil, nil, err
	}
	names, err := s.swarmDisplayNames(ctx, named)
	if err != nil {
		return nil, nil, err
	}
	for i := range present {
		member := &present[i]
		if member.agent {
			member.name = names[member.handle]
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
	for i := range departed {
		departed[i].name = names[departed[i].handle]
	}
	byName := func(a, b handleState) int { return strings.Compare(a.displayName(), b.displayName()) }
	slices.SortFunc(present, byName)
	slices.SortFunc(departed, byName)
	return present, departed, nil
}

// displayName gives an older record its original name and shows the current
// public name for a record that has been renamed.
func (s handleState) displayName() string {
	if s.name != "" {
		return s.name
	}
	return s.handle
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
	snap map[string]string, handle, name string, now time.Time, watching bool,
) string {
	due := s.firstUnreadSignalDeadline(snap, handle)
	switch {
	case !due.IsZero() && !now.Before(due):
		return formatSignalledNotReadingLine(name)
	case !watching:
		return formatUnreachableLine(name)
	default:
		return ""
	}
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
	if rec.Forgetting || rec.InitialChannel != nil ||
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
// exact owners of aliases, and all case variants of ordinary mentions. The
// sender, "all", and people and local services
// (who read on the dashboard and are registered only while they post) get no
// line. Only a channel message that addresses someone reads the member list; a
// direct message looks up its one recipient.
func (s *swarmHandle) absentLines(
	ctx context.Context, now time.Time, target messageTarget, event *messageEvent, mentions sendMentions,
) ([]string, error) {
	if recipient, direct := strings.CutPrefix(target.Key, "@"); direct {
		bindings, err := s.bindings(ctx, []string{recipient})
		if err != nil {
			return nil, err
		}
		st, known := s.handleState(now, recipient, bindings)
		name := strings.TrimPrefix(target.Text, "@")
		switch {
		case recipient == event.Sender:
		case !known:
			return []string{formatUnknownHandleLine(name)}, nil
		case st.dormant():
			return []string{formatNotReachableLine(name, now.Sub(st.lastSeen), true)}, nil
		case st.agent && !st.present:
			// Every handle keeps its inbox read position.
			return []string{formatNotPresentLine(name, now.Sub(st.lastSeen), true)}, nil
		case st.agent:
			leases, err := s.watchLeases(ctx, []string{st.handle})
			if err != nil {
				return nil, err
			}
			if line := s.reachabilityLine(s.state.Map(), st.handle, name, now, leases[st.handle] > 0); line != "" {
				return []string{line}, nil
			}
		}
		return nil, nil
	}

	named := mentions.bySpelling
	if len(named) == 0 {
		return nil, nil
	}
	var candidates []string
	for _, handles := range named {
		candidates = append(candidates, handles...)
	}
	bindings, err := s.bindings(ctx, deduplicateStrings(candidates))
	if err != nil {
		return nil, err
	}
	// A reply can address the original author without a written mention.
	// Its saved key identifies the recipient even after another rename.
	names := mentions.current
	if author := event.ReplyToSender; author != "" && author != event.Sender && names[author] == "" {
		names[author], err = s.publicName(ctx, author)
		if err != nil {
			return nil, err
		}
	}
	lines := make([]string, 0, len(named))
	watchSlots := make(map[string]int)
	for _, lower := range slices.Sorted(maps.Keys(named)) {
		var matches []handleState
		for _, handle := range deduplicateStrings(named[lower]) {
			if st, known := s.handleState(now, handle, bindings); known {
				st.name = names[handle]
				matches = append(matches, st)
			}
		}
		line, watch := s.channelSendRecipient(now, target.Key, lower, matches)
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
			lines[slot] = s.reachabilityLine(snap, handle, cmp.Or(names[handle], handle), now, leases[handle] > 0)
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
		return formatNotReachableLine(waiting.displayName(), now.Sub(waiting.lastSeen), true), ""
	case outside != nil:
		return formatNotInChannelLine(outside.displayName(), channel), ""
	case departed.dormant():
		return formatNotReachableLine(departed.displayName(), now.Sub(departed.lastSeen), false), ""
	default:
		return formatNotPresentLine(departed.displayName(), now.Sub(departed.lastSeen), saved), ""
	}
}
