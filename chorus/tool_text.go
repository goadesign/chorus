// This file renders the text returned by Chorus tools.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	genchorus "github.com/goadesign/chorus/gen/chorus"
	"goa.design/pulse/streaming"
)

const (
	// Wake diagnoses shown in the directory and to the sender of a message.
	cannotWakeText = "no chorus watch running"

	notifiedUnreadText = "notified, messages unread"
)

// unreadContinuation tells the agent to keep reading an incomplete delivery.
const unreadContinuation = "Call read for more unread messages."

// formatDirectory renders the who answer for caller in Chorus's compact
// line-oriented wire format: the participants that are present, the dormant
// agents (still registered and subscribed, but not reachable), the agents
// that left and every channel. When caller is set, it also includes that
// participant's subscriptions and inbox count. Present means
// registered and reachable, which the section's heading says; it does not
// mean working. A member that has not read messages addressed to it shows
// how many and how old the oldest is, from backlogs (keyed by handle). The
// dormant and departed sections are left out when empty. departed holds both
// kinds of absent agent, as members returns them. undecoded holds, for each
// channel whose messages were read for those counts, the number of stored
// entries that could not be decoded: each such channel gets a closing note
// line, because a count can miss a message that was passed over.
// formatDirectory reads only its arguments and performs no I/O.
//
// Example output:
//
//	me: @lead (Tech Lead)
//	present (registered):
//	@api (API Engineer) [1 unread mention, 14m ago]
//	@db (Database Specialist) [3 unread mentions, oldest 2h ago]
//	@lead (Tech Lead)
//	not reachable (still subscribed):
//	@qa (QA Engineer) [last seen 8h ago, 6 unread mentions, oldest 7h ago]
//	departed:
//	@ops [left, last seen 22m ago]
//	channels:
//	#arch [sub, 1 unread, head #2] - Schema and API contract decisions
//	dm: 0 unread
//	note: 1 stored message in #arch could not be decoded (skipped)
func formatDirectory(
	now time.Time,
	caller string,
	present, departed []handleState,
	backlogs map[string]mentionBacklog,
	undecoded map[string]int,
	snap map[string]string,
	subs []string,
) string {
	var b strings.Builder

	if caller != "" {
		b.WriteString("me: ")
		writeHandle(&b, caller, snap)
		b.WriteByte('\n')
	}

	var channels []string
	for k := range snap {
		if strings.HasPrefix(k, prefixChannel) {
			channels = append(channels, strings.TrimPrefix(k, prefixChannel))
		}
	}
	slices.Sort(channels)

	b.WriteString("present (registered):\n")
	if len(present) == 0 {
		b.WriteString("(none)\n")
	}
	for _, member := range present {
		writeHandle(&b, member.handle, snap)
		var notes []string
		if backlog := backlogs[member.handle]; backlog.count > 0 {
			notes = append(notes, formatBacklog(now, backlog))
		}
		switch member.wakeProblem {
		case signalledNotReading:
			notes = append(notes, notifiedUnreadText)
		case noWakeRoute:
			notes = append(notes, cannotWakeText)
		}
		if len(notes) > 0 {
			fmt.Fprintf(&b, " [%s]", strings.Join(notes, "; "))
		}
		b.WriteByte('\n')
	}

	dormant := slices.DeleteFunc(slices.Clone(departed), func(member handleState) bool { return !member.dormant() })
	left := slices.DeleteFunc(slices.Clone(departed), handleState.dormant)
	if len(dormant) > 0 {
		b.WriteString("not reachable (still subscribed):\n")
	}
	for _, member := range dormant {
		writeHandle(&b, member.handle, snap)
		fmt.Fprintf(&b, " [last seen %s ago", formatAge(now.Sub(member.lastSeen)))
		if backlog := backlogs[member.handle]; backlog.count > 0 {
			b.WriteString(", ")
			b.WriteString(formatBacklog(now, backlog))
		}
		b.WriteString("]\n")
	}
	if len(left) > 0 {
		b.WriteString("departed:\n")
	}
	for _, member := range left {
		fmt.Fprintf(&b, "@%s [%s, last seen %s ago", member.handle, member.gone, formatAge(now.Sub(member.lastSeen)))
		if backlog := backlogs[member.handle]; backlog.count > 0 {
			b.WriteString(", ")
			b.WriteString(formatBacklog(now, backlog))
		}
		b.WriteString("]\n")
	}

	b.WriteString("channels:\n")
	if len(channels) == 0 {
		b.WriteString("(none)\n")
	} else {
		for _, ch := range channels {
			topic := snap[channelMapKey(ch)]
			headSeq := parseSeq(snap[headMapKey(ch)])
			b.WriteString(ch)
			switch {
			case caller == "":
				fmt.Fprintf(&b, " [head #%d]", headSeq)
			case slices.Contains(subs, ch):
				curSeq := parseSeq(snap[cursorMapKey(caller, ch)])
				unread := max(0, headSeq-curSeq)
				fmt.Fprintf(&b, " [sub, %d unread, head #%d]", unread, headSeq)
			default:
				fmt.Fprintf(&b, " [unsub, head #%d]", headSeq)
			}
			if topic != "" {
				b.WriteString(" - ")
				b.WriteString(topic)
			}
			b.WriteByte('\n')
		}
	}

	if caller != "" {
		dmTarget := "@" + caller
		dmHeadSeq := parseSeq(snap[headMapKey(dmTarget)])
		dmCurSeq := parseSeq(snap[cursorMapKey(caller, dmTarget)])
		dmUnread := max(0, dmHeadSeq-dmCurSeq)
		if dmHeadSeq > 0 {
			fmt.Fprintf(&b, "dm: %d unread (head #%d)\n", dmUnread, dmHeadSeq)
		} else {
			fmt.Fprintf(&b, "dm: %d unread\n", dmUnread)
		}
	}
	for _, ch := range slices.Sorted(maps.Keys(undecoded)) {
		b.WriteString(formatUndecodedNote(ch, undecoded[ch]))
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// formatUndecodedNote renders the line that tells an agent that count stored
// entries of channel could not be decoded and were passed over, as in
// "note: 1 stored message in #arch could not be decoded (skipped)". who ends
// with it and join shows it after the channel's tail. Nobody can act on it,
// so it is not a "!" line.
func formatUndecodedNote(channel string, count int) string {
	noun := "messages"
	if count == 1 {
		noun = "message"
	}
	return fmt.Sprintf("note: %d stored %s in %s could not be decoded (skipped)", count, noun, channel)
}

// formatChannelMembers renders the compact "members: @a (Role), @b (Role)"
// line for a joined channel from the in-memory replicated map snapshot and
// per-agent subscription sets.
func formatChannelMembers(
	channel string,
	snap map[string]string,
	subsByAgent map[string][]string,
) string {
	var members []string
	for agent, subs := range subsByAgent {
		if slices.Contains(subs, channel) {
			members = append(members, agent)
		}
	}
	slices.Sort(members)

	var b strings.Builder
	b.WriteString("members: ")
	if len(members) == 0 {
		b.WriteString("(none)")
		return b.String()
	}
	for i, handle := range members {
		if i > 0 {
			b.WriteString(", ")
		}
		writeHandle(&b, handle, snap)
	}
	return b.String()
}

// formatMessageLine renders a single channel or direct message into its compact
// wire representation:
//   - Channel message: "#arch#14 @db: migration 004 applied"
//   - Human message:   "#arch#15 @raphael (human): please review the UI"
//   - Channel reply:   "#arch#16↩#15 @api: regenerating models"
//   - Direct message:  "@lead->me#3: check the auth test"
//   - Direct reply:    "@lead->me#3↩#2: sounds good"
//   - In a channel:    "@lead->me#4 (#arch): the auth test passes"
//   - Unreachable:     "#arch#17 ! api became unreachable"
//   - Leave:           "#arch#18 ! db left #arch"
//
// The last two are departure lines, which Chorus appends itself. "!" in place
// of "@sender:" marks them as a notice from Chorus rather than something the
// member said. Each records an event in the channel's history; who and the
// send result report a member's current state. An unreachable line is worded
// from its handle, so a line stored by an older server, whose text says "api
// expired", reads the same way. channel is the channel a direct message
// still belongs to (see currentChannels), or "" for none.
func formatMessageLine(target, reader, channel string, msg messageEvent) string {
	var b strings.Builder
	if msg.ChannelClose != nil {
		return fmt.Sprintf("%s#%d ! %s", target, msg.Seq, msg.Text)
	}
	if msg.Gone != "" {
		if msg.Gone == goneExpired {
			fmt.Fprintf(&b, "%s#%d ! %s", target, msg.Seq, formatDepartureText(msg.Sender, msg.Gone, target))
			return b.String()
		}
		fmt.Fprintf(&b, "%s#%d ! %s", target, msg.Seq, msg.Text)
		return b.String()
	}
	// Chorus writes the line that ends a departure request; its sender only
	// names the agent the request was for.
	if msg.Departure != nil && msg.Departure.State == departureDropped {
		fmt.Fprintf(&b, "%s#%d ! %s", target, msg.Seq, msg.Text)
		return b.String()
	}
	if strings.HasPrefix(target, "#") {
		b.WriteString(target)
		b.WriteByte('#')
		b.WriteString(strconv.Itoa(msg.Seq))
		if msg.ReplyTo > 0 {
			b.WriteString("↩#")
			b.WriteString(strconv.Itoa(msg.ReplyTo))
		}
		b.WriteString(" @")
		b.WriteString(msg.Sender)
		if msg.Human {
			b.WriteString(" (human)")
		}
		b.WriteString(": ")
		writeReplyBody(&b, target, reader, msg)
		return b.String()
	}
	b.WriteByte('@')
	b.WriteString(msg.Sender)
	if msg.Human {
		b.WriteString(" (human)")
	}
	b.WriteString("->me#")
	b.WriteString(strconv.Itoa(msg.Seq))
	if msg.ReplyTo > 0 {
		b.WriteString("↩#")
		b.WriteString(strconv.Itoa(msg.ReplyTo))
	}
	if channel != "" {
		b.WriteString(" (")
		b.WriteString(channel)
		b.WriteByte(')')
	}
	b.WriteString(": ")
	writeReplyBody(&b, target, reader, msg)
	return b.String()
}

// writeReplyBody quotes the verified original only for its exact author. The
// escaped quote cannot add delivery lines, trigger mentions or join the answer.
func writeReplyBody(b *strings.Builder, target, reader string, msg messageEvent) {
	if reply := msg.Reply; reply.complete() && reply.Sender == reader {
		source := target
		if strings.HasPrefix(target, "@") {
			source = "@" + msg.Sender
		}
		fmt.Fprintf(b, "Original message %s#%d from @%s (quoted): %s\n  Answer: ",
			source, reply.Seq, reply.Sender, strconv.Quote(reply.Text))
	}
	b.WriteString(msg.Text)
}

// formatDepartureText returns the plain sentence stored as the text of a
// departure line: "api became unreachable" when handle stopped being
// reachable while staying subscribed, or "db left #arch" when handle left
// channel. The
// handle carries no "@" so the line never counts as a mention of the member
// it is about.
func formatDepartureText(handle, gone, channel string) string {
	if gone == goneLeft {
		return handle + " left " + channel
	}
	return handle + " became unreachable"
}

// formatSendOutput formats the acknowledgement for a sent message, followed by
// one line per addressed handle the message will not wake and by any unread
// messages drained during the same call:
//
//	sent #arch#14
//	! not reachable: @api (last seen 12m ago; saved for its next read)
//	! not present: @ops (left, last seen 2h ago)
//	! unknown handle: @alice (no record in this swarm)
//	--- unread ---
//	#arch#13 @qa: tests pass
//
// A direct message that belongs to a channel names it: "sent @api#4 (#arch)".
// A continuation follows when another deliverable message remains.
func formatSendOutput(target string, seq int, channel *channelAssociation, absent []string, unread unreadBatch) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sent %s#%d", target, seq)
	if channel != nil {
		fmt.Fprintf(&b, " (%s)", channel.Name)
	}
	for _, line := range absent {
		b.WriteByte('\n')
		b.WriteString(line)
	}
	if len(unread.lines) > 0 {
		b.WriteString("\n--- unread ---\n")
		b.WriteString(strings.Join(unread.lines, "\n"))
	}
	if unread.more {
		b.WriteByte('\n')
		b.WriteString(unreadContinuation)
	}
	return b.String()
}

// formatNotPresentLine tells a sender that handle, which its message
// addresses, is no longer registered in the swarm: it left, and age is the
// time since its leave. saved reports whether the handle kept a read
// position on the target, so the message is delivered if it returns.
func formatNotPresentLine(handle string, age time.Duration, saved bool) string {
	line := fmt.Sprintf("! not present: @%s (%s, last seen %s ago", handle, goneLeft, formatAge(age))
	if saved {
		line += "; saved for return"
	}
	return line + ")"
}

// formatNotReachableLine tells a sender that handle, which its message
// addresses, is a dormant agent: still registered, but not reachable since
// its last call age ago. saved reports whether handle reads the target, so
// its next read delivers the message: its own inbox, or a channel it is
// subscribed to.
func formatNotReachableLine(handle string, age time.Duration, saved bool) string {
	line := fmt.Sprintf("! not reachable: @%s (last seen %s ago", handle, formatAge(age))
	if saved {
		line += "; saved for its next read"
	}
	return line + ")"
}

// readingUnavailableLine reports a read failure without discarding a completed
// send or join. If the registration changed, only the current session can read.
func readingUnavailableLine(ctx context.Context, err error) string {
	if !errors.Is(err, errInvalidCallerState) && !errors.Is(err, context.Canceled) {
		recordReadFailure(ctx, err)
	}
	if errors.Is(err, errReadRegistrationChanged) {
		return "! reading unavailable. Read from the session currently registered for this handle."
	}
	return "! reading unavailable. Call read to retry."
}

// formatNotInChannelLine tells a sender that handle is present in the swarm
// but not subscribed to channel, so it never receives the channel's messages.
func formatNotInChannelLine(handle, channel string) string {
	return fmt.Sprintf("! not in %s: @%s (present in swarm, not subscribed)", channel, handle)
}

// formatSignalledNotReadingLine tells a sender that chorus watch signalled
// new messages to handle over two minutes ago and handle still has not read
// them. The message is saved and handle reads it on its next Chorus call.
func formatSignalledNotReadingLine(handle string) string {
	return fmt.Sprintf("! %s: @%s (saved for its next read)", notifiedUnreadText, handle)
}

// formatUnreachableLine tells a sender that handle had no watch at send time.
// The message is saved, and handle sees it on its next read.
func formatUnreachableLine(handle string) string {
	return fmt.Sprintf("! %s at send: @%s (saved for its next read)", cannotWakeText, handle)
}

// formatUnknownHandleLine tells a sender that the swarm holds no record of
// handle: a typo, a person's name, a handle that has not joined yet, or one
// that departed so long ago that the swarm forgot it.
func formatUnknownHandleLine(handle string) string {
	return fmt.Sprintf("! unknown handle: @%s (no record in this swarm)", handle)
}

// formatBacklog renders how many messages addressed to a member it has not
// read and how long ago the oldest was sent: "1 unread mention, 14m ago" or
// "3 unread mentions, oldest 2h ago".
func formatBacklog(now time.Time, backlog mentionBacklog) string {
	age := formatAge(now.Sub(time.UnixMilli(backlog.oldestMs)))
	if backlog.count == 1 {
		return fmt.Sprintf("1 unread mention, %s ago", age)
	}
	return fmt.Sprintf("%d unread mentions, oldest %s ago", backlog.count, age)
}

// formatAge renders an elapsed time in the single compact unit the dashboard
// uses: "42s" below a minute, "12m" below an hour, "8h" below a day, then "3d".
func formatAge(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// formatJoinHeader renders the first line of a channel's join summary:
// "joined #arch (head #18)", or "joined #arch (head #18, 8 unread)" when the
// agent kept a read position that is behind the head.
func formatJoinHeader(channel string, headSeq, unread int) string {
	if unread > 0 {
		return fmt.Sprintf("joined %s (head #%d, %d unread)", channel, headSeq, unread)
	}
	return fmt.Sprintf("joined %s (head #%d)", channel, headSeq)
}

// textResult wraps a plain-text wire string in the generated Goa TextResult
// union structure expected by ToolContent("content").
func textResult(text string) *genchorus.TextResult {
	return &genchorus.TextResult{
		Content: []*genchorus.TextBlock{
			{
				Content: genchorus.NewContentText(&genchorus.ContentBranchText{
					Text: text,
				}),
			},
		},
	}
}

// writeHandle writes one participant as agents see it in directory and member
// lines, from the declarations in snap: "@api (API Engineer)" for an agent,
// and "human @raphael (Reviewer)" for a person. The kind comes only from the
// declared model and is written outside the parentheses, so no role text can
// make an agent read as a person.
func writeHandle(b *strings.Builder, handle string, snap map[string]string) {
	if snap[modelMapKey(handle)] == humanModel {
		b.WriteString("human ")
	}
	b.WriteByte('@')
	b.WriteString(handle)
	if role := snap[roleMapKey(handle)]; role != "" {
		b.WriteString(" (")
		b.WriteString(role)
		b.WriteString(")")
	}
}

// formatReadOutput shows delivered messages and whether another read is needed.
// It returns "none" when the read found no messages to deliver.
func formatReadOutput(batch unreadBatch) string {
	if len(batch.lines) == 0 {
		if batch.more {
			return unreadContinuation
		}
		return "none"
	}
	messages := strings.Join(batch.lines, "\n")
	if batch.more {
		return messages + "\n" + unreadContinuation
	}
	return messages
}

// formatHandleList renders a sorted slice of agent handles as "@a, @b".
func formatHandleList(handles []string) string {
	slices.Sort(handles)
	prefixed := make([]string, len(handles))
	for i, h := range handles {
		prefixed[i] = "@" + h
	}
	return strings.Join(prefixed, ", ")
}

// formatAnnouncedLine renders one chorus watch signal line for target: how
// many messages this watch is announcing and, when only some of them address
// it, how many mention it. Signalling only announces; the agent reads the
// messages with its next read call.
func formatAnnouncedLine(target string, count, mentions int) string {
	if mentions > 0 && mentions < count {
		return fmt.Sprintf("%s: %d new, %d mentions you. Call read.", target, count, mentions)
	}
	return fmt.Sprintf("%s: %d new. Call read.", target, count)
}

// formatJoinOutput shows the channel context and delivers unread messages
// once. The separate pinned manifest always remains in the channel context.
func formatJoinOutput(channels string, backlog unreadBatch) string {
	var out []string
	if channels != "" {
		delivered := make(map[string]bool, len(backlog.lines))
		for _, line := range backlog.lines {
			delivered[line] = true
		}
		for _, line := range strings.Split(channels, "\n") {
			if !delivered[line] {
				out = append(out, line)
			}
		}
	}
	if len(backlog.lines) > 0 {
		out = append(out, "--- unread ---")
		out = append(out, backlog.lines...)
	}
	if backlog.more {
		out = append(out, unreadContinuation)
	}
	return strings.Join(out, "\n")
}

// formatTailLines decodes the active pinned manifest line (if any) and up to
// tail most recent formatted messages from events (deduplicating the pinned
// message when it falls within the tail window) along with the current head
// sequence number of the stream. Entries that cannot be decoded are passed
// over (see decodeStoredEntry) and counted in undecoded, so that one of them
// does not keep an agent from joining the channel.
func formatTailLines(
	ctx context.Context,
	target, agent string,
	tail int,
	rawHead string,
	rawPin string,
	events []streaming.SnapshotEvent,
) (lines []string, headSeq, undecoded int) {
	headSeq = parseSeq(rawHead)

	var pinMsg messageEvent
	hasPin := false
	if rawPin != "" {
		if err := json.Unmarshal([]byte(rawPin), &pinMsg); err == nil && pinMsg.Seq > 0 {
			hasPin = true
			if pinMsg.Seq > headSeq {
				headSeq = pinMsg.Seq
			}
		}
	}

	decoded := make([]messageEvent, 0, len(events))
	for _, ev := range events {
		msg, ok := decodeStoredEntry(ctx, ev, target)
		if !ok {
			undecoded++
			continue
		}
		decoded = append(decoded, msg)
		headSeq = max(headSeq, msg.Seq)
	}

	if hasPin {
		lines = append(lines, "pin "+formatMessageLine(target, agent, "", pinMsg))
	}
	if tail <= 0 || len(decoded) == 0 {
		return lines, headSeq, undecoded
	}
	if len(decoded) > tail {
		decoded = decoded[len(decoded)-tail:]
	}
	for _, msg := range decoded {
		if hasPin && msg.Seq == pinMsg.Seq {
			continue
		}
		lines = append(lines, formatMessageLine(target, agent, "", msg))
	}
	return lines, headSeq, undecoded
}
