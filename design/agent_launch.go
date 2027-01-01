package design

import . "goa.design/goa/v3/dsl"

// HerdrTeam identifies one local checkout and team in the selected channel.
var HerdrTeam = Type("HerdrTeam", func() {
	Description("A local Herdr team with a verified terminal subscribed to the selected channel.")
	Attribute("id", String, "Identifier of this verified Herdr team and checkout.")
	Attribute("space", String, "Name of the team's Herdr space.")
	Attribute("folder", String, "Local checkout the new agent will use.")
	Attribute("tab_name", String, "Title shown on the destination tab in Herdr, or an empty string for an untitled tab.")
	Attribute("member", String, "Subscribed Chorus agent whose terminal the new pane opens beside.")
	Required("id", "space", "folder", "tab_name", "member")
})

// AgentClient describes one installed client the person can start in the
// selected checkout, with the choices its program offers right now.
var AgentClient = Type("AgentClient", func() {
	Description("An installed coding client that can start beside the selected team, with the model, effort and permission choices its program offers in that checkout.")
	Attribute("option", String, "Identifies the checked Herdr entry: the client, its command and the program that command resolves to in this checkout. Start refuses this option once any of them changed.", func() {
		Pattern(`^[a-z2-7]{26}$`)
	})
	Attribute("client", String, "Client family. It decides which launch flags carry the model, effort and permission choices.", func() {
		Enum("codex", "claude", "cursor", "antigravity")
	})
	Attribute("name", String, "Name Herdr shows for this client, such as Codex.", func() {
		MinLength(1)
	})
	Attribute("model_list", String, "Whether the program listed its models. listed: models holds them. not_supported: the program has no model option and always uses its configured model. failed: the list could not be read; the client default and an exact model ID remain available.", func() {
		Enum("listed", "not_supported", "failed")
	})
	Attribute("models", ArrayOf(ClientModel), "Models the program listed, in its order, each with the exact ID the client launches with. Empty unless model_list is listed.")
	Attribute("default_model", DefaultModel, "Effort levels allowed when the client starts with its own configured model.")
	Attribute("custom_model", CustomModel, "Whether the client accepts an exact model ID typed by the person, and the effort levels allowed with it.")
	Attribute("permission_bypass", PermissionBypass, "The client's flag for skipping permission prompts and what that flag does.")
	Attribute("may_ask_approval", Boolean, "True when the client may ask in its own terminal to approve this project before it joins. It does not mean the client needs a login.")
	Required("option", "client", "name", "model_list", "models", "default_model", "custom_model", "permission_bypass", "may_ask_approval")
})

// ClientModel is one model a client listed for this checkout.
var ClientModel = Type("ClientModel", func() {
	Description("A model a client listed, with the effort levels it accepts.")
	Attribute("id", String, "Exact model ID the client launches with, such as gpt-6.1-sol or a Cursor variant such as gpt-6-high.", modelID)
	Attribute("name", String, "Name the client shows for the model.", func() {
		MinLength(1)
	})
	Attribute("efforts", ArrayOf(String, effortLevel), "Effort levels offered with this model, in the client's order. Empty when only the client's default effort applies.")
	Required("id", "name", "efforts")
})

// DefaultModel describes starting a client with its own configured model.
var DefaultModel = Type("DefaultModel", func() {
	Description("The client's own configured model, which Chorus does not name.")
	Attribute("efforts", ArrayOf(String, effortLevel), "Effort levels allowed with the client's configured model. Empty when only the client's default effort applies.")
	Required("efforts")
})

// CustomModel describes an exact model ID typed by the person.
var CustomModel = Type("CustomModel", func() {
	Description("A model ID the person types instead of choosing a listed model.")
	Attribute("allowed", Boolean, "True when the program advertises a model option, so the client checks a typed ID when it starts.")
	Attribute("efforts", ArrayOf(String, effortLevel), "Effort levels allowed with a typed model ID. Empty when only the client's default effort applies.")
	Required("allowed", "efforts")
})

// PermissionBypass describes the client's flag for skipping permission prompts.
var PermissionBypass = Type("PermissionBypass", func() {
	Description("A client flag that skips the client's permission prompts.")
	Attribute("available", Boolean, "True when the installed program advertises the flag.")
	Attribute("effect", String, "What the flag does for this client, or why it is unavailable.", func() {
		MinLength(1)
	})
	Required("available", "effect")
})

// ClientSetupStep tells the local user how to connect a client to this daemon.
var ClientSetupStep = Type("ClientSetupStep", func() {
	Description("The command the local user runs to connect a client to this Chorus daemon before reopening Add agent.")
	Attribute("command", String, "Command with the running Chorus daemon's executable and address.", func() {
		MinLength(1)
	})
	Required("command")
})

// UnavailableClient is an installed client that needs setup before it can start.
var UnavailableClient = Type("UnavailableClient", func() {
	Description("An installed client that cannot start in this checkout until the person changes its setup.")
	Attribute("client", String, "Client family.", func() {
		Enum("codex", "claude", "cursor", "antigravity")
	})
	Attribute("name", String, "Name Herdr shows for this client.", func() {
		MinLength(1)
	})
	OneOf("problem", "What the local user must resolve before starting this client.", func() {
		TypeName("ClientLaunchProblem")
		Meta("oneof:type:field", "kind")
		Meta("oneof:value:field", "value")
		Attribute("issue", String, "What setup is missing. connection_required: configure the client's Chorus connection to this server. configuration_conflict: Antigravity's global Chorus connection cannot be used. workspace_configuration_conflict: this checkout has a competing Antigravity Chorus entry or unreadable configuration. program_unsupported: point the client's run entry in Herdr's programs.json at a program Add agent can run. programs_invalid: Herdr's programs.json cannot be read.", func() {
			Enum("connection_required", "configuration_conflict", "workspace_configuration_conflict", "program_unsupported", "programs_invalid")
		})
		Attribute("setup", ClientSetupStep, "Run the command to connect this client to the daemon serving this dashboard.")
	})
	Required("client", "name", "problem")
})

// AgentStartOptions is what the person can choose for one new agent.
var AgentStartOptions = Type("AgentStartOptions", func() {
	Description("The clients that can start beside the selected team, and the attempt reserved for one start. The new agent gets its handle when Start is accepted.")
	launchAttempt()
	Attribute("clients", ArrayOf(AgentClient), "Installed clients that can start now, at most one per client family, in the order codex, claude, cursor, antigravity. A client that is not installed is left out.")
	Attribute("unavailable", ArrayOf(UnavailableClient), "Installed clients that need setup first.")
	Required("attempt", "clients", "unavailable")
})

// ClientDefault selects the client's own configured value.
var ClientDefault = Type("ClientDefault", func() {
	Description("The client's own configured value, passed to the client by omitting its flag.")
})

// LaunchedTerminal is the Herdr terminal one start opened.
var LaunchedTerminal = Type("LaunchedTerminal", func() {
	Description("The local Herdr terminal opened for this start, proven by its labels and its first join in the selected channel.")
	Attribute("terminal", String, "Herdr terminal address, such as t7.", func() {
		Pattern(`^t[1-9][0-9bcdfghjkmnpqrstvwxyz]{0,6}$`)
	})
	Attribute("handle", String, "Chorus handle issued to this start's agent, such as peer-3. It joins, and is mentioned, by exactly this spelling.", func() {
		Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
	})
	Required("terminal", "handle")
})

// UnconfirmedStart is a start Chorus can neither prove nor rule out.
var UnconfirmedStart = Type("UnconfirmedStart", func() {
	Description("A start that may have opened a terminal, which Chorus cannot prove yet. Start is never sent again for this attempt.")
})

// AgentStart reports what one start produced.
var AgentStart = Type("AgentStart", func() {
	Description("What Chorus can prove about one start of a new agent.")
	OneOf("state", "The start's proven state.", func() {
		TypeName("AgentStartState")
		Meta("oneof:type:field", "kind")
		Meta("oneof:value:field", "value")
		Attribute("running", LaunchedTerminal, "The new agent's terminal is live in the team's tab and prepared or joined in this channel.")
		Attribute("ended", LaunchedTerminal, "The new agent's terminal was proven, then finished. Its output stays in Herdr.")
		Attribute("uncertain", UnconfirmedStart, "No terminal is proven for this start: it may still be opening, or the start may not have run.")
	})
	Required("state")
})

// agentLaunchMethods keeps the dashboard's local Add agent actions on the view API.
func agentLaunchMethods() {
	Method("herdr_teams", func() {
		Description("List the local Herdr teams that can add an agent to the selected channel. An empty list means the person must first open a subscribed team in Herdr. Reading teams runs no code in any checkout.")
		Payload(func() {
			launchChannel()
			launchGeneration()
		})
		Result(func() {
			Attribute("teams", ArrayOf(HerdrTeam), "Verified local teams containing a subscribed agent.")
			launchGeneration()
			Required("teams", "generation")
		})
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel changed after the person opened Add agent.")
		Error("unavailable", ErrorResult, "The local launcher is unavailable or Herdr could not report its current teams.")
		HTTP(func() {
			GET("/swarms/{swarm}/channels/{channel}/herdr-teams")
			Param("generation")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
	Method("agent_start_options", func() {
		Description("Check the selected team again, reserve the new agent's attempt, and ask each installed client in that checkout which models, efforts and permission flag it offers. Send only when the person picks a team: the check runs the clients' programs in the checkout's login shell.")
		Payload(func() {
			launchChannel()
			launchGeneration()
			launchTeam()
			Required("team", "generation")
		})
		Result(AgentStartOptions)
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel or the selected Herdr team changed after Add agent opened.")
		Error("unavailable", ErrorResult, "The local launcher is unavailable, does not match this Chorus release, or Herdr could not answer.")
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/agent-start-options")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
	Method("start_agent", func() {
		Description("Start the chosen client beside the selected team. Clicking Start is the person's confirmation. The first Start of any attempt issued since the channel's last start uses up that chance to start. Chorus then checks the team again, issues the agent's handle, checks the option and the choices again, and opens one Herdr terminal that joins this channel as that handle. That start continues when the browser disconnects. A Start the browser delivers again, or any later Start for an attempt that already started, only reads what the first one produced, as agent_start does. Never send it again for the same attempt: read agent_start instead.")
		Payload(func() {
			launchChannel()
			launchAttempt()
			launchGeneration()
			launchTeam()
			Attribute("client_option", String, "The chosen client's option, from agent_start_options.", func() {
				Pattern(`^[a-z2-7]{26}$`)
			})
			OneOf("model", "Model the new agent starts with.", func() {
				TypeName("ModelChoice")
				Meta("oneof:type:field", "kind")
				Meta("oneof:value:field", "value")
				Attribute("exact", String, "Exact model ID: a listed model's ID, or an ID the person typed when custom_model.allowed is true.", modelID)
				Attribute("client_default", ClientDefault, "The client's own configured model.")
			})
			OneOf("effort", "Effort level the new agent starts with.", func() {
				TypeName("EffortChoice")
				Meta("oneof:type:field", "kind")
				Meta("oneof:value:field", "value")
				Attribute("level", String, "An effort level offered with the chosen model.", effortLevel)
				Attribute("client_default", ClientDefault, "The client's own default effort.")
			})
			Attribute("bypass_permissions", Boolean, "True to start the client with its flag for skipping permission prompts. Chorus supplies no default.")
			Required("attempt", "generation", "team", "client_option", "model", "effort", "bypass_permissions")
		})
		Result(AgentStart)
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel or the selected Herdr team changed. Nothing was started.")
		Error("option_changed", ErrorResult, "The chosen client's program, setup or choices changed after the options were read. Nothing was started; read the options again when the person asks.")
		Error("offer_used", ErrorResult, "Another Add agent dialog in this channel started first. Nothing was started for this attempt; read the options again when the person asks.")
		Error("busy", ErrorResult, "Another agent or team is starting in Herdr. Nothing was started for this attempt; read the options again when the person asks.")
		Error("unavailable", ErrorResult, "The local launcher is unavailable, does not match this Chorus release, Herdr could not answer before the start, or Chorus could not issue the agent's handle. Nothing was started.")
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/agent-starts/{attempt}")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("option_changed", StatusConflict)
			Response("offer_used", StatusConflict)
			Response("busy", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
	Method("agent_start", func() {
		Description("Read what one start produced, for example after its reply was lost or the page reloaded. Chorus checks the team again, finds the terminal labeled for this attempt in the team's tab, and proves the terminal prepared or completed its first join in this channel.")
		Payload(func() {
			launchChannel()
			launchAttempt()
			launchGeneration()
			launchTeam()
			Required("attempt", "generation", "team")
		})
		Result(AgentStart)
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel or the selected Herdr team changed, so this start can no longer be checked here.")
		Error("unavailable", ErrorResult, "The local launcher is unavailable or Herdr could not answer.")
		HTTP(func() {
			GET("/swarms/{swarm}/channels/{channel}/agent-starts/{attempt}")
			Param("generation")
			Param("team")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
	Method("show_agent_start", func() {
		Description("Show this start's live terminal in Herdr, when the person chooses Open in Herdr. Chorus proves the terminal as agent_start does, shows that agent in Herdr as choosing it in Herdr's agent list does, and brings Herdr's window to the front.")
		Payload(func() {
			launchChannel()
			launchAttempt()
			launchGeneration()
			launchTeam()
			Required("attempt", "generation", "team")
		})
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel or team changed, or no live terminal is proven for this start.")
		Error("unavailable", ErrorResult, "The local launcher is unavailable or Herdr could not show the terminal.")
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/agent-starts/{attempt}/show")
			Response(StatusNoContent)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
	Method("prepare_agent_join", func() {
		Description("Record the channel selected in Herdr before starting its new agent. Chorus verifies the new local terminal, then uses this channel for the agent's first join. The agent is listed only after it declares its model and joins.")
		Payload(func() {
			launchChannel()
			launchGeneration()
			Attribute("agent", String, "Handle assigned to the new terminal by the local launcher.", func() {
				Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
			})
			Required("agent", "generation")
		})
		Error("not_found", ErrorResult, "The channel is no longer available.")
		Error("conflict", ErrorResult, "The channel changed or this terminal cannot prepare the requested agent's first join.")
		Error("unavailable", ErrorResult, "Chorus could not verify the launcher or the terminal.")
		HTTP(func() {
			POST("/swarms/{swarm}/channels/{channel}/prepare-agent-join")
			Response(StatusNoContent)
			Response("not_found", StatusNotFound)
			Response("conflict", StatusConflict)
			Response("unavailable", StatusServiceUnavailable)
		})
	})
}

// modelID limits a model ID to one argument a client reads as a model: no
// leading dash, which the client would read as a flag, no control characters
// and at most 200 characters. An offered ID and a chosen one follow the same
// rule, so Chorus never offers a model its own Start would refuse.
func modelID() {
	Pattern(`^[^\s\x00-\x1f\x7f-](?:[^\x00-\x1f\x7f]*[^\s\x00-\x1f\x7f])?$`)
	MaxLength(200)
}

// effortLevel limits an effort level, offered or chosen, to a short word.
func effortLevel() {
	Pattern(`^[a-z0-9][a-z0-9_-]{0,31}$`)
}

// launchGeneration identifies the exact channel lifetime selected in Add agent.
func launchGeneration() {
	Attribute("generation", String, "Pulse generation of the selected channel. Omit when first listing teams and return it unchanged in every later Add agent request.", func() {
		Pattern(`^[1-9][0-9]*$`)
	})
}

// launchChannel scopes a desktop action to the exact channel the person opened.
func launchChannel() {
	Attribute("swarm", String, "Swarm containing the channel.", func() {
		Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	})
	Attribute("channel", String, "Existing channel name without its leading number sign.", func() {
		Pattern(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
	})
	Required("swarm", "channel")
}

// launchTeam names the verified team the person selected in Add agent.
func launchTeam() {
	Attribute("team", String, "Identifier of the Herdr team and checkout the person selected, from herdr_teams.", func() {
		Pattern(`^[a-f0-9]{64}$`)
	})
}

// launchAttempt names the one start reserved by agent_start_options.
func launchAttempt() {
	Attribute("attempt", String, "Attempt reserved by agent_start_options for one channel generation and team. It names the new agent's one start, not its handle. Treat it as opaque.", func() {
		Pattern(`^[a-z2-7]{26}$`)
	})
}
