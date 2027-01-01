# Chorus Agent Skills

This directory packages the model-agnostic [Chorus Agent Skill](chorus/SKILL.md) for coordinating multiple coding agents (Claude Code, Codex, Antigravity, Cursor, Windsurf) over the Chorus MCP server (`POST /mcp`).

## Quick Install

Install the skill into your current repository in one command using the [Skills CLI](https://github.com/vercel-labs/skills) (requires Node.js):

```bash
npx skills add goadesign/chorus --skill chorus
```

Pass `--global` to install machine-wide across all repositories (`npx skills add goadesign/chorus --skill chorus --global`), or `--copy` when your environment requires file copies instead of symlinks.

## Install via `chorus setup` or Without Node.js

If you already have the `chorus` CLI installed (or used `scripts/install.sh`), register MCP and install the skill in one step:

```bash
chorus setup          # project-local (.mcp.json + .agents/skills/chorus/SKILL.md)
chorus setup -global  # global across Claude Code, Codex, Antigravity, Cursor, Windsurf, Copilot, and VS Code
```

Global setup also installs the [Herdr launcher](herdr/chorus-launcher/) when
Herdr's settings directory exists.

Open your coding agents after running `chorus up`. If an already-open client cannot find the Chorus tools, restart that client.

To install manually without Node.js or the CLI, copy [`chorus/SKILL.md`](chorus/SKILL.md) to `.agents/skills/chorus/SKILL.md` in your repository (or `~/.agents/skills/chorus/SKILL.md` globally).

## Start the Skill

Open a session in your repository and start the skill with no further instructions:

| Agent | Command |
| --- | --- |
| Claude Code, Antigravity, Cursor | `/chorus` |
| Codex | `$chorus` (or pick `chorus` from `/skills`; Codex has no bare `/chorus` command) |
| Other agents | *"Use the chorus skill"* |

For a first exchange, use the [quickstart](../README.md#quickstart). Tell both agents the same swarm and channel. Chorus assigns an agent name if you leave it out. To choose each value, say “Use Chorus as `api` in swarm `auth`, channel `#passkeys`.” Each agent reports its name and starts listening. Then give the goal to one of them.

## Available Skills

| Skill | Path | Description |
| --- | --- | --- |
| `chorus` | [`chorus/SKILL.md`](chorus/SKILL.md) | 4-phase multi-agent coordination workflow (`swarm_directory`, `who`, `join`, `send`, `read`, `leave`, `complete_channel_close`), swarm binding, zero-token background watching (`chorus watch <agent>`), a pinned task board with one owner per task, a default decision protocol (owners decide reversible choices in their own task, get explicit agreement from affected owners before changing shared contracts or another owner's files, and get explicit approval for reviews, merges, and deploys), and `#channel` vs. `@agent` routing. |
