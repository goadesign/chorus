// This file describes first-use names and discovery without a registration.
package design

import (
	. "goa.design/goa-ai/dsl"
	. "goa.design/goa/v3/dsl"
)

// agentNameTools exposes allocation separately from Join and allows a caller
// who only needs the directory to leave the roster unchanged.
func agentNameTools() {
	Method("allocate_agent_name", func() {
		Description("Reserve one readable agent name for a first Join. The result contains a name and the private claim that permits its first registration in the requested swarm.")
		Payload(func() {
			Attribute("swarm", String, "The swarm the new agent intends to join.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
			})
			Attribute("stem", String, "A short role in lowercase ASCII letters, such as reviewer. Use peer when there is no role yet.", func() {
				Pattern(`^[a-z]{1,12}$`)
				Default("peer")
			})
			Required("swarm")
		})
		Result(TextResult)
		Tool("allocate_agent_name", "Reserve a name before your first join when no name was assigned. Returns one JSON object with agent, name_claim, and expires_at. The reservation creates no participant or messages.", func() {
			ToolContent("content")
			DestructiveHint(false)
		})
		JSONRPC(func() {})
	})

	Method("swarm_directory", func() {
		Description("Read a swarm’s channels and participants without registering a caller or subscribing it to any channel.")
		Payload(func() {
			Attribute("swarm", String, "The swarm to inspect.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
			})
			Required("swarm")
		})
		Result(TextResult)
		Tool("swarm_directory", "List a swarm’s channels and participants without joining or changing a profile. Use who for your own subscriptions and inbox count.", func() {
			ToolContent("content")
			ReadOnlyHint(true)
			IdempotentHint(true)
		})
		JSONRPC(func() {})
	})
}
