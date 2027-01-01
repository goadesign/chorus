// This file encodes the presence and leave records kept in swarm state.
package chorus

import (
	"encoding/json"
	"fmt"
	"time"
)

type (
	// registrationOrigin is set on a registration created by the MCP service.
	// The origin checks outlive an individual watch, which might leave a cue
	// queued in the originating conversation.
	registrationOrigin struct {
		// ThreadID is empty for a registration created without local conversation metadata.
		ThreadID string `json:"thread_id,omitempty"`
		// NativeWake is set only by an explicit watch from this thread.
		NativeWake bool `json:"native_wake,omitempty"`
		// AssignedLaunch requires the owner and terminal verified by the native
		// Add agent launcher on calls for this registration.
		AssignedLaunch bool `json:"assigned_launch,omitempty"`
		// LaunchAttempt ties an issued public name to the dashboard start that
		// the local terminal was verified against before its first Join.
		LaunchAttempt string `json:"launch_attempt,omitempty"`
		// Terminal is the Herdr address supplied when this thread joined or opted in.
		Terminal string `json:"terminal,omitempty"`
		// Owner is the program identity verified for Terminal when available.
		Owner string `json:"owner,omitempty"`
	}

	// agentRecord is the presence record stored under "agent:<handle>" in a
	// swarm's replicated map. Every Chorus call by the agent may rewrite it,
	// so it holds nothing the agent declares; see prefixRole and prefixModel.
	agentRecord struct {
		// LastSeenUnix is the Unix timestamp in seconds when the agent last
		// invoked a Chorus operation.
		LastSeenUnix int64 `json:"ts"`
		// RegistrationID identifies one registration of the handle. Chorus
		// preserves it while the handle remains registered. An absent value
		// identifies a record last written by an older daemon.
		RegistrationID string `json:"registration_id,omitempty"`
		// Origin distinguishes registrations written by older servers from
		// an ordinary caller or a particular local conversation.
		Origin *registrationOrigin `json:"origin,omitempty"`
		// InitialChannel holds the exact channel a person chose until Join
		// saves the new terminal's first subscription.
		InitialChannel *ChannelLifetime `json:"initial_channel,omitempty"`
		// IssuedName records a completed first Join with a server-issued name.
		// It survives a normal departure for as long as this swarm retains the name.
		IssuedName bool `json:"issued_name,omitempty"`
		// Gone is empty while the handle is reachable. The departure check
		// sets it to goneExpired once it has found the handle unreachable
		// and told its channels, and leave sets it to goneLeft when the
		// handle leaves its last channel. An agent marked goneExpired is
		// dormant: it is still registered and subscribed, and its next call
		// clears the mark. A person or local service marked goneExpired, and
		// any handle marked goneLeft, is no longer registered: the next join
		// or who replaces the record with a fresh registration.
		Gone string `json:"gone,omitempty"`
		// Forgetting is set, with Gone, while the swarm deletes what it kept
		// about the handle (see swarmHandle.dropRegistration). Such a handle
		// is not listed, counted, or reported as having left, and a call
		// cannot resume it. Gone keeps a value older servers accept, so a
		// reader that knows nothing of this field sees an ended registration.
		Forgetting bool `json:"forgetting,omitempty"`
		// Untold is true from the write that records an agent's expiry until
		// every channel the agent is subscribed to has been told. The expiry
		// and this flag are one write, so a server that stops in between
		// leaves a record that says the channels are still owed their line;
		// the next check finishes the job and clears the flag.
		Untold bool `json:"untold,omitempty"`
	}

	// leaveRecord is the value stored under leavingMapKey while a member's
	// leave of one channel is in progress.
	leaveRecord struct {
		// LeftUnix is the Unix time in seconds of the leave. The departure
		// line carries it, which is how a repeated attempt recognizes the
		// line it already wrote.
		LeftUnix int64 `json:"ts"`
		// ChannelRemoved is set once the channel itself was removed, by this
		// leave or by the leave of its last other member. A removed channel
		// is owed no line, and a later channel of the same name must not get
		// one; the record then only waits for the member's own departure to
		// be finished.
		ChannelRemoved bool `json:"channel_removed,omitempty"`
		// RequestID is the pending departure request this leave completes, if
		// any. Its departure line names the request, and a channel that the
		// leave would empty keeps its messages and only loses its pin.
		RequestID string `json:"request_id,omitempty"`
		// Close records the decision and pending effects for a closing subscription.
		Close *channelCloseLeave `json:"close,omitempty"`
		// ChannelDone records that a leave already delivered its channel effects.
		ChannelDone bool `json:"channel_done,omitempty"`
	}
)

// encodeAgentRecord serializes an agentRecord to JSON for storage in rmap.
func encodeAgentRecord(rec agentRecord) (string, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return "", fmt.Errorf("encode agent record: %w", err)
	}
	return string(b), nil
}

// encodeLeaveRecord serializes a leaveRecord to JSON for storage in rmap.
func encodeLeaveRecord(rec leaveRecord) (string, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return "", fmt.Errorf("encode leave record: %w", err)
	}
	return string(b), nil
}

// parseLeaveRecord decodes a leaveRecord from its rmap JSON string. Only
// Chorus writes these records, so an undecodable value does not occur; it
// reads as a leave at time zero.
func parseLeaveRecord(raw string) leaveRecord {
	var rec leaveRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return leaveRecord{}
	}
	return rec
}

// parseAgentRecord decodes an agentRecord from its rmap JSON string.
func parseAgentRecord(raw string) (agentRecord, bool) {
	if raw == "" {
		return agentRecord{}, false
	}
	var rec agentRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return agentRecord{}, false
	}
	return rec, true
}

// parseLiveAgentRecord decodes raw as an agentRecord and reports whether the
// handle is reachable: its record is not marked gone, and it is watching or
// has been active within onlineWindow of now.
func parseLiveAgentRecord(
	now time.Time, onlineWindow time.Duration, raw string, watching bool,
) (agentRecord, bool) {
	rec, valid := parseAgentRecord(raw)
	if !valid || rec.Gone != "" {
		return agentRecord{}, false
	}
	if !watching && rec.LastSeenUnix > 0 && now.Sub(time.Unix(rec.LastSeenUnix, 0)) > onlineWindow {
		return agentRecord{}, false
	}
	return rec, true
}

// parseRegisteredRecord decodes raw, the record of a handle whose declared
// model is model, and reports whether the handle is still registered. An
// agent stays registered until it leaves its last channel or the swarm
// forgets it: being unreachable makes it dormant, not gone, so a timer never
// decides that an agent left. A person or a local service is registered
// only while it is reachable, since it is registered only while it posts.
// elsewhere reports that the handle's binding does not name this swarm: it
// names another one, or none. Every registration binds its handle first, so
// such a record was left behind, for example by a server older than dormancy
// that moved the handle to another swarm after it expired here. The binding
// is authoritative: such a record is not registered here, whatever this
// server's clock says about its last call.
func parseRegisteredRecord(
	now time.Time, onlineWindow time.Duration, raw, model string, watching, elsewhere bool,
) (agentRecord, bool) {
	if elsewhere {
		return agentRecord{}, false
	}
	if isHTTPParticipant(model) {
		return parseLiveAgentRecord(now, onlineWindow, raw, watching)
	}
	rec, valid := parseAgentRecord(raw)
	if !valid || rec.ended() {
		return agentRecord{}, false
	}
	return rec, true
}

// ended reports a record whose registration is over: the handle left its last
// channel, or the swarm is forgetting it.
func (r agentRecord) ended() bool {
	return r.Gone == goneLeft || r.Forgetting
}
