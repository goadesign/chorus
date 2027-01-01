// This file implements the local command that changes an agent's public name.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goadesign/chorus/chorus/internal/caller"
	genagentnames "github.com/goadesign/chorus/gen/agent_names"
)

// nameService serves the command-line name change without adding an MCP tool.
type nameService struct {
	// svc owns registrations, their names, and terminal bindings.
	svc *Service
}

// Rename changes the name of a registered agent, leaving its existing inbox,
// memberships, read positions, and watch under the original registration key.
func (n *nameService) Rename(ctx context.Context, p *genagentnames.RenamePayload) (*genagentnames.RenameResult, error) {
	ctx, span := startToolSpan(ctx, n.svc.tracer, "rename", "", p.Current)
	current, err := n.svc.rename(ctx, p.Current, p.NewName, joinText(p.ThreadID))
	finishSpan(span, err)
	switch {
	case err == nil:
		return &genagentnames.RenameResult{Name: current}, nil
	case errors.Is(err, errHandleInUse):
		return nil, genagentnames.MakeNameInUse(err)
	case errors.Is(err, errInvalidCallerState):
		return nil, genagentnames.MakeInvalidCaller(err)
	default:
		return nil, err
	}
}

// rename checks the local caller and orders the change with Join and Leave.
func (s *Service) rename(ctx context.Context, current, requested, thread string) (string, error) {
	if !caller.Local(ctx) || (thread != "" && !caller.CanonicalThreadID(thread)) {
		return "", fmt.Errorf("%w: run chorus rename from the local agent session", errInvalidCallerState)
	}
	address, err := resolveAgentName(ctx, s.rdb, current, false)
	if err != nil {
		return "", err
	}
	ctx, release, err := acquireHandleLease(ctx, s.rdb, address.Key)
	if err != nil {
		return "", err
	}
	defer release()
	if err := s.checkRenameCaller(ctx, address.Key, thread); err != nil {
		return "", err
	}
	sw, err := s.resolveMCPAgentSwarm(ctx, address.Key)
	if err != nil {
		return "", err
	}
	issued, err := readIssuedName(ctx, s.rdb, address.Key)
	if err != nil {
		return "", err
	}
	if issued == awaitingFirstJoin {
		return "", fmt.Errorf("%w: finish joining before renaming", errInvalidCallerState)
	}
	var terminal, owner string
	if s.terminalTitles != nil && s.terminalBindings != nil && current != requested {
		checkCtx, span := s.tracer.Start(ctx, "chorus.hc.title_owner")
		var err error
		terminal, owner, err = s.terminalBindings.BoundProgram(checkCtx, sw.name, address.Key)
		finishSpan(span, err)
	}
	names, changed, err := s.renameUnderSpellingLease(ctx, sw, address.Key, current, requested)
	if err == nil && changed {
		s.refreshTerminalTitle(ctx, sw, address.Key, names.Current, terminal, owner)
	}
	return names.Current, err
}

// renameUnderSpellingLease commits the new spelling before releasing the
// inbox and spelling leases. The optional desktop write holds neither one.
func (s *Service) renameUnderSpellingLease(
	ctx context.Context, sw *swarmHandle, key, current, requested string,
) (agentNames, bool, error) {
	ctx, releaseSpelling, err := acquireSpellingLease(ctx, s.rdb, requested)
	if err != nil {
		return agentNames{}, false, err
	}
	defer releaseSpelling()
	if err := s.releaseUnusedNames(ctx, requested); err != nil {
		return agentNames{}, false, err
	}
	ctx, releaseInbox, err := sw.acquireTargetLease(ctx, "@"+key)
	if err != nil {
		return agentNames{}, false, err
	}
	defer releaseInbox()
	return s.changeAgentName(ctx, sw, key, current, requested)
}

// checkRenameCaller refuses a name that belongs to someone other than a
// known program or conversation. A local command with neither form of
// evidence uses the name the caller supplied, as a plain watch does.
func (s *Service) checkRenameCaller(ctx context.Context, key, thread string) error {
	terminal := caller.Terminal(ctx)
	if terminal != "" && s.terminalBindings != nil {
		checkCtx, span := s.tracer.Start(ctx, "chorus.hc.rename_identity")
		registered, err := s.terminalBindings.RegisteredProgram(checkCtx, terminal)
		finishSpan(span, err)
		if err == nil && registered != nil && registered.Handle != key {
			return s.renameWrongAgent(ctx, registered.Handle)
		}
		// The saved registration can still identify this caller when the
		// terminal provider is unavailable. Naming needs no desktop reply.
	}
	if terminal == "" && thread == "" {
		return nil
	}
	bindings, err := s.rdb.HGetAll(ctx, agentSwarmHashKey).Result()
	if err != nil {
		return err
	}
	bySwarm := make(map[string][]string)
	for handle, swarm := range bindings {
		bySwarm[swarm] = append(bySwarm[swarm], handle)
	}
	var matches, threadMatches []string
	var owningThread string
	for swarm, handles := range bySwarm {
		state, registered, err := s.committedRegistrations(ctx, swarm, handles)
		if err != nil {
			return err
		}
		for _, handle := range handles {
			record, _ := parseAgentRecord(state[agentMapKey(handle)])
			origin := record.Origin
			if origin == nil || !registered(handle) {
				continue
			}
			if handle == key {
				owningThread = origin.ThreadID
			}
			if thread != "" && origin.ThreadID == thread {
				threadMatches = append(threadMatches, handle)
			}
			if terminal != "" && origin.Terminal == terminal {
				matches = append(matches, handle)
			}
		}
	}
	if len(threadMatches) != 0 {
		matches = threadMatches
	}
	if len(matches) != 0 && !slices.Contains(matches, key) {
		if len(matches) == 1 {
			return s.renameWrongAgent(ctx, matches[0])
		}
		for i, match := range matches {
			names, err := namesOf(ctx, s.rdb, match)
			if err != nil {
				return err
			}
			matches[i] = "@" + names.Current
		}
		slices.Sort(matches)
		return fmt.Errorf("%w: this conversation is registered under other names (%s); use the name from its Join result",
			errInvalidCallerState, strings.Join(matches, ", "))
	}
	if thread != "" && owningThread != "" && thread != owningThread {
		return caller.Refused(key)
	}
	return nil
}

// renameWrongAgent tells the caller its own current name without exposing a
// conversation identifier or a terminal's process proof.
func (s *Service) renameWrongAgent(ctx context.Context, key string) error {
	names, err := namesOf(ctx, s.rdb, key)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: your current name is @%s; use that name to rename your registration", errInvalidCallerState, names.Current)
}
