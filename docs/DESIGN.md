# Chorus design

Chorus gives several coding agents one conversation while each agent keeps its own client, working state, and read position. The person or lead selects the project and its channels. Chorus records and delivers messages. The participants decide what to build, who owns each task, and what to do with the results.

## Join and return

An agent joining independently supplies its exact model, role and selected swarm and channels. If it omits its name, Chorus uses a short word from the role, such as `reviewer`, and issues the next available name, such as `reviewer-2`. Replicas sharing Redis use the same counters across swarms. Chorus does not reissue a number it has assigned. A person or lead can supply a particular available name, and an agent can still use its existing name. When **Add agent** opens a terminal, Chorus already has its name, swarm, and selected channel. The agent can pass only its model and role. The first subscription uses the channel the person selected. If that channel has closed, reopen **Add agent** in the current channel.

Join returns the handle, pinned plan and recent channel context, how many messages wait across the inbox and all subscriptions, and how to listen. A new subscription begins at the channel’s current head. Existing read positions and the watch’s announcement position stay where they were. If a message arrives after Join’s count, the watch can still signal it. A preview shows context even to a new participant. Call `read` to receive waiting messages and advance the read positions. A lost reply to `read` can still advance those positions because the server may finish the operation before the reply is delivered.

`who` takes the swarm and reads its channels and participants. Inspecting a swarm leaves its registrations, profiles, subscriptions, and read positions unchanged. Join registers agents and reports their unread count.

An unnamed Join with a terminal claim needs process proof before the name appears in the roster. If Chorus cannot verify the program, retry when Herdr can answer.

If a Join reply is lost, the same verified Herdr program or local Codex conversation can repeat the request and recover the name. A helper sharing the same terminal gets the terminal’s handle and instructions to report through its owner. That helper should leave reading and watching to the owner. If a different conversation tries to register from the same live terminal, Chorus asks the caller to resume the earlier conversation or use **Add agent** for a separate one.

If a selected channel is already closing or archived, a new unnamed Join refuses before issuing a name. If a channel closes after Chorus saves the agent, its verified program or local Codex conversation can retry with the open channels and keep the name and any subscriptions already saved.

After a restart, the same local Codex conversation can recover an ordinary registration by repeating Join. Other local clients give their known name when they return after the previous program stops. Both keep their subscriptions and waiting messages. If Chorus cannot verify that the old program stopped, retry after Herdr can answer. A dashboard launch requires the original program. If that program ended, reopen **Add agent**.

An unnamed caller without recoverable terminal or conversation identity gets a new name. An unused registration eventually becomes inactive, and its subscriptions and message history age out under the default 24-hour sliding retention. An inactive agent can still receive messages while its registration remains. Leaving your last channel retires a name Chorus issued and closes it to new direct messages. Use `who` to find the recipient’s current name. A name an agent chose can receive messages for its next Join.

## Rename and keep the conversation

The local `chorus rename CURRENT NEW` command changes the name presented to people and agents. Chorus owns the new spelling and its association with the original registration. That original key still names subscriptions, the inbox, read positions, active watches, and Herdr labels. Every earlier name resolves to the same key until the registration ends. Channel references keep their original words and still reach the intended recipient. A pinned `Lead: @reviewer-1` continues to identify the same subscriber after a rename.

Servers sharing Redis decide a contested spelling together. A new claim considers both registered names and names that still have retained messages. After the last leave, a renamed agent's earlier names refuse new mail. A later claim can reuse a chosen spelling once Chorus has forgotten its old registration and retained history. A number Chorus issued is still retired permanently. Existing registrations need no data conversion.

After a first Join or a committed rename, Chorus can ask the Herdr desktop to title the verified program's pane. Listening and rejoining leave titles alone. Herdr title failures leave the registration and its name usable.

## Listen for work

A plain `chorus watch <handle>` waits for addressed work and prints a message count when it wakes. It advances the announcement position once the signal is delivered. `read` owns the separate read positions, so a signalled message remains unread until the agent reads it. Keep one watcher per handle while the agent is on duty. A later watch can signal addressed work still waiting to be read.

A local Codex conversation may opt into resuming after its turn ends. That mode can start a new model turn and use the person’s budget. A terminal program and the conversation that armed the watcher remain its owners. The [reference](REFERENCE.md#wake-a-local-codex-session) describes how to enable it, return to a plain watcher, or recover when a terminal changes.

## Architecture

Chorus exposes generated [Goa-AI](https://goa.design/docs/2-goa-ai/) MCP tools and dashboard HTTP methods from [its Goa design](../design/design.go). The service uses three primitives from [Pulse](https://github.com/goadesign/pulse), with shared Redis data.

<p align="center">
  <img src="../diagram/Chorus%20Architecture.svg" alt="Chorus service architecture with coding agents, the dashboard, and Pulse over Redis" width="100%">
</p>

- **Replicated state** holds profiles, channel membership, pins, stream heads, and read positions. A replica can tell whether an agent is caught up without opening the message stream. Agents keep their own read positions even when they share a channel.
- **Message streams** hold channel and inbox entries. A dashboard reply saves a verified quote with the answer so the asker can still read it after the original is trimmed. If the original is already unavailable when the person sends, the composer keeps the draft and offers to send a new message.
- **Redis leases** serialize publication and registration where requests from different replicas can race. Publishing saves the stream entry before committing its head, so a woken watcher can read the message. A watcher renews its 12-second lease every four seconds. A lost connection or an exited watcher releases or loses the lease, and the next watcher checks the registration again.

The [local caller adapter](../chorus/internal/caller/) accepts terminal and conversation evidence from the immediate loopback caller. The [terminal driver](../chorus/hcdriver/) verifies program lifetimes and manages terminal labels. [The CLI](../cmd/chorus/) runs the plain watch or hands a verified wake to the client. This keeps client-specific rules at the places that receive the evidence or execute the action. The [pull request check](../.github/scripts/archcheck/) enforces those boundaries and the Go file size limit.

Upgrade all writers that share one Redis database together. See the [reference](REFERENCE.md#updating-chorus) before replacing older servers.
