// This file records registration, profile, and reachability updates.
package chorus

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// humanModel identifies a person in profiles and saved messages.
	humanModel = "human"

	// touchInterval throttles background agent LastSeenUnix updates in rmap so
	// high-frequency tool calls do not write to Redis on every invocation.
	touchInterval = 15 * time.Second

	// goneExpired marks a handle the departure check found unreachable: no
	// call and no blocking read for longer than the online window, and no
	// running terminal program. An agent marked with it is dormant and stays
	// registered and subscribed; a person or local service is no longer
	// registered. The stored value predates dormancy and stays "expired" so
	// that records and departure lines written by older servers keep their
	// meaning.
	goneExpired = "expired"

	// goneLeft marks a handle that left its last channel.
	goneLeft = "left"
)

// isRegistered reports whether handle is registered in s (see
// parseRegisteredRecord): a reachable or dormant agent, or a reachable person
// or local service. Its callers ask about the swarm the handle is bound to,
// or about the swarm a join is about to bind it to, so a binding to another
// swarm is not in question.
func (s *swarmHandle) isRegistered(handle string) bool {
	raw, ok := s.state.Get(agentMapKey(handle))
	if !ok {
		return false
	}
	model, _ := s.state.Get(modelMapKey(handle))
	_, registered := parseRegisteredRecord(s.clock(), s.onlineWindow, raw, model, s.hasActiveWatch(handle), false)
	return registered
}

// touchAgent refreshes the record of a registered handle (see
// parseRegisteredRecord). A dormant agent resumes at once: its call, its
// watch heartbeat, or its verified terminal program clears the dormant mark,
// while an ordinary refresh is written at most once per presence interval. A
// compare-and-set keeps an older replica from restoring a registration
// removed during a tool call; a refresh that loses that race to the departure
// check leaves the agent dormant until its next call.
func (s *swarmHandle) touchAgent(ctx context.Context, agent string, now time.Time, forceSync bool) error {
	raw, _ := s.state.Get(agentMapKey(agent))
	model, _ := s.state.Get(modelMapKey(agent))
	rec, registered := parseRegisteredRecord(now, s.onlineWindow, raw, model, s.hasActiveWatch(agent), false)
	if !registered {
		return fmt.Errorf("%w: %q has no presence in swarm %q", errInvalidCallerState, agent, s.name)
	}
	dormant := rec.Gone != ""
	if dormant || now.Unix()-rec.LastSeenUnix >= int64(s.presenceInterval().Seconds()) {
		rec.LastSeenUnix = now.Unix()
		rec.Gone, rec.Untold = "", false
		current, exists, updated, err := s.updatePresence(ctx, agent, raw, rec)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %q left swarm %q", errInvalidCallerState, agent, s.name)
		}
		// The swarm decided to forget the dormant agent first (see
		// dropRegistration): the call does not resume it.
		if rec, _ := parseAgentRecord(current); !updated && rec.ended() {
			return fmt.Errorf("%w: %q left swarm %q", errInvalidCallerState, agent, s.name)
		}
		if dormant && updated {
			trace.SpanFromContext(ctx).AddEvent("registration resumed", trace.WithAttributes(
				attribute.String("chorus.agent", agent),
			))
		}
	}
	if forceSync {
		return s.state.Sync(ctx)
	}
	return nil
}

// updatePresence replaces the saved agent record only while it still matches
// before and keeps the shared swarm binding alive when the update succeeds.
// current is the record found when the update did not apply.
func (s *swarmHandle) updatePresence(
	ctx context.Context, agent, before string, rec agentRecord,
) (current string, exists, updated bool, err error) {
	encoded, err := encodeAgentRecord(rec)
	if err != nil {
		return "", false, false, err
	}
	current, exists, updated, err = s.state.TestAndSetEx(ctx, agentMapKey(agent), before, encoded)
	if err != nil {
		return "", false, false, fmt.Errorf("update agent %q presence: %w", agent, err)
	}
	if updated {
		if err := s.rdb.Expire(ctx, agentSwarmHashKey, s.swarmTTL).Err(); err != nil {
			return current, exists, updated, fmt.Errorf("refresh participant bindings: %w", err)
		}
	}
	return current, exists, updated, nil
}

// registerPresence makes a declared participant visible to other callers.
// A record without an ID starts a new registration. A repeat join preserves
// the identity and origin while making the registered participant reachable.
func (s *swarmHandle) registerPresence(ctx context.Context, agent string, record agentRecord, now time.Time) error {
	if record.RegistrationID == "" {
		record.RegistrationID = uuid.NewString()
	}
	next := agentRecord{
		LastSeenUnix:   now.Unix(),
		RegistrationID: record.RegistrationID,
		Origin:         record.Origin,
		InitialChannel: record.InitialChannel,
		IssuedName:     record.IssuedName,
	}
	if next.InitialChannel != nil {
		next.Gone = goneLeft
	}
	encoded, err := encodeAgentRecord(next)
	if err != nil {
		return err
	}
	if _, err := s.state.SetAndWait(ctx, agentMapKey(agent), encoded); err != nil {
		return fmt.Errorf("register presence for %q: %w", agent, err)
	}
	return nil
}

// presenceInterval keeps presence fresh even with a shorter online window.
func (s *swarmHandle) presenceInterval() time.Duration {
	return min(touchInterval, max(time.Second, s.onlineWindow/2))
}

// declareProfile saves the profile of a joining or posting participant. The model is
// always saved; the role is saved only when one is given, so an omitted role
// leaves the stored one alone. Each value has its own key, so no declaration
// reads and rewrites another one. Writing the model with SetAndWait also makes
// this server's copy catch up with every earlier write, including a role saved
// through another server, before the caller's response is built.
func (s *swarmHandle) declareProfile(ctx context.Context, agent, role, model string) error {
	if role != "" {
		if _, err := s.state.Set(ctx, roleMapKey(agent), role); err != nil {
			return fmt.Errorf("save role for %q: %w", agent, err)
		}
	}
	if _, err := s.state.SetAndWait(ctx, modelMapKey(agent), model); err != nil {
		return fmt.Errorf("save model for %q: %w", agent, err)
	}
	return nil
}
