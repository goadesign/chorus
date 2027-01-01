// This file names the Redis keys used for swarm state, messages, and leases.
package chorus

import (
	"fmt"
	"strings"
)

const (
	// agentSwarmHashKey is the Redis hash key mapping active agent handles to
	// their bound swarm names across cluster replicas.
	agentSwarmHashKey = "chorus:agents"

	// prefixAgent prefixes agent presence records in the swarm rmap.
	prefixAgent = "agent:"

	// prefixRole prefixes the role each agent last declared on join or who.
	// Only join and who write it, and only when they pass a role.
	prefixRole = "role:"

	// prefixModel prefixes the model each agent last declared on join or who
	// ("human" for a person using the dashboard). Only join and who write it.
	prefixModel = "model:"

	// prefixChannel prefixes channel topic records in the swarm rmap.
	prefixChannel = "chan:"

	// prefixPin prefixes active pinned channel message records in the swarm rmap.
	prefixPin = "pin:"

	// prefixSub prefixes per-agent channel subscription lists in the swarm rmap.
	prefixSub = "sub:"

	// prefixSeq prefixes monotonic per-target sequence counters in the swarm rmap.
	prefixSeq = "seq:"

	// prefixHead prefixes latest published sequence numbers in the swarm rmap.
	prefixHead = "head:"

	// prefixMention prefixes latest channel mention/reply sequence numbers in the swarm rmap.
	prefixMention = "mention:"

	// prefixCursor prefixes per-agent read watermarks in the swarm rmap.
	prefixCursor = "cur:"

	// prefixAnnounced prefixes per-agent announced watermarks in the swarm
	// rmap: the last sequence chorus watch signalled to the agent. Announcing
	// never moves the read watermark, so the messages stay unread until the
	// agent calls read.
	prefixAnnounced = "ann:"

	// prefixLeaving prefixes the records of leaves in progress, one per
	// handle and channel; see leavingMapKey.
	prefixLeaving = "leaving:"
)

// swarmStateMapName returns the name of the Pulse replicated map that holds
// the named swarm's agents, subscriptions, read positions, and pins.
func swarmStateMapName(name string) string {
	return fmt.Sprintf("chorus:%s:state", name)
}

// agentMapKey returns the rmap key storing presence metadata for agent.
func agentMapKey(agent string) string {
	return prefixAgent + agent
}

// roleMapKey returns the rmap key storing the role agent declared.
func roleMapKey(agent string) string {
	return prefixRole + agent
}

// modelMapKey returns the rmap key storing the model agent declared.
func modelMapKey(agent string) string {
	return prefixModel + agent
}

// channelMapKey returns the rmap key storing the topic for channel ("#name").
func channelMapKey(channel string) string {
	return prefixChannel + channel
}

// pinMapKey returns the rmap key storing the active pinned messageEvent JSON
// for channel ("#name").
func pinMapKey(channel string) string {
	return prefixPin + channel
}

// subMapKey returns the rmap key storing the JSON array of subscribed channels
// for agent.
func subMapKey(agent string) string {
	return prefixSub + agent
}

// seqMapKey returns the rmap key storing the monotonic sequence counter for
// target ("#channel" or "@agent").
func seqMapKey(target string) string {
	return prefixSeq + target
}

// headMapKey returns the rmap key storing the latest sequence number published
// to target ("#channel" or "@agent").
func headMapKey(target string) string {
	return prefixHead + target
}

// mentionMapKey returns the rmap key storing the latest sequence number in
// channel where handleLower (lowercase agent handle or "all") was @mentioned
// or replied to.
func mentionMapKey(handleLower, channel string) string {
	return prefixMention + handleLower + ":" + channel
}

// leavingMapKey returns the rmap key that records that agent is leaving
// channel; its value is a leaveRecord. leave writes it before it removes the
// subscription and deletes it as its very last step, so a leave that stops
// partway is visible to the member's retry and to the periodic check: with the
// subscription still there the leave never took effect, with the subscription
// gone the rest of the leave is still owed.
func leavingMapKey(agent, channel string) string {
	return prefixLeaving + agent + ":" + channel
}

// cursorMapKey returns the rmap key storing agent's read watermark on target
// ("#channel" or "@agent").
func cursorMapKey(agent, target string) string {
	return prefixCursor + agent + ":" + target
}

// announcedMapKey identifies the latest confirmed signal or join position.
// The signal time and read position are stored together with its sequence.
func announcedMapKey(agent, target string) string {
	return prefixAnnounced + agent + ":" + target
}

// streamName returns the Pulse stream name for target ("#channel" or "@agent")
// within swarm.
func streamName(swarm, target string) string {
	if strings.HasPrefix(target, "#") {
		return fmt.Sprintf("chorus:%s:chan:%s", swarm, strings.TrimPrefix(target, "#"))
	}
	return fmt.Sprintf("chorus:%s:dm:%s", swarm, strings.TrimPrefix(target, "@"))
}

// semaphoreName returns the Pulse semaphore name serializing publications to
// target ("#channel" or "@agent") within swarm.
func semaphoreName(swarm, target string) string {
	return fmt.Sprintf("chorus:%s:pub:%s", swarm, target)
}
