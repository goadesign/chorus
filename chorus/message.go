// This file defines stored messages, reply identity, and pinned leads.
package chorus

import (
	"encoding/json"
	"strings"
)

type (
	// messageEvent is the canonical event payload stored in a Pulse stream for
	// a single channel post or direct message.
	messageEvent struct {
		// Seq is the dense, strictly monotonic sequence number (1, 2, ...)
		// assigned to this message within its target stream.
		Seq int `json:"seq"`
		// Sender is the original registration key of the agent who sent it.
		Sender string `json:"sender"`
		// SenderName preserves the name shown when a renamed agent posted.
		// For earlier messages and unrenamed senders, Sender is also the name.
		SenderName string `json:"sender_name,omitempty"`
		// Human is true when the sender had declared model "human" when the
		// message was published. It is saved with the message and never
		// recomputed, so a later registration under the same handle cannot
		// change it.
		Human bool `json:"human,omitempty"`
		// Model is the model the sender had declared when the message was
		// published. Like Human it is saved with the message and never
		// recomputed, so the message keeps its sender's identity after the
		// sender leaves, expires, or the handle is reused. Empty for messages
		// published before senders' models were recorded.
		Model string `json:"model,omitempty"`
		// Text is the raw message body authored by the sender.
		Text string `json:"text"`
		// IssuedLead records the original key of a verified issued or renamed
		// subscriber named by a pin. A pin written before an issued agent
		// joined cannot appoint it later.
		IssuedLead string `json:"issued_lead,omitempty"`
		// Audience records whom a new post addresses. Retained posts written
		// before Chorus saved the audience use the original mention rules.
		Audience *messageAudience `json:"audience,omitempty"`
		// ReplyTo is the optional sequence number supplied by the sender. A
		// channel reply names a message in that channel; a direct-message
		// number does not identify which inbox contains its parent. Zero
		// means not a reply.
		ReplyTo int `json:"reply_to,omitempty"`
		// ReplyToSender is, on a channel reply, the handle that sent the
		// message ReplyTo names, as found when the reply was published. It is
		// saved with the reply and never recomputed, so the reply keeps its
		// addressee after that earlier message is trimmed from the channel.
		// Empty when the message is not a channel reply, when it replies to a
		// departure line or to a message that was already trimmed, and on
		// replies published before this field was recorded.
		ReplyToSender string `json:"reply_to_sender,omitempty"`
		// Reply keeps the verified original for the recipient of a dashboard
		// reply, including after the original is trimmed from its stream.
		Reply *messageReply `json:"reply,omitempty"`
		// Standalone records a deliberate dashboard post without a reply.
		Standalone bool `json:"standalone,omitempty"`
		// Channel is, on a direct message, the channel whose view also shows
		// it. Nil on channel posts and on a direct message that belongs to no
		// channel, including every one stored before Chorus recorded this.
		Channel *channelAssociation `json:"channel,omitempty"`
		// Gone is goneExpired or goneLeft on a departure line: the message
		// Chorus itself appends to a channel when Sender became unreachable
		// while staying subscribed, or left the channel. The line records
		// that event; it says nothing about Sender's state when it is read.
		// It is empty on every message a participant sent. Text then holds
		// the plain sentence ("api became unreachable", "db left #arch") for
		// readers that know nothing about this field.
		Gone string `json:"gone,omitempty"`
		// LastSeenUnix is, on a departure line, the Unix time in seconds of
		// the departed handle's last call. Readers render it as an age.
		LastSeenUnix int64 `json:"last_seen_unix,omitempty"`
		// Woke lists, on a departure line, the lowercase handles the line
		// woke: the pin's author and the senders of the messages addressed
		// to the departed handle that it had not read, as found when the line
		// was written. The text addresses nobody, so this is how a reader
		// that waits only for messages addressed to it knows the line is
		// for it. It is saved with the line and never recomputed, is trimmed
		// with it, and is never shown. Empty on every other message and on
		// departure lines written before Chorus saved it.
		Woke []string `json:"woke,omitempty"`
		// Departure is set only on a line about a person's request that an
		// agent leave the channel (see departure_request.go): the request,
		// its withdrawal, its end, or the agent's leave that completed it.
		// Such a line never answers a question.
		Departure *departureLine `json:"departure,omitempty"`
		// ChannelClose identifies Chorus's notice of a close or cancellation.
		ChannelClose *channelCloseLine `json:"channel_close,omitempty"`
		// CloseRemoval identifies a final note or explicit removal for recovery.
		CloseRemoval string `json:"close_removal,omitempty"`
	}

	// messageAudience records the publication's delivery decision. A
	// broadcast also addresses dashboard viewers who appear later.
	messageAudience struct {
		// Recipients are the exact keys named by mentions, replies, or a DM.
		Recipients []string `json:"recipients"`
		// Unresolved keeps mention spellings for which publication found no
		// recipient. A person can use a dashboard handle before registering.
		Unresolved []string `json:"unresolved,omitempty"`
		// Broadcast reports whether the message addresses everyone.
		Broadcast bool `json:"broadcast,omitempty"`
		// BroadcastExcept keeps the existing agent behavior for case variants
		// of the sender's key. It does not exclude an explicitly named recipient.
		BroadcastExcept []string `json:"broadcast_except,omitempty"`
	}

	// messagePosition identifies an entry in the selected stream generation.
	messagePosition struct {
		// Generation distinguishes a stream from any later stream at its address.
		Generation string `json:"generation"`
		// Anchor identifies one of that stream's entries.
		Anchor string `json:"anchor"`
	}

	// channelAssociation names the channel a direct message belongs to as it
	// existed when the message was stored. Generation is that channel
	// stream's Pulse generation: removing the channel destroys the stream,
	// and a channel created again under the same name gets a new generation,
	// so the message never appears in the new channel.
	channelAssociation struct {
		// Name is the channel, including '#'.
		Name string `json:"name"`
		// Generation is the channel stream's generation when the message was
		// stored.
		Generation string `json:"generation"`
	}

	// messageReply carries only the verified identity and words of the
	// original. The answer's destination and sender identify its source.
	messageReply struct {
		// Position identifies the original entry for the dashboard.
		Position messagePosition `json:"position"`
		// Seq is its display number in the original stream.
		Seq int `json:"seq"`
		// Sender authored the original and is the only agent shown its quote.
		Sender string `json:"sender"`
		// Text holds the original words exactly as published.
		Text string `json:"text"`
	}

	// storedMessage is one retained message of a channel or inbox stream
	// together with its immutable Redis entry ID and storage time.
	storedMessage struct {
		messageEvent
		// entryID distinguishes messages even when a swarm expires and reuses a sequence number.
		entryID string
		// generation identifies the stream that supplied entryID.
		generation string
		// sentAtMs is when the message was stored, in Unix milliseconds.
		sentAtMs int64
	}
)

// complete reports whether a stored reply contains its verified original.
func (r *messageReply) complete() bool {
	return r != nil && r.Seq > 0 && r.Sender != "" && r.Text != "" &&
		r.Position.Generation != "" && r.Position.Anchor != ""
}

// displaySender returns the name this message was sent with.
func (m messageEvent) displaySender() string {
	if m.SenderName == "" {
		return m.Sender
	}
	return m.SenderName
}

// readChannelPin loads a published pin from the swarm's saved state.
func readChannelPin(raw string) (messageEvent, bool) {
	var pin messageEvent
	if raw == "" || json.Unmarshal([]byte(raw), &pin) != nil || pin.Seq <= 0 {
		return messageEvent{}, false
	}
	return pin, true
}

// pinnedLead recognizes a declaration naming a Chorus-issued agent only if
// that agent had joined the channel when the pin was published.
func pinnedLead(pin messageEvent, snap map[string]string) (string, bool) {
	lead, ok := declaredLead(pin.Text)
	if !ok {
		return "", false
	}
	if pin.IssuedLead != "" {
		return pin.IssuedLead, true
	}
	record, _ := parseAgentRecord(snap[agentMapKey(lead)])
	if record.IssuedName {
		return "", false
	}
	return lead, true
}

// declaredLead returns the handle a pinned message's text declares as its
// channel's lead, and whether it declares one. The text declares a lead only
// when it starts with "Lead: @" and a valid handle that ends the text or is
// followed by a byte that cannot continue a handle, as in "Lead: @api | Goal:
// ...". Anything else declares none: a declaration later in the text, one in
// Markdown emphasis, a lowercase "lead:", a name longer than a handle, or "all"
// in any letter case, which mentions every member rather than one agent. The
// handle keeps the text's exact spelling. Handles that differ only in letter
// case are distinct agents, although a mention of either spelling addresses all
// of them, so a caller uses the lead only when exactly one subscribed agent's
// handle matches it without regard to case and is spelled exactly as declared.
// This is the only reader of the declaration. A declaration only names a
// handle: it never shows that the agent is present or accepted the role, and
// never establishes who the agent is.
func declaredLead(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, "Lead: @")
	if !ok || rest == "" || !isAlnumByte(rest[0]) {
		return "", false
	}
	end := 1
	for end < len(rest) && isHandleChar(rest[end]) {
		end++
	}
	if end > 32 || strings.EqualFold(rest[:end], "all") {
		return "", false
	}
	return rest[:end], true
}

// sentBy compares the original registration keys. Old messages used folded
// handles to recognize their author. A line Chorus wrote was sent by nobody.
func (m messageEvent) sentBy(handle string) bool {
	return !m.writtenByChorus() &&
		(m.Sender == handle || m.Audience == nil && strings.EqualFold(m.Sender, handle))
}

// writtenByChorus reports a line Chorus writes about its Sender rather than a
// message a participant sent: a departure line, or the line that ends a
// departure request because the handle got a new registration or was
// forgotten. Nobody reads such a line as their own, and a reply to it
// addresses nobody.
func (m messageEvent) writtenByChorus() bool {
	return m.ChannelClose != nil || m.Gone != "" || m.Departure != nil && m.Departure.State == departureDropped
}
