// This file lists local Herdr teams for the dashboard and starts agents beside
// them through the installed Chorus launcher in Herdr.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genviewclient "github.com/goadesign/chorus/gen/http/view/client"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/goadesign/chorus/skills"
)

type (
	// herdrAgentLauncher reads the desktop layout with herdr-app and runs the
	// installed launcher's dashboard actions. The launcher owns every check
	// and Herdr change for a start; this type passes it the server's target.
	herdrAgentLauncher struct {
		// command is the herdr-app executable.
		command string
		// appHome is Herdr's app folder, which holds the installed launcher.
		appHome string
		// origin is this server's own address, which the new agent joins.
		origin string
		// home holds the Antigravity configuration for the local user.
		home string
		// relay is the stable executable setup registers with Antigravity.
		relay string
	}

	// herdrLayout is the part of the live app listing needed to locate a team.
	herdrLayout struct {
		Spaces []struct {
			ID      string  `json:"id"`
			Name    string  `json:"name"`
			Machine *string `json:"machine"`
			Tabs    []struct {
				ID        string      `json:"id"`
				Name      string      `json:"name"`
				Terminals []herdrPane `json:"terminals"`
			} `json:"tabs"`
		} `json:"spaces"`
	}

	// herdrPane identifies a terminal that the desktop displays in a team tab.
	herdrPane struct {
		Address string `json:"terminal"`
		Pane    string `json:"pane"`
	}

	// herdrStartTarget is the verified team, channel and attempt the launcher
	// checks again before every action.
	herdrStartTarget struct {
		Space      string `json:"space"`
		Tab        string `json:"tab"`
		Root       string `json:"root"`
		Terminal   string `json:"terminal"`
		Member     string `json:"member"`
		Process    string `json:"process"`
		Swarm      string `json:"swarm"`
		Channel    string `json:"channel"`
		Generation string `json:"generation"`
		Team       string `json:"team"`
		Origin     string `json:"origin"`
		Attempt    string `json:"attempt"`
	}

	// herdrStartChoice is the person's choice as the launcher reads it.
	herdrStartChoice struct {
		Option            string               `json:"option"`
		Model             genview.ModelChoice  `json:"model"`
		Effort            genview.EffortChoice `json:"effort"`
		BypassPermissions bool                 `json:"bypass_permissions"`
	}

	// herdrStartReply is one launcher reply. Exactly one field is set.
	herdrStartReply struct {
		// Options lists what the team's checkout offers.
		Options *struct {
			Clients     []*genviewclient.AgentClientResponseBody       `json:"clients"`
			Unavailable []*genviewclient.UnavailableClientResponseBody `json:"unavailable"`
		} `json:"options"`
		// Running and Ended name the attempt's terminal and the handle on its
		// label, which the server checks against its own agent record.
		Running *genview.LaunchedTerminal `json:"running"`
		Ended   *genview.LaunchedTerminal `json:"ended"`
		// Uncertain means the launcher cannot prove what the attempt produced.
		Uncertain *genview.UnconfirmedStart `json:"uncertain"`
		// Refused names the check that refused before anything was claimed.
		Refused *struct {
			Reason chorus.AgentStartRefusalReason `json:"reason"`
		} `json:"refused"`
	}
)

const (
	// launcherFolder is where global setup installs the launcher in Herdr.
	launcherFolder = "mods/chorus-launcher"
	// bundledLauncherFolder is the launcher's folder in skills.HerdrLauncher.
	bundledLauncherFolder = "herdr/chorus-launcher"
	// herdrShowTimeout bounds the Herdr command that shows a terminal.
	herdrShowTimeout = 10 * time.Second
)

// errLauncherOutdated means the installed launcher is not this release's, so
// a start could pass a target its checks do not understand.
var errLauncherOutdated = chorus.AgentStartRefusal{Reason: chorus.RefusedLauncherOutdated}

// localHerdrAgentLauncher enables Add agent only for a loopback daemon with
// the desktop command and an installed launcher.
func localHerdrAgentLauncher(home, addr string) *herdrAgentLauncher {
	if !chorus.IsLoopbackHost(addr) {
		return nil
	}
	app, err := exec.LookPath("herdr-app")
	if err != nil {
		return nil
	}
	appHome := cmp.Or(os.Getenv("HERDR_APP_HOME"), filepath.Join(home, ".config", "herdr-app"))
	info, err := os.Stat(filepath.Join(appHome, launcherFolder, "add_agent.py"))
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return nil
	}
	return &herdrAgentLauncher{
		command: app, appHome: appHome, origin: "http://" + addr, home: home, relay: serviceExecutable(executable),
	}
}

// Teams intersects verified terminals with the app's live local layout. Each
// tab and checkout appears once even when several members subscribe from it.
func (h *herdrAgentLauncher) Teams(
	ctx context.Context, terminals []hcdriver.Terminal,
) ([]chorus.HerdrTeam, error) {
	if len(terminals) == 0 {
		return nil, nil
	}
	raw, err := exec.CommandContext(ctx, h.command, "ls").Output()
	if err != nil {
		return nil, fmt.Errorf("open Herdr to choose a local team: %w", err)
	}
	var layout herdrLayout
	if err := json.Unmarshal(raw, &layout); err != nil {
		return nil, fmt.Errorf("read local Herdr spaces: %w", err)
	}
	var teams []chorus.HerdrTeam
	for _, space := range layout.Spaces {
		if space.ID == "" || space.Machine != nil {
			continue
		}
		for _, tab := range space.Tabs {
			if tab.ID == "" {
				continue
			}
			checkouts := make(map[string]bool)
			for _, term := range terminals {
				folder := cmp.Or(term.Labels["chorus.project"], term.CWD)
				member := term.Labels["chorus.handle"]
				if !filepath.IsAbs(folder) || member == "" || checkouts[folder] ||
					!slices.ContainsFunc(tab.Terminals, func(pane herdrPane) bool { return pane.Address == term.Address }) {
					continue
				}
				teams = append(teams, chorus.HerdrTeam{
					Space: space.ID, Name: space.Name, Tab: tab.ID, TabName: tab.Name,
					Folder: folder, Terminal: term.Address, Member: member,
					Process: term.Labels["chorus.process-start"],
				})
				checkouts[folder] = true
			}
		}
	}
	return teams, nil
}

// Options asks the launcher what the team's checkout can start. The reply
// must pass the same validation the dashboard's generated client applies.
func (h *herdrAgentLauncher) Options(
	ctx context.Context, target chorus.AgentStartTarget,
) (chorus.AgentStartOffer, error) {
	_, connection, _ := inspectAntigravityConnection(h.home, target.Team.Folder, h.origin, h.relay)
	reply, err := h.run(ctx, "dashboard-options", map[string]any{
		"target": h.target(target), "antigravity_connection": connection,
	})
	if err != nil {
		return chorus.AgentStartOffer{}, err
	}
	if reply.Options == nil {
		return chorus.AgentStartOffer{}, errors.New("the Herdr launcher did not list options")
	}
	body := &genviewclient.AgentStartOptionsResponseBody{
		Attempt: &target.Attempt, Clients: reply.Options.Clients, Unavailable: reply.Options.Unavailable,
	}
	if err := genviewclient.ValidateAgentStartOptionsResponseBody(body); err != nil {
		return chorus.AgentStartOffer{}, fmt.Errorf("read the Herdr launcher's options: %w", err)
	}
	offer := genviewclient.NewAgentStartOptionsAgentStartOptionsOK(body)
	for _, entry := range offer.Unavailable {
		if reason, ok := entry.Problem.AsIssue(); !ok || entry.Client != "antigravity" || reason != "connection_required" {
			continue
		}
		address, err := antigravityRelayAddress(h.origin)
		if err != nil {
			return chorus.AgentStartOffer{}, err
		}
		command := fmt.Sprintf("%s setup -antigravity -addr %s",
			antigravityShellArg(h.relay), antigravityShellArg(address))
		entry.Problem.SetSetup(&genview.ClientSetupStep{Command: command})
	}
	return chorus.AgentStartOffer{Clients: offer.Clients, Unavailable: offer.Unavailable}, nil
}

// Start asks the launcher to check the choice again and open the terminal
// whose agent joins as handle. Once the launcher has run, a failure is
// uncertain: it may have opened one.
func (h *herdrAgentLauncher) Start(
	ctx context.Context, target chorus.AgentStartTarget, handle string, choice chorus.AgentChoice,
) (genview.AgentStartState, error) {
	_, connection, _ := inspectAntigravityConnection(h.home, target.Team.Folder, h.origin, h.relay)
	reply, err := h.run(ctx, "dashboard-start", map[string]any{
		"target": h.target(target), "handle": handle, "antigravity_connection": connection,
		"choice": herdrStartChoice{
			Option: choice.Option, Model: choice.Model, Effort: choice.Effort,
			BypassPermissions: choice.BypassPermissions,
		},
	})
	var refusal chorus.AgentStartRefusal
	if errors.As(err, &refusal) {
		return genview.AgentStartState{}, refusal
	}
	var state genview.AgentStartState
	if err == nil && reply.Ended == nil {
		state, err = reply.state()
	}
	if err != nil || reply.Ended != nil {
		// Once the launcher ran it may have opened the terminal, so a failure
		// or a reply without a start state proves nothing. A start never
		// reports ended: only a status read does.
		return genview.NewAgentStartStateUncertain(&genview.UnconfirmedStart{}), nil
	}
	return state, nil
}

// Status asks the launcher for the attempt's labeled terminal in the team's tab.
func (h *herdrAgentLauncher) Status(
	ctx context.Context, target chorus.AgentStartTarget,
) (genview.AgentStartState, error) {
	reply, err := h.run(ctx, "dashboard-start-status", map[string]any{"target": h.target(target)})
	if err != nil {
		return genview.AgentStartState{}, err
	}
	return reply.state()
}

// Show shows a proven terminal's agent in Herdr, as choosing it in Herdr's
// agent list does, then raises Herdr's window. agent.focus runs first and
// fails when no window is open, so bare herdr-app only ever raises a running
// window: it never starts the app as this server's child.
func (h *herdrAgentLauncher) Show(ctx context.Context, terminal string) error {
	ctx, cancel := context.WithTimeout(ctx, herdrShowTimeout)
	defer cancel()
	args, err := json.Marshal(map[string]string{"terminal": terminal})
	if err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, h.command, "do", "agent.focus", string(args)).Run(); err != nil {
		return fmt.Errorf("show terminal %s in Herdr: %w", terminal, err)
	}
	if err := exec.CommandContext(ctx, h.command).Run(); err != nil {
		return fmt.Errorf("raise the Herdr window: %w", err)
	}
	return nil
}

// target writes target as the launcher reads it.
func (h *herdrAgentLauncher) target(target chorus.AgentStartTarget) herdrStartTarget {
	return herdrStartTarget{
		Space: target.Team.Space, Tab: target.Team.Tab, Root: target.Team.Folder,
		Terminal: target.Team.Terminal, Member: target.Team.Member, Process: target.Team.Process,
		Swarm: target.Swarm, Channel: target.Channel.Name, Generation: target.Channel.Generation,
		Team: target.Team.ID(), Origin: h.origin, Attempt: target.Attempt,
	}
}

// run checks the installed launcher, runs one dashboard action with request
// on standard input, and decodes its one reply. The launcher's standard error
// is never read: its messages can name local paths and are not for the page.
func (h *herdrAgentLauncher) run(ctx context.Context, action string, request any) (herdrStartReply, error) {
	if err := h.checkInstalled(); err != nil {
		return herdrStartReply{}, err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return herdrStartReply{}, fmt.Errorf("encode the %s request: %w", action, err)
	}
	command := exec.CommandContext(ctx, "python3", "-B",
		filepath.Join(h.appHome, launcherFolder, "launch.py"), h.appHome, action, "-")
	command.Stdin = bytes.NewReader(raw)
	command.WaitDelay = time.Second
	out, err := command.Output()
	if err != nil {
		return herdrStartReply{}, fmt.Errorf("the Herdr launcher's %s did not finish: %w", action, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.DisallowUnknownFields()
	var reply herdrStartReply
	if err := decoder.Decode(&reply); err != nil {
		return herdrStartReply{}, fmt.Errorf("read the Herdr launcher's %s reply: %w", action, err)
	}
	if decoder.More() || reply.count() != 1 {
		return herdrStartReply{}, fmt.Errorf("the Herdr launcher's %s reply has %d results", action, reply.count())
	}
	if reply.Refused != nil {
		if !slices.Contains(launcherRefusals, reply.Refused.Reason) {
			return herdrStartReply{}, fmt.Errorf("the Herdr launcher refused for an unknown reason %q", reply.Refused.Reason)
		}
		return herdrStartReply{}, chorus.AgentStartRefusal{Reason: reply.Refused.Reason}
	}
	return reply, nil
}

// checkInstalled refuses unless every launcher program Herdr runs is the one
// this release bundles. Setup owns installation, so a stale or edited copy
// is reported, never repaired here.
func (h *herdrAgentLauncher) checkInstalled() error {
	names, err := fs.Glob(skills.HerdrLauncher, bundledLauncherFolder+"/*.py")
	if err != nil || len(names) == 0 {
		return fmt.Errorf("read the bundled Herdr launcher: %w", cmp.Or(err, fs.ErrNotExist))
	}
	for _, name := range names {
		bundled, err := skills.HerdrLauncher.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read the bundled Herdr launcher: %w", err)
		}
		installed, err := os.ReadFile(filepath.Join(h.appHome, launcherFolder, path.Base(name)))
		if err != nil || !bytes.Equal(installed, bundled) {
			return errLauncherOutdated
		}
	}
	return nil
}

// launcherRefusals are the reasons the launcher may refuse with.
var launcherRefusals = []chorus.AgentStartRefusalReason{
	chorus.RefusedChannelChanged, chorus.RefusedTeamChanged, chorus.RefusedOptionChanged,
	chorus.RefusedBusy, chorus.RefusedHerdrUnavailable,
}

// state returns a status reply's state.
func (r herdrStartReply) state() (genview.AgentStartState, error) {
	switch {
	case r.Running != nil && r.Running.Terminal != "" && r.Running.Handle != "":
		return genview.NewAgentStartStateRunning(r.Running), nil
	case r.Ended != nil && r.Ended.Terminal != "" && r.Ended.Handle != "":
		return genview.NewAgentStartStateEnded(r.Ended), nil
	case r.Uncertain != nil:
		return genview.NewAgentStartStateUncertain(r.Uncertain), nil
	default:
		return genview.AgentStartState{}, errors.New("the Herdr launcher did not report a start state")
	}
}

// count reports how many results the reply carries.
func (r herdrStartReply) count() int {
	n := 0
	for _, set := range []bool{r.Options != nil, r.Running != nil, r.Ended != nil, r.Uncertain != nil, r.Refused != nil} {
		if set {
			n++
		}
	}
	return n
}
