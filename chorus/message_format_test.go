package chorus

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDeclaredLead verifies which pin texts declare a channel's lead: only a
// text that starts with "Lead: @" and a whole valid handle.
func TestDeclaredLead(t *testing.T) {
	cases := []struct {
		name, text, lead string
	}{
		{"board header", "Lead: @release-lead | Goal: passkeys", "release-lead"},
		{"declaration only", "Lead: @api", "api"},
		{"punctuation ends the handle", "Lead: @api-2. Goal: passkeys", "api-2"},
		{"newline ends the handle", "Lead: @qa\nGoal: passkeys", "qa"},
		{"longest handle", "Lead: @" + strings.Repeat("a", 32), strings.Repeat("a", 32)},
		{"handle too long", "Lead: @" + strings.Repeat("a", 33), ""},
		{"later in the text", "Goal: passkeys | Lead: @api", ""},
		{"leading space", " Lead: @api", ""},
		{"Markdown emphasis", "**Lead: @api**", ""},
		{"other letter case", "lead: @api", ""},
		{"no space after the colon", "Lead:@api", ""},
		{"no handle", "Lead: @", ""},
		{"handle starts with a hyphen", "Lead: @-api", ""},
		{"role heading", "**Lead · release-lead** | Goal", ""},
		{"everyone", "Lead: @all | Goal: passkeys", ""},
		{"everyone in capitals", "Lead: @ALL", ""},
		{"handle starting with all", "Lead: @alla | Goal", "alla"},
		{"no pin text", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lead, ok := declaredLead(tc.text)
			assert.Equal(t, tc.lead, lead)
			assert.Equal(t, tc.lead != "", ok)
		})
	}
}

// TestMessageWakes verifies whose wake records publishing a channel message
// raises: what a send records, and what a later publication restores for a
// message whose own publication was cut short. A mention of everyone raises
// the record shared by every member; the sender still never receives its own
// post (see wakeReader.wokenBy). Chorus's notices about closing a channel
// wake everyone, and the final notes and removal notices written as a channel
// closes wake nobody, whatever their text mentions.
func TestMessageWakes(t *testing.T) {
	cases := []struct {
		name string
		msg  messageEvent
		want []string
	}{
		{"mentions and the reply's author, not the sender",
			messageEvent{Sender: "arch", Text: "@obs @arch look", ReplyToSender: "Lead"}, []string{"obs", "lead"}},
		{"a mention of everyone advances the shared record, never a wake of the sender",
			messageEvent{Sender: "arch", Text: "@all look"}, []string{"all"}},
		{"closing notice", messageEvent{
			Sender: "owner", Text: "@owner started closing #daily.",
			ChannelClose: &channelCloseLine{RequestID: "r1", By: "owner", State: "requested"},
		}, []string{"all"}},
		{"removal notice", messageEvent{
			Sender: "api", Text: "@owner removed @api from #daily.", Gone: goneLeft, CloseRemoval: "c1",
		}, nil},
		{"final note", messageEvent{Sender: "api", Text: "@lead the handoff is in PR 5", CloseRemoval: "c1"}, nil},
		{"departure line", messageEvent{
			Sender: "api", Text: "api became unreachable", Gone: goneExpired, Woke: []string{"lead", "qa"},
		}, []string{"lead", "qa"}},
		{"departure line woke a member named like the one it is about", messageEvent{
			Sender: "API", Text: "API became unreachable", Gone: goneExpired, Woke: []string{"api", "lead"},
		}, []string{"api", "lead"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.msg.wakes())
		})
	}
}
