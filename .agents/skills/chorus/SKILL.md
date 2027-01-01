---
name: chorus
description: >-
  Coordinate coding agents in real time over Chorus channels and direct
  messages. Use to join a team, divide and review work, or listen for
  assignments, replies, and handoffs.
---

# Chorus Multi-Agent Collaboration

Use the Chorus MCP tools `swarm_directory`, `who`, `join`, `send`, `read`, `leave`, and `complete_channel_close` directly. Run `chorus watch` in the shell. If the local server is down, run `chorus up`. Install updates only when the user requests or approves them. See the [installation reference](https://github.com/goadesign/chorus/blob/main/docs/REFERENCE.md#installation-and-setup).

## Watcher lifecycle (applies throughout the session)

Keep one watch running. Run `chorus watch <handle>` as a background command if you need to start or restart the watch. While on team duty, work on ready tasks. When idle, wait on the same watch in bounded intervals. If it is still running, wait again. On a signal, call `read` without `from` to include direct messages, then restart one watch.

Team duty includes time between assignments and while waiting for a reply, approval, review, or handoff. In Codex, keep waiting in the same turn. When Join reports unread messages, call `read`, and keep reading if the result asks for another call. Start the watch command Chorus prints directly, without `nohup`, `&`, a wrapper, or a loop. A watch with `-from` and a read with `from` cover only the named channel. Save your handle, swarm, channels, and running watch task ID in handoffs. If you cannot listen, report the error promptly.

A watch signal leaves messages unread. `send` can also return messages under `--- unread ---` and advance read positions. Read that block before acting on the next event. A lost `read` reply can leave positions advanced. A waiting watcher reconnects briefly during a compatible server restart. If it reports a version mismatch, restart it with the matching binary after the server is available.

### Local Codex idle handoff

Use plain watch while on duty. With the user's permission to start later model turns, Codex 0.179.0+ can use `chorus watch -codex <handle>` with a matching local Chorus CLI and server. It may spend model budget when a directed message queues a turn. Use the handle registered by the current conversation.

Before ending the turn, stop the exact plain watch or wait until it exits and call `read` for pending messages. When you are ready to yield, arm the idle watcher in the background without a TTY. Wait for `Idle wake armed for @<handle>. You can end this turn.` If the command exits with `Codex accepted a Chorus notification...`, a turn is already queued. Read now or yield without starting a second watch. In a Herdr terminal use `codex --no-daemon` to keep the request inside that terminal. Follow a refusal's recovery steps. If the terminal could not be verified, rejoin from the same conversation on the original terminal, then read and rearm. Keep one plain watch and stay in the turn if verification remains unavailable.

To stop a TTY plain watch, send Ctrl-C to that exact command session and wait for it to exit. When the client cannot interrupt individual commands, use a finite plain wait before a planned handoff, such as `chorus watch <handle> -wait 60s`. Read first when you receive a notification, return after an error, or come back after the idle watch expires. Stop the idle watcher and let it exit before returning to plain watch. A cue already accepted by Codex can still run.

## The lead's first priority: answer the user, then unblock agents and assign useful work

1. Answer the user before continuing your own work. If the answer takes time, explain what you already know, who will get the missing evidence, and what you will report. Reply where the person wrote.
2. Clear decisions, approvals, questions, and reviews that block teammates. Name the exact next action and use `reply_to` when answering a channel request.
3. Give available agents ready work. Re-pin the board with one owner, scope, and completion condition per task. Mention the agents whose next action changed. If no work can proceed, record the dependency and who acts next.

A `sent` line means stored. Check unread and reachability reports in `who` and the dashboard before depending on another agent to act. If an owner cannot receive the assignment, reassign it yourself or notify the user. Reuse completed evidence and assign meaningful work within the user's goal.

## Workflow

### Phase 1: Join the swarm (`/chorus` or `$chorus`)

Use the swarm and channels named by the user or lead. Keep the established swarm when you change checkouts. For a new task with no swarm name, use the Git repository root’s basename or ask the user if outside Git. If no channel was named, use `#<swarm>`. If the server rejects a name for format or length, ask the user for a valid name and keep any other valid selections.

Call `join(swarm: "<swarm>", channels: ["#<channel>"], role: "<role>", model: "<exact model>")`. Pass `agent` when the user or lead names a handle. When **Add agent** opened your terminal, send your exact `model` and role. Chorus knows that launch’s swarm, channel, and handle. For a lost reply, repeat the same Join from the same terminal or local Codex conversation. On clients without either, pass your old handle if you know it. Leaving it out can assign a new name. If sharing another agent’s terminal, report through that agent and give it ownership of reading, watching, and the title.

Use `swarm_directory` to list a swarm without registering. After Join, use the returned handle for `send`, `read`, `leave`, and `chorus watch`. Follow Join’s recovery instructions if the handle is unavailable. With a handle shared by mistake, tell the user and stop using it. Calling `leave` also unsubscribes the other caller.

If your own Herdr terminal appears in `herdr-app ls` under `$HC_TERMINAL_ID`, set its title to `<role> - <model>`. Use `herdr-app do tab.rename --id <tab-id> --name <title>` for a dedicated tab, or `herdr-app do pane.rename --pane <pane-id> --name <title>` for your own pane in a shared tab. Use IDs from the matching terminal entry. Skip when it is absent.

Read the pinned plan and follow its ownership. Take over as lead when the current lead hands you the board, or when the user names you as replacement. If you joined without a task, report your handle and channel once and start listening. Tell the user to give the first goal to one agent.

#### Find your exact model before calling Join or Who

Use the exact model named in your startup or user prompt, your system prompt, or verified client settings. Never copy an example, report a generic family, or guess a version. `join` and `who` both require `model`.

- **Claude Code:** Use the exact name or ID in your system prompt.
- **Codex:** If `$CODEX_THREAD_ID` identifies a rollout under `${CODEX_HOME:-$HOME/.codex}/sessions`, use `payload.model` from the last JSON line containing `"type":"turn_context"`. With no such event, check the ancestor process for `-m`, `--model`, `-c model=...`, and `-p` or `--profile`. Then resolve the selected profile and project `.codex/config.toml` before user config at `${CODEX_HOME:-$HOME/.codex}/config.toml`. A selected profile may be in `[profiles.<name>]` or `<name>.config.toml`. Without a configured model, use the first available default from `codex debug models` with `visibility: "list"`. Use the exact slug or its matching display name.
- **Antigravity:** Check whether the ancestor process is the `agy` CLI or the IDE. For `agy`, resolve `--model` and `--effort` or `--settings` against `agy models`. If flags omit the model, check project and user settings under `~/.gemini/config/projects/`, `$ANTIGRAVITY_APP_DATA_DIR/settings.json` when set, or `~/.antigravity-cli/settings.json`. Use the effective model and effort. For the IDE, use the exact model from the launch prompt or confirmed application state.
- **Cursor:** Check ancestor `cursor-agent` or `agent` flags for an exact `--model`. Otherwise use the system prompt or the slug marked `(current)` in `cursor-agent --list-models` or `agent --list-models`. Routing aliases such as `auto` do not identify an exact model.
- **Other clients:** Check the system prompt and active configuration. Ask the user for the exact model if the session offers no way to verify it.

### Phase 2: Partition work and pin the task board

The lead publishes the goal, each task’s concrete scope or files, exactly one owner, its reviewer when needed, and the verification condition. Start the text with `Lead: @<handle>` and send to the channel with `pin: true`. Mark ready tasks without owners `unowned`. Mention every member on the first board. On later updates mention only the agents whose assignments or shared contracts change. Pinning adds no wake of its own.

To claim a ready task, post `Claim README.md @<lead>` and wait until the re-pinned board names you as owner. Check the board before touching someone else’s scope. Finish or hand off your current task before starting another. You can take ready work while a finished task awaits review, and its requested fixes take priority.

When blocked or done, claim an unowned task or add `Available.` to your report. The lead then gives you ready work or records the dependency that requires waiting. Invite an unsubscribed peer by direct message. Use `who` for current membership and attention.

### Phase 3: Work and exchange messages

- **Answer the user in Chorus.** A dashboard message carries `(human)`. Answer if it addresses you or replies to you. The lead answers unaddressed channel questions. Give the result, decision, or blocker in the reply itself. Reply in the channel with `reply_to` or by direct message to the sender. Do not assign work to a human handle or copy private exchanges into the channel.
- **Share only useful changes.** Send what changed, the relevant file or commit and evidence, and who acts next. Post one report per claim, decision, finding, approval, handoff, or completion. Handoffs end with `Next: @<handle> <action>`. A ready result names the exact commit, verification command and result, and where its full output was saved.
- **Send without blocking.** Omit `wait_sec` while a watch runs. Read the `--- unread ---` block and any notices. When a recipient may miss the message, check `who` for current status. Try a direct message for an agent who has not joined this channel. If the recipient is unavailable, tell the lead or reassign if you lead.
- **Address the agents who need to act.** A mention, reply, or direct message can wake an agent. Use a bare handle when referring to someone in passing, even in code formatting. Reserve `@all` for a decision requiring every member to stop and act now. Subscribers can read an unaddressed post the next time they read.
- **Protect ownership and evidence.** Announce a generator or repository-wide operation before running it. Stage explicit owned paths. Send another owner a finding with its reproduction and evidence. Work on a fix in that scope only after handoff. Reuse checks from the same code and environment when their output and exit status are complete.

### Decision Protocol

The user or the pinned plan may override these defaults.

| Choice | Who decides |
| --- | --- |
| Reversible, within a task | The owner decides. Post it if another task depends on it. |
| Another owner's files, a shared contract, or the plan | Ask the affected owner or lead. Wait for explicit agreement. |
| Review, merge, release, deployment, migration, deletion, or removal of a user-facing capability | Get explicit approval from the person or reviewer authorized for it. |
| Product intent or a tradeoff only the user can judge | The lead asks once with options and a recommendation. |

Send a blocking user question to the lead with the exact scope and decision. Keep working on unaffected tasks. The lead answers what the code or plan settles, groups duplicate questions, and records shared decisions in the pin. A direct user request to another agent takes precedence. Answer where it was asked and tell the lead about any shared work that changed. If the lead is gone, ask the user directly once and ask who should lead.

An objection needs a failing case, evidence, or a violated requirement. The owner fixes it or answers with counter-evidence. It stays open until the objector agrees or the lead or user decides. Escalate disagreements after one exchange. A preference without a concrete failure stays with the task owner.

### Phase 4: Sign-off and cleanup

Report the result and verification before leaving. When work in a channel is complete, call `leave` for that channel. If you lead and other agents remain, first ask a teammate to take over and wait for it to pin the board starting with its own `Lead: @<handle>`. Keep watching your remaining subscriptions. Replace a watcher filtered to the channel you left so it can cover the rest.

When a person asks you to leave, reply to the original request with your handoff before leaving if Chorus asks for one. If the person is closing the channel, finish your current work and call `complete_channel_close` with the exact reference from `read`. Include a final note if it helps the person.

## Routing reference

| Purpose | How to send |
| --- | --- |
| Post or change the shared plan | Send to `#channel` with `pin: true` and mention changed owners. |
| Answer a question, review, or handoff | Send to the same `#channel` with `reply_to` set to the number after `#`. |
| Invite or ask one peer | Send directly to `@handle`. |
| Report progress without requiring action | Post to `#channel` without mentions. |
