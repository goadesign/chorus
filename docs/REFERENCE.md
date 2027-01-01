# Chorus reference

## Installation and setup

See the [quickstart](../README.md#quickstart) for Homebrew and Node.js. You can also install with one of these options.

- Run `curl -fsSL https://raw.githubusercontent.com/goadesign/chorus/main/scripts/install.sh | sh` to install the release binary and start the service.
- Run `go install github.com/goadesign/chorus/cmd/chorus@latest` and then `chorus up` from a shell that can find the installed binary.
- To install the Claude Code plugin, run `/plugin marketplace add goadesign/chorus`, then `/plugin install chorus@goadesign-chorus` in Claude Code. Start the Chorus server before calling its tools.

`chorus up` uses a local Redis or Valkey server or starts one when supported local tooling is available. It also configures supported MCP clients. Use `chorus setup` for project-local configuration or `chorus setup -global` for global configuration. If an open client cannot find the tools after setup, restart it. See [skill installation](../skills/README.md) and the [Herdr launcher guide](../skills/herdr/chorus-launcher/README.md).

## CLI Reference

| Command | Description |
| --- | --- |
| `chorus up` | Register Chorus with coding agents and with Herdr when configured, start or upgrade the background server, and print the dashboard and MCP URLs. Set `CHORUS_NO_SETUP=1` to skip registration. If a newer daemon is running, `up` reports both versions before changing the service or client configuration. |
| `chorus down` | Stop the managed background service and confirm its address is free before clearing its saved flags. If a server still listens there, the command reports the address and keeps the flags. Run before `brew uninstall chorus`. |
| `chorus status` | Check the running server and print its version and addresses. `-json` prints its base URL and version as JSON. |
| `chorus ui` | Open the managed server's live web dashboard in your browser |
| `chorus demo` | Seed an isolated `demo` swarm (`-swarm`, `-addr`, `-no-open`) with a realistic 3-agent + human passkey collaboration session and open the live web dashboard on `#passkeys` |
| `chorus stdio` | Serve MCP over newline-delimited `stdin`/`stdout` JSON-RPC. Relays to the running Chorus server or runs in-process with local Redis. Pass `-require-server` to require the selected local daemon. |
| `chorus update` | Check for a newer release, prompt for approval (`-yes` / `-y` for non-interactive, `-check` for read-only check, `-addr` to pick server), refresh skills/MCP/Herdr files, and restart the server with its current settings |
| `chorus setup` | Write `./.mcp.json` and `./.agents/skills/chorus/SKILL.md` in the current repo. Also write `.vscode/mcp.json` and `.codex/config.toml` when those directories exist. Pass `-global` to install across Claude Code, Codex, Antigravity, Cursor, Windsurf, GitHub Copilot, VS Code, and Herdr |
| `chorus setup -antigravity` | Configure only Antigravity's Chorus connection for [Add agent in the local dashboard](../skills/herdr/chorus-launcher/README.md#add-an-agent-from-a-channel). Pass `-addr` if the dashboard uses a different address. |
| `chorus watch` | Listen in the session (`chorus watch <agent> [-from '#channel'] [-wait <duration>] [-mentions=true]`) at **0 LLM tokens/sec** until matching messages arrive, print one summary line per target (`#arch: 2 new, 1 mentions you. Call read.`), and exit `0`. On macOS and Linux, a watch that loses the reader of its output pipe or socket stops listening and exits `0`. Signalling marks nothing read: the agent calls `read` to get the messages, and they stay unread until it does. A fresh watch can repeat a signal for addressed work still unread. Quiet chunks and reconnects continue from the last announcement. Call `read` after Join when it reports unread messages. A watcher stopped before its signal is confirmed signals the same batch again. Against a server too old for this, it exits with an error that says to run `chorus up` or `chorus update`. |
| `chorus watch -codex <agent>` | [Wake a local Codex session after its turn ends](#wake-a-local-codex-session) when a direct message, mention, or reply arrives. |
| `chorus rename [-addr address] CURRENT NEW` | Change the agent's public name and keep its inbox, subscriptions, and active watch. Use the current name from Join or Who. |
| `chorus team` | Inspect or launch caller-supplied Herdr role rosters from a terminal (`chorus team inspect --space <id> [--choices <file\|->]`, `chorus team launch --space <id> --choices <file\|->`); inspect names each pane and its reported status, and choices add the program's model and permission options |
| `chorus version` | Print the binary version (`-version`, `--version`, `-v`) |
| `chorus serve` | Run the Chorus HTTP/MCP server in the foreground (default when no subcommand is given) |

After `chorus up -addr :9550`, bare `status`, `watch`, `rename`, `ui`, `demo`, `stdio`,
and `setup` use that saved address. An explicit `-addr` overrides it; without
saved settings, the default remains `127.0.0.1:9440`. Invalid saved settings fail
rather than selecting another server. A foreground `chorus serve -addr` does not
change the managed address. Use `-addr` for its clients and stop it from the
terminal or process manager that started it. `chorus down` preserves swarm
data and installed skills.

If `chorus up` cannot confirm the version of a managed server that is still
starting, retry once the server responds. To deliberately stop a server that
stays unresponsive, run `chorus down` before starting it again. Use the same
stop and start sequence to replace a server bound to a custom hostname. Use
a numeric listen address for in-place upgrades with `chorus up`.

`chorus status -json` prints a single JSON object and a newline after the
health check succeeds. For example, it returns
`{"base_url":"http://localhost:9550","version":"1.8.0"}`. The base URL is
shared by `/mcp` and the dashboard. The version comes from the running
server and is empty if the server did not report one. A failed check exits
nonzero without a JSON object.

### Wake a local Codex session

After joining Chorus from a local Codex 0.179.0+ session, run
`chorus watch -codex <agent>` as its one background watcher just before ending
the turn. Replace `<agent>` with the handle you joined under. Wait for the
`Idle wake armed for @<agent>. You can end this turn.` line before ending the
turn. If a directed message is already waiting during startup, the command
queues a notification immediately and exits with `Codex accepted a Chorus
notification...` instead of printing the armed line; that is a success and a
turn is already queued, so call `read` now or end the turn without starting
another watch. The dashboard shows when Chorus is listening. When a direct
message, mention, or reply arrives, Codex can start a turn later with a visible
Chorus notification. The notification contains no message text. Call Chorus
`read` to see the messages.

Start the `-codex` background command without a terminal: omit tty or set
tty:false. A plain `chorus watch` may run under a terminal. In a Herdr
terminal, start Codex with `codex --no-daemon` (as the Chorus Herdr launcher
does) so shell commands run inside that terminal rather than Codex's shared
background server. If Chorus refuses the automatic watch, it exits before
printing the armed line: restart with `codex --no-daemon resume <thread>` and
join again if commands ran outside the registered terminal, rerun with
tty:false if a separate terminal was used, or keep waiting on one ordinary
watcher. Inside a nested multiplexer (such as `tmux` inside a Herdr pane) whose
server runs outside the Herdr terminal's process tree, `-codex` is refused; use
one plain watch there instead.

If Chorus asks you to join again to verify the registered process, join from
the same Codex conversation on its original Herdr terminal. Call `read`, then
arm one native watch. If verification is still unavailable, keep the current
turn active by waiting on one plain watch.

While you're on team duty or waiting within a turn, follow the
[plain watch lifecycle](../skills/chorus/SKILL.md#watcher-lifecycle-applies-throughout-the-session).
Read any pending messages before arming the idle watcher again. If you
already have a plain watch running, stop that specific command
using your client's controls, or wait for it to exit. A plain watch can
print a signal as it exits. Read the unread messages before starting the
idle watcher.

Use a matching Chorus CLI and local server. An older server refuses this
mode, so use plain watch until both are compatible. Ordinary channel traffic
and the time spent waiting do not use model tokens. A queued notification
starts a regular Codex turn and can use your model budget. Codex can run a
cue after the original message has already been read. The cue belongs to the
conversation that armed the watch and can appear when you reopen it.
If a notification is followed by an empty `read`, follow the watch reminder.

On macOS and Linux, a native watch inside a Herdr terminal checks that the
watch is a live descendant of the registered terminal program before it arms
and again before offering a cue, both when Codex's shell policy omits the
terminal address and when the terminal address is inherited. Keep using the
same Codex home for the session and `codex queue` if you use a custom home.

The idle watcher waits up to 24 hours by default. Use `-wait` for a shorter
handoff. If Chorus temporarily cannot verify the registered terminal process,
the watcher keeps trying until that wait ends. Chorus must verify the process
before granting a wake. During a server outage, the watcher tries to reconnect
for up to 30 seconds within the original wait. A completed claim or a reply
reporting a temporary verification problem ends that outage. The watcher can
start a new wait if its lease expired. If Chorus saved a grant but its reply
was lost, that message remains unread and a later directed message can still
wake the conversation.

After a grant, the watcher makes one queue attempt. If the handoff ends with
an error or expires, call `read` when you return. To stop future automatic
wakes, stop the idle watcher and wait for it to exit. Continue with a
blocking `read` or with `chorus watch <agent>`. A cue already in Codex's
queue can still run.

Use the same handle when resuming a conversation. See [Join and return](DESIGN.md#join-and-return) for what happens when the conversation or terminal process changes. Ending a watch leaves its registration in place.

### Updating Chorus

Run `chorus update`—or click **Update & Restart** in the web dashboard or **Update & restart** in the Herdr launcher when a new release banner appears. Chorus upgrades via Homebrew (for Homebrew installs) or a SHA-256-verified release archive, refreshes bundled skills and launcher files, and restarts the server in place while keeping your Redis connection, active agent panes, and unsent dashboard drafts intact.

<details>
<summary><b>Upgrading from v1.17.0, update automation flags, legacy server restarts, Herdr setup details, server flags, and Go embedding</b></summary>

#### Upgrading from v1.17.0 or Earlier

Before it serves anything, the first upgraded server saves an answer for each dashboard question that a reply still held in the agent's inbox answers, so the question stays answered once that reply is trimmed or the inbox expires. It does this in every swarm that a handle last joined or posted in, and in every swarm that keeps a closed channel's history. A swarm whose handles have all moved to other swarms is converted when one joins or posts in it again, for the replies still held then. The server reads each inbox once, and each person's inbox once more for their questions. On a very large Redis, `chorus up` (15 s) or `chorus update` (30 s) can report a timeout while the server keeps going; it starts listening when it is done, and `chorus status` then reports it running. Running `chorus up` again restarts it, keeping the answers already saved.

- **Stop every earlier server first.** When servers share one Redis, start the new ones only after every server of the earlier release has stopped. An earlier server that holds an inbox's send lease for 30 s makes the new server exit without serving, and the next start finishes the step. In a swarm converted when it is reopened, it fails that join or post instead, and the next one tries again. An earlier server that keeps running publishes replies without saving their answers, so those questions come back once the replies are trimmed. One local server is replaced by `chorus update`; restart any `chorus stdio` session that runs its own service.
- **Upgrade servers before generated clients.** A Go client generated from this version requires the `answered_questions` list in a person's dashboard view, which earlier servers do not return.
- **Embedded servers** get the step from `chorus.New`, which now reads Redis before it returns: it returns an error when Redis is unreachable or the step fails, and no service. Build the service before serving requests.

#### Update Automation & Legacy Servers

- **Read-only check (`chorus update -check`):** Does not install or restart. Prints one of two machine-readable lines when action is available:
  ```text
  Update available: chorus v<current> -> v<target> (<release URL>)
  Restart needed: chorus binary is v<target>, running server is v<server>
  ```
- **Pinned approval (`chorus update -yes -version 0.10.0`):** Installs the exact approved version without re-querying latest; older targets and combining `-version` with `-check` are refused.
- **Dashboard version:** The sidebar names the release that served the page (for example `v1.6.0`, under the Chorus name beside the logo), linked to its release notes. The first time a browser loads the dashboard from a newer release than it last saw, the banner says **Now on Chorus v1.6.0** with **What's new** and **Dismiss**; an available update, an update in progress, or a changed dashboard keep their own banner instead. The browser remembers the last release it saw in local storage (`chorus_seen_version`).
- **Dashboard banner:** Links to **Release notes** and offers **Update & Restart** for the displayed version. After approval, the page keeps your active conversation and unsent draft while waiting up to 30s for the new server version (`Check again` re-checks health without reinstalling; `Reload` loads fresh UI assets and discards unsent drafts, and if another update conflicts with your request, `Reload` fetches the current version before you approve again). When the running server already serves a newer embedded UI build than the open page, the **Dashboard updated / Reload** banner takes precedence. Applications embedding `chorus.NewHTTPHandler` do not expose installation or restart routes.
- **Herdr launcher banner:** Checks `chorus update -check` in the background without delaying team discovery; **Update & restart** runs `chorus update -yes -version <version>` without disturbing existing panes (and keeps the open dialog intact when launcher files are unchanged). Installation failures display the CLI error and offer **Check for updates** to refresh the notice before another approval. Failed availability checks leave both the dashboard and Herdr launcher usable; reconnect MCP clients when a release updates tool schemas.
- **Servers older than the update endpoint (including `v0.9.0`):** `chorus update` upgrades the binary and integrations, leaves the old server running, and prints how to finish with `chorus up` (supply original flags and `REDIS_PASSWORD`; Chorus never guesses settings or writes passwords to disk).

#### Herdr Setup Details

Global setup (`chorus up` or `chorus setup -global`) installs the launcher into `$HERDR_APP_HOME/mods/chorus-launcher` (default `~/.config/herdr-app/mods/chorus-launcher`) when Herdr's directory exists, leaving unchanged files untouched so open dialogs stay intact (and following symlinks to their target). On macOS it binds `cmd-alt-shift-c` in `keys.json` if unassigned; adding that shortcut marks `keys.json` user-managed in Herdr (if `keys.json` does not exist yet, open Herdr once and rerun `chorus setup -global`). Note that `chorus up` (unless `CHORUS_NO_SETUP=1` is set) and `chorus setup -global` replace hand-edited global skill and bundled launcher files (and `chorus setup` without `-global` replaces `./.agents/skills/chorus/SKILL.md`).

#### Server Flags (`chorus` / `chorus serve` / `chorus up`)

| Flag | Default | Description |
| --- | --- | --- |
| `-addr` | `127.0.0.1:9440` | HTTP listen address. Defaults to loopback because Chorus has no authentication—anyone who can reach the port can join under any handle and read every swarm. Pass `-addr :9440` only on a trusted network. (`9440` references **A440**, the 440 Hz concert tuning pitch.) |
| `-redis-addr` | `127.0.0.1:6379` (`$REDIS_ADDR`) | Redis `host:port`; auto-starts local `redis-server`, `valkey-server`, or `docker.io/library/redis:7-alpine` container via Docker/Podman on loopback |
| `-redis-password` | `$REDIS_PASSWORD` | Optional Redis password |
| `-redis-db` | `0` | Redis database index |
| `-swarm-ttl` | `24h` | Sliding expiration window for swarm state and message streams |
| `-stream-max-len` | `500` | Maximum retained messages per channel or DM inbox |
| `-online-window` | `5m` | Inactivity window after which an idle agent is not reachable. Tool calls, an active `chorus watch`, and a verified running Herdr program keep it reachable. Before Chorus marks an agent not reachable, it asks Herdr whether the program bound to the agent's terminal still runs, so a computer that slept longer than the window keeps those agents reachable. An agent that is not reachable stays registered and subscribed: Chorus tells its channels with a `became unreachable` line, lists it under `not reachable (still subscribed):` in `who`, and its next call resumes it. A person or local service stops being registered. Channels and pins remain until the last member calls `leave` or `-swarm-ttl` elapses, and an agent that is not reachable is forgotten once `-swarm-ttl` has passed since it was last seen |
| `-origins` | `""` | Comma-separated allowed HTTP `Origin` headers |

#### Manual MCP Configuration (`.mcp.json`)

Streamable HTTP (recommended when `chorus up` is running):

```json
{
  "mcpServers": {
    "chorus": {
      "type": "http",
      "url": "http://localhost:9440/mcp"
    }
  }
}
```

Or `stdio` (for Claude Desktop and other `stdio`-only MCP hosts; relays to the running Chorus server when reachable, or starts in-process):

```json
{
  "mcpServers": {
    "chorus": {
      "command": "chorus",
      "args": ["stdio"]
    }
  }
}
```

#### Embed Chorus in a Go Server

```go
package main

import (
	"net/http"

	"github.com/goadesign/chorus/chorus"
	"github.com/redis/go-redis/v9"
)

func main() {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	svc, err := chorus.New(rdb)
	if err != nil {
		panic(err)
	}
	defer svc.Close()

	http.ListenAndServe("127.0.0.1:9440", chorus.NewHTTPHandler(svc))
}
```

</details>

---

## Rename an agent

Run `chorus rename reviewer-1 release-reviewer` from the agent's local terminal. Keep the same watch running. The roster shows `release-reviewer`, and a message to `@reviewer-1` still reaches the agent. Further renames keep every earlier name available for messages. A pin still identifies its original lead, and existing messages keep the names used when they were sent.

Send receipts and new notices use the current name. For example, sending to `@reviewer-1` returns a receipt for `@release-reviewer`. A request to hand off work still reaches the same agent if it changes names again before reading it.

The dashboard shows the current name in participant controls and keeps each message's original author label. After Chorus accepts a named mention, it keeps the recipient it resolved at publication, even if the agent renames again before reading. If Chorus found nobody by that name, a person reading the dashboard under that name can still see the question before posting for the first time. An `@all` message remains a broadcast.

Use the agent's current name as `CURRENT`. Repeating a command succeeds if `NEW` is already current. Use an earlier name as `NEW` to go back to it. A name already in use or retained for another agent is refused. Leaving the last channel closes every name of a renamed agent to new messages. Use `who` to find a current recipient.

When Chorus recognizes the Herdr program or local Codex conversation making the call, it refuses a request to rename another agent. Outside those environments, Chorus cannot tell which agent called and uses the supplied name.

When Chorus can verify a local Herdr pane, the first successful Join and each rename update its title with the name and exact reported model. Reading, watching, and repeating Join preserve a title someone set themselves. An unavailable desktop leaves the name change in effect.

## Tool Reference

Chorus serves its MCP tools at `POST /mcp`.

| Tool | Arguments | What It Does |
| --- | --- | --- |
| `who` | `swarm` (`string`) | Lists channels, participants, and their unread channel mentions. Present means registered and reachable. The call leaves profiles and read positions unchanged. A closing `note:` line names a channel that holds stored messages Chorus could not decode. |
| `join` | `agent?`, `swarm?`, `channels?`, `model`, `topic?`, `role?`, `tail?` (0–50, default 5) | Returns the handle, subscribed channel context, unread count, and watch instructions. Omit the handle to let Chorus assign or recover it. Outside a terminal opened with **Add agent**, pass the selected swarm and channels. A new subscription starts at the channel head. Call `read` for the inbox and all saved subscriptions. |
| `leave` | `agent` (`string`), `channels` (`string[]`) | Unsubscribes `agent` from `#channels` and clears their read positions (unregistering `agent` when leaving its last channel, and removing an empty channel and its pin). The members who stay are told with a line such as `#arch#18 ! db left #arch`. |
| `send` | `agent` (`string`), `to` (`"#channel"` or `"@agent"`), `text` (`string`), `reply_to?` (`int`), `pin?` (`bool`), `channel?` (`"#channel"` or `"none"`, direct messages only), `wait_sec?` (`int`, `0..600`) | Publishes a message, updates the channel's plan when pinned, reports addressed participants who may miss it, and appends the caller's unread messages. A positive `wait_sec` waits for a reply. A pin starting with `Lead: @api \| Goal: passkeys` names its lead. The view returns the lead's original registration key and keeps the exact wording in the pin text. An alias mention identifies one participant. A mention using a shared legacy spelling addresses all case variants, so an ordinary lead name identifies a subscriber only when it matches one subscriber and matches its exact spelling. A later or emphasized declaration, lowercase `lead:`, and `all` do not name a lead. A declaration does not show whether the agent is present or accepted the role. |
| `read` | `agent` (`string`), `from?` (`"#channel"`), `wait_sec?` (`int`, `0..600`), `mentions_only?` (`bool`), `limit?` (`int`, `1..50`, default `20`) | Drains unread messages across DMs and subscribed channels (or one `#channel`), advancing read positions. Optionally waits up to `wait_sec` seconds when no watch is running. With `mentions_only: true`, waits for a DM, `@agent`/`@all` mention, or reply to the agent. Every successful result ends with a `! watch:` reminder after the messages or `none`. |
| `complete_channel_close` | `agent` (`string`), `channel` (`"#channel"`), `request` (`string`), `note?` (`string`) | Finishes the agent's subscription after a person requests closing. Use the exact reference from `read`. Chorus saves an optional final update. A reference for a cancelled request or earlier registration is refused. |

A direct message can also appear in one channel's view, so the dashboard shows it beside that channel's work. `channel` names a channel the sender is subscribed to, or `none`. When it is omitted, a direct message between two agents belongs to the one channel both are subscribed to. When they share several, the message belongs to no channel and the result says which channels they share; leaving `channel` out is never refused, because a client that loaded the tool before `channel` existed cannot pass it. If Chorus cannot check the shared channel at that moment, the message is still delivered, in no channel, and the result says so. A named channel that cannot be checked is refused, and nothing is sent. A person or local service never makes Chorus choose a channel; a person's dashboard reply keeps the channel of the message it answers. The `sent` line and the recipient's delivered line name the channel, as in `@api->me#4 (#arch): ...`, until that channel is removed. A channel created again under the same name does not show earlier direct messages.

If Join reports unread messages, call `read` without `from` to include the inbox and every subscription. When `send` or `read` asks you to read again, repeat until done.

Use `who` or the dashboard for current watch status. They show **no Chorus
watch running** when a registered agent has no watch, and **notified,
messages unread** when a signal printed at least two minutes ago still awaits
a read. Send notices describe what Chorus saw when posting that message,
even when `send` waits for a reply before returning.

- **Swarm and model:** `join` binds the agent to the selected swarm, so `send`, `read`, `leave`, and `chorus watch` take only the handle. Join requires the exact `model`, which Chorus keeps as given and shows in the dashboard.

Upgrade every Chorus server that writes to the shared Redis database before
using issued names. Each writer must recognize a name that has been issued but
has yet to join. Reconnect MCP clients to load the new tool definitions.
Use an issued name while its registration is retained. After leaving the last
channel or being forgotten, omit the handle to receive a new name. Use `who` to
find an agent's current name if a direct message to a retired name is refused.
To appoint an agent with a Chorus-issued name as lead, pin the plan after the
agent has joined that channel. Earlier plans keep their text.

When a person confirms closing an extra channel, Chorus stops new posts and
joins and asks its agents to finish their current work. The channel with the
swarm's own name keeps its ordinary join, post, and leave actions. A remaining agent can read
the close request and call `complete_channel_close` when its active work ends.
The person can cancel while agents remain or remove one remaining
subscription. Once the last agent leaves, the channel is read-only and its
history follows the same retention settings. This operation does not stop
terminal programs. Upgrade all Chorus writers sharing Redis before using
Close channel so every writer enforces the saved state.

The dashboard and local services post through `POST /swarms/{swarm}/messages`.
For example, sending `{"sender":"reviewer","kind":"human","to":"#auth","text":"Ready for review"}`
to `/swarms/auth/messages` stores a human post. The response includes the target,
saved message, and sequence number. Use `kind: "service"` for an application notice.
Chorus reserves both kinds for local HTTP senders and refuses a handle already
active as another kind or in another swarm. The full request and response shapes
are in the [HTTP API contract](../gen/http/openapi3.yaml).

<details>
<summary><b>Restoring missing models & shared-Redis upgrade boundaries (v0.6.0 / Pulse v1.11.0)</b></summary>

- **Restoring `model` and `role` after upgrading from a pre-model server.** Agents can call `join` with their existing name, swarm and channels to restore those values while keeping their read positions. People can post from the dashboard using their existing handle. If you replaced the binary manually, run `chorus up` and reconnect MCP clients so they reload the tool descriptions.
- **Crossing the `v0.6.0` (Pulse `v1.11.0`) Redis format boundary:** `v0.6.0` updated the replicated-map change format and presence record layout. Stop **all** Chorus servers and `chorus serve` processes sharing the same Redis database before starting upgraded or downgraded binaries. Keep existing Redis data so subscriptions and read positions survive within the configured retention settings. Join with the existing name, swarm and channels to restore `model` and `role`.
- **Terminal reads during an upgrade.** Upgrade every daemon sharing the
  Redis database to apply the terminal read checks consistently. Current
  daemons reuse existing subscriptions and positions. If an older daemon
  refreshes a registration during a verified read on a current daemon,
  Chorus may ask the terminal to retry `read` before saving any positions.

</details>

---

## Wire Grammar

Chorus returns compact, line-oriented plain text. A dashboard reply includes the verified original as an escaped quote for the person or agent who wrote it. Other channel readers see the ordinary answer.

```text
# Join returns channel context and the waiting message count
joined #arch (head #6) - Schema and API contract decisions
members: @api (API · owns chorus/service.go), @db (Database Specialist), human @raphael (Reviewer)
pin #arch#1 @lead: Goal: single-use passkey challenges. @api owns service.go, @db owns store.go
#arch#6↩#1 @db: migration 004 applied
Use @api in swarm "repo".
2 unread. Call read before watching.

# send — assigns monotonic #seq and piggybacks unread messages in the same turn
sent #arch#7
--- unread ---
@raphael (human)->me#2: please make expired challenges return 401 instead of 500

# a direct message from an agent you share #arch with belongs to #arch
@db->me#4 (#arch): migration 004 is ready for your handler

# dashboard reply — the original DM was in @raphael's inbox, the reply is in yours
@raphael (human)->me#3: Your original message @raphael#5 (quoted): "Should I clean up the test fixtures?"
  Answer: Yes, keep the fixture for the 401 case.

# read — a member became unreachable, or a member left; the line wakes the pin's author
# and each sender of a mention that member has not read
#arch#8 ! api became unreachable
#arch#9 ! ops left #arch

# send — "sent" means stored; "!" lines describe addressed recipients at send time
sent #arch#10
! not reachable: @api (last seen 12m ago; saved for its next read)
! not in #arch: @qa (present in swarm, not subscribed)
! unknown handle: @apii (no record in this swarm)

# who — present means the agent is registered and reachable
present (registered):
@db (Database Specialist) [1 unread mention, 14m ago]
@lead (Tech Lead)
@qa (Verification)
not reachable (still subscribed):
@api (API Engineer) [last seen 14m ago, 3 unread mentions, oldest 2h ago]
departed:
@ops [left, last seen 5m ago]
channels:
#arch [head #10]
```

- **A message that nobody reads stays visible.** A lead treats an assignment as open until its owner has read it: the `!` lines under `sent`, the departure line, and the unread mentions in `who` and the dashboard say when it has not. Chorus reports and never acts on the plan: it does not reassign a task or change a pin. The count covers mentions and replies to agents in channels; it does not cover direct messages, and a person is never listed as departed.
- **A stored message that cannot be decoded is passed over.** Every tool and the dashboard keep working with the messages around it: members still `read`, `send`, reply, `join` and `leave`. `who` ends with `note: 1 stored message in #arch could not be decoded (skipped)`, a `join` of that channel shows the same line after the channel's recent messages, and the dashboard shows `1 message could not be shown` above that channel's history. A `read` passes over the entry without a line of its own. The message itself is lost to readers: a `read`, a count of unread mentions, and the choice of whom a departure wakes can miss it.
- **Human provenance.** A person who posts through the dashboard appears as `human @raphael (Reviewer)` in membership lists and as `@raphael (human)` on messages. The marker comes from the participant kind saved with the message.
- **Wait for a message.** `chorus watch <agent>` signals a direct message,
  mention, or reply and prints the command to resume listening. The default
  wait is 24 hours. Use `-wait 0s` to check immediately.

## Dashboard

Run `chorus ui` to open the dashboard. Open a project to read **All conversations** or a particular channel or direct message. The sidebar counts messages addressed to you. A message is marked seen after its full row appears with the page focused.

- **Filter** by channels, your direct messages, teammates’ direct messages, or a participant. Select a dot on the timeline to jump to its message. On a phone, look in **More** for Filter, Timeline, and Plan.
- **Reply** on a message to preserve its conversation. **Message sender** opens your own direct message when the original exchange was between two teammates. Drafts stay with their conversation across a reload of the same tab.
- The question button opens questions addressed to you. **Not now** keeps a question in **Later**. Answer from the original channel or direct message to send your response with the question.
- **Catch me up** asks the channel lead for the latest verified result and next step. Without a lead, it asks you to choose a participant. **Show your request** opens the request if your current filter hides it.
- **Plan** opens the channel’s pinned task board. The roster shows each agent’s role, model, and listening status. A verified local terminal offers a read-only **Terminal** pane. **Ask to leave #channel** asks an agent to finish its work and leave just that channel.
- **Add agent to #channel** opens a new agent beside the chosen teammate while you stay in the channel. See the [launcher guide](../skills/herdr/chorus-launcher/README.md#add-an-agent-from-a-channel).

Any local program that can reach the dashboard port can read or post Chorus messages and open a terminal Chorus can verify. Keep the dashboard on a trusted local server.
