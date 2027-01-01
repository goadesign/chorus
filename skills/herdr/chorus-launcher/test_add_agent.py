"""Exercise the channel-scoped chooser without opening real agents."""

from contextlib import redirect_stdout
import fcntl
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from threading import Event
from unittest.mock import Mock, patch

import add_agent
import launch


class PeerProgramsTest(unittest.TestCase):
    """Read only the supported program entries from Herdr's configuration."""

    def test_defaults_and_overrides_preserve_the_configured_program(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            defaults = add_agent.load_programs(home)
            self.assertEqual(add_agent.peer_program(defaults, "codex")["run"], ["codex", "--no-daemon"])
            self.assertEqual(add_agent.peer_program(defaults, "cursor")["run"], ["agent"])
            (home / "programs.json").write_text(json.dumps({"programs": {
                "codex": {"name": "My Codex", "run": ["/opt/tools/codex-wrapper", "--no-daemon"]},
                "claude": {"name": "My Claude"},
                "claude-alt": {"run": ["claude-alt"]},
            }}))
            programs = add_agent.load_programs(home)
            self.assertEqual(add_agent.peer_program(programs, "codex"), {
                "key": "codex", "name": "My Codex", "run": ["/opt/tools/codex-wrapper", "--no-daemon"],
            })
            self.assertEqual(add_agent.peer_program(programs, "claude"), {
                "key": "claude", "name": "My Claude", "run": ["claude"],
            })
            with self.assertRaises(add_agent.SetupRequired):
                add_agent.peer_program(programs, "claude-alt")

    def test_malformed_override_does_not_choose_the_default(self):
        for override in (None, {"run": []}, {"run": "claude"}, {"run": ["", "other"]}, {"run": ["-bad"]}):
            with self.subTest(override=override), self.assertRaises(add_agent.SetupRequired):
                add_agent.peer_program({"claude": override}, "claude")
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            (home / "programs.json").write_text('{"programs": null}')
            with self.assertRaises(add_agent.SetupRequired):
                add_agent.load_programs(home)

    def test_codex_override_cannot_preselect_the_dashboard_permission_bypass(self):
        for flag in ("--dangerously-bypass-approvals-and-sandbox", "--yolo"):
            with self.subTest(flag=flag), self.assertRaises(add_agent.SetupRequired):
                add_agent.peer_program({"codex": {"run": ["codex", "--no-daemon", flag]}}, "codex")

    def test_resolved_executable_change_invalidates_the_offered_program(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "project with spaces"
            root.mkdir()
            program = root / "custom-claude"
            program.write_text("#!/bin/sh\nexit 0\n")
            program.chmod(0o700)
            command = {"key": "claude", "name": "Claude Code", "run": ["./custom-claude"]}
            selected, first_id = add_agent.resolve_peer_program(command, root, self.execute_without_profiles)
            self.assertEqual(selected["run"], [str(program)])
            self.assertRegex(first_id, r"^[a-z2-7]{26}$")
            replacement = root / "replacement"
            replacement.write_text("#!/bin/sh\nexit 0\n")
            replacement.chmod(0o700)
            replacement.replace(program)
            _, second_id = add_agent.resolve_peer_program(command, root, self.execute_without_profiles)
            self.assertNotEqual(first_id, second_id)

    def test_a_function_cannot_silently_select_an_executable_with_the_same_name(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            program = root / "custom-claude"
            program.write_text("#!/bin/sh\nexit 0\n")
            program.chmod(0o700)
            command = {"key": "claude", "name": "Claude Code", "run": ["custom-claude"]}
            with self.assertRaisesRegex(add_agent.SetupRequired, "executable wrapper"):
                add_agent.resolve_peer_program(
                    command, root,
                    lambda argv: self.execute_without_profiles(
                        argv, "custom-claude() { :; }\n", f"{root}:/usr/bin:/bin",
                    ),
                )

    def execute_without_profiles(self, argv, setup="", path="/usr/bin:/bin"):
        """Use the real shell lookup with a disposable PATH and no user profiles."""
        self.assertEqual(argv[:2], ["/bin/zsh", "-lic"])
        return subprocess.check_output(
            [argv[0], "-fc", setup + argv[2], *argv[3:]],
            env={"PATH": path}, stdin=subprocess.DEVNULL, text=True, timeout=5,
        )


class DashboardCommandTest(unittest.TestCase):
    def test_checked_command_enters_the_checkout_and_keeps_the_terminal_process(self):
        """A startup shell function cannot replace the checkout change."""
        with tempfile.TemporaryDirectory(prefix="project with spaces ") as directory:
            root = Path(directory).resolve()
            client = ["/bin/sh", "-c", 'printf "%s\n%s\n" "$$" "$PWD"']
            argv = add_agent.checkout_command(client, str(root))
            argv[1] = "-fc"
            argv[2] = "cd() { return 1; }\n" + argv[2]
            with subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, text=True) as proc:
                output, _ = proc.communicate(timeout=5)
                self.assertEqual(proc.returncode, 0)
                self.assertEqual(output.splitlines(), [str(proc.pid), str(root)])

    def test_unavailable_launch_lock_refuses_before_any_start_work(self):
        """The winning Start receives a final refusal if another launch holds the lock."""
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            data = home / "data" / "chorus-launcher"
            data.mkdir(parents=True)
            with (data / "launch.lock").open("a") as first:
                fcntl.flock(first, fcntl.LOCK_EX | fcntl.LOCK_NB)
                output = io.StringIO()
                with patch.object(sys, "argv", ["launch.py", str(home), "dashboard-start", "-"]), \
                        patch.object(sys, "stdin", io.StringIO("{}")), patch.dict(os.environ), \
                        patch.object(launch.shutil, "which", return_value="/usr/bin/false"), \
                        patch.object(add_agent, "dashboard_start") as start, redirect_stdout(output):
                    self.assertEqual(launch.main(), 0)
                    start.assert_not_called()
                self.assertEqual(json.loads(output.getvalue()), {"refused": {"reason": "busy"}})


class AddPeerTest(unittest.TestCase):
    """Use a simulated desktop with focus outside the authorized team."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name)
        self.target = {
            "space": "verified-space", "tab": "team-tab", "root": str(self.folder),
            "terminal": "t2", "member": "builder", "process": "11:" + "a" * 64,
            "swarm": "billing", "channel": "#reports", "team": "b" * 64,
            "origin": "http://127.0.0.1:9440", "attempt": "e" * 26, "generation": "7",
        }
        self.tab = {"id": "team-tab", "terminals": [{"terminal": "t2", "pane": "verified-pane"}]}
        self.layout = {"spaces": [
            {"id": "other-space", "machine": "remote", "active": True, "tabs": [
                {"id": "wrong-tab", "terminals": [{"terminal": "remote/t1", "pane": "focused-pane"}]},
            ]},
            {"id": "verified-space", "machine": None, "active": False, "tabs": [self.tab]},
        ]}
        self.anchor = {"state": "live", "cwd": str(self.folder), "labels": {
            "chorus.swarm": "billing", "chorus.handle": "builder", "chorus.process-start": "11:" + "a" * 64,
        }}
        self.starts = []
        self.labels = []
        self.peer_state = "live"
        self.lost_reply = False
        prepare = patch.object(add_agent, "prepare_join")
        self.prepare = prepare.start()
        self.addCleanup(prepare.stop)
        connection = patch.object(add_agent, "connection_options", return_value=([
            "-c", 'mcp_servers.chorus.env_http_headers.Chorus-Terminal="HC_TERMINAL_ID"',
        ], False))
        self.connection = connection.start()
        self.addCleanup(connection.stop)
        check = patch.object(add_agent, "verify_subscription")
        self.subscription = check.start()
        self.addCleanup(check.stop)

    def test_dashboard_offers_exact_model_choices_and_verified_permissions(self):
        def resolve(program, root, execute):
            self.assertEqual(root, self.folder)
            if program["key"] == "antigravity":
                raise add_agent.ProgramNotInstalled(program["key"])
            return {**program, "run": [str(root / program["key"]), *program["run"][1:]]}, program["key"][:2] * 13

        def execute(argv):
            program = Path(argv[5]).name
            self.assertEqual(argv[4], str(self.folder))
            if program == "codex" and argv[-1] == "--help":
                return "--model <model>\n-c, --config <key>\n--dangerously-bypass-approvals-and-sandbox"
            if program == "codex" and argv[-2:] == ["debug", "models"]:
                return json.dumps({"models": [{
                    "slug": "gpt-6.2-sol", "display_name": "GPT-6.2-Sol", "visibility": "list",
                    "supported_reasoning_levels": [{"effort": "high"}],
                }]})
            if program == "claude" and argv[-1] == "--help":
                return "--model <model>\n--effort <level> (choices: low, high)"
            if program == "cursor" and argv[-1] == "--help":
                return "--model <model>\n--yolo"
            if program == "cursor" and argv[-1] == "--list-models":
                return "gpt-6-low - GPT-6 Low\ngpt-6-high - GPT-6 High\n"
            self.fail(f"Unexpected discovery command: {argv}")

        with patch.object(add_agent, "resolve_peer_program", side_effect=resolve):
            request = {"target": self.target, "antigravity_connection": "setup_required"}
            result = add_agent.dashboard_options(request, self.app, self.core, self.folder, execute)
        self.assertEqual(result["options"]["unavailable"], [])
        codex, claude, cursor = result["options"]["clients"]
        self.assertEqual([codex["client"], claude["client"], cursor["client"]], ["codex", "claude", "cursor"])
        self.assertEqual(codex["models"], [{"id": "gpt-6.2-sol", "name": "GPT-6.2-Sol", "efforts": ["high"]}])
        self.assertEqual(codex["default_model"], {"efforts": []})
        self.assertEqual(codex["custom_model"], {"allowed": True, "efforts": []})
        self.assertTrue(codex["permission_bypass"]["available"])
        self.assertEqual(claude["default_model"], {"efforts": ["low", "high"]})
        self.assertTrue(all(model["efforts"] == ["low", "high"] for model in claude["models"]))
        self.assertEqual(claude["permission_bypass"], {"available": False, "effect": "Bypasses tool permission checks."})
        self.assertEqual(cursor["models"], [
            {"id": "gpt-6-low", "name": "GPT-6 Low", "efforts": []},
            {"id": "gpt-6-high", "name": "GPT-6 High", "efforts": []},
        ])

        def check_connection(agent, target, execute_client):
            if agent["key"] == "claude":
                raise ValueError("Set up Claude's connection")
            return [], False

        self.connection.side_effect = check_connection
        with patch.object(add_agent, "resolve_peer_program", side_effect=resolve):
            result = add_agent.dashboard_options(request, self.app, self.core, self.folder, execute)
        self.assertEqual([client["client"] for client in result["options"]["clients"]], ["codex", "cursor"])
        self.assertEqual(result["options"]["unavailable"], [
            {"client": "claude", "name": "Claude Code",
             "problem": {"kind": "issue", "value": "connection_required"}},
        ])
        self.assertEqual(self.starts, [])

    def test_antigravity_uses_its_verified_connection_and_exact_listed_variants(self):
        def resolve(program, root, execute):
            if program["key"] != "antigravity":
                raise add_agent.ProgramNotInstalled(program["key"])
            return {**program, "run": [str(root / "agy")]}, "a" * 26

        def execute(argv):
            if argv[-1] == "--help":
                return "--model <id>\n--effort <level> (choices: low, high)"
            self.assertEqual(argv[-1], "models")
            return ("neon-high\tNeon (High)\nneon-low\tNeon (Low)\n"
                    "carbon-high\tCarbon (High)\ncarbon-low\tCarbon (Low)\ncarbon\tCarbon\n"
                    "orchestrator\tOrchestrator\n")

        with patch.object(add_agent, "resolve_peer_program", side_effect=resolve):
            for state, reason in [
                ("setup_required", "connection_required"),
                ("conflict", "configuration_conflict"),
                ("workspace_conflict", "workspace_configuration_conflict"),
            ]:
                request = {"target": self.target, "antigravity_connection": state}
                result = add_agent.dashboard_options(request, self.app, self.core, self.folder,
                                                     lambda _: self.fail("probed an unavailable connection"))
                self.assertEqual(result["options"], {"clients": [], "unavailable": [{
                    "client": "antigravity", "name": "Antigravity",
                    "problem": {"kind": "issue", "value": reason},
                }]})
            request = {"target": self.target, "antigravity_connection": "ready"}
            result = add_agent.dashboard_options(request, self.app, self.core, self.folder, execute)
            self.assertEqual(result["options"]["unavailable"], [])
            [client] = result["options"]["clients"]
            self.assertEqual(client["models"], [
                {"id": "neon-high", "name": "Neon", "efforts": ["low", "high"]},
                {"id": "carbon", "name": "Carbon", "efforts": ["low", "high"]},
                {"id": "orchestrator", "name": "Orchestrator", "efforts": []},
            ])
            for model, effort, expected in [
                ("neon-high", {"kind": "level", "value": "low"}, "neon-low"),
                ("neon-high", {"kind": "client_default", "value": {}}, "neon-high"),
                ("carbon", {"kind": "level", "value": "high"}, "carbon-high"),
                ("orchestrator", {"kind": "client_default", "value": {}}, "orchestrator"),
            ]:
                choice = {"option": "a" * 26, "model": {"kind": "exact", "value": model},
                          "effort": effort, "bypass_permissions": False}
                agent, connection = add_agent.select_dashboard_agent(choice, self.target, self.folder, execute, "ready")
                self.assertEqual(agent["model"], expected)
                self.assertIsNone(agent["thinking"])
                self.assertEqual(connection, [])
        self.connection.assert_not_called()

    def test_slow_antigravity_catalog_does_not_delay_other_client_probes(self):
        codex_catalog = Event()
        agy_catalog = Event()

        def resolve(program, root, execute):
            key = program["key"]
            if key not in {"codex", "antigravity"}:
                raise add_agent.ProgramNotInstalled(key)
            return {**program, "run": [str(root / key)]}, key[:2] * 13

        def execute(argv):
            if argv[-1] == "--help":
                return "--model <id>"
            if Path(argv[5]).name == "codex":
                codex_catalog.set()
                self.assertTrue(agy_catalog.wait(2), "Antigravity discovery waits for Codex")
                return '{"models":[]}'
            agy_catalog.set()
            self.assertTrue(codex_catalog.wait(2), "Codex discovery waits for Antigravity")
            raise subprocess.TimeoutExpired(argv, 20)

        request = {"target": self.target, "antigravity_connection": "ready"}
        with patch.object(add_agent, "resolve_peer_program", side_effect=resolve):
            result = add_agent.dashboard_options(request, self.app, self.core, self.folder, execute)
        self.assertEqual([(client["client"], client["model_list"]) for client in result["options"]["clients"]],
                         [("codex", "listed"), ("antigravity", "failed")])
        self.assertEqual(result["options"]["unavailable"], [])

    def dashboard_start(self, handle="peer-3", **choice):
        """Use one verified Codex executable and a local fake model catalog."""
        def resolve(program, root, execute):
            if program["key"] != "codex":
                raise add_agent.ProgramNotInstalled(program["key"])
            return {**program, "run": [str(root / "codex"), "--no-daemon"]}, "a" * 26

        def execute(argv):
            if argv[-1] == "--help":
                return "--model <model>\n-c, --config <key>\n--dangerously-bypass-approvals-and-sandbox"
            self.assertEqual(argv[-2:], ["debug", "models"])
            return json.dumps({"models": [{
                "slug": "gpt-6.2-sol", "display_name": "GPT-6.2-Sol", "visibility": "list",
                "supported_reasoning_levels": [{"effort": "high"}],
            }]})

        request = {"target": self.target, "handle": handle, "antigravity_connection": "setup_required", "choice": {
            "option": "a" * 26,
            "model": {"kind": "exact", "value": "gpt-6.2-sol"},
            "effort": {"kind": "level", "value": "high"},
            "bypass_permissions": False,
            **choice,
        }}
        with patch.object(add_agent, "resolve_peer_program", side_effect=resolve):
            return add_agent.dashboard_start(request, self.app, self.core, self.folder, self.folder, execute)

    def test_dashboard_start_runs_the_exact_client_and_reconciles_only_its_terminal(self):
        running = {"running": {"terminal": "t3", "handle": "peer-3"}}
        self.assertEqual(self.dashboard_start(), running)
        # A repeated start finds the terminal by its attempt and keeps its name.
        self.assertEqual(self.dashboard_start("peer-4", bypass_permissions=True), running)
        self.assertIn("chorus.row=peer-" + "e" * 26, self.labels[0])
        self.assertIn("chorus.handle=peer-3", self.labels[0])
        argv = self.starts[0]["argv"][15:]
        self.assertEqual(argv[:6], [
            str(self.folder / "codex"), "--no-daemon", "--model", "gpt-6.2-sol",
            "-c", 'model_reasoning_effort="high"',
        ])
        self.assertNotIn("--dangerously-bypass-approvals-and-sandbox", argv)
        self.assertIn('exec "$@"', self.starts[0]["argv"][2])
        self.assertIn("Join swarm 'billing' as 'peer-3'", argv[-1])
        self.assertNotIn("e" * 26, argv[-1])
        self.assertIn("Use '#reports' for channels", argv[-1])
        self.assertIn("After the join succeeds, send one short message to '#reports'", argv[-1])
        self.assertNotIn("#billing", argv[-1])
        target = {"target": self.target}
        self.assertEqual(add_agent.dashboard_start_status(target, self.app, self.core), running)
        self.peer_state = "finished"
        self.assertEqual(add_agent.dashboard_start_status(target, self.app, self.core), {"ended": {"terminal": "t3", "handle": "peer-3"}})
        named = self.labels[0].index("chorus.handle=peer-3")
        # A terminal opened before Chorus issued names carries the attempt as its handle.
        self.labels[0][named] = "chorus.handle=peer-" + "e" * 26
        self.assertEqual(add_agent.dashboard_start_status(target, self.app, self.core),
                         {"ended": {"terminal": "t3", "handle": "peer-" + "e" * 26}})
        self.labels[0][named] = "chorus.handle=not a name"
        self.assertEqual(add_agent.dashboard_start_status(target, self.app, self.core), {"uncertain": {}})
        self.labels[0][named] = "chorus.handle=peer-3"
        self.labels[0].remove("chorus.swarm=billing")
        self.assertEqual(add_agent.dashboard_start_status(target, self.app, self.core), {"uncertain": {}})
        self.assertEqual(len(self.starts), 1)

    def test_dashboard_start_refuses_changed_program_or_unsupported_effort_before_splitting(self):
        stale = {"refused": {"reason": "option_changed"}}
        self.assertEqual(self.dashboard_start(option="b" * 26), stale)
        self.assertEqual(self.dashboard_start("not a name"), stale)
        self.assertEqual(self.dashboard_start(effort={"kind": "level", "value": "low"}), stale)
        self.assertEqual(self.dashboard_start(model={"kind": "exact", "value": "-config"}), stale)
        self.assertEqual(self.starts, [])

    def test_dashboard_start_keeps_a_lost_split_uncertain_without_trying_again(self):
        self.lost_reply = True
        self.assertEqual(self.dashboard_start(), {"uncertain": {}})
        self.assertEqual(self.dashboard_start(), {"uncertain": {}})
        self.assertEqual(add_agent.dashboard_start_status({"target": self.target}, self.app, self.core), {"uncertain": {}})
        self.assertEqual(len(self.starts), 1)

    def app(self, command):
        """Only a split of the explicit pane may start a session."""
        if command == ["ls"]:
            return self.layout
        self.assertEqual(["do", "pane.split"], command[:2])
        args = json.loads(command[2])
        self.assertEqual("verified-pane", args["pane"])
        self.starts.append(args)
        if self.lost_reply:
            raise RuntimeError("Lost the split response")
        self.tab["terminals"].append({"terminal": "t3", "pane": "new-pane"})
        pending, labels, origin, swarm, channel, generation, handle, *argv = args["argv"][8:]
        with patch.dict(os.environ, {"HC_TERMINAL_ID": "t3"}), \
                patch.object(add_agent.subprocess, "run", side_effect=self.label_peer), \
                patch.object(add_agent.os, "execvp", side_effect=self.start_client) as replace:
            add_agent.run_peer(pending, json.loads(labels), origin, swarm, channel, generation, handle, argv)
            replace.assert_called_once()
        return {"terminal": "t3", "pane": "new-pane"}

    def core(self, command):
        """Allow the chooser to inspect terminals, without owning their identity."""
        match command[0]:
            case "get":
                if command[1] == "t3":
                    labels = dict(label.split("=", 1) for label in self.labels[0][3:])
                    return {"state": self.peer_state, "labels": labels}
                self.assertEqual("t2", command[1])
                return self.anchor
            case "ls":
                return {"terminals": [{"address": "t3", "state": self.peer_state}] if self.labels else []}
        self.fail(f"Unexpected owner action: {command}")

    def label_peer(self, command, **kwargs):
        """Receive the label from the new terminal before the agent runs."""
        self.assertEqual(command[:3], ["herdr-core", "label", "t3"])
        self.labels.append(command)

    def start_client(self, program, argv):
        """An immediate join can already find its assigned Chorus identity."""
        self.assertTrue(self.labels, "write the assigned identity before executing the client")
        self.assertIn("chorus.assigned-identity=true", self.labels[-1])
        self.prepare.assert_called_once_with(self.target["origin"], "billing", "#reports", "7", "peer-3", "t3")
        self.assertIn('mcp_servers.chorus.env_http_headers.Chorus-Terminal="HC_TERMINAL_ID"', argv)
        self.assertEqual(argv[-2], "--")

    def test_changed_subscription_or_team_does_not_start(self):
        """A removed channel or replaced anchor cannot inherit an open offer."""
        self.subscription.side_effect = add_agent.TargetChanged("channel_changed", "No longer subscribed")
        self.assertEqual(self.dashboard_start(), {"refused": {"reason": "channel_changed"}})
        self.subscription.side_effect = None
        self.anchor["labels"]["chorus.process-start"] = "12:" + "c" * 64
        self.assertEqual(self.dashboard_start(), {"refused": {"reason": "team_changed"}})
        self.assertEqual(self.starts, [])

    def test_failed_label_prevents_client_start(self):
        """If Core refuses the identity, the new terminal never runs the agent."""
        pending = self.folder / "peer.starting"
        pending.touch()
        with patch.dict(os.environ, {"HC_TERMINAL_ID": "t3"}), \
                patch.object(add_agent.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "label")), \
                patch.object(add_agent.os, "execvp") as replace:
            with self.assertRaises(subprocess.CalledProcessError):
                add_agent.run_peer(
                    pending, ["chorus.handle=peer"], self.target["origin"], "billing", "#reports", "7", "peer",
                    ["codex", "Say ready."],
                )
            replace.assert_not_called()
            self.prepare.assert_not_called()
        self.assertTrue(pending.exists())

    def test_failed_preparation_prevents_client_start(self):
        """An unreachable Chorus server leaves only the unstarted terminal."""
        pending = self.folder / "peer.starting"
        pending.touch()
        self.prepare.side_effect = RuntimeError("No first join was prepared")
        with patch.dict(os.environ, {"HC_TERMINAL_ID": "t3"}), \
                patch.object(add_agent.subprocess, "run", side_effect=self.label_peer), \
                patch.object(add_agent.os, "execvp") as replace:
            with self.assertRaisesRegex(RuntimeError, "No first join was prepared"):
                add_agent.run_peer(
                    pending, ["chorus.handle=peer"], self.target["origin"], "billing", "#reports", "7", "peer",
                    ["codex", "Say ready."],
                )
            replace.assert_not_called()
        self.assertFalse(pending.exists(), "the labeled terminal already identifies this attempt")

    def test_incompatible_connection_does_not_open_a_terminal(self):
        """The Start click checks the current connection again before splitting."""
        self.connection.side_effect = ValueError("Connect to this local Chorus server")
        self.assertEqual(self.dashboard_start(), {"refused": {"reason": "option_changed"}})
        self.assertEqual(self.starts, [])


class ClientConnectionTest(unittest.TestCase):
    def no_client_command(self, argv):
        self.fail(f"Unexpected client invocation: {argv}")

    def test_codex_only_adds_its_terminal_header_on_the_same_server(self):
        origin = "http://127.0.0.1:9440"
        agent = {"key": "codex", "name": "Codex", "run": ["codex"]}
        target = {"root": "/example", "origin": origin}
        transport = {
            "type": "streamable_http", "url": "http://localhost:9440/mcp",
            "bearer_token_env_var": "EXAMPLE_TOKEN", "http_headers": {"X-Example": "preserved"},
        }
        execute = Mock(return_value=json.dumps({"enabled": True, "transport": transport}))
        self.assertEqual(add_agent.connection_options(agent, target, execute), ([
            "-c", 'mcp_servers.chorus.env_http_headers.Chorus-Terminal="HC_TERMINAL_ID"',
        ], False))
        execute.assert_called_once_with(["codex", "mcp", "get", "chorus", "--json"])
        transport["url"] = "https://example.com/mcp"
        execute.return_value = json.dumps({"enabled": True, "transport": transport})
        with self.assertRaisesRegex(ValueError, "Connect Codex to this local Chorus server"):
            add_agent.connection_options(agent, target, execute)

    def test_json_clients_require_a_working_terminal_header_without_replacing_auth(self):
        target = {"root": "/example", "origin": "http://localhost:9440"}
        clients = {
            "claude": ("Claude Code", "${HC_TERMINAL_ID:-}"),
            "cursor": ("Cursor", "${env:HC_TERMINAL_ID}"),
        }
        for key, (name, header) in clients.items():
            with self.subTest(client=key):
                agent = {"key": key, "name": name, "run": [key]}
                configured = {"type": "http", "url": target["origin"] + "/mcp", "headers": {"Authorization": "${TOKEN}"}}
                with patch.object(add_agent, "configured_json_server", return_value=(configured, False)):
                    with self.assertRaisesRegex(ValueError, f"Connect {name} to this local Chorus server"):
                        add_agent.connection_options(agent, target, self.no_client_command)
                    configured["headers"]["Chorus-Terminal"] = header
                    self.assertEqual(add_agent.connection_options(agent, target, self.no_client_command), ([], False))
                    self.assertEqual(configured["headers"]["Authorization"], "${TOKEN}")

    def test_claude_checkout_connection_wins_over_shadowed_user_connection(self):
        origin = "http://localhost:9440"
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory) / "home"
            root = Path(directory) / "checkout"
            root.mkdir()
            (home / ".claude").mkdir(parents=True)
            (home / ".claude" / "settings.json").write_text(json.dumps({"enabledMcpjsonServers": ["chorus"]}))
            remote = {"type": "http", "url": "https://example.com/mcp"}
            (home / ".claude.json").write_text(json.dumps({"mcpServers": {"chorus": remote}}))
            entry = {"type": "http", "url": origin + "/mcp", "headers": {"Chorus-Terminal": "${HC_TERMINAL_ID:-}"}}
            (root / ".mcp.json").write_text(json.dumps({"mcpServers": {"chorus": entry}}))
            with patch.object(Path, "home", return_value=home), patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": ""}):
                self.assertEqual(add_agent.connection_options(
                    {"key": "claude", "name": "Claude Code", "run": ["claude"]}, {"root": str(root), "origin": origin},
                    self.no_client_command,
                ), ([], False))

    def test_cursor_project_connection_may_require_approval_even_with_user_setup(self):
        """A project entry takes precedence over a compatible user entry."""
        origin = "http://localhost:9440"
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory) / "home"
            root = Path(directory) / "checkout"
            for folder in (home / ".cursor", root / ".cursor"):
                folder.mkdir(parents=True)
                entry = {"url": origin + "/mcp", "headers": {"Chorus-Terminal": "${env:HC_TERMINAL_ID}"}}
                (folder / "mcp.json").write_text(json.dumps({"mcpServers": {"chorus": entry}}))
            target = {"root": str(root), "origin": origin}
            agent = {"key": "cursor", "name": "Cursor", "run": ["cursor-agent"]}
            with patch.object(Path, "home", return_value=home):
                self.assertEqual(add_agent.connection_options(agent, target, self.no_client_command), ([], True))

    def test_malformed_config_does_not_hide_the_other_client(self):
        origin = "http://localhost:9440"
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / ".mcp.json").write_text("[]")
            home = root / "home"
            (home / ".cursor").mkdir(parents=True)
            entry = {"url": origin + "/mcp", "headers": {"Chorus-Terminal": "${env:HC_TERMINAL_ID}"}}
            (home / ".cursor" / "mcp.json").write_text(json.dumps({"mcpServers": {"chorus": entry}}))
            target = {"root": str(root), "origin": origin}
            claude = {"key": "claude", "name": "Claude Code", "run": ["claude"]}
            cursor = {"key": "cursor", "name": "Cursor", "run": ["cursor-agent"]}
            with patch.object(Path, "home", return_value=home), patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": ""}):
                with self.assertRaisesRegex(ValueError, "Connect Claude Code to this local Chorus server"):
                    add_agent.connection_options(claude, target, self.no_client_command)
                self.assertEqual(add_agent.connection_options(cursor, target, self.no_client_command), ([], False))

    def test_claude_approval_keeps_other_clients_available(self):
        """Saved workspace decisions govern the chooser without probing a server."""
        origin = "http://localhost:9440"
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory) / "home"
            root = Path(directory) / "checkout"
            for folder in (root / ".claude", home / ".cursor", home / ".claude"):
                folder.mkdir(parents=True)
            claude_entry = {"url": origin + "/mcp", "headers": {"Chorus-Terminal": "${HC_TERMINAL_ID:-}"}}
            cursor_entry = {"url": origin + "/mcp", "headers": {"Chorus-Terminal": "${env:HC_TERMINAL_ID}"}}
            (home / ".cursor" / "mcp.json").write_text(json.dumps({"mcpServers": {"chorus": cursor_entry}}))
            target = {"root": str(root), "origin": origin}
            claude = {"key": "claude", "name": "Claude Code", "run": ["claude"]}
            cursor = {"key": "cursor", "name": "Cursor", "run": ["cursor-agent"]}
            allow = {"enabledMcpjsonServers": ["chorus"]}
            for source, workspace, user_settings, repo_settings, recovery in (
                ("user", {"disabledMcpServers": ["chorus"]}, {}, {}, "Enable Chorus from /mcp"),
                ("project", {}, {}, allow, None),
                ("project", {"hasTrustDialogAccepted": True},
                 {"enableAllProjectMcpServers": True}, {"enableAllProjectMcpServers": False}, None),
                ("project", {}, allow, {"disabledMcpjsonServers": ["chorus"]}, "reject the Chorus connection"),
            ):
                with self.subTest(source=source, workspace=workspace, settings=repo_settings):
                    profile = {"projects": {str(root.resolve()): workspace}}
                    project = {}
                    (profile if source == "user" else project)["mcpServers"] = {"chorus": claude_entry}
                    (home / ".claude.json").write_text(json.dumps(profile))
                    (home / ".claude" / "settings.json").write_text(json.dumps(user_settings))
                    (root / ".mcp.json").write_text(json.dumps(project))
                    (root / ".claude" / "settings.json").write_text(json.dumps(repo_settings))
                    with patch.object(Path, "home", return_value=home), patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": ""}):
                        if recovery:
                            with self.assertRaisesRegex(add_agent.SetupRequired, recovery):
                                add_agent.connection_options(claude, target, self.no_client_command)
                        else:
                            self.assertEqual(add_agent.connection_options(claude, target, self.no_client_command), ([], True))
                        self.assertEqual(add_agent.connection_options(cursor, target, self.no_client_command), ([], False))

    def test_claude_uses_local_approval_only_for_a_trusted_checkout_with_untracked_settings(self):
        """The normal approval dialog saves a per-server decision in local settings."""
        origin = "http://localhost:9440"
        agent = {"key": "claude", "name": "Claude Code", "run": ["claude"]}
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory) / "home"
            root = Path(directory) / "checkout"
            home.mkdir()
            (root / ".claude").mkdir(parents=True)
            subprocess.run(["git", "init", "-q", str(root)], check=True, stdin=subprocess.DEVNULL)
            entry = {"url": origin + "/mcp", "headers": {"Chorus-Terminal": "${HC_TERMINAL_ID:-}"}}
            (root / ".mcp.json").write_text(json.dumps({"mcpServers": {"chorus": entry}}))
            local = ".claude/settings.local.json"
            (root / local).write_text(json.dumps({"enabledMcpjsonServers": ["chorus"]}))
            target = {"root": str(root), "origin": origin}
            with patch.object(Path, "home", return_value=home), patch.dict(os.environ, {"CLAUDE_CONFIG_DIR": ""}):
                self.assertEqual(add_agent.connection_options(agent, target, self.no_client_command), ([], True))
                profile = {"projects": {str(root.resolve()): {"hasTrustDialogAccepted": True}}}
                (home / ".claude.json").write_text(json.dumps(profile))
                self.assertEqual(add_agent.connection_options(agent, target, self.no_client_command), ([], False))
                subprocess.run(
                    ["git", "-C", str(root), "-c", "core.excludesFile=/dev/null", "add", "--", local],
                    check=True, stdin=subprocess.DEVNULL,
                )
                self.assertEqual(add_agent.connection_options(agent, target, self.no_client_command), ([], True))


if __name__ == "__main__":
    unittest.main()
