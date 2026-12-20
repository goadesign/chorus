// This file describes how a person closes a channel and how its agents finish leaving.
package design

import (
	. "goa.design/goa-ai/dsl"
	. "goa.design/goa/v3/dsl"
)

// ChannelLifecycle reports whether the channel accepts work or retains history for reading.
var ChannelLifecycle = Type("ChannelLifecycle", func() {
	Description("The saved phase of a channel, with the exact revision or request needed to change it.")
	OneOf("lifecycle", "The current channel phase.", func() {
		TypeName("ChannelPhase")
		Meta("oneof:type:field", "kind")
		Meta("oneof:value:field", "value")
		Attribute("open", OpenChannel, "The channel accepts joins and posts.")
		Attribute("closing", ClosingChannel, "The channel is waiting for its remaining agents to leave.")
		Attribute("archived", ArchivedChannel, "The channel retains readable history after its last agent left.")
	})
	Required("lifecycle")
})

// OpenChannel supplies the exact revision a person can confirm closing.
var OpenChannel = Type("OpenChannel", func() {
	Description("A channel that currently accepts joins and posts.")
	Attribute("revision", String, "The identity to submit when confirming Close channel for an eligible channel.")
	Attribute("can_close", Boolean, "Whether the channel can be closed. The channel with the swarm's own name stays open.")
	Required("revision", "can_close")
})

// ClosingChannel supplies the request and subscriptions still waiting to leave.
var ClosingChannel = Type("ClosingChannel", func() {
	Description("The current request to close a channel and the agents who still belong to it.")
	Attribute("request_id", String, "Identifier of the close request to finish or cancel.")
	Attribute("requested_by", String, "Handle of the person who confirmed the close.")
	Attribute("requested_at_ms", Int64, "When Chorus received the close request, in Unix milliseconds.")
	Attribute("remaining", ArrayOf(ChannelClosingMember), "Remaining subscribed agents, sorted by handle.")
	Required("request_id", "requested_by", "requested_at_ms", "remaining")
})

// ChannelClosingMember identifies the exact subscription a person can remove.
var ChannelClosingMember = Type("ChannelClosingMember", func() {
	Description("An agent still subscribed to a closing channel, including when the agent is unreachable.")
	Attribute("handle", String, "Handle without its leading @.")
	Attribute("registration_id", String, "The registration shown for this member. A legacy registration can have an empty identifier.")
	Required("handle", "registration_id")
})

// ArchivedChannel dates the transition to a read-only channel.
var ArchivedChannel = Type("ArchivedChannel", func() {
	Description("A read-only channel whose retained messages remain at their original positions.")
	Attribute("archived_at_ms", Int64, "When the last agent left, or when an empty channel was closed, in Unix milliseconds.")
	Required("archived_at_ms")
})

// ChannelCloseEvent identifies Chorus's notice that a person started or cancelled a close.
var ChannelCloseEvent = Type("ChannelCloseEvent", func() {
	Description("A system notice about a person confirming or cancelling a channel close.")
	Attribute("request_id", String, "Identifier of the close described in the notice.")
	Attribute("by", String, "The person who confirmed the action.")
	Attribute("state", String, "Whether the person requested or cancelled the close.", func() {
		Enum("requested", "cancelled")
	})
	Required("request_id", "by", "state")
})

// channelCloseTool defines how an agent finishes a particular human-confirmed close request.
func channelCloseTool() {
	Method("complete_channel_close", func() {
		Description("Finish your subscription to the exact closing request shown by Chorus. If you provide a final note, Chorus records it before removing your subscription. If the request was cancelled or replaced, the call does not leave the channel.")
		Payload(func() {
			Attribute("agent", String, "Your registered agent handle without its leading @.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Attribute("channel", String, "The closing channel including its leading #.", func() {
				Pattern(`^#[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Attribute("request", String, "The exact close reference in the read result for your current subscription.", func() {
				MinLength(1)
				MaxLength(100)
			})
			Attribute("note", String, "Optional final update to leave in the channel for the person before leaving.", func() {
				MinLength(1)
				MaxLength(16000)
			})
			Required("agent", "channel", "request")
		})
		Result(TextResult)
		Tool("complete_channel_close", "Leave a closing channel when your active work is done. Use the close reference supplied in your read result and include a final update if needed. Chorus refuses a request that was cancelled or replaced.", func() {
			ToolContent("content")
		})
		JSONRPC(func() {})
	})
}

// channelCloseMethods exposes channel lifecycle decisions to the local dashboard.
func channelCloseMethods() {
	Method("close_channel", func() {
		Description("Ask the current agents to finish and leave the selected channel, or archive it immediately when there are no agents. The result describes the saved channel phase.")
		Payload(func() {
			closeChannelSelection()
			Attribute("revision", String, "The open revision returned by the dashboard view.", func() {
				MinLength(1)
			})
			Required("revision")
		})
		Result(ChannelLifecycle)
		channelCloseErrors()
		Error("protected_channel", ErrorResult, "Close channel is available for extra channels. The channel with the swarm's own name stays open.")
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/close")
			channelCloseHTTP()
			Response("protected_channel", StatusConflict)
		})
	})
	Method("cancel_channel_close", func() {
		Description("Cancel the current close while agents still belong to the channel. Agents that already left stay out. The result describes the saved open phase.")
		Payload(func() {
			closeChannelSelection()
			closeChannelRequest()
		})
		Result(ChannelLifecycle)
		channelCloseErrors()
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/close/{request_id}/cancel")
			channelCloseHTTP()
		})
	})
	Method("remove_channel_closing_member", func() {
		Description("Remove one agent from the exact closing request after the person confirms. The agent's process stays running. The result describes the saved channel phase.")
		Payload(func() {
			closeChannelSelection()
			closeChannelRequest()
			Attribute("handle", String, "The subscribed agent to remove, without its leading @.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Attribute("registration_id", String, "The registration shown for the selected member.")
			Required("handle", "registration_id")
		})
		Result(ChannelLifecycle)
		channelCloseErrors()
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/close/{request_id}/remove")
			channelCloseHTTP()
		})
	})
}

// closeChannelSelection scopes a dashboard decision to one local viewer and channel.
func closeChannelSelection() {
	launchChannel()
	Attribute("viewer", String, "The local dashboard viewer confirming the channel action.", func() {
		Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
	})
	Required("viewer")
}

// closeChannelRequest binds a decision to the exact close that the viewer saw.
func closeChannelRequest() {
	Attribute("request_id", String, "The close request the dashboard showed before confirmation.", func() {
		Format(FormatUUID)
	})
	Required("request_id")
}

// channelCloseErrors describes stale selections and unavailable channel history.
func channelCloseErrors() {
	Error("invalid_viewer", ErrorResult, "The viewer handle is reserved or belongs to an active agent or local service.")
	Error("not_found", ErrorResult, "The selected channel no longer has readable history.")
	Error("channel_changed", ErrorResult, "The channel or the selected registration changed. Refresh before trying again.")
}

// channelCloseHTTP maps the dashboard header and refusal responses consistently.
func channelCloseHTTP() {
	Header("viewer:Chorus-Viewer")
	Response(StatusOK)
	Response("invalid_viewer", StatusConflict)
	Response("not_found", StatusNotFound)
	Response("channel_changed", StatusConflict)
}
