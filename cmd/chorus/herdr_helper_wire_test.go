// This file runs the bundled Herdr launcher's dashboard actions through the
// server's Go reader, with Herdr, the client and Chorus simulated.
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goadesign/chorus/chorus"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/goadesign/chorus/skills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHerdrApp answers the desktop commands the launcher sends. A split
// records its request and adds terminal t9 to the team's tab.
const fakeHerdrApp = `#!/bin/sh
state="$CHORUS_TEST_HERDR"
case "$1" in
  ls)
    extra=""
    [ -e "$state/split" ] && extra=',{"terminal":"t9","pane":"p9"}'
    printf '{"spaces":[{"id":"local","name":"Work","machine":null,"tabs":[{"id":"review","name":"Review","terminals":[{"terminal":"t1","pane":"p1"}%s]}]}]}\n' "$extra"
    ;;
  do)
    [ "$2" = pane.split ] || exit 1
    printf '%s' "$3" > "$state/split"
    printf '{"terminal":"t9","pane":"p9"}\n'
    ;;
  *) exit 1 ;;
esac
`

// fakeHerdrCore answers the terminal reads. Before the split no terminal
// carries the attempt's row label; after it, t9 does.
const fakeHerdrCore = `#!/bin/sh
state="$CHORUS_TEST_HERDR"
case "$1 $2" in
  "get t1")
    printf '{"state":"live","cwd":"%s","labels":{"chorus.swarm":"payments","chorus.handle":"builder","chorus.process-start":"%s","chorus.project":"%s"}}\n' \
      "$CHORUS_TEST_ROOT" "$CHORUS_TEST_PROCESS" "$CHORUS_TEST_ROOT"
    ;;
  "get t9")
    printf '{"state":"live","labels":{"chorus.swarm":"payments","chorus.handle":"%s","chorus.row":"%s","chorus.project":"%s"}}\n' \
      "$CHORUS_TEST_HANDLE" "$CHORUS_TEST_ROW" "$CHORUS_TEST_ROOT"
    ;;
  "ls --all")
    if [ -e "$state/split" ] && [ "$5" = "chorus.row=$CHORUS_TEST_ROW" ]; then
      printf '{"terminals":[{"address":"t9"}]}\n'
    else
      printf '{"terminals":[]}\n'
    fi
    ;;
  *) exit 1 ;;
esac
`

// fakeCodex answers the Codex probes the launcher runs in the checkout.
const fakeCodex = `#!/bin/sh
[ "$1" = --no-daemon ] && shift
case "$*" in
  "mcp get chorus --json")
    printf '{"enabled":true,"transport":{"type":"streamable_http","url":"%s/mcp","env_http_headers":{"Chorus-Terminal":"HC_TERMINAL_ID"}}}\n' "$CHORUS_TEST_ORIGIN"
    ;;
  "--help")
    printf 'Usage: codex [OPTIONS]\n  -m, --model <MODEL>\n  -c, --config <key=value>\n  --dangerously-bypass-approvals-and-sandbox\n'
    ;;
  "debug models")
    printf '{"models":[{"slug":"gpt-6.1-sol","display_name":"GPT-6.1 Sol","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]}]}\n'
    ;;
  *) exit 1 ;;
esac
`

// TestBundledHelperRepliesReachTheGoReader runs this release's launcher
// files, as setup installs them, for options, start and status. It checks
// that each Python reply decodes in the server's reader into what the
// dashboard receives. Nothing real starts: Herdr, Codex and Chorus's team
// check are stand-ins, and the split only records its request. HOME and
// ZDOTDIR point at temporary folders for this test's processes only, so the
// checkout's login shell reads no personal shell setup and writes nothing in
// the real home.
func TestBundledHelperRepliesReachTheGoReader(t *testing.T) {
	// The launcher needs both programs to start any agent, so a machine
	// without them has no launcher to check, as on a Linux host without zsh.
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("the Herdr launcher runs with python3, which this machine lacks")
	}
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("the Herdr launcher finds clients with /bin/zsh, which this machine lacks")
	}
	home, appHome, bin, state := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	names, err := fs.Glob(skills.HerdrLauncher, bundledLauncherFolder+"/*.py")
	require.NoError(t, err)
	for _, name := range names {
		bundled, err := skills.HerdrLauncher.ReadFile(name)
		require.NoError(t, err)
		writeExecutable(t, filepath.Join(appHome, launcherFolder, path.Base(name)), bundled)
	}
	codex := filepath.Join(bin, "codex")
	writeExecutable(t, codex, []byte(fakeCodex))
	writeExecutable(t, filepath.Join(bin, "herdr-app"), []byte(fakeHerdrApp))
	writeExecutable(t, filepath.Join(bin, "herdr-core"), []byte(fakeHerdrCore))
	// Point every client at a fixed path so the checkout's login shell can
	// never resolve a client installed on this machine.
	programs, err := json.Marshal(map[string]any{"programs": map[string]any{
		"codex":  map[string]any{"run": []string{codex, "--no-daemon"}},
		"claude": map[string]any{"run": []string{filepath.Join(bin, "missing-claude")}},
		"cursor": map[string]any{"run": []string{filepath.Join(bin, "missing-agent")}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(appHome, "programs.json"), programs, 0o600))

	team := chorus.HerdrTeam{
		Space: "local", Name: "Work", Tab: "review", TabName: "Review", Folder: root,
		Terminal: "t1", Member: "builder", Process: "11:" + strings.Repeat("a", 64),
	}
	target := chorus.AgentStartTarget{
		Team: team, Swarm: "payments", Channel: chorus.ChannelLifetime{Name: "#reports", Generation: "4"},
		Attempt: "abcdefghijklmnopqrstuvwxyz",
	}
	teams := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/swarms/payments/channels/reports/herdr-teams" || r.URL.Query().Get("generation") != "4" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"generation":"4","teams":[{"id":%q,"folder":%q}]}`, team.ID(), root)
	}))
	defer teams.Close()

	t.Setenv("HOME", home)
	t.Setenv("ZDOTDIR", home)
	t.Setenv("PATH", strings.Join([]string{bin, filepath.Dir(python), "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	t.Setenv("CHORUS_TEST_HERDR", state)
	t.Setenv("CHORUS_TEST_ROOT", root)
	t.Setenv("CHORUS_TEST_PROCESS", team.Process)
	t.Setenv("CHORUS_TEST_HANDLE", "peer-3")
	t.Setenv("CHORUS_TEST_ROW", "peer-"+target.Attempt)
	t.Setenv("CHORUS_TEST_ORIGIN", teams.URL)
	launcher := &herdrAgentLauncher{command: filepath.Join(bin, "herdr-app"), appHome: appHome, origin: teams.URL}

	// Options: Codex is offered with its listed model and permission flag;
	// the other two clients are not installed, so they are left out.
	offer, err := launcher.Options(t.Context(), target)
	require.NoError(t, err)
	require.Len(t, offer.Clients, 1, "unavailable: %+v", offer.Unavailable)
	client := offer.Clients[0]
	assert.Equal(t, "codex", client.Client)
	assert.Equal(t, "listed", client.ModelList)
	require.Len(t, client.Models, 1)
	assert.Equal(t, "gpt-6.1-sol", client.Models[0].ID)
	assert.Equal(t, []string{"high"}, client.Models[0].Efforts)
	assert.True(t, client.PermissionBypass.Available)
	assert.Empty(t, offer.Unavailable)

	// Status before any start: nothing carries the attempt's label.
	state0, err := launcher.Status(t.Context(), target)
	require.NoError(t, err)
	assert.Equal(t, genview.AgentStartStateKindUncertain, state0.Kind())

	// Start: the launcher checks the choice again and splits beside t1.
	started, err := launcher.Start(t.Context(), target, "peer-3", chorus.AgentChoice{
		Option: client.Option, Model: genview.NewModelChoiceExact("gpt-6.1-sol"),
		Effort: genview.NewEffortChoiceLevel("high"), BypassPermissions: true,
	})
	require.NoError(t, err)
	running, ok := started.AsRunning()
	require.True(t, ok, "start state %s", started.Kind())
	assert.Equal(t, &genview.LaunchedTerminal{Terminal: "t9", Handle: "peer-3"}, running)
	split, err := os.ReadFile(filepath.Join(state, "split"))
	require.NoError(t, err)
	assert.Contains(t, string(split), `"pane": "p1"`)
	assert.Contains(t, string(split), "chorus.row=peer-"+target.Attempt)
	assert.Contains(t, string(split), "chorus.handle=peer-3")
	assert.Contains(t, string(split), "--dangerously-bypass-approvals-and-sandbox")

	// Status after the start finds the attempt's labeled terminal in the tab.
	state1, err := launcher.Status(t.Context(), target)
	require.NoError(t, err)
	running, ok = state1.AsRunning()
	require.True(t, ok, "status state %s", state1.Kind())
	assert.Equal(t, &genview.LaunchedTerminal{Terminal: "t9", Handle: "peer-3"}, running)

	// Another attempt with a choice the client does not offer is refused
	// before anything is claimed.
	other := target
	other.Attempt = "bcdefghijklmnopqrstuvwxyz2"
	_, err = launcher.Start(t.Context(), other, "peer-4", chorus.AgentChoice{
		Option: client.Option, Model: genview.NewModelChoiceExact("gpt-6.1-sol"),
		Effort: genview.NewEffortChoiceLevel("max"), BypassPermissions: false,
	})
	assert.Equal(t, chorus.AgentStartRefusal{Reason: chorus.RefusedOptionChanged}, err)
}
