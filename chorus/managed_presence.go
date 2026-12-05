// This file keeps a saved registration reachable when its Herdr process is
// still running after Chorus has been unavailable.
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

// restoreTerminalPresence handles a driver's observation of a pane after its
// saved registration expired. Ordinary live presence takes the shorter path.
func (s *Service) restoreTerminalPresence(
	ctx context.Context, sw *swarmHandle, handle string, check hcdriver.TerminalPresenceCheck,
) (err error) {
	ctx, span := s.tracer.Start(ctx, "chorus.hc.restore_presence", trace.WithAttributes(
		attribute.String("chorus.swarm", sw.name), attribute.String("chorus.agent", handle),
	))
	defer func() { finishSpan(span, err) }()
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	if err := sw.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync registration before restoring %q: %w", handle, err)
	}
	if sw.isLiveAgent(handle) {
		return nil
	}
	raw, _ := sw.state.Get(agentMapKey(handle))
	rec, valid := parseAgentRecord(raw)
	if !valid {
		return nil
	}
	_, err = sw.preserveManagedPresence(ctx, handle, raw, rec, s.clock(), check)
	return err
}

// preserveManagedPresence refreshes the saved registration if its original
// terminal process still runs. It returns true when the caller can skip
// expiry, including when a verified agent's final leave still needs to finish.
// It runs under the handle lease with synchronized swarm state.
func (s *swarmHandle) preserveManagedPresence(
	ctx context.Context, handle, raw string,
	rec agentRecord, now time.Time, check hcdriver.TerminalPresenceCheck,
) (bool, error) {
	if check == nil {
		return false, nil
	}
	span := trace.SpanFromContext(ctx)
	model, exists := s.state.Get(modelMapKey(handle))
	if !exists || isHTTPParticipant(model) || now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL {
		recordRefusedRestore(span, handle, "registration cannot be restored")
		return false, nil
	}
	if rec.Untold {
		recordRefusedRestore(span, handle, "expiry notice is pending")
		return false, nil
	}
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil {
		return false, err
	}
	if bound != s.name {
		recordRefusedRestore(span, handle, "swarm binding changed")
		return false, nil
	}
	verified, err := check(ctx, s.name, handle)
	if err != nil {
		// The caller can still record an expiry or try a refresh next tick.
		span.RecordError(fmt.Errorf("verify managed terminals: %w", err))
	}
	if err != nil || !verified {
		recordRefusedRestore(span, handle, "terminal process could not be verified")
		return false, nil
	}
	// A partial leave keeps its other subscriptions. Refresh that agent
	// before announcing the completed part of the leave to other members.
	// If the final subscription is gone, let the leave itself record that
	// the agent departed. A registration created by who may have no channels.
	if channels, _ := s.state.GetValues(subMapKey(handle)); len(channels) == 0 {
		for _, key := range s.state.Keys() {
			if strings.HasPrefix(key, prefixLeaving+handle+":") {
				recordRefusedRestore(span, handle, "final leave is pending")
				return true, nil
			}
		}
	}
	_, updated, err := s.updatePresence(ctx, handle, raw, agentRecord{LastSeenUnix: now.Unix()})
	if err != nil {
		return false, err
	}
	if !updated {
		recordRefusedRestore(span, handle, "registration changed")
		return false, nil
	}
	span.AddEvent("managed terminal presence restored", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.reason", "original terminal process verified"),
	))
	return true, s.state.Sync(ctx)
}

// recordRefusedRestore explains why Chorus left an existing decision alone.
func recordRefusedRestore(span trace.Span, handle, reason string) {
	span.AddEvent("managed terminal presence not restored", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.reason", reason),
	))
}
