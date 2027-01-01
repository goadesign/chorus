// This file matches mentions and decides which stored messages wake a reader.
package chorus

import (
	"context"
	"slices"
	"strings"
)

type (
	// sendMentions keeps the addresses already resolved for one send.
	// Notices may name the recipients, but never change the delivery decision.
	sendMentions struct {
		// bySpelling groups the matching registrations for each written name.
		bySpelling map[string][]string
		// current gives the public name of each renamed registration.
		current map[string]string
	}

	// mentionBacklog is what one member has been addressed with in its
	// channels and has not read; see addUnreadMentions for what counts.
	mentionBacklog struct {
		// count is the number of those messages.
		count int
		// oldestMs is when the oldest of them was sent, in Unix
		// milliseconds. It is zero when count is zero.
		oldestMs int64
	}

	// wakeReader is one member reading one channel or inbox, with the wake
	// records Chorus keeps for that channel. It decides which unread
	// messages wake a member that waits only for messages addressed to it:
	// the mentions-only read, the text watch and the native wake all ask
	// it, so they agree. Counts of unread mentions do not: a departure line
	// wakes without being a mention (see messageAddresses).
	wakeReader struct {
		// target is the channel or inbox, and handle the member reading it.
		target, handle string
		// record and allRecord are, in a channel, the numbers of the latest
		// messages published to wake handle and every member; see
		// commitMessage. Both are zero for an inbox.
		record, allRecord int
	}
)

// mentionsHandle reports whether the lowercase handles from addressees include
// handle or "all".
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
		var addressed func(string) bool
		for handle, read := range readers {
			if msg.Seq <= read || msg.sentBy(handle) {
				continue
			}
			if addressed == nil {
				addressed = msg.channelAudienceMatches()
			}
			if !addressed(handle) {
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

// extractMentionedHandles returns the first spelling of each name mentioned as
// an "@<handle>" token, ignoring case when detecting repeats. A token in an
// address such as "user@api.com" is ignored.
func extractMentionedHandles(text string) []string {
	var handles []string
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		if i > 0 && isHandleChar(text[i-1]) {
			continue
		}
		start := i + 1
		if start >= len(text) || !isAlnumByte(text[start]) {
			continue
		}
		end := start + 1
		for end < len(text) && isHandleChar(text[end]) {
			end++
		}
		if end-start <= 32 {
			h := text[start:end]
			if !slices.ContainsFunc(handles, func(prior string) bool { return strings.EqualFold(prior, h) }) {
				handles = append(handles, h)
			}
		}
		i = end - 1
	}
	return handles
}

// isAlnumByte reports whether b is an ASCII letter or digit ([a-zA-Z0-9]).
func isAlnumByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// isHandleChar reports whether b is a valid agent handle byte ([a-zA-Z0-9_-]).
func isHandleChar(b byte) bool {
	return isAlnumByte(b) || b == '_' || b == '-'
}

// deduplicateStrings returns a new slice preserving the order of first appearance
// with duplicate strings removed.
func deduplicateStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// countAddressed returns how many of msgs address handle (messageAddresses).
func countAddressed(msgs []messageEvent, target, handle string) int {
	count := 0
	for _, msg := range msgs {
		if messageAddresses(msg, target, handle) {
			count++
		}
	}
	return count
}

// messageAddresses reports whether msg addresses handle. Earlier direct
// messages took their recipient from the inbox that held them. A departure
// line may wake a reader without being a mention.
func messageAddresses(msg messageEvent, target, handle string) bool {
	return strings.HasPrefix(target, "@") && msg.Audience == nil || msg.channelAudienceMatches()(handle)
}

// channelAudienceMatches returns one predicate for all readers of a message.
// Only history without saved recipients needs to parse the authored text.
func (m messageEvent) channelAudienceMatches() func(string) bool {
	if m.Audience != nil {
		return m.Audience.includes
	}
	addressees := m.addressees()
	return func(handle string) bool { return mentionsHandle(addressees, handle) }
}

// includes checks the saved exact recipients or the broadcast audience.
func (a *messageAudience) includes(key string) bool {
	return slices.Contains(a.Recipients, key) ||
		slices.ContainsFunc(a.Unresolved, func(name string) bool { return strings.EqualFold(name, key) }) ||
		a.Broadcast && !slices.Contains(a.BroadcastExcept, key)
}

// newWakeReader returns handle reading target with the wake records of snap.
func newWakeReader(snap map[string]string, target, handle string) wakeReader {
	reader := wakeReader{target: target, handle: handle}
	if strings.HasPrefix(target, "#") {
		reader.record = parseSeq(snap[mentionMapKey(strings.ToLower(handle), target)])
		reader.allRecord = parseSeq(snap[mentionMapKey("all", target)])
	}
	return reader
}

// addressees reads the mentioned spellings and reply handle from a message.
// Legacy delivery uses these handles, and name retention uses the references
// in the text even when no current agent received the message. This returns
// every member ("all") for the notice that someone started or
// cancelled closing the channel, nobody for a final note or removal notice
// written as a member leaves a closing channel, which Chorus publishes
// without waking anyone, and otherwise the handles its text mentions ("all"
// for a mention of every member) and the sender of the message it replies to.
func (m messageEvent) addressees() []string {
	switch {
	case m.ChannelClose != nil:
		return []string{"all"}
	case m.CloseRemoval != "":
		return nil
	}
	handles := extractMentionedHandles(m.Text)
	for i, handle := range handles {
		handles[i] = strings.ToLower(handle)
	}
	if author := strings.ToLower(m.ReplyToSender); author != "" && !slices.Contains(handles, author) {
		handles = append(handles, author)
	}
	return handles
}

// resolveMentions resolves named recipients once while publishing a channel
// message. The temporary map keeps each written name for send notices,
// including names without a known member. Only the delivery decision is saved.
func (s *swarmHandle) resolveMentions(ctx context.Context, m *messageEvent) (sendMentions, error) {
	m.Audience = &messageAudience{Recipients: []string{}}
	named := make(map[string][]string)
	current := make(map[string]string)
	ordinary := make(map[string]string)
	senderLower := strings.ToLower(m.Sender)
	for _, spelling := range extractMentionedHandles(m.Text) {
		lower := strings.ToLower(spelling)
		if lower == "all" {
			m.Audience.Broadcast = true
			continue
		}
		address, err := resolveAgentName(ctx, s.rdb, lower, true)
		if err != nil {
			return sendMentions{}, err
		}
		if address.Names.Swarm == s.name {
			if address.Key != m.Sender {
				named[lower] = []string{address.Key}
				current[address.Key] = address.Names.Current
			}
		} else if lower != senderLower {
			ordinary[lower] = spelling
			named[lower] = nil
		}
	}
	if m.Audience.Broadcast || len(ordinary) > 0 {
		for _, key := range s.state.Keys() {
			handle, ok := strings.CutPrefix(key, prefixAgent)
			if !ok {
				continue
			}
			lower := strings.ToLower(handle)
			if m.Audience.Broadcast && lower == senderLower && handle != m.Sender {
				m.Audience.BroadcastExcept = append(m.Audience.BroadcastExcept, handle)
			}
			if _, mentioned := ordinary[lower]; mentioned {
				named[lower] = append(named[lower], handle)
			}
		}
	}
	for lower, handles := range named {
		written, ordinaryMention := ordinary[lower]
		if !ordinaryMention {
			m.Audience.Recipients = append(m.Audience.Recipients, handles...)
			continue
		}
		count := len(m.Audience.Recipients)
		for _, handle := range handles {
			if s.isRegistered(handle) {
				m.Audience.Recipients = append(m.Audience.Recipients, handle)
			}
		}
		if len(m.Audience.Recipients) == count {
			m.Audience.Unresolved = append(m.Audience.Unresolved, written)
		}
	}
	if author := m.ReplyToSender; author != "" && author != m.Sender {
		spelling := strings.ToLower(author)
		named[spelling] = append(named[spelling], author)
		m.Audience.Recipients = append(m.Audience.Recipients, author)
	}
	slices.Sort(m.Audience.Recipients)
	slices.Sort(m.Audience.BroadcastExcept)
	slices.Sort(m.Audience.Unresolved)
	m.Audience.Recipients = slices.Compact(m.Audience.Recipients)
	return sendMentions{bySpelling: named, current: current}, nil
}

// wakes returns the wake records that publishing m, a channel message, raises
// (see commitMessage): those of its addressees and of the members its saved
// departure audience names. It leaves out the handle that sent m (sentBy),
// since a member's own message never wakes it, but keeps "all", the record for
// a mention of every member. A line Chorus writes about a member was sent by
// nobody, so its saved audience is kept whole, even a handle that differs from
// that member's only in letter case.
func (m messageEvent) wakes() []string {
	if m.Audience != nil {
		wake := make([]string, 0, len(m.Audience.Recipients)+len(m.Audience.Unresolved)+1)
		for _, key := range m.Audience.Recipients {
			wake = append(wake, strings.ToLower(key))
		}
		for _, spelling := range m.Audience.Unresolved {
			wake = append(wake, strings.ToLower(spelling))
		}
		if m.Audience.Broadcast {
			wake = append(wake, "all")
		}
		return deduplicateStrings(wake)
	}
	wake := m.addressees()
	for _, h := range m.Woke {
		if !slices.Contains(wake, h) {
			wake = append(wake, h)
		}
	}
	wake = slices.DeleteFunc(wake, func(h string) bool { return h != "all" && m.sentBy(h) })
	return wake
}

// mayWakeAfter reports whether a message numbered after position can wake the
// reader. In a channel, a published message that wakes the reader raised one
// of its wake records to its own number at the latest when the head passed it
// (see coverUnpublished), and a record never moves back, so when neither is
// above position the channel need not be read. A message that a server older
// than coverUnpublished published past a failed record write is the
// exception: it stays out of this check for good, though a plain read still
// returns it. Every direct message can wake its recipient.
func (r wakeReader) mayWakeAfter(position int) bool {
	return !strings.HasPrefix(r.target, "#") || max(r.record, r.allRecord) > position
}

// wokenBy reports whether msg wakes the reader while it is unread. A message
// addressed to the reader does (messageAddresses), and so does a departure
// line whose saved audience names it. So does the message the reader's own
// wake record names: that covers a departure line written before Chorus saved
// its audience, and a member that a departure line wakes when it is published
// again although its saved audience does not name it (see appendDeparture).
// The record names only the latest message stored to wake the reader, so such
// a line stops waking the reader once a newer one is stored, until that one is
// published too, and for good if it is trimmed first; once published, the
// newer one wakes the reader and its read returns the line. Nothing else names
// whom such a line woke, and Chorus does not guess it. A post with a saved
// audience always uses that audience. Its wake record may be shared by
// several legacy handles and is only an index into the messages to check.
func (r wakeReader) wokenBy(msg messageEvent) bool {
	if msg.sentBy(r.handle) {
		return false
	}
	if msg.Audience != nil {
		return messageAddresses(msg, r.target, r.handle)
	}
	return msg.Seq == r.record || messageAddresses(msg, r.target, r.handle) ||
		slices.Contains(msg.Woke, strings.ToLower(r.handle))
}

// latestWake returns the number of the newest of retained, the target's
// messages as readMessages decodes them, numbered after position and no later
// than head that wakes the reader, or zero when there is none. A message that
// is not published yet, or no longer retained, wakes nobody.
func (r wakeReader) latestWake(retained []storedMessage, position, head int) int {
	for _, msg := range slices.Backward(retained) {
		if msg.Seq > head {
			continue
		}
		if msg.Seq <= position {
			break
		}
		if r.wokenBy(msg.messageEvent) {
			return msg.Seq
		}
	}
	return 0
}
