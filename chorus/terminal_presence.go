// This file applies an observed terminal process to its registered agent's reachability.
package chorus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RefreshTerminalRegistration keeps an agent that has not left reachable
// after verifying the process Chorus bound. A dormant agent resumes, because
// a running program is reachable; this includes one whose host slept,
// because the sleep stopped the agent and Chorus alike. A terminal cannot
// create, move, or undo a leave, or open a missing watch.
func (s *Service) RefreshTerminalRegistration(
	ctx context.Context, swarm, handle string, observed hcdriver.Terminal,
) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil || bound != swarm {
		return err
	}
	sw, err := s.swarm(ctx, swarm)
	if err != nil {
		return err
	}
	if err := sw.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync terminal registration for %q: %w", handle, err)
	}
	if !sw.terminalMayKeep(handle) {
		return nil
	}
	verified, err := s.terminalBindings.VerifyPresence(ctx, swarm, handle, observed)
	if err != nil || !verified {
		return err
	}
	return sw.touchAgent(ctx, handle, s.clock(), false)
}

// verifyBoundProcess asks Herdr whether the process Chorus bound to handle's
// labeled terminal still runs. A daemon that does not own Herdr labels
// verifies nothing. Herdr failures are recorded on the span and returned.
func (s *Service) verifyBoundProcess(ctx context.Context, swarm, handle string) (bool, error) {
	if s.terminalBindings == nil {
		return false, nil
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.verify_bound_process")
	verified, err := s.terminalBindings.VerifyBoundProcess(ctx, swarm, handle)
	finishSpan(span, err)
	return verified, err
}

// keepRunningTerminal refreshes handle's registration, whose last call is
// older than the online window, while the swarm's verifyTerminal confirms
// through Herdr that the process Chorus bound to the handle's terminal still
// runs, so the handle stays reachable. A host that sleeps stops its agents
// and this server together, so the time it slept is no evidence that a
// program stopped. The departure check calls it before it marks a handle
// unreachable, holding the handle's registration lease with synchronized
// state. When Herdr cannot answer, nothing is kept, so an unreachable Herdr
// never keeps a program that ended reachable.
func (s *swarmHandle) keepRunningTerminal(ctx context.Context, handle string, now time.Time) (bool, error) {
	if !s.terminalMayKeep(handle) {
		return false, nil
	}
	if verified, err := s.verifyTerminal(ctx, s.name, handle); err != nil || !verified {
		return false, nil
	}
	trace.SpanFromContext(ctx).AddEvent("registration kept", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.reason", "the bound terminal process still runs"),
	))
	return true, s.touchAgent(ctx, handle, now, false)
}

// terminalMayKeep reports whether a verified terminal may keep handle
// reachable: an agent that has not left and is not finishing its final
// leave. A dormant agent may be kept, which resumes it. People and local
// services are registered only while they post. The caller holds the
// handle's lease with synchronized state.
func (s *swarmHandle) terminalMayKeep(handle string) bool {
	model, ok := s.state.Get(modelMapKey(handle))
	if !ok || isHTTPParticipant(model) {
		return false
	}
	raw, _ := s.state.Get(agentMapKey(handle))
	if rec, valid := parseAgentRecord(raw); !valid || rec.ended() {
		return false
	}
	// A failed leave can remove the last subscription before recording
	// the departure. Leave owns that transition.
	if subs, _ := s.state.GetValues(subMapKey(handle)); len(subs) == 0 {
		for _, key := range s.state.Keys() {
			if strings.HasPrefix(key, prefixLeaving+handle+":") {
				return false
			}
		}
	}
	return true
}
