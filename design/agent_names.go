// This file defines the local HTTP exchange used by the chorus rename command.
package design

import . "goa.design/goa/v3/dsl"

var _ = Service("agent_names", func() {
	Description("Change a registered agent's public name from the local command line.")
	Method("rename", func() {
		Description("Use a new name for a registered agent. Earlier names still reach the agent. The registration, subscriptions, messages and running watch keep their positions.")
		Payload(func() {
			Attribute("current", String, "The agent's current name.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Attribute("new_name", String, "The name the agent wants to use.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Attribute("thread_id", String, "Local conversation identifier, supplied by the CLI when its runtime has one.", func() {
				Pattern(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
			})
			Required("current", "new_name")
		})
		Result(func() {
			Attribute("name", String, "The agent's current name after the request.")
			Required("name")
		})
		Error("invalid_caller", ErrorResult, "The agent is not registered, the caller belongs to a different registration, or the current name changed.")
		Error("name_in_use", ErrorResult, "The requested name is reserved for someone else or Chorus still retains its history.")
		HTTP(func() {
			POST("/agent-names/rename")
			Header("thread_id:Chorus-Thread")
			Response(StatusOK)
			Response("invalid_caller", StatusConflict)
			Response("name_in_use", StatusConflict)
		})
	})
})
