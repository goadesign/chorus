// These tests check how the desktop listing identifies launch destinations
// and how the server reads the installed launcher's dashboard replies.
package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/goadesign/chorus/skills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLauncherPython stands in for python3 running the installed launcher.
// It saves the request for the action in $4 and prints that action's reply.
const fakeLauncherPython = `#!/bin/sh
/bin/cat > "$CHORUS_TEST_LAUNCHER/$4.request"
/bin/cat "$CHORUS_TEST_LAUNCHER/reply"
echo "Traceback: /private/launcher/secret.py" >&2
exit "$(/bin/cat "$CHORUS_TEST_LAUNCHER/exit")"
`

// TestHerdrTeamsKeepTabTitles checks that two tabs in one checkout retain
// their own title and subscribed terminal, including when a title is empty.
func TestHerdrTeamsKeepTabTitles(t *testing.T) {
	app := filepath.Join(t.TempDir(), "herdr-app")
	writeExecutable(t, app, []byte(`#!/bin/sh
[ "$1" = ls ] || exit 1
cat <<'JSON'
{"spaces":[{"id":"local","name":"Work","machine":null,"tabs":[
  {"id":"writing","name":"Writing","terminals":[{"terminal":"t1"}]},
  {"id":"review","name":"","terminals":[{"terminal":"t2"}]}
]}]}
JSON
`))
	launcher := &herdrAgentLauncher{command: app}
	teams, err := launcher.Teams(t.Context(), []hcdriver.Terminal{
		{Address: "t1", CWD: "/example/reports", Labels: map[string]string{"chorus.handle": "builder"}},
		{Address: "t2", CWD: "/example/reports", Labels: map[string]string{"chorus.handle": "reviewer"}},
	})
	require.NoError(t, err)
	require.Len(t, teams, 2)
	assert.Equal(t, "writing", teams[0].Tab)
	assert.Equal(t, "Writing", teams[0].TabName)
	assert.Equal(t, "builder", teams[0].Member)
	assert.Equal(t, "review", teams[1].Tab)
	assert.Empty(t, teams[1].TabName)
	assert.Equal(t, "reviewer", teams[1].Member)
	assert.NotEqual(t, teams[0].ID(), teams[1].ID())
}

// TestHerdrLauncherReadsDashboardReplies runs each dashboard action against a
// stand-in for python3 and checks what the server makes of each reply.
func TestHerdrLauncherReadsDashboardReplies(t *testing.T) {
	appHome, bin, replies := t.TempDir(), t.TempDir(), t.TempDir()
	writeExecutable(t, filepath.Join(bin, "python3"), []byte(fakeLauncherPython))
	t.Setenv("PATH", bin)
	t.Setenv("CHORUS_TEST_LAUNCHER", replies)
	names, err := fs.Glob(skills.HerdrLauncher, bundledLauncherFolder+"/*.py")
	require.NoError(t, err)
	require.NotEmpty(t, names)
	for _, name := range names {
		bundled, err := skills.HerdrLauncher.ReadFile(name)
		require.NoError(t, err)
		writeExecutable(t, filepath.Join(appHome, launcherFolder, path.Base(name)), bundled)
	}
	launcher := &herdrAgentLauncher{
		command: "herdr-app", appHome: appHome, origin: "http://127.0.0.1:9440", relay: "/opt/Chorus Team's/bin/chorus",
	}
	target := chorus.AgentStartTarget{
		Team: chorus.HerdrTeam{
			Space: "local", Tab: "review", Folder: "/example/reports", Terminal: "t1", Member: "builder",
			Process: "11:" + strings.Repeat("a", 64),
		},
		Swarm: "payments", Channel: chorus.ChannelLifetime{Name: "#reports", Generation: "4"},
		Attempt: "abcdefghijklmnopqrstuvwxyz",
	}
	choice := chorus.AgentChoice{
		Option: "r2d2c3pobb4ee5ff6gg7hh2iij", Model: genview.NewModelChoiceExact("gpt-6.1-sol"),
		Effort: genview.NewEffortChoiceClientDefault(&genview.ClientDefault{}), BypassPermissions: true,
	}
	reply := func(text string, exit int) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(replies, "reply"), []byte(text), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(replies, "exit"), []byte{byte('0' + exit)}, 0o600))
	}
	const client = `{"option":"r2d2c3pobb4ee5ff6gg7hh2iij","client":"codex","name":"Codex","model_list":"listed",` +
		`"models":[{"id":"gpt-6.1-sol","name":"GPT-6.1 Sol","efforts":["high"]}],"default_model":{"efforts":[]},` +
		`"custom_model":{"allowed":true,"efforts":[]},` +
		`"permission_bypass":{"available":true,"effect":"Disables approval prompts and command sandboxing."},` +
		`"may_ask_approval":false}`

	// Options: the launcher's list passes the dashboard client's checks.
	reply(`{"options":{"clients":[`+client+`],"unavailable":[`+
		`{"client":"cursor","name":"Cursor","problem":{"kind":"issue","value":"connection_required"}},`+
		`{"client":"antigravity","name":"Antigravity","problem":{"kind":"issue","value":"connection_required"}}]}}`, 0)
	offer, err := launcher.Options(t.Context(), target)
	require.NoError(t, err)
	require.Len(t, offer.Clients, 1)
	assert.Equal(t, "gpt-6.1-sol", offer.Clients[0].Models[0].ID)
	require.Len(t, offer.Unavailable, 2)
	issue, ok := offer.Unavailable[0].Problem.AsIssue()
	require.True(t, ok)
	assert.Equal(t, "connection_required", string(issue))
	setup, ok := offer.Unavailable[1].Problem.AsSetup()
	require.True(t, ok)
	assert.Equal(t, `'/opt/Chorus Team'\''s/bin/chorus' setup -antigravity -addr '127.0.0.1:9440'`,
		setup.Command)
	var sent struct {
		Target herdrStartTarget `json:"target"`
	}
	raw, err := os.ReadFile(filepath.Join(replies, "dashboard-options.request"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &sent))
	assert.Equal(t, herdrStartTarget{
		Space: "local", Tab: "review", Root: "/example/reports", Terminal: "t1", Member: "builder",
		Process: target.Team.Process, Swarm: "payments", Channel: "#reports", Generation: "4",
		Team: target.Team.ID(), Origin: "http://127.0.0.1:9440", Attempt: target.Attempt,
	}, sent.Target)

	// Replies the dashboard could not trust are errors, not refusals. An
	// offered model or effort that Start's own rules refuse is one of them.
	for _, text := range []string{
		`{"options":{"clients":[{"option":"x"}],"unavailable":[]}}`,
		`{"options":{"clients":[` + strings.Replace(client, `"gpt-6.1-sol"`, `"-gpt"`, 1) + `],"unavailable":[]}}`,
		`{"options":{"clients":[` + strings.Replace(client, `["high"]`, `["High effort"]`, 1) + `],"unavailable":[]}}`,
		`{"options":{"clients":[],"unavailable":[]},"extra":1}`,
		`{"refused":{"reason":"later_release_reason"}}`,
		`{"uncertain":{}}`,
	} {
		reply(text, 0)
		_, err := launcher.Options(t.Context(), target)
		var refusal chorus.AgentStartRefusal
		assert.Error(t, err, text)
		assert.False(t, errors.As(err, &refusal), "%s must not read as a refusal", text)
	}

	// Start: a refusal proves nothing was claimed; the choice reaches the
	// launcher exactly as the person made it.
	reply(`{"refused":{"reason":"busy"}}`, 0)
	_, err = launcher.Start(t.Context(), target, "peer-3", choice)
	assert.Equal(t, chorus.AgentStartRefusal{Reason: chorus.RefusedBusy}, err)
	raw, err = os.ReadFile(filepath.Join(replies, "dashboard-start.request"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"choice":{"option":"r2d2c3pobb4ee5ff6gg7hh2iij",`+
		`"model":{"kind":"exact","value":"gpt-6.1-sol"},"effort":{"kind":"client_default","value":{}},"bypass_permissions":true}`)
	assert.Contains(t, string(raw), `"handle":"peer-3"`)
	reply(`{"running":{"terminal":"t9","handle":"peer-3"}}`, 0)
	state, err := launcher.Start(t.Context(), target, "peer-3", choice)
	require.NoError(t, err)
	running, ok := state.AsRunning()
	require.True(t, ok)
	assert.Equal(t, &genview.LaunchedTerminal{Terminal: "t9", Handle: "peer-3"}, running)
	// Once the launcher ran, a failure or a report of an ended terminal may
	// hide an opened one: the start is uncertain, and stderr goes nowhere.
	for _, failed := range []struct {
		text string
		exit int
	}{
		{`{"running":{"terminal":"t9","handle":"peer-3"}}`, 1}, {`not json`, 0},
		{`{"ended":{"terminal":"t9","handle":"peer-3"}}`, 0}, {`{"running":{"terminal":"","handle":"peer-3"}}`, 0},
		{`{"running":{"terminal":"t9"}}`, 0}, {`{"options":{"clients":[],"unavailable":[]}}`, 0},
	} {
		reply(failed.text, failed.exit)
		state, err := launcher.Start(t.Context(), target, "peer-3", choice)
		require.NoError(t, err)
		assert.Equal(t, genview.AgentStartStateKindUncertain, state.Kind(), failed.text)
	}

	// Status reports an ended terminal; a failed status read is an error.
	reply(`{"ended":{"terminal":"t9","handle":"peer-3"}}`, 0)
	state, err = launcher.Status(t.Context(), target)
	require.NoError(t, err)
	ended, ok := state.AsEnded()
	require.True(t, ok)
	assert.Equal(t, &genview.LaunchedTerminal{Terminal: "t9", Handle: "peer-3"}, ended)
	reply(`{"running":{"terminal":"t9","handle":"peer-3"}}`, 1)
	_, err = launcher.Status(t.Context(), target)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")

	// A launcher from another release never runs.
	require.NoError(t, os.Remove(filepath.Join(replies, "dashboard-start.request")))
	require.NoError(t, os.WriteFile(filepath.Join(appHome, launcherFolder, "add_agent.py"), []byte("# edited\n"), 0o600))
	_, err = launcher.Start(t.Context(), target, "peer-3", choice)
	assert.Equal(t, chorus.AgentStartRefusal{Reason: chorus.RefusedLauncherOutdated}, err)
	assert.NoFileExists(t, filepath.Join(replies, "dashboard-start.request"))
}

// TestHerdrLauncherShowRaisesOnlyAnOpenWindow checks that Show focuses the
// agent first and runs bare herdr-app only after Herdr's window answered.
func TestHerdrLauncherShowRaisesOnlyAnOpenWindow(t *testing.T) {
	dir := t.TempDir()
	app, calls, closed := filepath.Join(dir, "herdr-app"), filepath.Join(dir, "calls"), filepath.Join(dir, "closed")
	writeExecutable(t, app, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "`+calls+`"
[ "$1" = do ] && [ -e "`+closed+`" ] && exit 1
exit 0
`))
	launcher := &herdrAgentLauncher{command: app}
	require.NoError(t, launcher.Show(t.Context(), "t9"))
	raw, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "do agent.focus {\"terminal\":\"t9\"}\n\n", string(raw), "focus, then bare herdr-app")

	require.NoError(t, os.WriteFile(closed, nil, 0o600))
	require.NoError(t, os.Remove(calls))
	require.Error(t, launcher.Show(t.Context(), "t9"))
	raw, err = os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "do agent.focus {\"terminal\":\"t9\"}\n", string(raw), "a closed window is never opened")
}
