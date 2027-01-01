"""Discover and start one ordinary peer from a Chorus channel."""

import base64
import hashlib
import http.client
import ipaddress
import json
import os
import re
import stat
import subprocess
import sys
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.parse import quote, urlsplit

from launch import (
    CLIENTS, NAME_PATTERN, agent_command, app_command, client_argv, discover, launch_model_instruction,
    model_choices, model_rows, validate,
)


# Herdr documents these commands in its programs.json guide. Add agent uses
# only these client families and honors their overrides below.
PEER_PROGRAM_DEFAULTS = {
    "codex": ("Codex", ("codex", "--no-daemon")),
    "claude": ("Claude Code", ("claude",)),
    "cursor": ("Cursor", ("agent",)),
    "antigravity": ("Antigravity", ("agy",)),
}
ANTIGRAVITY_CONNECTION_ERRORS = {
    "setup_required": "connection_required",
    "conflict": "configuration_conflict",
    "workspace_conflict": "workspace_configuration_conflict",
}
ANTIGRAVITY_CONNECTIONS = ("ready", *ANTIGRAVITY_CONNECTION_ERRORS)
TERMINAL_ADDRESS = re.compile(r"t[1-9][0-9bcdfghjkmnpqrstvwxyz]{0,6}")


class SetupRequired(ValueError):
    """An installed client has a known, user-facing setup step."""


class ProgramNotInstalled(SetupRequired):
    """The selected client's command was not found in the checkout."""


class ClientUnavailable(Exception):
    """A supported client cannot be offered for one of the dashboard setup reasons."""


class TargetChanged(RuntimeError):
    """The saved channel or local team no longer matches the target."""

    def __init__(self, reason, message):
        super().__init__(message)
        self.reason = reason


def refused(reason):
    """Return a definitive refusal before Herdr could have opened a terminal."""
    return {"refused": {"reason": reason}}


def load_programs(app_home):
    """Read one snapshot of Herdr's documented program overrides."""
    try:
        with (app_home / "programs.json").open(encoding="utf-8") as source:
            config = json.load(source)
    except FileNotFoundError:
        return {}
    except (OSError, ValueError):
        raise SetupRequired("Check Herdr's programs.json, then reopen Add agent.") from None
    programs = config.get("programs", {}) if isinstance(config, dict) else None
    if not isinstance(programs, dict):
        raise SetupRequired("Check Herdr's programs.json, then reopen Add agent.")
    return programs


def peer_program(programs, key):
    """Apply one supported override without substituting for invalid settings."""
    if key not in PEER_PROGRAM_DEFAULTS:
        raise SetupRequired("Choose Codex, Claude Code, Cursor, or Antigravity to add an agent from Chorus.")
    name, command = PEER_PROGRAM_DEFAULTS[key]
    override = programs.get(key, {})
    guidance = f"Check the {name} entry in Herdr's programs.json, then reopen Add agent."
    if not isinstance(override, dict):
        raise SetupRequired(guidance)
    program = {
        "key": key,
        "name": override.get("name", name),
        "run": override.get("run", list(command)),
    }
    try:
        agent_command(program)
    except ValueError:
        raise SetupRequired(guidance) from None
    if program["run"][0].startswith("-") or any(ord(char) < 32 for part in program["run"] for char in part):
        raise SetupRequired(guidance)
    if key != "codex" and len(program["run"]) != 1:
        raise SetupRequired(guidance)
    if key == "codex":
        bypass_flags = {CLIENTS[key]["yolo"], "--yolo"}
        if any(arg.partition("=")[0] in bypass_flags for arg in program["run"][1:]):
            raise SetupRequired(f"Remove the fixed permission bypass from the {name} command and choose it in Chorus.")
    return program


def resolve_peer_program(program, root, execute):
    """Resolve an executable in the checkout and identify the exact launch offer."""
    # whence -p alone skips functions and aliases, which could silently choose
    # a different client. Check how zsh would actually resolve the command first.
    script = r"""
        builtin cd -- "$1" || exit
        case "$(builtin whence -w -- "$2")" in
            (*": command") builtin printf '\0command\0%s\0' "$(builtin whence -p -- "$2")" ;;
            (*": function") builtin printf '\0function\0\0' ;;
            (*": none") builtin printf '\0missing\0\0' ;;
            (*) builtin printf '\0unsupported\0\0' ;;
        esac
    """
    guidance = f"Set {program['name']} to an installed executable in Herdr, then reopen Add agent."
    try:
        shell_output = execute(["/bin/zsh", "-lic", script, "/bin/zsh", str(root), program["run"][0]])
        kind, path, tail = shell_output.rsplit("\0", 3)[1:]
    except (OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        raise SetupRequired(guidance) from None
    if kind == "missing":
        raise ProgramNotInstalled(guidance)
    if kind == "function":
        raise SetupRequired(
            f"Set {program['name']} to the client executable or an executable wrapper in Herdr, then reopen Add agent."
        )
    if kind != "command" or not path or tail:
        raise SetupRequired(guidance)
    executable = Path(root) / path
    try:
        resolved = executable.resolve(strict=True)
        identity = resolved.stat()
    except OSError:
        raise SetupRequired(guidance) from None
    if not stat.S_ISREG(identity.st_mode) or not os.access(executable, os.X_OK):
        raise SetupRequired(guidance)

    # Keep the invoked path, including its basename, for executable shims.
    # The resolved file is part of the offer so retargeting a shim invalidates it.
    facts = [program["key"], program["run"], str(executable), str(resolved),
             identity.st_dev, identity.st_ino, identity.st_size, identity.st_mtime_ns]
    digest = hashlib.sha256(json.dumps(facts).encode("utf-8")).digest()
    option = base64.b32encode(digest[:16]).decode("ascii").rstrip("=").lower()
    return {**program, "run": [str(executable), *program["run"][1:]]}, option


def dashboard_options(request, app, core, app_home, execute):
    """Return available clients and setup reasons from the selected team's checkout."""
    if (not isinstance(request, dict) or set(request) != {"target", "antigravity_connection"}
            or request["antigravity_connection"] not in ANTIGRAVITY_CONNECTIONS):
        return refused("team_changed")
    try:
        target = request["target"]
        inspect_target(target, app, core)
    except TargetChanged as error:
        return refused(error.reason)
    except (KeyError, TypeError, ValueError):
        return refused("team_changed")
    except (OSError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        return refused("herdr_unavailable")

    def issue(key, name, reason):
        """Report what the launcher found so the daemon can show the next step."""
        return {"client": key, "name": name, "problem": {"kind": "issue", "value": reason}}

    clients = []
    unavailable = []
    try:
        programs = load_programs(app_home)
    except SetupRequired:
        unavailable = [
            issue(key, name, "programs_invalid")
            for key, (name, _) in PEER_PROGRAM_DEFAULTS.items()
        ]
        return {"options": {"clients": clients, "unavailable": unavailable}}
    def discover_peer(key):
        name, _ = PEER_PROGRAM_DEFAULTS[key]
        try:
            program = peer_program(programs, key)
        except SetupRequired:
            return None, issue(key, name, "program_unsupported")
        try:
            agent, option = resolve_peer_program(program, Path(target["root"]), execute)
            offer, _, _ = dashboard_offer(agent, option, target, execute, request["antigravity_connection"])
        except ProgramNotInstalled:
            return None, None
        except SetupRequired:
            return None, issue(key, program["name"], "program_unsupported")
        except ClientUnavailable as error:
            return None, issue(key, program["name"], str(error))
        return offer, None

    with ThreadPoolExecutor(max_workers=len(PEER_PROGRAM_DEFAULTS)) as probes:
        for client, missing in probes.map(discover_peer, PEER_PROGRAM_DEFAULTS):
            if client is not None:
                clients.append(client)
            if missing is not None:
                unavailable.append(missing)
    return {"options": {"clients": clients, "unavailable": unavailable}}


def dashboard_offer(agent, option, target, execute, antigravity_connection):
    """Check the connection and derive choices supported by this exact executable."""
    def client_command(argv):
        return execute(checkout_command(argv, target["root"]))

    key = agent["key"]
    if key == "antigravity":
        if antigravity_connection != "ready":
            raise ClientUnavailable(ANTIGRAVITY_CONNECTION_ERRORS[antigravity_connection])
        connection, may_ask_approval = [], True
    else:
        try:
            connection, may_ask_approval = connection_options(agent, target, client_command)
        except (OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
            raise ClientUnavailable("connection_required") from None
    try:
        details = discover(agent, client_command, catalog=dashboard_model_choices)
    except (OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        raise ClientUnavailable("program_unsupported") from None
    custom = details["model_supported"]
    default_efforts = details["efforts"] if key == "claude" else []
    models = []
    variants = {}
    for model in details["models"]:
        efforts = default_efforts
        if key in {"codex", "antigravity"} and details["thinking_supported"]:
            efforts = model.get("efforts", [])
        models.append({"id": model["id"], "name": model["name"], "efforts": efforts})
        if "variants" in model:
            variants[model["id"]] = model["variants"]
    model_list = "not_supported"
    if custom:
        model_list = "failed" if details["error"] else "listed"
    return {
        "client": key,
        "name": agent["name"],
        "option": option,
        "model_list": model_list,
        "models": models,
        "default_model": {"efforts": default_efforts},
        "custom_model": {"allowed": custom, "efforts": default_efforts if custom else []},
        "permission_bypass": {"available": bool(details["yolo_flag"]), "effect": CLIENTS[key]["yolo_effect"]},
        "may_ask_approval": may_ask_approval,
    }, connection, variants


def dashboard_model_choices(key, output, efforts):
    """Offer exact launch IDs while keeping Antigravity families selectable."""
    if key == "cursor":
        return [{"id": model, "name": name} for model, name in model_rows(key, output)]
    models = model_choices(key, output, efforts)
    if key == "antigravity":
        advertised = dict(model_rows(key, output))
        for model in models:
            if model["id"] not in advertised:
                model["id"] = next(iter(model["variants"].values()))
    return models


def checkout_command(argv, root):
    """Enter the verified checkout and preserve the shell's process ID on exec."""
    script = r'\builtin cd -- "$1" || \builtin exit; \builtin shift; \builtin exec "$@"'
    return ["/bin/zsh", "-lic", script, "/bin/zsh", root, *argv]


def dashboard_start(request, app, core, app_home, directory, execute):
    """Recheck and launch the choice from the request that consumed the server offer."""
    if (not isinstance(request, dict) or set(request) != {"target", "handle", "choice", "antigravity_connection"}
            or not isinstance(request["handle"], str) or not NAME_PATTERN.fullmatch(request["handle"])
            or request["antigravity_connection"] not in ANTIGRAVITY_CONNECTIONS):
        return refused("option_changed")
    try:
        target, choice = request["target"], request["choice"]
        tab, anchor = inspect_target(target, app, core)
    except TargetChanged as error:
        return refused(error.reason)
    except (KeyError, TypeError, ValueError):
        return refused("team_changed")
    except (OSError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        return refused("herdr_unavailable")

    handle = request["handle"]
    pending = directory / f"{attempt_row(target)}.starting"
    claimed = pending.exists()
    try:
        previous = attempt_terminal(target, tab, core)
    except (KeyError, TypeError, OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        return {"uncertain": {}} if claimed else refused("herdr_unavailable")
    if previous is not None or claimed:
        if previous is not None and "running" in previous:
            return previous
        return {"uncertain": {}}
    try:
        agent, connection = select_dashboard_agent(choice, target, app_home, execute, request["antigravity_connection"])
    except (ClientUnavailable, ValueError):
        return refused("option_changed")
    try:
        result = split_peer(target, handle, agent, connection, anchor, app, pending)
        terminal = result["terminal"]
        if not TERMINAL_ADDRESS.fullmatch(terminal):
            return {"uncertain": {}}
    except (KeyError, TypeError, OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        return {"uncertain": {}}
    return {"running": {"terminal": terminal, "handle": handle}}


def select_dashboard_agent(choice, target, app_home, execute, antigravity_connection):
    """Recompute the chosen client and verify the exact selection against its capabilities."""
    if not isinstance(choice, dict) or set(choice) != {"option", "model", "effort", "bypass_permissions"}:
        raise ValueError("Missing launch choice")
    option = choice["option"]
    bypass = choice["bypass_permissions"]
    if not isinstance(option, str) or not re.fullmatch(r"[a-z2-7]{26}", option) or not isinstance(bypass, bool):
        raise ValueError("Invalid launch choice")
    programs = load_programs(app_home)
    for key in PEER_PROGRAM_DEFAULTS:
        try:
            program = peer_program(programs, key)
            agent, current_option = resolve_peer_program(program, Path(target["root"]), execute)
        except SetupRequired:
            continue
        if current_option == option:
            offer, connection, variants = dashboard_offer(agent, current_option, target, execute, antigravity_connection)
            break
    else:
        raise ValueError("The offered executable changed")

    model = chosen_value(choice["model"], "exact")
    available = offer["default_model"]
    if model is not None:
        available = next((item for item in offer["models"] if item["id"] == model), None)
        if available is None:
            available = offer["custom_model"]
            if not available["allowed"]:
                raise ValueError("This client does not accept a custom model")
    effort = chosen_value(choice["effort"], "level")
    if effort is not None and effort not in available["efforts"]:
        raise ValueError("The selected model does not offer this effort")
    if bypass and not offer["permission_bypass"]["available"]:
        raise ValueError("This client does not offer a permission bypass")
    if effort is not None and model in variants:
        model, effort = variants[model][effort], None
    agent.update(id=attempt_row(target), model=model, thinking=effort, yolo=bypass)
    validate({
        "space": target["space"], "root": target["root"], "swarm": target["channel"][1:],
        "agents": [agent],
    })
    return agent, connection


def chosen_value(choice, kind):
    """Decode the required explicit default or exact model or effort choice."""
    if isinstance(choice, dict) and set(choice) == {"kind", "value"}:
        if choice["kind"] == "client_default" and choice["value"] == {}:
            return None
        if choice["kind"] == kind and isinstance(choice["value"], str) and choice["value"]:
            return choice["value"]
    raise ValueError("Invalid model or effort choice")


def dashboard_start_status(request, app, core):
    """Report a verified terminal in the chosen team, or leave the start uncertain."""
    if not isinstance(request, dict) or set(request) != {"target"}:
        return {"uncertain": {}}
    try:
        target = request["target"]
        tab, _ = inspect_target(target, app, core)
        observed = attempt_terminal(target, tab, core)
    except (KeyError, TypeError, OSError, ValueError, RuntimeError, TimeoutError, subprocess.SubprocessError):
        observed = None
    return observed if observed is not None else {"uncertain": {}}


def attempt_row(target):
    """Name the attempt's chorus.row label and start file, which never change with the agent's handle."""
    return "peer-" + target["attempt"]


def attempt_terminal(target, tab, core):
    """Find the exact attempt's terminal and the handle on its label.

    Absence is distinct from mismatched evidence. The label only says which
    handle Chorus should check: the server proves it against its own record.
    """
    row = attempt_row(target)
    rows = core(["ls", "--all", "--json", "--label", f"chorus.row={row}"])["terminals"]
    if not rows:
        return None
    if len(rows) != 1:
        return {"uncertain": {}}
    address = rows[0]["address"]
    if not TERMINAL_ADDRESS.fullmatch(address) or not any(terminal["terminal"] == address for terminal in tab["terminals"]):
        return {"uncertain": {}}
    terminal = core(["get", address, "--json"])
    expected = {
        "chorus.project": target["root"],
        "chorus.swarm": target["swarm"],
        "chorus.row": row,
    }
    labels = terminal.get("labels", {})
    handle = labels.get("chorus.handle")
    if (any(labels.get(key) != value for key, value in expected.items())
            or not isinstance(handle, str) or not NAME_PATTERN.fullmatch(handle)):
        return {"uncertain": {}}
    state = terminal.get("state")
    if state == "live":
        return {"running": {"terminal": address, "handle": handle}}
    if state == "finished":
        return {"ended": {"terminal": address, "handle": handle}}
    return {"uncertain": {}}


def inspect_target(target, app, core):
    """Verify the selected channel and local checkout independent of the focused window."""
    fields = {
        "space", "tab", "root", "terminal", "member", "process", "swarm", "channel", "team", "origin",
        "attempt", "generation",
    }
    if not isinstance(target, dict) or set(target) != fields or any(
        not isinstance(value, str) or not value or any(ord(char) < 32 for char in value)
        for value in target.values()
    ):
        raise ValueError("Reopen Add agent from your Chorus channel.")
    if (
        not Path(target["root"]).is_absolute()
        or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}", target["swarm"])
        or not re.fullmatch(r"#[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}", target["channel"])
        or not re.fullmatch(r"[1-9][0-9]*", target["generation"])
        or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}", target["member"])
        or not re.fullmatch(r"[1-9][0-9]*:[a-f0-9]{64}", target["process"])
        or not re.fullmatch(r"[a-f0-9]{64}", target["team"])
        or not re.fullmatch(r"[a-z2-7]{26}", target["attempt"])
        or not TERMINAL_ADDRESS.fullmatch(target["terminal"])
    ):
        raise ValueError("The selected channel or Herdr team is invalid. Reopen Add agent in Chorus.")
    verify_subscription(target)
    layout = app(["ls"])
    space = next((s for s in layout["spaces"] if s["id"] == target["space"] and s["machine"] is None), None)
    tab = next((t for t in space["tabs"] if t["id"] == target["tab"]), None) if space else None
    anchor = next((p for p in tab["terminals"] if p["terminal"] == target["terminal"]), None) if tab else None
    if anchor is None:
        raise TargetChanged("team_changed", "The selected local team tab moved or closed. Reopen Add agent in Chorus.")
    terminal = core(["get", target["terminal"], "--json"])
    labels = terminal.get("labels", {})
    if (
        terminal.get("state") != "live"
        or labels.get("chorus.swarm") != target["swarm"]
        or labels.get("chorus.handle") != target["member"]
        or labels.get("chorus.process-start") != target["process"]
        or (labels.get("chorus.project") or terminal.get("cwd")) != target["root"]
        or not Path(target["root"]).is_dir()
    ):
        raise TargetChanged("team_changed", "The selected agent's local checkout changed. Reopen Add agent in Chorus.")
    return tab, anchor


def local_chorus(url):
    """Open only the loopback endpoint supplied by the Chorus dashboard."""
    origin = urlsplit(url)
    if (
        origin.scheme != "http" or not origin.hostname or origin.username or origin.password
        or origin.path or origin.query or origin.fragment
        or (origin.hostname != "localhost" and not ipaddress.ip_address(origin.hostname).is_loopback)
    ):
        raise ValueError("Add agent requires the local Chorus dashboard.")
    return http.client.HTTPConnection(origin.hostname, origin.port, timeout=6)


def verify_subscription(target):
    """Ask the same loopback Chorus server for the current channel's verified teams."""
    swarm, channel = quote(target["swarm"], safe=""), quote(target["channel"][1:], safe="")
    generation = quote(target["generation"], safe="")
    conn = local_chorus(target["origin"])
    try:
        conn.request("GET", f"/swarms/{swarm}/channels/{channel}/herdr-teams?generation={generation}",
                     headers={"Accept": "application/json"})
        reply = conn.getresponse()
        if reply.status in (404, 409):
            raise TargetChanged("channel_changed", "The selected channel closed. Reopen Add agent in the current channel.")
        if reply.status != 200:
            raise RuntimeError("Chorus could not verify this channel's local team. Reopen Add agent in Chorus.")
        selection = json.load(reply)
        if selection["generation"] != target["generation"]:
            raise TargetChanged("channel_changed", "The selected channel changed. Reopen Add agent in the current channel.")
        if not any(
            team["id"] == target["team"] and team["folder"] == target["root"] for team in selection["teams"]
        ):
            raise TargetChanged("team_changed", "This Herdr team is no longer available in the channel. Reopen Add agent in Chorus.")
    finally:
        conn.close()


def connection_help(agent):
    """Explain how to recover without including private client configuration."""
    return (
        f"Connect {agent['name']} to this local Chorus server, then reopen Add agent. "
        "For a new connection, run `chorus setup --global`."
    )


def connection_options(agent, target, execute_client):
    """Return launch arguments and whether the client may ask for project approval."""
    agent_command(agent)
    client = agent["key"]
    if client not in PEER_PROGRAM_DEFAULTS:
        raise ValueError("Start this client from Herdr and join the channel using the Chorus skill.")
    root = Path(target["root"])
    error = connection_help(agent)
    if client == "codex":
        try:
            resolved = json.loads(execute_client([*agent["run"], "mcp", "get", "chorus", "--json"]))
        except ValueError:
            raise ValueError(error) from None
        if not isinstance(resolved, dict) or not isinstance(resolved.get("transport"), dict):
            raise ValueError(error)
        server = resolved["transport"]
        if (not resolved.get("enabled") or server.get("type") != "streamable_http"
                or not same_chorus_endpoint(server.get("url"), target["origin"])
                or server.get("http_headers_helper") or terminal_header(server.get("http_headers")) is not None):
            raise ValueError(error)
        header = terminal_header(server.get("env_http_headers"))
        if header == "HC_TERMINAL_ID":
            return [], False
        if header is None:
            return ["-c", 'mcp_servers.chorus.env_http_headers.Chorus-Terminal="HC_TERMINAL_ID"'], False
        raise ValueError(error)

    if len(agent["run"]) != 1:
        raise ValueError(f"Select the installed {agent['name']} client directly in Herdr, then reopen Add agent.")
    try:
        server, may_require_approval = configured_json_server(client, root)
    except SetupRequired:
        raise
    except (OSError, ValueError):
        raise ValueError(error) from None
    if not server or (
        server.get("type", "http") != "http" or server.get("headersHelper")
        or not same_chorus_endpoint(server.get("url"), target["origin"])
    ):
        raise ValueError(error)
    forms = {"${HC_TERMINAL_ID}", "${HC_TERMINAL_ID:-}"} if client == "claude" else {"${env:HC_TERMINAL_ID}"}
    if terminal_header(server.get("headers")) in forms:
        return [], may_require_approval
    raise ValueError(error)


def configured_json_server(client, root):
    """Read the highest-priority Chorus entry and any saved project approval."""
    def object_value(value):
        if not isinstance(value, dict):
            raise ValueError("The client MCP configuration must use JSON objects.")
        return value

    def read(path):
        try:
            with path.open() as source:
                return object_value(json.load(source))
        except FileNotFoundError:
            return {}

    def chorus_entry(profile):
        servers = object_value(profile.get("mcpServers", {}))
        return object_value(servers["chorus"]) if "chorus" in servers else None

    if client == "claude":
        config = os.environ.get("CLAUDE_CONFIG_DIR")
        settings_dir = Path(config) if config else Path.home() / ".claude"
        user = read(Path(config) / ".claude.json" if config else Path.home() / ".claude.json")
        managed = (Path("/Library/Application Support/ClaudeCode"), Path("/etc/claude-code"))
        if any((folder / name).is_file() for folder in managed for name in ("managed-mcp.json", "managed-settings.json")):
            raise SetupRequired("Ask your Claude Code administrator to verify the Chorus connection, then start Claude Code from Herdr.")
        root = root.resolve()
        projects = object_value(user.get("projects", {}))
        local = object_value(projects.get(str(root), {}))
        if claude_lists_chorus(local, "disabledMcpServers"):
            raise SetupRequired("Enable Chorus from /mcp in Claude Code for this checkout, then reopen Add agent.")
        entry = chorus_entry(local)
        if entry is not None:
            return entry, False
        entry = chorus_entry(read(root / ".mcp.json"))
        if entry is None:
            return chorus_entry(user), False
        settings = (
            read(settings_dir / "settings.json"),
            read(root / ".claude" / "settings.json"),
            read(root / ".claude" / "settings.local.json"),
        )
        return entry, not claude_project_approved(root, local, settings)

    managed = (Path("/Library/Application Support/Cursor"), Path("/etc/cursor"))
    if any((folder / "private-inference.toml").is_file() for folder in managed):
        raise ValueError("Managed Cursor settings require an administrator to verify this connection.")
    # Cursor decides project approval in its own terminal. The project
    # entry takes precedence even if a user entry points at the same server.
    entry = chorus_entry(read(root / ".cursor" / "mcp.json"))
    if entry is not None:
        return entry, True
    return chorus_entry(read(Path.home() / ".cursor" / "mcp.json")), False


def claude_project_approved(root, workspace, settings):
    """Honor known refusals and Claude's documented saved project approvals."""
    if any(claude_lists_chorus(profile, "disabledMcpjsonServers") for profile in (workspace, *settings)):
        raise SetupRequired("Claude Code settings reject the Chorus connection for this checkout. "
                            "Review disabledMcpjsonServers in Claude Code settings, then reopen Add agent.")
    user, shared, local = settings
    enabled = "enabledMcpjsonServers"
    enable_all = "enableAllProjectMcpServers"
    sources = [user]
    if workspace.get("hasTrustDialogAccepted") is True:
        sources.append(shared)
        if enabled in local or enable_all in local:
            index = subprocess.run(
                ["git", "ls-files", "-z", "--", ".claude/settings.local.json"], cwd=root,
                stdin=subprocess.DEVNULL, capture_output=True, timeout=6,
            )
            if index.returncode:
                return False
            if not index.stdout:
                sources.append(local)
    approve_all = next((profile[enable_all] for profile in reversed(sources) if enable_all in profile), False)
    return approve_all is True or any(claude_lists_chorus(profile, enabled) for profile in sources)


def claude_lists_chorus(profile, field):
    """Read a saved Claude approval or disable list without interpreting other settings."""
    names = profile.get(field, [])
    if not isinstance(names, list):
        raise ValueError("Claude Code's saved server decisions must be a list.")
    return "chorus" in names


def terminal_header(headers):
    """Read the one terminal header, treating a case-folded duplicate as invalid."""
    if headers is None:
        return None
    if not isinstance(headers, dict):
        raise ValueError("The client MCP headers must use a JSON object.")
    values = [value for name, value in headers.items() if name.casefold() == "chorus-terminal"]
    if not values:
        return None
    return values[0] if len(values) == 1 and isinstance(values[0], str) else ""


def same_chorus_endpoint(url, origin):
    """Allow local setup's localhost spelling without redirecting credentials."""
    if not isinstance(url, str):
        return False
    actual, expected = urlsplit(url), urlsplit(origin)
    same_host = actual.hostname == expected.hostname or {actual.hostname, expected.hostname} <= {"localhost", "127.0.0.1"}
    return (same_host and actual.scheme == "http" and actual.path == "/mcp" and actual.port == expected.port
            and not (actual.username or actual.password or actual.query or actual.fragment))


def split_peer(target, handle, agent, connection, anchor, app, pending):
    """Claim the attempt before opening a terminal that will label itself and join as handle."""
    # The desktop split cannot set labels at creation. Give the terminal
    # process a short entry point that claims its own address before it
    # executes the agent, so even an immediate join gets the right binding.
    labels = [
        f"chorus.project={target['root']}", f"chorus.swarm={target['swarm']}",
        f"chorus.handle={handle}", "chorus.assigned-identity=true",
        f"chorus.agent={agent['key']}", f"chorus.row={agent['id']}",
        "chorus.options=" + json.dumps({key: agent[key] for key in ("model", "thinking", "yolo")}),
    ]
    client = client_argv(agent, peer_prompt(target, agent, handle))
    if connection:
        client = [*client[:-1], *connection, "--", client[-1]]
    argv = [
        sys.executable, "-B", str(Path(__file__).resolve()), str(pending), json.dumps(labels),
        target["origin"], target["swarm"], target["channel"], target["generation"], handle, *client,
    ]
    try:
        with pending.open("x"):
            pass
    except FileExistsError:
        raise RuntimeError("Herdr could not confirm the earlier start. Check the team tab before starting another agent.") from None
    # Until Herdr identifies the terminal, a transport error cannot tell us
    # whether the split succeeded. Keep the attempt and leave every pane alone.
    # Replace the starting shell so the proof covers the terminal's root
    # process, which is preserved again when Python executes the client.
    command = checkout_command(argv, target["root"])
    return app_command(app, "pane.split", pane=anchor["pane"], direction="right", argv=command)


def run_peer(pending, labels, origin, swarm, channel, generation, handle, argv):
    """Prepare the confirmed first join before this terminal executes the client."""
    terminal = os.environ.get("HC_TERMINAL_ID", "")
    if not TERMINAL_ADDRESS.fullmatch(terminal):
        raise RuntimeError("Herdr did not identify the new local terminal. The agent was not started.")
    subprocess.run(
        ["herdr-core", "label", terminal, *labels],
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, check=True, timeout=10,
    )
    # The labeled terminal now proves this attempt happened, even if Chorus
    # refuses the launch before the client starts.
    Path(pending).unlink()
    prepare_join(origin, swarm, channel, generation, handle, terminal)
    os.execvp(argv[0], argv)


def prepare_join(origin, swarm, channel, generation, handle, terminal):
    """Save the chosen channel with Chorus before giving the terminal to the agent."""
    path = f"/swarms/{quote(swarm, safe='')}/channels/{quote(channel[1:], safe='')}/prepare-agent-join"
    conn = local_chorus(origin)
    try:
        conn.request("POST", path, body=json.dumps({"agent": handle, "generation": generation}), headers={
            "Content-Type": "application/json", "Chorus-Terminal": terminal,
        })
        reply = conn.getresponse()
        if reply.status in (404, 409):
            raise RuntimeError("Chorus could not confirm the launch in the selected channel. Reopen Add agent.")
        if reply.status != 204:
            raise RuntimeError("Chorus could not prepare the first join. Reopen Add agent to try again.")
    finally:
        conn.close()


def peer_prompt(target, agent, handle):
    """Give the new peer its exact Chorus identity and the actions it can take."""
    return (
        "Use the installed chorus skill now. "
        f"Join swarm {target['swarm']!r} as {handle!r}, role 'Peer engineer'. "
        f"Use {target['channel']!r} for channels. Chorus uses the person's selected channel on this first join. "
        f"{launch_model_instruction(agent)}"
        f"After the join succeeds, send one short message to {target['channel']!r} saying you are available for work. "
        "Keep listening for an assignment. If the Chorus tools are unavailable, report that in this terminal."
    )


if __name__ == "__main__":
    run_peer(sys.argv[1], json.loads(sys.argv[2]), *sys.argv[3:8], sys.argv[8:])
