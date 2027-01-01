// This file verifies channel membership and saves subscriptions on Join.
package chorus

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"goa.design/pulse/streaming"
)

type (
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

	// ChannelLifetime identifies one channel using its Pulse stream generation.
	// A new channel of the same name has a different generation.
	ChannelLifetime struct {
		// Name is the channel's name within its swarm.
		Name string `json:"name"`
		// Generation identifies the current Pulse stream lifetime for Name.
		Generation string `json:"generation"`
	}
)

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
	name, list, err := s.membershipNames(ctx, agent, members)
	if err != nil {
		return err
	}
	if list == "" {
		return fmt.Errorf(
			"%w: agent %q has not joined %s in swarm %q; call join first",
			errInvalidCallerState, name, channel, s.name,
		)
	}
	return fmt.Errorf(
		"%w: agent %q has not joined %s in swarm %q (members: %s); call join first or use your joined handle",
		errInvalidCallerState, name, channel, s.name, list,
	)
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
	unique := deduplicateStrings(channels)
	joined := make([]joinedChannel, 0, len(unique))
	for _, ch := range unique {
		jc, err := s.joinChannel(ctx, agent, ch, topic, tail, initialChannel)
		if err != nil {
			return "", err
		}
		joined = append(joined, jc)
	}
	if initialChannel != nil {
		if err := s.completeInitialJoin(ctx, agent, claim.issuedName); err != nil {
			return "", err
		}
	}
	if err := s.state.Sync(ctx); err != nil {
		return "", fmt.Errorf("sync channels for %q: %w", agent, err)
	}
	return s.joinSummary(ctx, agent, s.state.Map(), joined)
}

// existingJoinContext returns context for the caller's current subscriptions.
// A requested channel outside that membership is never opened or shown.
func (s *swarmHandle) existingJoinContext(ctx context.Context, agent string, channels []string, tail int) (string, error) {
	snap := s.state.Map()
	subs, _ := s.state.GetValues(subMapKey(agent))
	var selected []string
	for _, channel := range deduplicateStrings(channels) {
		if slices.Contains(subs, channel) {
			selected = append(selected, channel)
		}
	}
	if len(selected) == 0 && len(subs) > 0 {
		selected = subs[:1]
	}
	var joined []joinedChannel
	for _, channel := range selected {
		events, _, err := s.snapshotTarget(ctx, channel)
		if err != nil {
			return "", err
		}
		joined = append(joined, joinChannelContext(ctx, agent, channel, tail, snap, events))
	}
	return s.joinSummary(ctx, agent, snap, joined)
}

// joinSummary renders channel context and counts all unread messages using
// the saved positions from the same swarm snapshot.
func (s *swarmHandle) joinSummary(ctx context.Context, agent string, snap map[string]string, joined []joinedChannel) (string, error) {
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return "", err
	}
	subsByAgent := s.channelSubscriptions(snap, s.clock(), bindings)
	names, err := s.swarmDisplayNames(ctx, slices.Collect(maps.Keys(subsByAgent)))
	if err != nil {
		return "", err
	}
	sections := make([]string, 0, len(joined)+1)

	for _, ch := range joined {
		effectiveTopic := snap[channelMapKey(ch.name)]
		header := formatJoinHeader(ch.name, ch.headSeq, ch.unread)
		if effectiveTopic != "" {
			header += " - " + effectiveTopic
		}
		header += "\n" + formatChannelMembers(ch.name, snap, subsByAgent, names)
		if len(ch.lines) > 0 {
			header += "\n" + strings.Join(ch.lines, "\n")
		}
		sections = append(sections, header)
	}
	name := names[agent]
	if name == "" {
		name = agent
	}
	sections = append(sections, fmt.Sprintf("Use @%s in swarm %q.", name, s.name))
	return formatJoinOutput(strings.Join(sections, "\n"), agent, snap, subsByAgent[agent]), nil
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
	returning := slices.Contains(subs, channel)
	if !close.allowsJoin(returning && initial == nil) {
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
	jc := joinChannelContext(ctx, agent, channel, tail, snap, events)
	if returning {
		return jc, nil
	}
	jc.unread = 0
	if jc.headSeq > 0 {
		if _, err := s.state.Set(ctx, cursorMapKey(agent, channel), strconv.Itoa(jc.headSeq)); err != nil {
			return joinedChannel{}, fmt.Errorf("set cursor for %s: %w", channel, err)
		}
	}
	if _, err := s.state.AppendUniqueValues(ctx, subMapKey(agent), channel); err != nil {
		return joinedChannel{}, fmt.Errorf("subscribe %q to %s: %w", agent, channel, err)
	}
	return jc, nil
}

// joinChannelContext renders the saved pin, recent messages and read position.
func joinChannelContext(
	ctx context.Context, agent, channel string, tail int, snap map[string]string, events []streaming.SnapshotEvent,
) joinedChannel {
	lines, headSeq, undecoded := formatTailLines(
		ctx, channel, agent, tail, snap[headMapKey(channel)], snap[pinMapKey(channel)], events,
	)
	if undecoded > 0 {
		lines = append(lines, formatUndecodedNote(channel, undecoded))
	}
	unread := max(0, headSeq-parseSeq(snap[cursorMapKey(agent, channel)]))
	return joinedChannel{name: channel, headSeq: headSeq, unread: unread, lines: lines}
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

// hasChannelSubscribers reports whether any agent in subsByAgent is subscribed
// to channel.
func hasChannelSubscribers(channel string, subsByAgent map[string][]string) bool {
	for _, subs := range subsByAgent {
		if slices.Contains(subs, channel) {
			return true
		}
	}
	return false
}
