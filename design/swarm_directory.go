// This file describes swarm discovery without a registration.
package design

import (
	. "goa.design/goa-ai/dsl"
	. "goa.design/goa/v3/dsl"
)

// swarmDirectoryTool lets a caller read the directory with no roster changes.
func swarmDirectoryTool() {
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
