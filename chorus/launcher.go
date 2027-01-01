// This file lists teams and defines how the service starts an agent in a terminal.
package chorus

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
	genview "github.com/goadesign/chorus/gen/view"
)

type (
	// AgentLauncher finds teams in the local desktop and starts agents beside
	// them through the installed Herdr launcher. The daemon's composition root
	// binds it for a loopback server only.
	//
	// Options, Start and Status return an AgentStartRefusal when a check
	// refused before anything was claimed. Any other error from Options or
	// Status means the launcher could not answer. Start returns any other
	// error only when the launcher never ran, so nothing was started; a start
	// the launcher ran but could not confirm is the uncertain state, not an
	// error.
	AgentLauncher interface {
		// Teams intersects verified terminals with the desktop's live layout.
		Teams(context.Context, []hcdriver.Terminal) ([]HerdrTeam, error)
		// Options lists the clients target's checkout can start now.
		Options(context.Context, AgentStartTarget) (AgentStartOffer, error)
		// Start opens one terminal for target's attempt with choice. Its agent
		// joins as handle, which Chorus issued for this attempt.
		Start(ctx context.Context, target AgentStartTarget, handle string, choice AgentChoice) (genview.AgentStartState, error)
		// Status reports the terminal labeled for target's attempt in its tab
		// and the handle on its label, which proves nothing by itself.
		Status(context.Context, AgentStartTarget) (genview.AgentStartState, error)
		// Show shows terminal's agent in the desktop app and raises its window.
		Show(context.Context, string) error
	}

	// HerdrTeam describes the exact local space and tab that host a subscribed agent.
	HerdrTeam struct {
		// Space identifies the app's local space.
		Space string
		// Name is the space's display name.
		Name string
		// Tab identifies the existing team tab in Space.
		Tab string
		// TabName is the title shown in Herdr. An untitled tab has an empty title.
		TabName string
		// Folder is the team's checkout from its terminal labels.
		Folder string
		// Terminal is the subscribed member's verified terminal.
		Terminal string
		// Member is the handle whose subscription authorized Terminal.
		Member string
		// Process identifies the lifetime of the program holding that subscription.
		Process string
	}
)

// WithAgentLauncher enables Add agent in this daemon's local dashboard.
func WithAgentLauncher(launcher AgentLauncher) Option {
	return func(s *Service) {
		s.agentLauncher = launcher
	}
}

// HerdrTeams lists verified local targets in the selected channel.
func (v *viewService) HerdrTeams(
	ctx context.Context, p *genview.HerdrTeamsPayload,
) (*genview.HerdrTeamsResult, error) {
	if !v.agentLaunchAvailable() {
		return nil, genview.MakeUnavailable(errors.New("The local Herdr launcher is unavailable."))
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	expected := ""
	if p.Generation != nil {
		expected = *p.Generation
	}
	teams, generation, err := v.herdrTeams(ctx, p.Swarm, "#"+p.Channel, expected)
	if err != nil {
		return nil, err
	}
	result := &genview.HerdrTeamsResult{Generation: generation, Teams: make([]*genview.HerdrTeam, 0, len(teams))}
	for _, team := range teams {
		result.Teams = append(result.Teams, &genview.HerdrTeam{
			ID: team.ID(), Space: team.Name, Folder: team.Folder,
			TabName: team.TabName, Member: team.Member,
		})
	}
	return result, nil
}

// agentLaunchAvailable requires both the local launcher and terminal proof.
func (v *viewService) agentLaunchAvailable() bool {
	return v.svc.agentLauncher != nil && v.svc.terminalBindings != nil
}

// herdrTeams intersects real channel subscriptions, verified running programs,
// and Herdr's local desktop layout without retaining a copy of any of them.
func (v *viewService) herdrTeams(
	ctx context.Context, swarm, channel, expected string,
) ([]HerdrTeam, string, error) {
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil {
		return nil, "", err
	}
	if sw == nil {
		return nil, "", genview.MakeNotFound(errors.New("This channel is no longer available."))
	}
	leaseCtx, release, err := sw.acquireTargetLease(ctx, channel)
	if err != nil {
		return nil, "", err
	}
	snap, generation, err := sw.launchChannelState(leaseCtx, channel, expected)
	release()
	if err != nil {
		return nil, "", err
	}
	bindings, err := sw.rosterBindings(ctx, snap)
	if err != nil {
		return nil, "", err
	}
	subs := sw.channelSubscriptions(snap, sw.clock(), bindings)
	members := make(map[string]bool)
	for handle, channels := range subs {
		if slices.Contains(channels, channel) {
			members[handle] = true
		}
	}
	terms, err := v.svc.terminalBindings.VerifiedLaunchTerminals(ctx, swarm, members)
	if err != nil {
		return nil, "", genview.MakeUnavailable(err)
	}
	teams, err := v.svc.agentLauncher.Teams(ctx, terms)
	if err != nil {
		return nil, "", genview.MakeUnavailable(err)
	}
	return teams, generation, nil
}

// ID binds the listed desktop tab and checkout to its verified subscribed process.
func (t HerdrTeam) ID() string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %q %q",
		t.Space, t.Tab, t.Folder, t.Terminal, t.Member, t.Process,
	)))
}
