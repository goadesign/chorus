// This file opens swarm state and lists swarms with registered participants.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"

	genview "github.com/goadesign/chorus/gen/view"
	"go.opentelemetry.io/otel/attribute"
)

// swarm returns the active swarmHandle for name, joining its Pulse replicated
// map on first access.
//
// In this release, the first access in this process also saves the answers
// of earlier dashboard replies in the swarm (see saveSwarmEarlierAnswers)
// before any request uses the handle, then refreshes the handle's copy of the
// swarm state once, so the first view lists every answer saved by then. When
// that fails, swarm returns the error and keeps nothing open, and the next
// access tries again. Two first accesses at once, in this process or on two
// servers, both run it; the second saves nothing new.
func (s *Service) swarm(ctx context.Context, name string) (*swarmHandle, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("chorus: service is closed")
	}
	if h, ok := s.swarms[name]; ok {
		s.mu.Unlock()
		return h, nil
	}
	s.mu.Unlock()

	created, err := openSwarm(
		ctx, s.rdb, name, s.swarmTTL, s.streamMaxLen, s.onlineWindow, s.clock, s.releaseTerminal,
		s.verifyBoundProcess, s.ownerIdentity,
	)
	if err != nil {
		return nil, fmt.Errorf("open swarm %q: %w", name, err)
	}
	err = s.saveSwarmEarlierAnswers(ctx, created)
	if err == nil {
		// The dashboard view reads the copy without refreshing it, and an
		// answer saved here or by another server reaches the copy only with
		// its update message. Another server's answer can be for a reply that
		// expired before this pass read its inbox, so the refresh does not
		// depend on what this pass found.
		if err = created.state.Sync(ctx); err != nil {
			err = fmt.Errorf("sync swarm state after saving answers: %w", err)
		}
	}
	if err != nil {
		created.close()
		return nil, fmt.Errorf("open swarm %q: save the answers of earlier dashboard replies: %w", name, err)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		created.close()
		return nil, errors.New("chorus: service is closed")
	}
	if existing, ok := s.swarms[name]; ok {
		s.mu.Unlock()
		created.close()
		return existing, nil
	}
	s.swarms[name] = created
	s.mu.Unlock()
	return created, nil
}

// openSwarms returns a snapshot of all currently open swarmHandles on s.
func (s *Service) openSwarms() []*swarmHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	handles := make([]*swarmHandle, 0, len(s.swarms))
	for _, h := range s.swarms {
		handles = append(handles, h)
	}
	return handles
}

// swarmHasRegisteredAgent reports whether a handle bound to name is still
// registered. It reads those handles' committed presence and model fields
// without opening or refreshing the swarm's replica.
func (s *Service) swarmHasRegisteredAgent(ctx context.Context, name string, agents []string) (bool, error) {
	_, registered, err := s.committedRegistrations(ctx, name, agents)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(agents, registered), nil
}

// Swarms lists, sorted, the swarms in which at least one participant bound by
// join or who is still registered: a reachable or dormant agent, or a person
// or local service that posted within the online window. A swarm whose agents
// are all dormant stays listed, so its conversations stay discoverable until
// they leave or the swarm forgets them. A swarm with nobody registered is left
// out even before the existing leave, resolve, and reap paths delete its
// bindings, so the dashboard never offers a swarm with nobody in it.
func (v *viewService) Swarms(ctx context.Context) (*genview.SwarmsResult, error) {
	ctx, span := v.svc.tracer.Start(ctx, "chorus.view.swarms")
	names, err := v.registeredSwarmNames(ctx)
	span.SetAttributes(attribute.Int("chorus.swarm_count", len(names)))
	finishSpan(span, err)
	if err != nil {
		return nil, err
	}
	return &genview.SwarmsResult{Swarms: names}, nil
}

// swarmNames returns the sorted, de-duplicated swarm names stored in the
// agent-to-swarm binding hash.
func (v *viewService) swarmNames(ctx context.Context) ([]string, error) {
	vals, err := v.svc.rdb.HVals(ctx, agentSwarmHashKey).Result()
	if err != nil {
		return nil, fmt.Errorf("list swarm bindings: %w", err)
	}
	slices.Sort(vals)
	return slices.Compact(vals), nil
}

// registeredSwarmNames returns the sorted names of the bound swarms in which
// at least one bound participant is registered in the swarm's latest
// committed state. It writes nothing and leaves no swarm open that was not
// open before.
func (v *viewService) registeredSwarmNames(ctx context.Context) ([]string, error) {
	bindings, err := v.svc.rdb.HGetAll(ctx, agentSwarmHashKey).Result()
	if err != nil {
		return nil, fmt.Errorf("list swarm bindings: %w", err)
	}
	agentsBySwarm := make(map[string][]string)
	for agent, name := range bindings {
		agentsBySwarm[name] = append(agentsBySwarm[name], agent)
	}
	names := []string{}
	for name, agents := range agentsBySwarm {
		registered, err := v.svc.swarmHasRegisteredAgent(ctx, name, agents)
		if err != nil {
			return nil, err
		}
		if registered {
			names = append(names, name)
		}
	}
	retained, err := v.svc.retainedCloseSwarms(ctx, "")
	if err != nil {
		return nil, err
	}
	names = append(names, retained...)
	slices.Sort(names)
	return slices.Compact(names), nil
}

// openBoundSwarm returns the handle for name when at least one agent is bound
// to it, or nil when none is.
func (v *viewService) openBoundSwarm(ctx context.Context, name string) (*swarmHandle, error) {
	names, err := v.swarmNames(ctx)
	if err != nil {
		return nil, err
	}
	if _, found := slices.BinarySearch(names, name); !found {
		retained, err := v.svc.retainedCloseSwarms(ctx, name)
		if err != nil || len(retained) == 0 {
			return nil, err
		}
	}
	return v.svc.swarm(ctx, name)
}
