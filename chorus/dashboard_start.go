// This file starts agents from the local dashboard. Each attempt belongs to
// one channel lifetime and team, and the channel's launch epoch lets only the
// first Start of its epoch launch, however often the browser delivers it.
package chorus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/rmap"

	genview "github.com/goadesign/chorus/gen/view"
)

type (
	// AgentStartTarget names one attempt to start an agent beside a verified
	// team. The launcher hands it to the installed helper unchanged.
	AgentStartTarget struct {
		// Team is the verified team the new agent starts beside.
		Team HerdrTeam
		// Swarm contains Channel.
		Swarm string
		// Channel is the channel lifetime the new agent joins first.
		Channel ChannelLifetime
		// Attempt names this start. Its terminal is labeled peer-<Attempt>,
		// whatever handle the new agent receives.
		Attempt string
	}

	// AgentChoice is what the person confirmed by clicking Start.
	AgentChoice struct {
		// Option identifies the verified client entry from Options.
		Option string
		// Model is an exact model ID or the client's own default.
		Model genview.ModelChoice
		// Effort is an offered effort level or the client's own default.
		Effort genview.EffortChoice
		// BypassPermissions starts the client with its flag for skipping
		// permission prompts.
		BypassPermissions bool
	}

	// AgentStartOffer lists what one team's checkout can start now.
	AgentStartOffer struct {
		// Clients can start now, at most one per client family.
		Clients []*genview.AgentClient
		// Unavailable are installed clients that need setup first.
		Unavailable []*genview.UnavailableClient
	}

	// AgentStartRefusal is the launcher's proof that one of its checks refused
	// before anything was claimed, so no terminal exists for the attempt.
	AgentStartRefusal struct {
		// Reason names the check that refused.
		Reason AgentStartRefusalReason
	}

	// AgentStartRefusalReason names a launcher check that refused.
	AgentStartRefusalReason string

	// launchEpoch is the value stored under launchEpochKey. Attempts issued in
	// Current may still start; the first Start among them consumes it. Only
	// Consumer started from Previous: any other attempt of Previous was
	// offered but never started.
	launchEpoch struct {
		// Current is the hex epoch new attempts are issued in.
		Current string `json:"current"`
		// Previous is the epoch the last Start consumed, if any.
		Previous string `json:"previous,omitempty"`
		// Consumer is the attempt that consumed Previous.
		Consumer string `json:"consumer,omitempty"`
	}

	// attemptBinding is what an attempt was issued for. Start, status and show
	// refuse an attempt presented with a different swarm, channel lifetime or
	// team, so a request cannot point an offer at another team.
	attemptBinding struct {
		// swarm contains channel.
		swarm string
		// channel is the channel lifetime the attempt joins.
		channel ChannelLifetime
		// team is the HerdrTeam ID the options were read for.
		team string
	}

	// launchDecision is what one Start may do with its attempt.
	launchDecision int
)

const (
	// RefusedChannelChanged means the channel no longer matches the target.
	RefusedChannelChanged AgentStartRefusalReason = "channel_changed"
	// RefusedTeamChanged means the team's tab, checkout or member changed.
	RefusedTeamChanged AgentStartRefusalReason = "team_changed"
	// RefusedOptionChanged means the chosen entry, its setup or the choice
	// changed since the options were read.
	RefusedOptionChanged AgentStartRefusalReason = "option_changed"
	// RefusedBusy means another launch holds the launcher's lock.
	RefusedBusy AgentStartRefusalReason = "busy"
	// RefusedHerdrUnavailable means Herdr could not answer before the claim.
	RefusedHerdrUnavailable AgentStartRefusalReason = "herdr_unavailable"
	// RefusedLauncherOutdated means the launcher installed in Herdr is not
	// this release's, so it was not run.
	RefusedLauncherOutdated AgentStartRefusalReason = "launcher_outdated"
)

const (
	// launchConsumed means this Start consumed its epoch and may launch.
	launchConsumed launchDecision = iota
	// launchReconcile means this Start may only report what its attempt
	// produced: a repeated delivery, or an attempt from an older epoch.
	launchReconcile
	// launchOfferUsed means another attempt consumed this attempt's epoch,
	// so nothing was started for this one.
	launchOfferUsed
)

const (
	// prefixLaunchEpoch prefixes each channel's launch epoch record. Removing
	// the channel removes it (see purgeChannel).
	prefixLaunchEpoch = "launch-epoch:"
	// agentOptionsTimeout bounds the team check and the clients' discovery,
	// which runs their programs in the checkout's login shell.
	agentOptionsTimeout = time.Minute
	// agentStartTimeout bounds a consumed start, which the server owns once
	// the epoch is consumed, whether or not the browser stays connected.
	agentStartTimeout = 2 * time.Minute
	// agentStartCheckTimeout bounds a status check or a show request.
	agentStartCheckTimeout = 15 * time.Second
)

// attemptEncoding writes an attempt's 16 bytes as 26 base32 characters.
var attemptEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// AgentStartOptions checks the selected team again, issues an attempt in the
// channel's current launch epoch, and lists what the team's checkout offers.
// It stores nothing per attempt, so any number of open dialogs stay eligible.
func (v *viewService) AgentStartOptions(
	ctx context.Context, p *genview.AgentStartOptionsPayload,
) (*genview.AgentStartOptions, error) {
	if !v.agentLaunchAvailable() {
		return nil, genview.MakeUnavailable(errors.New("The local Herdr launcher is unavailable."))
	}
	ctx, cancel := context.WithTimeout(ctx, agentOptionsTimeout)
	defer cancel()
	binding := newAttemptBinding(p.Swarm, p.Channel, p.Generation, p.Team)
	target, err := v.agentStartTarget(ctx, binding, "")
	if err != nil {
		return nil, err
	}
	sw, err := v.openLaunchSwarm(ctx, p.Swarm)
	if err != nil {
		return nil, err
	}
	epoch, err := sw.currentLaunchEpoch(ctx, binding.channel)
	if err != nil {
		return nil, err
	}
	target.Attempt = binding.mint(epoch)
	offer, err := v.svc.agentLauncher.Options(ctx, target)
	if err != nil {
		return nil, launchRefusalError(ctx, err)
	}
	return &genview.AgentStartOptions{
		Attempt: target.Attempt, Clients: offer.Clients, Unavailable: offer.Unavailable,
	}, nil
}

// StartAgent lets the first Start of the attempt's epoch launch. Every other
// Start for the attempt only reports what it produced, so a Start the
// browser delivers several times opens at most one terminal.
func (v *viewService) StartAgent(ctx context.Context, p *genview.StartAgentPayload) (*genview.AgentStart, error) {
	if !v.agentLaunchAvailable() {
		return nil, genview.MakeUnavailable(errors.New("The local Herdr launcher is unavailable. Nothing was started."))
	}
	binding := newAttemptBinding(p.Swarm, p.Channel, p.Generation, p.Team)
	epoch, ok := binding.epoch(p.Attempt)
	if !ok {
		return nil, errAttemptBinding
	}
	sw, err := v.openLaunchSwarm(ctx, p.Swarm)
	if err != nil {
		return nil, err
	}
	decision, err := sw.claimLaunch(ctx, binding.channel.Name, p.Attempt, epoch)
	if err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		return nil, genview.MakeUnavailable(errors.New("Chorus could not reserve this start. Nothing was started."))
	}
	switch decision {
	case launchOfferUsed:
		return nil, genview.MakeOfferUsed(errors.New("Another Add agent dialog in this channel started first. Nothing was started for this choice."))
	case launchReconcile:
		return v.reconcileAgentStart(ctx, binding, p.Attempt), nil
	}

	// This request consumed the epoch. The launch is the server's from here:
	// a browser that disconnects or delivers the request again changes nothing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentStartTimeout)
	defer cancel()
	target, err := v.agentStartTarget(ctx, binding, p.Attempt)
	if err != nil {
		return nil, err
	}
	handle, err := v.svc.reserveLaunchName(ctx, p.Swarm, p.Attempt)
	if err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		return nil, genview.MakeUnavailable(errors.New("Chorus could not name the new agent. Nothing was started."))
	}
	state, err := v.svc.agentLauncher.Start(ctx, target, handle, AgentChoice{
		Option: p.ClientOption, Model: p.Model, Effort: p.Effort, BypassPermissions: p.BypassPermissions,
	})
	if err != nil {
		return nil, launchRefusalError(ctx, err)
	}
	return &genview.AgentStart{State: state}, nil
}

// AgentStart reports what one attempt produced, for example after its Start
// reply was lost or the page reloaded.
func (v *viewService) AgentStart(ctx context.Context, p *genview.AgentStartPayload) (*genview.AgentStart, error) {
	if !v.agentLaunchAvailable() {
		return nil, genview.MakeUnavailable(errors.New("The local Herdr launcher is unavailable."))
	}
	ctx, cancel := context.WithTimeout(ctx, agentStartCheckTimeout)
	defer cancel()
	binding := newAttemptBinding(p.Swarm, p.Channel, p.Generation, p.Team)
	if _, ok := binding.epoch(p.Attempt); !ok {
		return nil, errAttemptBinding
	}
	state, err := v.agentStartState(ctx, binding, p.Attempt)
	if err != nil {
		return nil, err
	}
	return &genview.AgentStart{State: state}, nil
}

// ShowAgentStart shows the attempt's terminal in Herdr's window, only
// while the same checks as AgentStart prove it is running.
func (v *viewService) ShowAgentStart(ctx context.Context, p *genview.ShowAgentStartPayload) error {
	if !v.agentLaunchAvailable() {
		return genview.MakeUnavailable(errors.New("The local Herdr launcher is unavailable."))
	}
	ctx, cancel := context.WithTimeout(ctx, agentStartCheckTimeout)
	defer cancel()
	binding := newAttemptBinding(p.Swarm, p.Channel, p.Generation, p.Team)
	if _, ok := binding.epoch(p.Attempt); !ok {
		return errAttemptBinding
	}
	state, err := v.agentStartState(ctx, binding, p.Attempt)
	if err != nil {
		return err
	}
	running, ok := state.AsRunning()
	if !ok {
		return genview.MakeConflict(errors.New("No running terminal is proven for this start."))
	}
	if err := v.svc.agentLauncher.Show(ctx, running.Terminal); err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		return genview.MakeUnavailable(errors.New("Herdr could not show the terminal."))
	}
	return nil
}

// Error describes the refusal for spans; callers map it with launchRefusalError.
func (r AgentStartRefusal) Error() string {
	return "the Herdr launcher refused: " + string(r.Reason)
}

// errAttemptBinding refuses an attempt presented with another swarm, channel
// lifetime or team than the one it was issued for.
var errAttemptBinding = genview.MakeConflict(errors.New(
	"This choice was offered for another team or channel. Nothing was started; choose Add agent again."))

// reconcileAgentStart reports what attempt produced without starting
// anything. A check that cannot complete makes the result uncertain.
func (v *viewService) reconcileAgentStart(
	ctx context.Context, binding attemptBinding, attempt string,
) *genview.AgentStart {
	ctx, cancel := context.WithTimeout(ctx, agentStartCheckTimeout)
	defer cancel()
	state, err := v.agentStartState(ctx, binding, attempt)
	if err != nil {
		// A check that cannot run proves nothing either way.
		trace.SpanFromContext(ctx).AddEvent("agent_start_unproven",
			trace.WithAttributes(attribute.String("chorus.agent_start.reason", err.Error())))
		return &genview.AgentStart{State: genview.NewAgentStartStateUncertain(&genview.UnconfirmedStart{})}
	}
	return &genview.AgentStart{State: state}
}

// agentStartState proves what attempt produced. The launcher proves the
// terminal labeled for the attempt in the team's tab and reads the handle on
// its label; the agent record of that handle proves that this attempt's
// terminal prepared its first join in this channel, or completed it.
func (v *viewService) agentStartState(
	ctx context.Context, binding attemptBinding, attempt string,
) (genview.AgentStartState, error) {
	target, err := v.agentStartTarget(ctx, binding, attempt)
	if err != nil {
		return genview.AgentStartState{}, err
	}
	state, err := v.svc.agentLauncher.Status(ctx, target)
	if err != nil {
		return genview.AgentStartState{}, launchRefusalError(ctx, err)
	}
	terminal, ok := state.AsRunning()
	if !ok {
		terminal, ok = state.AsEnded()
	}
	if !ok {
		return state, nil
	}
	sw, err := v.openLaunchSwarm(ctx, binding.swarm)
	if err != nil {
		return genview.AgentStartState{}, err
	}
	if !sw.launchedInto(terminal, attempt, binding.channel) {
		return genview.NewAgentStartStateUncertain(&genview.UnconfirmedStart{}), nil
	}
	return state, nil
}

// agentStartTarget finds binding's team among the channel's verified teams.
func (v *viewService) agentStartTarget(
	ctx context.Context, binding attemptBinding, attempt string,
) (AgentStartTarget, error) {
	teams, _, err := v.herdrTeams(ctx, binding.swarm, binding.channel.Name, binding.channel.Generation)
	if err != nil {
		return AgentStartTarget{}, err
	}
	for _, team := range teams {
		if team.ID() == binding.team {
			return AgentStartTarget{Team: team, Swarm: binding.swarm, Channel: binding.channel, Attempt: attempt}, nil
		}
	}
	return AgentStartTarget{}, genview.MakeConflict(errors.New(
		"The selected Herdr team changed. Choose a team in this channel again."))
}

// openLaunchSwarm opens the swarm of a launch request, which must exist.
func (v *viewService) openLaunchSwarm(ctx context.Context, swarm string) (*swarmHandle, error) {
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil {
		return nil, err
	}
	if sw == nil {
		return nil, genview.MakeNotFound(errors.New("This channel is no longer available."))
	}
	return sw, nil
}

// currentLaunchEpoch returns channel's current launch epoch and creates the
// channel's record on its first Add agent. It holds the channel's lease and
// checks the channel first, so it never creates a record for a removed
// channel: purgeChannel removes the record under the same lease.
func (s *swarmHandle) currentLaunchEpoch(ctx context.Context, channel ChannelLifetime) (string, error) {
	ctx, release, err := s.acquireTargetLease(ctx, channel.Name)
	if err != nil {
		return "", err
	}
	defer release()
	if _, _, err := s.launchChannelState(ctx, channel.Name, channel.Generation); err != nil {
		return "", err
	}
	key := launchEpochKey(channel.Name)
	if raw, ok := s.state.Get(key); ok {
		record, err := parseLaunchEpoch(raw)
		if err != nil {
			return "", err
		}
		return record.Current, nil
	}
	record := launchEpoch{Current: newLaunchEpoch()}
	encoded, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	created, err := s.state.SetIfNotExists(ctx, key, string(encoded))
	if err != nil {
		return "", fmt.Errorf("save the launch epoch of %s: %w", channel.Name, err)
	}
	if !created {
		// launchChannelState synced the map under the lease, and only a
		// holder of the lease creates the record.
		return "", fmt.Errorf("the launch epoch of %s appeared while Chorus held the channel", channel.Name)
	}
	return record.Current, nil
}

// claimLaunch decides what one Start for attempt, issued in epoch, may do in
// channel. It is the only writer that consumes an epoch, and its
// compare-and-set makes exactly one Start the consumer, even across servers.
// It never creates a record, so a removed channel stays removed.
func (s *swarmHandle) claimLaunch(ctx context.Context, channel, attempt, epoch string) (launchDecision, error) {
	key := launchEpochKey(channel)
	// Read Redis itself: the options call that issued attempt may have
	// created the record a moment ago, before this replica saw it.
	fields, err := rmap.ReadFields(ctx, swarmStateMapName(s.name), s.rdb, key)
	if err != nil {
		return 0, fmt.Errorf("read the launch epoch of %s: %w", channel, err)
	}
	raw := fields[key]
	for {
		record, err := parseLaunchEpoch(raw)
		if err != nil {
			return 0, err
		}
		switch {
		case record.Current == epoch:
		case record.Previous == epoch && record.Consumer != attempt:
			return launchOfferUsed, nil
		default:
			return launchReconcile, nil
		}
		next, err := json.Marshal(launchEpoch{Current: newLaunchEpoch(), Previous: epoch, Consumer: attempt})
		if err != nil {
			return 0, err
		}
		prev, existed, updated, err := s.state.TestAndSetEx(ctx, key, raw, string(next))
		if err != nil {
			return 0, fmt.Errorf("consume the launch epoch of %s: %w", channel, err)
		}
		if updated {
			return launchConsumed, nil
		}
		if !existed {
			// The channel was removed with its record.
			return launchReconcile, nil
		}
		raw = prev
	}
}

// launchedInto reports whether launched's handle is registered to its
// terminal for attempt, and was prepared for channel's lifetime or has since
// joined channel. The handle comes from the terminal's label, so the saved
// attempt is what ties the registration to this start.
func (s *swarmHandle) launchedInto(launched *genview.LaunchedTerminal, attempt string, channel ChannelLifetime) bool {
	raw, ok := s.state.Get(agentMapKey(launched.Handle))
	if !ok {
		return false
	}
	record, valid := parseAgentRecord(raw)
	if !valid || record.Forgetting || record.Origin == nil || !record.Origin.AssignedLaunch ||
		record.Origin.Terminal != launched.Terminal || !record.Origin.launchedBy(attempt, launched.Handle) {
		return false
	}
	if record.InitialChannel != nil {
		return *record.InitialChannel == channel
	}
	subs, _ := s.state.GetValues(subMapKey(launched.Handle))
	return slices.Contains(subs, channel.Name)
}

// launchedBy reports whether attempt prepared this origin for handle. An
// origin saved before Chorus issued names holds no attempt: that agent's
// handle is peer-<attempt> itself.
func (o *registrationOrigin) launchedBy(attempt, handle string) bool {
	if o.LaunchAttempt == "" {
		return handle == "peer-"+attempt
	}
	return o.LaunchAttempt == attempt
}

// launchRefusalError maps a launcher error to the calling method's error.
// A refusal proves nothing was claimed; any other error means the launcher
// could not answer.
func launchRefusalError(ctx context.Context, err error) error {
	var refusal AgentStartRefusal
	if !errors.As(err, &refusal) {
		trace.SpanFromContext(ctx).RecordError(err)
		return genview.MakeUnavailable(errors.New("The local Herdr launcher did not answer. Nothing was started."))
	}
	switch refusal.Reason {
	case RefusedChannelChanged:
		return genview.MakeConflict(errors.New("This channel changed after Add agent opened. Nothing was started."))
	case RefusedTeamChanged:
		return genview.MakeConflict(errors.New("The selected Herdr team changed. Nothing was started."))
	case RefusedOptionChanged:
		return genview.MakeOptionChanged(errors.New("The chosen client or its setup changed. Nothing was started."))
	case RefusedBusy:
		return genview.MakeBusy(errors.New("Another agent or team is starting in Herdr. Nothing was started."))
	case RefusedLauncherOutdated:
		return genview.MakeUnavailable(errors.New(
			"Herdr's Chorus launcher is from another Chorus release. Run chorus setup -global, then try again. Nothing was started."))
	default:
		return genview.MakeUnavailable(errors.New("Herdr could not answer. Nothing was started."))
	}
}

// newAttemptBinding names what a launch request's attempt must be bound to.
func newAttemptBinding(swarm, channel, generation, team string) attemptBinding {
	return attemptBinding{swarm: swarm, channel: ChannelLifetime{Name: "#" + channel, Generation: generation}, team: team}
}

// mint returns a new attempt in epoch, bound to b. An attempt is 8 epoch
// bytes, 4 random bytes and the first 4 bytes of a hash of all three with b,
// written as 26 lowercase base32 characters.
func (b attemptBinding) mint(epoch string) string {
	var nonce [4]byte
	rand.Read(nonce[:]) // crypto/rand.Read never returns an error.
	return b.encode(epoch, nonce)
}

// epoch returns the epoch attempt was issued in, and whether it was issued
// for b. Only the attempt b would mint from the same epoch and nonce passes,
// which also rejects every non-canonical spelling.
func (b attemptBinding) epoch(attempt string) (string, bool) {
	raw, err := attemptEncoding.DecodeString(strings.ToUpper(attempt))
	if err != nil || len(raw) != 16 {
		return "", false
	}
	epoch := hex.EncodeToString(raw[:8])
	return epoch, b.encode(epoch, [4]byte(raw[8:12])) == attempt
}

// encode writes the attempt for epoch and nonce bound to b. Every epoch it
// receives was checked by parseLaunchEpoch or decoded from an attempt.
func (b attemptBinding) encode(epoch string, nonce [4]byte) string {
	epochBytes, err := hex.DecodeString(epoch)
	if err != nil || len(epochBytes) != 8 {
		panic(fmt.Sprintf("launch epoch %q is not 8 hex bytes", epoch))
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%x %x %q %q %q %q",
		epochBytes, nonce, b.swarm, b.channel.Name, b.channel.Generation, b.team))
	raw := slices.Concat(epochBytes, nonce[:], sum[:4])
	return strings.ToLower(attemptEncoding.EncodeToString(raw))
}

// launchEpochKey returns the rmap key holding channel's launch epoch.
func launchEpochKey(channel string) string {
	return prefixLaunchEpoch + channel
}

// parseLaunchEpoch reads a stored launch epoch; an absent record is empty.
// A present record always names its current epoch as 8 hex bytes.
func parseLaunchEpoch(raw string) (launchEpoch, error) {
	var record launchEpoch
	if raw == "" {
		return record, nil
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return launchEpoch{}, fmt.Errorf("read a launch epoch: %w", err)
	}
	if epoch, err := hex.DecodeString(record.Current); err != nil || len(epoch) != 8 {
		return launchEpoch{}, fmt.Errorf("read a launch epoch: current epoch %q is not 8 hex bytes", record.Current)
	}
	return record, nil
}

// newLaunchEpoch returns 8 random bytes in hex.
func newLaunchEpoch() string {
	var epoch [8]byte
	rand.Read(epoch[:]) // crypto/rand.Read never returns an error.
	return hex.EncodeToString(epoch[:])
}
