// This file keeps a saved registration reachable when its Herdr process is
// still running after Chorus has been unavailable.
package chorus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type (
	// managedTerminalPresence provides one observation of which terminal
	// processes still correspond to labels Chorus wrote.
	managedTerminalPresence interface {
		ObserveManagedTerminals(context.Context) (func(swarm, handle string) bool, error)
	}

	// managedPresencePass shares one terminal observation among all the
	// candidates a sweep checks. The observation ends with that sweep.
	managedPresencePass struct {
		// source is absent when the daemon has no Herdr integration.
		source managedTerminalPresence
		// check verifies a matching process against the labels in the observation.
		check func(swarm, handle string) bool
		// observed prevents another query in the same sweep after a failure.
		observed bool
	}
)

// restoreTerminalPresence handles a driver's observation of a pane after its
// saved registration expired. Ordinary live presence takes the shorter path.
func (s *Service) restoreTerminalPresence(ctx context.Context, sw *swarmHandle, handle string) (err error) {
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
	_, err = sw.restoreManagedPresence(ctx, handle, raw, rec, s.clock(), &managedPresencePass{source: s.terminalPresence})
	return err
}

// restoreManagedPresence updates only the last-seen record of a retained agent.
// It runs with the handle lease and synchronized swarm state. An explicit
// leave and an expiry notice already in progress get to finish first.
func (s *swarmHandle) restoreManagedPresence(
	ctx context.Context, handle, raw string, rec agentRecord, now time.Time, presence *managedPresencePass,
) (bool, error) {
	if presence.source == nil {
		return false, nil
	}
	span := trace.SpanFromContext(ctx)
	model, exists := s.state.Get(modelMapKey(handle))
	if !exists || isHTTPParticipant(model) || rec.Gone == goneLeft || now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL {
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
	if !presence.observed {
		presence.observed = true
		presence.check, err = presence.source.ObserveManagedTerminals(ctx)
		if err != nil {
			// The caller can still record an expiry, or retry a refresh on its
			// next tick. Keep the failed observation on the current span.
			span.RecordError(fmt.Errorf("verify managed terminals: %w", err))
		}
	}
	if presence.check == nil || !presence.check(s.name, handle) {
		recordRefusedRestore(span, handle, "terminal process could not be verified")
		return false, nil
	}
	// Reuse the existing leave records rather than letting a background
	// refresh supersede the user's leave as an explicit join would.
	for _, key := range s.state.Keys() {
		if strings.HasPrefix(key, prefixLeaving+handle+":") {
			recordRefusedRestore(span, handle, "leave is pending")
			return false, nil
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
	span.AddEvent("managed terminal presence restored", trace.WithAttributes(attribute.String("chorus.agent", handle)))
	return true, s.state.Sync(ctx)
}

// recordRefusedRestore explains why Chorus left an existing decision alone.
func recordRefusedRestore(span trace.Span, handle, reason string) {
	span.AddEvent("managed terminal presence not restored", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.reason", reason),
	))
}
