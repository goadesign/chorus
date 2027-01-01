// This file finds the local Herdr teams a dashboard can start agents beside,
// and binds a started agent's first join to its channel.
package chorus

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
	genview "github.com/goadesign/chorus/gen/view"
	"github.com/redis/go-redis/v9"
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

// PrepareAgentJoin accepts the choice only from the new local terminal, while
// it still belongs to a live assigned program. It writes no participant profile.
func (v *viewService) PrepareAgentJoin(ctx context.Context, p *genview.PrepareAgentJoinPayload) error {
	address := requestTerminal(ctx)
	if !v.agentLaunchAvailable() || address == "" {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new local Herdr terminal."))
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ctx, release, err := acquireHandleLease(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	defer release()
	sw, err := v.openBoundSwarm(ctx, p.Swarm)
	if err != nil {
		return err
	}
	if sw == nil {
		return genview.MakeNotFound(errors.New("This channel is no longer available."))
	}

	// The new terminal already carries the launcher's assigned swarm and
	// handle. Only this call binds it before the chosen client is executed.
	claim, err := v.svc.bindTerminal(ctx, p.Swarm, p.Agent)
	if err != nil {
		return genview.MakeConflict(err)
	}
	if claim.assigned == nil {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new assigned Herdr terminal."))
	}
	process := claim.owner
	if process == "" {
		return genview.MakeUnavailable(errors.New("Chorus could not verify the new process lifetime."))
	}
	channel := ChannelLifetime{Name: "#" + p.Channel, Generation: p.Generation}
	ctx, releaseChannel, err := sw.acquireTargetLease(ctx, channel.Name)
	if err != nil {
		return err
	}
	defer releaseChannel()
	if _, _, err := sw.launchChannelState(ctx, channel.Name, channel.Generation); err != nil {
		return err
	}
	origin := registrationOrigin{Terminal: address, Owner: process, AssignedLaunch: true}
	nameState, err := readIssuedName(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	issued := nameState != unissuedName
	bound, err := agentBinding(ctx, v.svc.rdb, p.Agent)
	if err != nil {
		return err
	}
	if bound != "" && bound != p.Swarm {
		return genview.MakeConflict(errors.New("This agent handle already belongs to a different swarm."))
	}
	if raw, exists := sw.state.Get(agentMapKey(p.Agent)); exists {
		record, _ := parseAgentRecord(raw)
		if record.InitialChannel != nil && *record.InitialChannel == channel && !record.Forgetting && record.Origin != nil &&
			record.Origin.AssignedLaunch && record.Origin.Terminal == address && record.Origin.Owner == process {
			if issued && (record.Origin.LaunchAttempt == "" || claim.launchRow != "peer-"+record.Origin.LaunchAttempt) {
				return genview.MakeConflict(errors.New("This terminal does not belong to the start that reserved its name."))
			}
			if bound == p.Swarm {
				return nil
			}
			// The earlier preparation saved the selection but did not bind it.
			return v.svc.recordAgentSwarm(ctx, p.Agent, p.Swarm, issued)
		}
		return genview.MakeConflict(errors.New("This agent handle already has a registration."))
	}
	if bound != "" {
		return genview.MakeConflict(errors.New("This agent handle already has a registration."))
	}
	if issued {
		if nameState != awaitingFirstJoin {
			return genview.MakeConflict(errors.New("This agent name has already joined. Rejoin from its terminal."))
		}
		reserved, err := readNameReservation(ctx, v.svc.rdb, p.Agent)
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if strings.ToLower(p.Agent) != p.Agent || reserved.Attempt == "" || reserved.Swarm != p.Swarm ||
			claim.launchRow != "peer-"+reserved.Attempt {
			return genview.MakeConflict(errors.New("This terminal does not belong to the start that reserved its name."))
		}
		origin.LaunchAttempt = reserved.Attempt
	}
	record, err := encodeAgentRecord(agentRecord{
		LastSeenUnix: sw.clock().Unix(), Gone: goneLeft, InitialChannel: &channel, Origin: &origin,
	})
	if err != nil {
		return err
	}
	if _, err := sw.state.SetAndWait(ctx, agentMapKey(p.Agent), record); err != nil {
		return fmt.Errorf("save the agent's first channel: %w", err)
	}
	return v.svc.recordAgentSwarm(ctx, p.Agent, p.Swarm, issued)
}

// checkLaunchedTerminal relies on Chorus's existing loopback caller trust
// boundary. It verifies that the terminal named by the caller still holds
// the process prepared by the launcher.
func (s *Service) checkLaunchedTerminal(
	ctx context.Context, swarm, handle string, origin *registrationOrigin,
) error {
	if !localPeer(ctx) || !localTerminalRequest(ctx) || s.terminalBindings == nil {
		return fmt.Errorf("%w: reconnect this terminal to its local Chorus server, then retry",
			errInvalidCallerState)
	}
	if requestTerminal(ctx) != origin.Terminal {
		return fmt.Errorf("%w: retry from the Herdr terminal opened for @%s", errInvalidCallerState, handle)
	}
	owner, matched, err := s.ownerIdentity(ctx, origin.Terminal, swarm, handle)
	if err != nil {
		return terminalOwnerCheckError{cause: err}
	}
	if !matched || owner != origin.Owner {
		return fmt.Errorf("%w: the Herdr launch for @%s ended. Reopen Add agent to start a new terminal",
			errInvalidCallerState, handle)
	}
	return nil
}

// completeInitialJoin makes the agent visible only after the selected
// subscription is saved. The caller holds the agent's registration lease.
func (s *swarmHandle) completeInitialJoin(ctx context.Context, agent string, name nameAdmission) error {
	key := agentMapKey(agent)
	raw, _ := s.state.Get(key)
	record, valid := parseAgentRecord(raw)
	if !valid || record.InitialChannel == nil && !record.NameJoinPending {
		return fmt.Errorf("complete initial join for %q: pending registration missing", agent)
	}
	if name.firstJoin {
		ctx, release, err := s.acquireTargetLease(ctx, "@"+agent)
		if err != nil {
			return err
		}
		defer release()
		if err := s.state.Sync(ctx); err != nil {
			return err
		}
		if name.reservation != nil {
			if err := s.redeemNameReservation(ctx, agent, record.RegistrationID, *name.reservation); err != nil {
				return err
			}
		}
		// Mail written before this name joined was never addressed to this
		// participant. Start its inbox at the published head under the same
		// lease that guards inbound delivery.
		head, _ := s.state.Get(headMapKey("@" + agent))
		if seq := parseSeq(head); seq > 0 {
			if _, err := s.state.SetAndWait(ctx, cursorMapKey(agent, "@"+agent), strconv.Itoa(seq)); err != nil {
				return err
			}
		}
		// The proof and subscriptions are saved. Consume the durable exception
		// first, so a return can finish publishing even if the profile write fails.
		if err := s.rdb.HDel(ctx, nameExceptions, agent).Err(); err != nil {
			return fmt.Errorf("record the first join of %q: %w", agent, err)
		}
		record.IssuedName = true
	}
	record.NameJoinPending = false
	record.InitialChannel, record.Gone = nil, ""
	encoded, err := encodeAgentRecord(record)
	if err != nil {
		return err
	}
	if _, err := s.state.SetAndWait(ctx, key, encoded); err != nil {
		return fmt.Errorf("complete initial join for %q: %w", agent, err)
	}
	return nil
}

// initialChannelClosed directs the agent to a new consent step after the
// original channel disappeared or was replaced.
func initialChannelClosed(channel string) error {
	return fmt.Errorf("%w: %s closed after this launch was prepared. Reopen Add agent in the current channel",
		errInvalidCallerState, channel)
}

// localAgentLauncher rejects servers and peers that do not both use loopback.
// A browser may change launcher state only from this dashboard's own origin:
// a site allowed with -origins can read the dashboard but cannot start or
// show agents. A request without an Origin, from a local process, passes.
func localAgentLauncher(next http.Handler) http.Handler {
	return localDashboardPeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !localTerminalRequest(r.Context()) {
			http.Error(w, "forbidden: Add agent requires a loopback listener", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); r.Method != http.MethodGet && origin != "" && origin != "http://"+r.Host {
			http.Error(w, "forbidden: Add agent accepts changes only from this dashboard", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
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

// launchChannelState reads the channel under its lease. A new selection may
// establish the stream for an empty channel. A confirmation only reads its
// existing generation and rejects a different lifetime.
func (s *swarmHandle) launchChannelState(
	ctx context.Context, channel, expected string,
) (map[string]string, string, error) {
	if err := s.state.Sync(ctx); err != nil {
		return nil, "", fmt.Errorf("read selected channel: %w", err)
	}
	snap := s.state.Map()
	close, err := readChannelClose(snap[channelCloseKey(channel)])
	if err != nil {
		return nil, "", err
	}
	if close.readOnly() {
		return nil, "", genview.MakeConflict(errChannelClosed)
	}
	if _, exists := snap[channelMapKey(channel)]; !exists {
		return nil, "", genview.MakeNotFound(errors.New("This channel is no longer available."))
	}
	if expected == "" {
		generation, err := s.openChannelGeneration(ctx, channel)
		return snap, generation, err
	}
	generation, err := s.currentChannelGeneration(ctx, channel)
	if err != nil {
		return nil, "", err
	}
	if generation != expected {
		return nil, "", genview.MakeConflict(errors.New("This channel closed after Add agent opened. Choose Add agent from the current channel."))
	}
	return snap, generation, nil
}

// ID binds the listed desktop tab and checkout to its verified subscribed process.
func (t HerdrTeam) ID() string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %q %q",
		t.Space, t.Tab, t.Folder, t.Terminal, t.Member, t.Process,
	)))
}
