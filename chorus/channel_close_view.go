// The dashboard names the local viewer, the selected channel lifetime and
// the exact decision or registration the person confirmed.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"goa.design/pulse/rmap"
	"goa.design/pulse/streaming"

	genview "github.com/goadesign/chorus/gen/view"
)

const closingChannelsHash = "chorus:channel-closes"

// CloseChannel saves the selected open revision and starts the notice to its agents.
func (v *viewService) CloseChannel(
	ctx context.Context, p *genview.CloseChannelPayload,
) (*genview.ChannelLifecycle, error) {
	return v.changeChannelClose(ctx, p.Swarm, "#"+p.Channel, p.Viewer, "dashboard.close_channel",
		func(ctx context.Context, sw *swarmHandle, generation string, rec channelClose) (channelClose, error) {
			return sw.startChannelClose(ctx, "#"+p.Channel, p.Viewer, generation, p.Revision, rec)
		})
}

// CancelChannelClose reopens the selected request while agents still remain.
func (v *viewService) CancelChannelClose(
	ctx context.Context, p *genview.CancelChannelClosePayload,
) (*genview.ChannelLifecycle, error) {
	return v.changeChannelClose(ctx, p.Swarm, "#"+p.Channel, p.Viewer, "dashboard.cancel_channel_close",
		func(ctx context.Context, sw *swarmHandle, _ string, rec channelClose) (channelClose, error) {
			return sw.cancelChannelClose(ctx, "#"+p.Channel, p.Viewer, p.RequestID, rec)
		})
}

// RemoveChannelClosingMember deprives only the confirmed registration of
// this subscription. It does not terminate its terminal program.
func (v *viewService) RemoveChannelClosingMember(
	ctx context.Context, p *genview.RemoveChannelClosingMemberPayload,
) (res *genview.ChannelLifecycle, err error) {
	ctx, span := startToolSpan(ctx, v.svc.tracer, "dashboard.remove_channel_closing_member", p.Swarm, p.Viewer)
	defer func() {
		finishSpan(span, err)
		err = channelCloseViewError(err)
	}()
	address, err := resolveAgentName(ctx, v.svc.rdb, p.Handle, false)
	if err != nil {
		return nil, err
	}
	sw, err := v.openCloseSwarm(ctx, p.Swarm, p.Viewer, address.Key)
	if err != nil {
		return nil, err
	}
	ctx, unlock, err := acquireHandleLease(ctx, sw.rdb, address.Key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	channel := "#" + p.Channel
	if err := sw.leaveClosingChannel(ctx, address.Key, channel, channelCloseReference(p.RequestID, address.Key, p.RegistrationID), p.Viewer, nil); err != nil {
		return nil, err
	}
	generation, rec, err := sw.currentChannelClose(ctx, channel)
	if err != nil {
		return nil, err
	}
	return sw.channelCloseResult(ctx, channel, generation, rec)
}

// changeChannelClose authorizes the viewer and uses the same channel lease as
// join, post and leave to order a close or cancellation.
func (v *viewService) changeChannelClose(
	ctx context.Context, swarm, channel, viewer, action string,
	change func(context.Context, *swarmHandle, string, channelClose) (channelClose, error),
) (res *genview.ChannelLifecycle, err error) {
	ctx, span := startToolSpan(ctx, v.svc.tracer, action, swarm, viewer)
	defer func() {
		finishSpan(span, err)
		err = channelCloseViewError(err)
	}()
	sw, err := v.openCloseSwarm(ctx, swarm, viewer, "")
	if err != nil {
		return nil, err
	}
	ctx, unlockViewer, err := acquireHandleLease(ctx, sw.rdb, viewer)
	if err != nil {
		return nil, err
	}
	defer unlockViewer()
	ctx, unlock, err := sw.acquireTargetLease(ctx, channel)
	if err != nil {
		return nil, err
	}
	defer unlock()
	generation, rec, err := sw.currentChannelClose(ctx, channel)
	if err != nil {
		return nil, err
	}
	if err := sw.checkChannelCloseViewer(ctx, viewer); err != nil {
		return nil, err
	}
	rec, err = change(ctx, sw, generation, rec)
	if err != nil {
		return nil, err
	}
	if generation == "" && !rec.readOnly() {
		// A cancellation is already saved. Give the re-opened channel a
		// new lifetime before returning its confirmation revision.
		generation, err = sw.openChannelGeneration(ctx, channel)
		if err != nil {
			return nil, err
		}
	}
	return sw.channelCloseResult(ctx, channel, generation, rec)
}

// openCloseSwarm locates an existing channel's swarm without creating one
// for an arbitrary request. A viewer cannot remove their own agent handle.
func (v *viewService) openCloseSwarm(ctx context.Context, swarm, viewer, member string) (*swarmHandle, error) {
	if strings.EqualFold(viewer, "all") || strings.EqualFold(viewer, member) {
		return nil, errInvalidViewer
	}
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil {
		return nil, err
	}
	if sw == nil {
		return nil, errCloseChannelMissing
	}
	return sw, nil
}

// checkChannelCloseViewer uses the same local viewer rules as dashboard reads.
func (s *swarmHandle) checkChannelCloseViewer(ctx context.Context, viewer string) error {
	snap := s.state.Map()
	bindings, err := s.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	claimed, err := s.dashboardViewerClaimed(ctx, snap, viewer, s.clock(), bindings)
	if err != nil {
		return err
	}
	if claimed {
		return errInvalidViewer
	}
	return nil
}

// currentChannelClose reads the synchronized channel decision only if the
// existing stream still owns that decision.
func (s *swarmHandle) currentChannelClose(ctx context.Context, name string) (string, channelClose, error) {
	if err := s.state.Sync(ctx); err != nil {
		return "", channelClose{}, fmt.Errorf("read current channel: %w", err)
	}
	if _, exists := s.state.Get(channelMapKey(name)); !exists {
		return "", channelClose{}, errCloseChannelMissing
	}
	generation, err := s.currentChannelGeneration(ctx, name)
	if err != nil {
		return "", channelClose{}, err
	}
	rec, err := s.channelClose(name)
	if err != nil {
		return "", channelClose{}, err
	}
	if generation == "" && !rec.closing() {
		return "", channelClose{}, errCloseChannelMissing
	}
	if rec.ArchivedAt != 0 && rec.Generation == generation {
		retained, err := s.archivedHistoryRetained(ctx, name, rec)
		if err != nil {
			return "", channelClose{}, err
		}
		if !retained {
			return "", channelClose{}, errCloseChannelMissing
		}
	}
	if generation != "" && rec.Generation != generation {
		rec = channelClose{}
	}
	return generation, rec, nil
}

// channelCloseResult supplies the same channel phase the dashboard can reload.
func (s *swarmHandle) channelCloseResult(
	ctx context.Context, name, generation string, rec channelClose,
) (*genview.ChannelLifecycle, error) {
	var remaining []*genview.ChannelClosingMember
	if rec.closing() {
		var err error
		remaining, err = s.channelClosingMembers(ctx, name)
		if err != nil {
			return nil, err
		}
	}
	return &genview.ChannelLifecycle{Lifecycle: s.channelPhase(name, generation, rec, remaining)}, nil
}

// channelCloseViewError maps refusals into the generated dashboard contract.
func channelCloseViewError(err error) error {
	switch {
	case errors.Is(err, errInvalidViewer):
		return genview.MakeInvalidViewer(err)
	case errors.Is(err, errCloseChannelMissing):
		return genview.MakeNotFound(err)
	case errors.Is(err, errChannelChanged):
		return genview.MakeChannelChanged(err)
	case errors.Is(err, errMainChannel):
		return genview.MakeProtectedChannel(err)
	default:
		return err
	}
}

// indexChannelClose only stores a pointer to the current stream generation.
// Discovery verifies both the channel decision and the retained stream.
func (s *swarmHandle) indexChannelClose(ctx context.Context, channel, generation string) error {
	if err := s.rdb.HSet(ctx, closingChannelsHash, s.name+":"+channel, generation).Err(); err != nil {
		return fmt.Errorf("index closing channel: %w", err)
	}
	return nil
}

// retainedCloseSwarms finds swarms with retained closures even after their
// last agent unbinds. It never extends stream retention or opens a swarm.
func (s *Service) retainedCloseSwarms(ctx context.Context, swarm string) ([]string, error) {
	entries, err := s.rdb.HGetAll(ctx, closingChannelsHash).Result()
	if err != nil {
		return nil, fmt.Errorf("list channel closes: %w", err)
	}
	var names []string
	for key, generation := range entries {
		name, channel, ok := strings.Cut(key, ":")
		if !ok || swarm != "" && name != swarm || slices.Contains(names, name) {
			continue
		}
		sw := &swarmHandle{name: name, rdb: s.rdb, swarmTTL: s.swarmTTL, streamMaxLen: s.streamMaxLen}
		fields, err := rmap.ReadFields(ctx, swarmStateMapName(name), s.rdb, channelCloseKey(channel))
		if err != nil {
			return nil, fmt.Errorf("read indexed channel close: %w", err)
		}
		rec, err := readChannelClose(fields[channelCloseKey(channel)])
		if err != nil {
			return nil, err
		}
		if rec.Generation != generation || !rec.readOnly() {
			continue
		}
		if rec.ArchivedAt != 0 {
			retained, err := sw.archivedHistoryRetained(ctx, channel, rec)
			if err != nil {
				return nil, err
			}
			if retained {
				names = append(names, name)
			}
			continue
		}
		current, err := sw.currentChannelGeneration(ctx, channel)
		if err != nil {
			return nil, err
		}
		if current == generation || current == "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// legacyChannelHistory establishes the identity for an existing open
// channel created before Join always initialized its stream.
func (s *swarmHandle) legacyChannelHistory(
	ctx context.Context, name string,
) ([]streaming.SnapshotEvent, string, error) {
	ctx, unlock, err := s.acquireTargetLease(ctx, name)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	if err := s.state.Sync(ctx); err != nil {
		return nil, "", fmt.Errorf("sync existing channel: %w", err)
	}
	if _, exists := s.state.Get(channelMapKey(name)); !exists {
		return nil, "", nil
	}
	events, generation, err := s.snapshotTarget(ctx, name)
	if err != nil || generation != "" {
		return events, generation, err
	}
	close, err := s.channelClose(name)
	if err != nil || close.readOnly() {
		return nil, "", err
	}
	generation, err = s.openChannelGeneration(ctx, name)
	return nil, generation, err
}
