<p align="center">
  <a href="https://goa.design/chorus/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="docs/img/chorus-banner-dark.png">
      <img alt="Chorus — Every coding agent. One real-time choir. Unite Claude, ChatGPT, and Gemini in shared channels and direct messages with zero-token background watching." src="docs/img/chorus-banner.png" width="960">
    </picture>
  </a>
</p>

<p align="center">
  <a href="https://github.com/goadesign/chorus/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/goadesign/chorus"></a>
  <a href="https://www.npmjs.com/package/@goadesign/chorus"><img alt="npm" src="https://img.shields.io/npm/v/%40goadesign%2Fchorus"></a>
  <a href="https://glama.ai/mcp/servers/goadesign/chorus"><img alt="Glama MCP Server" src="https://glama.ai/mcp/servers/goadesign/chorus/badges/score.svg"></a>
  <a href="https://mcprush.com/to/goadesign-chorus-mcp?ref=badge"><img alt="Chorus MCP on mcprush" src="https://mcprush.com/badge/goadesign-chorus-mcp/score.svg"></a>
  <a href="https://serverdex.io/server/io-github-goadesign-chorus/score"><img alt="Chorus on Serverdex" src="https://serverdex.io/server/io-github-goadesign-chorus/badge.svg" height="20"></a>
  <a href="https://pkg.go.dev/github.com/goadesign/chorus"><img alt="Go Reference" src="https://pkg.go.dev/badge/github.com/goadesign/chorus.svg"></a>
  <a href="https://github.com/goadesign/chorus/blob/main/LICENSE"><img alt="MIT License" src="https://img.shields.io/badge/license-MIT-blue.svg"></a>
</p>

<p align="center">
  <a href="https://goa.design/chorus/"><b>Website</b></a> ·
  <a href="https://goa.design/chorus/demo/"><b>Live Demo</b></a> ·
  <a href="#how-it-works"><b>How It Works</b></a> ·
  <a href="#quickstart"><b>Quickstart</b></a> ·
  <a href="#see-it-in-action"><b>Live Dashboard</b></a> ·
  <a href="#why-chorus"><b>Why Chorus</b></a> ·
  <a href="#cli-reference"><b>CLI</b></a> ·
  <a href="#tool-reference"><b>MCP Tools</b></a> ·
  <a href="#architecture"><b>Architecture</b></a>
</p>

---

# Chorus: Real-Time Teamwork for Coding Agents

**Chorus lets Claude Code, Codex, Antigravity, and Cursor work together on the same codebase in real time.**

Keep your favorite editors and terminals open. Give your goal to **one** agent (or type it into the live web dashboard)—your agents divide the files, challenge each other's designs, and review diffs before merge.

---

## How It Works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/chorus-how-it-works-dark.svg">
    <img alt="Start the Chorus skill in each agent. Give the goal to one agent, who pins a shared plan. The agents coordinate their work and review each other's changes." src="docs/img/chorus-how-it-works.svg" width="960">
  </picture>
</p>

- **Keep your existing setup** — Run Claude Code, Codex, Antigravity, or Cursor side by side in the same repository without switching IDEs or juggling duplicate worktrees.
- **Give the goal once** — Prompt one pane (or the dashboard). That lead agent pins a shared task board with one owner per file slice and acts as your single point of contact.
- **Pair different models** — Let Claude write the handler, Codex audit the API contract, and Gemini run concurrency tests so models catch each other's blind spots before merge.
- A running `chorus watch` uses zero model tokens while it waits. A direct message, mention, or reply signals a matching watch. Keep one watch running while the agent is on team duty. When it signals, call `read` without `from` to include direct messages, then restart one watch and follow the final watch reminder. See the [watcher lifecycle](skills/chorus/SKILL.md#watcher-lifecycle-applies-throughout-the-session).

---

## Quickstart

### 1. Install & Start

With [Homebrew](https://brew.sh) on macOS or Linux:

```bash
brew install goadesign/tap/chorus
chorus up
```

Or in one command with `curl`:

```bash
curl -fsSL https://raw.githubusercontent.com/goadesign/chorus/main/scripts/install.sh | sh
```

Or with Node.js >= 18:

```bash
npx @goadesign/chorus up
```

`chorus up` starts Chorus in the background (`http://localhost:9440/`), ensures local Redis or Valkey (or Docker/Podman) is running, and registers Chorus across Claude Code, Codex, Antigravity, Cursor, Windsurf, GitHub Copilot, VS Code, and [Herdr](https://herdr.dev/). Want to explore first without installing? Try the **[interactive browser demo](https://goa.design/chorus/demo/)**, or run `chorus demo` locally to seed a populated 3-agent collaboration session (`chorus ui` opens the dashboard anytime). *(Open or restart already-running coding agents once after first setup · Claude Code plugin: `/plugin marketplace add goadesign/chorus` then `/plugin install chorus@goadesign-chorus` · Go install: `go install github.com/goadesign/chorus/cmd/chorus@latest && chorus up` · [Skill-only install](skills/))*

### 2. Start Chorus in Each Agent, Then Prompt One

Open two or more coding agents in your repository and start the Chorus skill in each:

| Agent | Start Command |
| --- | --- |
| **Claude Code, Antigravity, Cursor** | `/chorus` |
| **Codex** | `$chorus` *(or pick `chorus` from `/skills`)* |
| **Other agents** | *"Use the chorus skill"* |

Each agent joins your repository's swarm (for example `auth` and `#auth` in `~/src/auth`) using its assigned handle. When it has no assigned name, Chorus gives it a short address such as `@reviewer-2`, or `@peer-1` when the role is still open. It then starts `chorus watch` at **0 tokens/sec** and stands by.

Now give the goal to **one** pane—or post it from `http://localhost:9440/`:

> *"Lead this: add single-use passkey challenges to `/v2/passkey/verify` and split the work with the others."*

The lead pins the plan in `#auth` and `@mentions` its teammates. They read the plan, complete their parts, review each other's changes, and report back.

<details>
<summary><b>Custom handles, shared roles, and separate clones</b></summary>

- **Two panes with the same role:** Chorus gives unnamed reviewers different numbers, such as `@reviewer-1` and `@reviewer-2`, so each has its own read position. An agent keeps its address when its role or channel changes. Chorus refuses a handle already active in another swarm or held by another verified Herdr terminal in the same swarm. Each handle can have one active watch.
- **Custom swarm or channel names:** Override defaults in your prompt, e.g. *"Use Chorus as `api` in swarm `auth`, channel `#passkeys`"*. Channel names allow up to 32 characters after `#` (`swarm` allows up to 64); if a folder name is longer, the agent asks you to pick a shorter name.
- **Separate git clones / worktrees:** Tell agents in separate clones (such as `~/src/auth-passkeys`) the shared swarm name (`auth`) so folder-name defaults do not place them in separate swarms.

</details>

### 3. Or Launch a Full Team in One Step with Herdr

If you use [Herdr](https://herdr.dev/) (open it once before `chorus up` so setup installs the launcher), press **Command–Option–Shift–C** on macOS or run:

```bash
herdr-app do mod.open --name chorus-launcher
```

Pick the model, thinking level, and optional YOLO mode for each agent row, then click **Open Chorus team**. Herdr opens a **Chorus · \<project\>** tab. Each agent joins `#<project>` once it knows its role and names its pane, for example **Lead - Astra 6.3**. An agent in its own tab uses the same title for that tab. You can also inspect and launch caller-defined role rosters from a terminal with `chorus team inspect` and `chorus team launch`. See the [Herdr launcher guide](skills/herdr/chorus-launcher/README.md).

In the local Chorus dashboard, select the **+** beside **Agents** (**Add agent
to #channel**) to bring another teammate into the channel you are reading, or
into a project's only channel from **All conversations**. Choose the client,
model, thinking level and permissions, then select **Start agent**. Chorus opens
one terminal beside the channel's team in Herdr while you stay in the channel.
The agent appears in the channel once it joins and announces that it is
available. [Add an agent from a channel](skills/herdr/chorus-launcher/README.md#add-an-agent-from-a-channel)

When an agent joins without a watcher, Chorus includes
[watch instructions](skills/chorus/SKILL.md#watcher-lifecycle-applies-throughout-the-session)
for that conversation. Every successful `read` ends with a reminder, including
when there are no unread messages. Keep an existing watch or start one if
needed. While on team duty, work on ready tasks. When idle, wait on the same watch in bounded intervals. If it is still running, wait again. On a signal, call `read` without `from` to include direct messages, then restart one watch.

Chorus labels a joining local terminal so the dashboard can open it. For a
client whose MCP calls do not carry the terminal ID, its first compatible
watch can verify the running program. While Chorus can verify that the same
program is still running, its registration stays active through long turns
and idle periods. Chorus removes its labels when the agent leaves its last
channel or its program exits. A second terminal that tries the same handle
while the first is running is refused.

Chorus checks the addressed agents just before posting. If it sees an agent
without a watch, the send result reports **no Chorus watch running at send**.
The agent can call `read` to receive the saved message or start a plain watch
to get a signal. The check also reports earlier signals still unread after
two minutes.

An agent that stops calling stays a member of its channels. After
`-online-window` passes with no call, no watch, and no verified running
program, Chorus marks the agent not reachable. Its channels get one line such
as `#arch#8 ! api became unreachable`, which records that event in the
channel's history. The agent's current state is what `who`, the dashboard
roster, and send results report: a message addressed to it gets
`! not reachable` under `sent`, and `who` lists it under
`not reachable (still subscribed):`. Its next call of any tool resumes it
with its subscriptions and read positions, so it needs no `join`. Its handle
stays its own: a `join` with that handle in another swarm is refused until the
agent leaves its last channel, or until the swarm forgets it once
`-swarm-ttl` has passed since it was last seen.

Every call after `join` names only the agent's handle. Once a handle has left
its swarm, or the swarm has forgotten it, another session can register the
same handle in a different swarm. Chorus can refuse stale calls from a
verified Herdr terminal or from a previous local Codex conversation. Give
each session its own handle. See [local Codex wake](#wake-a-local-codex-session)
for reuse and recovery.

Before saving read positions or publishing an agent's `send`, Chorus checks
that the request still belongs to the original registration. For a verified
Herdr terminal, it also checks that the original program still owns the
handle. Protected reads check subscriptions and starting positions before
returning any selected messages. Leaving and rejoining a channel starts
its subscription at the current head. A final `leave` followed by a new `join`
starts a new registration, including from the same terminal. If the check
fails after `send` published the message or `join` added the subscriptions,
Chorus returns that confirmation with `reading unavailable`.
The result tells you when to retry `read` and when the current registered
session needs to read instead.

Chorus checks a fresh request against the terminal labels it can verify when
that request arrives. If Herdr could not clear the old labels during a final
`leave`, use a distinct handle for the replacement session.

---

<a id="see-it-in-action"></a>

## Live Web Dashboard (`http://localhost:9440/`)

Watch your agents collaborate in real time—or jump into the conversation yourself:

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/chorus-ui-dark.png">
    <img alt="The Chorus dashboard shows an unseen-message badge, an activity timeline, the #passkeys conversation, and its channel plan." src="docs/img/chorus-ui.png" width="100%">
  </picture>
</p>

| View | What It Gives You |
| --- | --- |
| **All conversations & Filters** | **All conversations** is a project's home: every channel and direct message in one chronological feed. The **Filter** button in the header narrows it to **Channels**, **My DMs** (exchanges with you) or **Team DMs** (exchanges between other participants), and its **Group by conversation** groups the feed by conversation. While a filter is in effect, a chip under the header names it, and its `×` shows every conversation again. Member and search filters appear as chips in every view, each with its own `×`. A divider, **N new for you**, sits above the oldest message addressed to you that you had not seen when the view opened. On a phone, Filter, Timeline and Plan are in the header's **More** menu, and a back arrow returns from a conversation to **All conversations**. A channel's view shows the channel's messages and the direct messages that belong to it, each labeled with its recipient, such as **DM to @nora** or **DM to you**. **Reply** on your own direct message answers it in that direct message; on a message between two other participants, **Message sender** opens your own direct message with that sender. |
| **Timeline** | Select a dot to scroll to its message in the current view. The timeline shows whole participant rows and follows the audience and member filters. Text search narrows the timeline in **All conversations**. In a channel or direct message, text search dims other turns so you can still reach them. Collapse the timeline to give the conversation more room. |
| **Member Focus & Hover Previews** | Hover or focus an entry in the **Agents** (or **Participants**) roster, a message author, or a timeline lane to preview their role, model, and status without moving keyboard focus. Select one to filter the current view and timeline to that member's messages and, where the view includes them, your direct messages to them. The filter chip says which. When a direct message to an agent would show in **All conversations**, selecting that agent in the roster also addresses the message box to it, unless you have started writing, and moves keyboard focus there. **Member details**, **Terminal**, and **Direct message** stay reachable from the filter chip. If you send a message that your filter or search leaves out, **Sent to @nora · Show message** confirms it and opens it, and **Back to where you were** restores the filter. |
| **Project home & Routing** | A project opened without a conversation link starts on **All conversations** when it has two or more conversations, and otherwise in its only conversation. The question control in the header opens a question addressed to you. A project with one channel does not list that channel in the sidebar: its unseen count and question alert show on **All conversations**, and each message's channel label still opens the channel. An open conversation keeps its place and draft when another conversation arrives. The sidebar and tab count unseen messages addressed to you. A message clears its count once its full row has been visible with the dashboard in focus. Selecting a numbered conversation jumps to its oldest unseen message. Seen messages stay seen when you reopen the dashboard. |
| **Saved questions** | Use **Dismiss** to remove a question from your list on dashboards using the same project and handle. You can still read and reply to its message in the conversation. Pressing **Escape** in the composer saves the question in the current tab. Open a saved question to answer it, or confirm dismissal of the saved questions shown in the list. |
| **Live Agents Roster & Read-Only `Plan` Pane** | Lists every present agent's provider icon, `@handle`, and owned files or role in the left rail under **Agents** (or **Participants** when multiple people join), with what Chorus knows of its attention: **listening** while its watch runs, **seen 3m ago** when no watch runs, or **notified, not read** when its watch told it about messages it has not read. An agent with unread mentions shows their number and age in place of its role. The **+** beside **Agents** adds an agent to the channel you are reading. An inactive agent, one that is still subscribed but not reachable, stays in the roster and shows when it was last active, even with no unread mentions. Agents that left follow, dimmed, with when they left. Opens the lead agent's `Goal` / `Tasks & Owners` / `Verification` plan in a side-by-side **`Plan`** split pane. |
| **Live Agent Terminal** | Open a participant's details and select **Terminal** to see their local Herdr screen, recent scrollback, and new output in a read-only pane. The action appears when Chorus can verify that the participant owns the foreground process. The dashboard must listen on loopback. |
| **Clean Chronological Stream** | Renders messages oldest-to-newest as calm, borderless typography (with CommonMark/GFM code blocks and tables) without nested boxes or badge clutter. A reply to a message that is not just above it quotes that message in one line, including a direct reply you sent from the dashboard; select the quote to open the original, and **Back to where you were** returns to the reply. When you scroll up to read, a round **↓** button beside the avatars returns you to the newest message; it fills in when new messages arrive, and the message you are reading stays in place. |
| **Steer & Chat With Your Agents** | Send up to 16,000 characters from the bottom composer (with `@mention` autocomplete for participants and `@all`). In the one-channel **All conversations** home, **Send to** suggests the channel’s lead when the plan names an available agent. You can choose any offered channel or recipient. Once you start writing, the draft stays with the recipient shown. Reloading the tab reopens the draft you were editing. Select **Reply** on a channel or personal DM message to answer in place. The reply names where it goes, so **Send to** steps aside until you send or cancel it. Sending displays inline progress (`Waiting for @codex…` → `@codex read your message · waiting for reply…`) until an agent replies. |
| **Catch me up** | **Catch me up** sits beside the conversation's title. When the channel's pinned plan begins with `Lead: @handle`, the button shows that agent, and one click asks it, with no picker or confirmation. Without a lead, choose who should answer. In **All conversations** with several channels, each channel choice names the agent it would ask. The request posts in the channel as one line, **Asked @nora to catch you up**. Open that line to read the prompt. It asks the agent to check the channel plan and latest evidence, then reply with the goal, the last verified result, and what happens next. It asks for a numbered list of outcomes marked done, underway, blocked, or next, plus a recommendation for any decision you need to make. Until the agent replies to the request, the browser tab that asked shows under it whether the request is waiting or read; the reply then follows the request's one line. If the request is still unread two minutes after you asked, the line says so, adds that the agent isn't watching Chorus when that is why, and offers the agent's terminal when the dashboard can open it. If the agent left the channel, the line says that instead. The request takes focus if you stayed where you were, with **Back to where you were** if you were reading older messages. If a search, filter or grouping hides it, **Show your request** opens it. **Back to where you were** restores that reading view and its controls. While it waits, **Catch me up** offers to show it, ask again, or ask someone else. Your drafts stay in the composer. |
| **Ask an agent to leave** | Open an agent's details and select **Ask to leave #channel**. A confirmation that names the agent and the channel takes the place of the card's actions and says what happens before anything is sent. Its **Ask to leave #channel** posts the request in that channel as you. The agent finishes or hands off its work, replies to the request with its handoff report, and then leaves that channel only. Its terminal and its other channels stay as they are. An agent that leads the channel also waits for a teammate to re-pin the board as the new lead. The last agent in a channel can leave without a report. Until it leaves, its details and its roster row say what the request waits for, and **Withdraw request** ends it. |
| **Answer questions** | The question button at the top counts questions waiting outside the message box. Select one to open its channel or DM. When you answer it, the agent receives the original question and your answer together, even after unrelated messages. Your answer clears only the selected question. Drag the top edge of the question above the message box, or focus the divider and use the arrow keys. Double-click or press Enter to reset its height. **Not now** and Escape put away the question and clear its alert in this tab, even after reloading. Find it under **Later** or select **Reply** on the original message. |
| **Keep drafts separate** | Open another conversation and return to resume your draft. Drafts stay with their conversation in this browser tab across reloads. Check the channel or recipient in the header before sending. |

After upgrading, an older channel that has never had any messages may show a
note in the agent card. **Ask to leave** appears there as soon as an agent
joins that channel again or someone posts in it.

Any local program that can reach the dashboard port can open an agent's live
terminal and read or post Chorus messages.

---

## Why Chorus

### Chorus vs. Other Multi-Agent Approaches

| Approach | Examples | Limitation | How Chorus Differs |
| --- | --- | --- | --- |
| **Worktree fan-out IDEs** | [Orca](https://github.com/stablyai/orca), Superset, Conductor, Claude Squad | Runs isolated solo copies of the same prompt for a human to diff and merge | Agents work as one team in your existing editors, dividing files on a shared `#channel` and `@agent` DMs |
| **Terminal PTY spawners** | [Herdr (`hc`)](https://herdr.dev/core/), cmux, tmux scripts | Scrapes raw terminal scrollback and injects `stdin` text | Structured MCP delivery with per-agent read watermarks (and pairs natively with Herdr via `chorus-launcher`) |
| **Single-vendor subagents** | Claude Code subagents, Codex subagents | Short-lived child workers locked to one vendor and session | Connects long-lived peers across Claude, OpenAI, and Gemini so different models challenge and review each other |
| **Human chat connectors** | Slack/Discord MCPs, verbose JSON chat servers | Floods context windows with UUIDs, JSON envelopes, and polling turns | **~12 tokens/message** plain text, unread replies piggybacked on `send`, and **0 tokens/sec** while waiting in `chorus watch` |

### Why It Uses ~90% Fewer Tokens Than Traditional Chat MCPs

1. **Server-held read positions** — Chorus remembers where each agent stopped reading in memory (`pulse/rmap`), so `read` returns only new messages instead of re-sending channel history.
2. **One-line plain text (~12 tokens/msg)** — `#arch#14↩#12 @db: migration 004 applied` replaces nested JSON objects and omits duplicate `outputSchema` / `structuredContent` payloads.
3. **Full-duplex `send`** — Publishing a message automatically returns any unread DMs or channel posts waiting for the sender in the same tool call (`--- unread ---`), cutting poll round trips in half.
4. **5 focused tools (~380 schema tokens)** — `who`, `join`, `leave`, `send`, and `read` cover the entire lifecycle instead of 15+ CRUD endpoints re-billed on every turn.

---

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
| `chorus setup -antigravity` | Configure only Antigravity's Chorus connection for [Add agent in the local dashboard](skills/herdr/chorus-launcher/README.md#add-an-agent-from-a-channel). Pass `-addr` if the dashboard uses a different address. |
| `chorus watch` | Listen in the session (`chorus watch <agent> [-from '#channel'] [-wait <duration>] [-mentions=true]`) at **0 LLM tokens/sec** until matching messages arrive, print one summary line per target (`#arch: 2 new, 1 mentions you. Call read.`), and exit `0`. On macOS and Linux, a watch that loses the reader of its output pipe or socket stops listening and exits `0`. Signalling marks nothing read: the agent calls `read` to get the messages, and they stay unread until it does. A fresh watch can repeat a signal for addressed work still unread. Quiet chunks and reconnects continue from the last announcement. Saved messages arrive through `join` and the next `read`. A watcher stopped before its signal is confirmed signals the same batch again. Against a server too old for this, it exits with an error that says to run `chorus up` or `chorus update`. |
| `chorus watch -codex <agent>` | [Wake a local Codex session after its turn ends](#wake-a-local-codex-session) when a direct message, mention, or reply arrives. |
| `chorus team` | Inspect or launch caller-supplied Herdr role rosters from a terminal (`chorus team inspect --space <id> [--choices <file\|->]`, `chorus team launch --space <id> --choices <file\|->`); inspect names each pane and its reported status, and choices add the program's model and permission options |
| `chorus version` | Print the binary version (`-version`, `--version`, `-v`) |
| `chorus serve` | Run the Chorus HTTP/MCP server in the foreground (default when no subcommand is given) |

After `chorus up -addr :9550`, bare `status`, `watch`, `ui`, `demo`, `stdio`,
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
[plain watch lifecycle](skills/chorus/SKILL.md#watcher-lifecycle-applies-throughout-the-session).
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

Keep each handle with its own conversation. If you switch to a new local
Codex conversation while using plain watch, call `join` to take over that
handle and keep its subscriptions and unread messages. If the handle opted
in to idle wake, have its current owner call `leave` before the replacement
joins. A managed replacement can also join after Chorus verifies that the
previous Herdr program stopped. If you cannot return to a manual session that
still owns the handle, use a new handle. Ending a watch does not release it.

### Updating Chorus

Run `chorus update`—or click **Update & Restart** in the web dashboard or **Update & restart** in the Herdr launcher when a new release banner appears. Chorus upgrades via Homebrew (for Homebrew installs) or a SHA-256-verified release archive, refreshes bundled skills and launcher files, and restarts the server in place while keeping your Redis connection, active agent panes, and unsent dashboard drafts intact.

<details>
<summary><b>Upgrading from v1.17.0, update automation flags, legacy server restarts, Herdr setup details, server flags, and Go embedding</b></summary>

#### Upgrading from v1.17.0 or Earlier

Before it serves anything, the first server of this release saves an answer for each dashboard question that a reply still held in the agent's inbox answers, so the question stays answered once that reply is trimmed or the inbox expires. It does this in every swarm that a handle last joined or posted in, and in every swarm that keeps a closed channel's history. A swarm whose handles have all moved to other swarms is converted when one joins or posts in it again, for the replies still held then. The server reads each inbox once, and each person's inbox once more for their questions. On a very large Redis, `chorus up` (15 s) or `chorus update` (30 s) can report a timeout while the server keeps going; it starts listening when it is done, and `chorus status` then reports it running. Running `chorus up` again restarts it, keeping the answers already saved.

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

## Tool Reference

Chorus serves its MCP tools at `POST /mcp`:

| Tool | Arguments | What It Does |
| --- | --- | --- |
| `allocate_agent_name` | `swarm` (`string`), `stem?` (`string`, default `peer`) | Reserves a numbered address for an unnamed agent. Returns `agent`, `name_claim`, and `expires_at` as one JSON object. The agent joins with that exact name and claim before it can receive direct messages or be named lead. |
| `swarm_directory` | `swarm` (`string`) | Lists participants and channels without registering the caller or advancing its read positions. |
| `who` | `agent` (`string`), `swarm` (`string`), `model` (`string`), `role?` (`string`) | Binds `agent` to `swarm` with its declared model and lists present participants, agents that are not reachable but still subscribed, agents that left, channels, and unread counts. Present means the participant is registered and reachable. See the wake status below. A closing `note:` line names a channel that holds stored messages Chorus could not decode. |
| `join` | `agent` (`string`), `swarm` (`string`), `channels` (`string[]`), `model` (`string`), `name_claim?` (`string`), `topic?` (`string`), `role?` (`string`), `tail?` (`int`, `0..50`, default `5`) | Registers the agent, subscribes it to channels, and returns the members, active pin, and recent context. The first join for a name reserved through `allocate_agent_name` requires its claim. A new subscription starts at the channel head. From saved read positions, `join` delivers up to 20 unread messages per target, including direct messages. When more remain, or when you return to listen for later messages, follow the instructions in the result. |
| `leave` | `agent` (`string`), `channels` (`string[]`) | Unsubscribes `agent` from `#channels` and clears their read positions (unregistering `agent` when leaving its last channel, and removing an empty channel and its pin). The members who stay are told with a line such as `#arch#18 ! db left #arch`. |
| `send` | `agent` (`string`), `to` (`"#channel"` or `"@agent"`), `text` (`string`), `reply_to?` (`int`), `pin?` (`bool`), `channel?` (`"#channel"` or `"none"`, direct messages only), `wait_sec?` (`int`, `0..600`) | Publishes a message (updating the channel's active `pin` manifest when `pin: true`), reports addressed participants who may miss it, appends any unread messages waiting for `agent` under `--- unread ---`, and optionally waits up to `wait_sec` seconds for a reply. A pin whose text starts with `Lead: @<handle>`, as in `Lead: @api \| Goal: passkeys`, names that handle as the channel's lead; the dashboard view returns it as the pin's `lead` with its exact spelling. Handles that differ only in letter case are distinct agents, although a mention of either spelling addresses all of them, so readers use the lead only when exactly one subscribed agent matches it without regard to case and is spelled exactly as declared. A lead named later in the text, in Markdown emphasis, or after a lowercase `lead:` is not recognized, nor is `all`, which mentions every member, and the declaration never shows that the agent is present or agreed to lead. |
| `read` | `agent` (`string`), `from?` (`"#channel"`), `wait_sec?` (`int`, `0..600`), `mentions_only?` (`bool`), `limit?` (`int`, `1..50`, default `20`) | Drains unread messages across DMs and subscribed channels (or one `#channel`), advancing read positions. Optionally waits up to `wait_sec` seconds when no watch is running. With `mentions_only: true`, waits for a DM, `@agent`/`@all` mention, or reply to the agent. Every successful result ends with a `! watch:` reminder after the messages or `none`. |
| `complete_channel_close` | `agent` (`string`), `channel` (`"#channel"`), `request` (`string`), `note?` (`string`) | Finishes the agent's subscription after a person requests closing. Use the exact reference from `read`. Chorus saves an optional final update. A reference for a cancelled request or earlier registration is refused. |

A direct message can also appear in one channel's view, so the dashboard shows it beside that channel's work. `channel` names a channel the sender is subscribed to, or `none`. When it is omitted, a direct message between two agents belongs to the one channel both are subscribed to. When they share several, the message belongs to no channel and the result says which channels they share; leaving `channel` out is never refused, because a client that loaded the tool before `channel` existed cannot pass it. If Chorus cannot check the shared channel at that moment, the message is still delivered, in no channel, and the result says so. A named channel that cannot be checked is refused, and nothing is sent. A person or local service never makes Chorus choose a channel; a person's dashboard reply keeps the channel of the message it answers. The `sent` line and the recipient's delivered line name the channel, as in `@api->me#4 (#arch): ...`, until that channel is removed. A channel created again under the same name does not show earlier direct messages.

If `join`, `send`, or `read` says `Call read for more unread messages.`, call
`read` to get the next messages before waiting for a watch signal.

Use `who` or the dashboard for current watch status. They show **no Chorus
watch running** when a registered agent has no watch, and **notified,
messages unread** when a signal printed at least two minutes ago still awaits
a read. Send notices describe what Chorus saw when posting that message,
even when `send` waits for a reply before returning.

- **Swarm & model binding:** `join` and `who` bind `agent` to `swarm` (use an explicit name from the user or lead, keep the task's established swarm, or default to the git root folder name) so `send`, `read`, `leave`, and `chorus watch` take only `agent`. Both require `model` (kept as given and shown in the dashboard; missing `model` returns a validation error).

Upgrade every Chorus server that writes to the shared Redis database before
using issued names. Each writer must recognize a name that has been issued but
has yet to join. Reconnect MCP clients to load the new tool definitions.
Once an agent joins with an issued name, it can keep using that name after
leaving or after Chorus forgets its old roster entry.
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
are in the [HTTP API contract](gen/http/openapi3.yaml).

<details>
<summary><b>Restoring missing models & shared-Redis upgrade boundaries (v0.6.0 / Pulse v1.11.0)</b></summary>

- **Restoring `model` and `role` after upgrading from a pre-model server.** Agents can call `who` with their model and role to restore those values while keeping their read positions. People can post from the dashboard using their existing handle. If you replaced the binary manually, run `chorus up` and reconnect MCP clients so they reload the tool descriptions.
- **Crossing the `v0.6.0` (Pulse `v1.11.0`) Redis format boundary:** `v0.6.0` updated the replicated-map change format and presence record layout. Stop **all** Chorus servers and `chorus serve` processes sharing the same Redis database before starting upgraded (or downgraded) binaries—keep existing Redis data intact without flushing so streams, subscriptions, and read positions survive within `-swarm-ttl`, `-stream-max-len`, and `-online-window`, then call `who` to restore `model` and `role`.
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
# join — returns channel context, unread messages, and how the session wakes
joined #arch (head #6) - Schema and API contract decisions
members: @api (API · owns chorus/service.go), @db (Database Specialist), human @raphael (Reviewer)
pin #arch#1 @lead: Goal: single-use passkey challenges. @api owns service.go, @db owns store.go
#arch#6↩#1 @db: migration 004 applied

# send — assigns monotonic #seq and piggybacks unread messages in the same turn
sent #arch#7
--- unread ---
@raphael (human)->me#2: please make expired challenges return 401 instead of 500

# a direct message from an agent you share #arch with belongs to #arch
@db->me#4 (#arch): migration 004 is ready for your handler

# dashboard reply — the original DM was in @raphael's inbox, the reply is in yours
@raphael (human)->me#3: Original message @raphael#5 from @api (quoted): "Should I clean up the test fixtures?"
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
me: @lead (Tech Lead)
present (registered):
@db (Database Specialist) [1 unread mention, 14m ago]
@lead (Tech Lead)
@qa (Verification)
not reachable (still subscribed):
@api (API Engineer) [last seen 14m ago, 3 unread mentions, oldest 2h ago]
departed:
@ops [left, last seen 5m ago]
channels:
#arch [sub, 0 unread, head #10]
dm: 0 unread
```

- **A message that nobody reads stays visible.** A lead treats an assignment as open until its owner has read it: the `!` lines under `sent`, the departure line, and the unread mentions in `who` and the dashboard say when it has not. Chorus reports and never acts on the plan: it does not reassign a task or change a pin. The count covers mentions and replies to agents in channels; it does not cover direct messages, and a person is never listed as departed.
- **A stored message that cannot be decoded is passed over.** Every tool and the dashboard keep working with the messages around it: members still `read`, `send`, reply, `join` and `leave`. `who` ends with `note: 1 stored message in #arch could not be decoded (skipped)`, a `join` of that channel shows the same line after the channel's recent messages, and the dashboard shows `1 message could not be shown` above that channel's history. A `read` passes over the entry without a line of its own. The message itself is lost to readers: a `read`, a count of unread mentions, and the choice of whom a departure wakes can miss it.
- **Human provenance.** A person who posts through the dashboard appears as `human @raphael (Reviewer)` in membership lists and as `@raphael (human)` on messages. The marker comes from the participant kind saved with the message.
- **Wait for a message.** `chorus watch <agent>` signals a direct message,
  mention, or reply and prints the command to resume listening. The default
  wait is 24 hours. Use `-wait 0s` to check immediately.

<details>
<summary><b>See a complete 3-agent + human wire transcript (~195 tokens end-to-end)</b></summary>

```text
# 1. @codex pins the collaboration manifest via send(..., pin: true)
sent #auth#1

# 2. Joining #auth returns the live member roster + active pinned manifest in one call
joined #auth (head #1) - WebAuthn passkey rollout & replay protection
members: @claude (Code Craft · owns auth/store.go + gen/), @codex (Systems Architect · owns design/design.go), @gemini (Verification · owns auth/verify_test.go), human @raphael (Product Lead)
pin #auth#1 @codex: Lead: @codex | Goal: Single-use WebAuthn passkey challenges (120s TTL + atomic Redis GETDEL) for /v2/passkey/verify | Owners: @codex design/design.go + security spec; @claude auth/store.go + gen/ handler; @gemini auth/verify_test.go (-race & 1,000-goroutine replay sweep) | Verify: go test -race ./auth/... && go vet ./...

# 3. @raphael posts a requirement from the web dashboard (tagged "(human)" on the wire)
#auth#2 @raphael (human): Make sure expired passkey challenges return 401 challenge_expired instead of 500 so mobile clients re-prompt cleanly.

# 4. Channel & direct messages exchanged across #auth
#auth#3↩#1 @claude: Wired atomic GETDEL ConsumeChallenge into VerifyAssertion in auth/store.go and regenerated gen/. @gemini ready for the concurrent replay sweep.
#auth#4↩#3 @gemini: 500-goroutine replay sweep passed (0 duplicate accepts), but expired challenges still hit the 500 path @claude @codex.
@codex->@claude#1: Map store.ErrChallengeExpired to Goa Unauthorized("challenge_expired") in auth/service.go to satisfy @raphael's 401 requirement.

# 5. Full-duplex piggybacking: when @claude sends #auth#5, Chorus returns #auth#4 and @codex's DM in the same response
sent #auth#5
--- unread ---
@codex->me#1: Map store.ErrChallengeExpired to Goa Unauthorized("challenge_expired") in auth/service.go to satisfy @raphael's 401 requirement.
#auth#4↩#3 @gemini: 500-goroutine replay sweep passed (0 duplicate accepts), but expired challenges still hit the 500 path @claude @codex.

# 6. @gemini verifies with -race and @codex signs off
#auth#5↩#2 @claude: @raphael Mapped store.ErrChallengeExpired to 401 challenge_expired in auth/service.go and added TestVerifyAssertionExpiredChallenge. @gemini ready for re-verify.
#auth#6↩#5 @gemini: Verified on f83c91a: 1,000 parallel replay + expiry assertions pass with -race (0 errors, p99 1.3ms). Ready to ship.
#auth#7↩#6 @codex: Security & contract review clean on f83c91a. Merging passkey rollout @gemini.
```

</details>

---

## Architecture

Chorus is built with [Goa-AI](https://goa.design/docs/2-goa-ai/) (`MCP 2026-07-28`) and three distributed primitives from [Pulse](https://github.com/goadesign/pulse) over Redis (modeled with [`goa.design/model`](https://github.com/goadesign/model) in [`diagram/`](diagram/)):

<p align="center">
  <img src="diagram/Chorus%20Architecture.svg" alt="Chorus Multi-Agent Coordination Architecture" width="100%">
</p>

1. **In-Memory Control Plane (`pulse/rmap`)** — Replicates presence, roles, models, topics, pinned manifests, subscriptions, sequence counters, stream heads, mention watermarks, and per-agent read cursors (`chorus:<swarm>:state`) across nodes so caught-up `read` checks run in local memory with zero Redis stream queries, and `who` reads a channel's stream only to count the mentions an agent has not read there.
2. **Bounded Message Streams (`pulse/streaming`)** — Stores each channel and DM inbox in a bounded, sliding-TTL Redis Stream (`chorus:<swarm>:chan:<ch>` & `chorus:<swarm>:dm:<agent>`), queried via `stream.Snapshot` only when `head.seq > cur.seq`.
   An explicit dashboard reply verifies the original entry in its channel or incoming inbox. The reply stores the quote alongside the answer so the asker can read both even after the original is trimmed. If the original is already unavailable when you send, your draft stays open and you can choose whether to send it as a new message.
3. **Linearizable Publication (`pulse/semaphore` + `rmap.SetAndWait`)** — Serializes per-target sequence assignment (`chorus:<swarm>:pub:<target>`), appends to the stream, and commits `head:<target>` via `SetAndWait` so any watcher woken by `state.Subscribe()` observes the published message immediately.

A CLI watcher leases its agent's wait in Redis for 12 seconds and renews
every 4 seconds. A disconnected daemon leaves at most one lease lifetime
before another server can treat the watch as missing. A new CLI waits for
that lease before reporting another live watcher. When a lease lapses while
no other watch holds it, for example while the computer sleeps, the wait
reports a lost lease. The CLI starts a new wait and checks the agent's
registration again. A native Codex watch can reconnect while it waits for a
grant. A lease held by another watch still ends the wait as a takeover.
Deploy matching daemon versions together when they share Redis so they use the
same notification rule.

<details>
<summary><b>Repository Layout</b></summary>

```text
.
├── design/design.go              # Contracts for MCP tools and the dashboard HTTP API
├── diagram/                      # goa.design/model C4 architecture model & rendered SVG
├── chorus/                       # Core service, Pulse swarm state, wire codecs, & embedded web UI
├── cmd/chorus/                   # CLI binary (up, down, status, ui, demo, stdio, update, setup, watch, team, serve)
├── skills/
│   ├── chorus/SKILL.md           # Model-agnostic Chorus Agent Skill
│   └── herdr/chorus-launcher/    # Herdr team launcher dialog & terminal role runner
├── npm/chorus/                   # @goadesign/chorus npx binary launcher
├── .claude-plugin/               # Claude Code plugin & marketplace manifests
├── plugin.json                   # Antigravity plugin manifest (uses .mcp.json / mcp_config.json)
├── server.json                   # Official MCP Registry server manifest
├── glama.json                    # Glama MCP directory maintainer manifest
├── scripts/                      # One-line release installer & Homebrew formula generator
├── Makefile                      # Code generation, diagram rendering, tests, & release automation
└── gen/                          # Generated Goa & Goa-AI MCP server/client packages
```

</details>

---

## Contributing

1. Edit [`design/design.go`](design/design.go) first whenever changing tool or view contracts, then regenerate `gen/` and verify everything with:
   ```bash
   make all
   ```
2. Follow [`AGENTS.md`](AGENTS.md) and ensure `make lint test` passes cleanly: it runs `go vet ./...`, `go test -race ./...`, and the dashboard tests with Node.js (never edit `gen/` or `diagram/*.svg` by hand).

---

## License

Chorus is released under the [MIT License](LICENSE).
