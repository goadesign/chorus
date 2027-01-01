// This file settles expired and superseded registrations.
package chorus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CheckDepartures runs one departure check in every swarm this server has
// open. It marks agents that stopped being reachable as dormant and tells
// their channels. It also finishes announcements and leaves that an earlier
// failure left unfinished, forgets the handles last seen longer ago than the
// swarm TTL, and forgets agents whose handle is bound to another swarm (the
// work of swarmHandle.sweep).
//
// The server's composition root calls it on a timer, so a member that drops
// out is announced even while nobody calls Join, which runs the same
// check for their own swarm. Several servers may call it at the same time: a
// departure is settled under the departed handle's registration lease. One
// Redis call reads every binding for the whole pass; a swarm with nothing to
// settle costs nothing more and produces no span. A failure
// is recorded on the span of the swarm it happened in; the next call starts
// again from the stored state, so there is nothing for the caller to handle.
func (s *Service) CheckDepartures(ctx context.Context) {
	now := s.clock()
	// One read of every binding serves the whole pass.
	bindings, bindingsErr := s.rdb.HGetAll(ctx, agentSwarmHashKey).Result()
	for _, sw := range s.openSwarms() {
		var superseded []string
		if bindingsErr == nil {
			superseded = sw.supersededHandles(bindings)
		}
		expired, leaving, forgotten := sw.departuresDue(now)
		if bindingsErr == nil && len(superseded)+len(expired)+len(leaving)+len(forgotten) == 0 {
			continue
		}
		spanCtx, span := s.tracer.Start(
			ctx, "chorus.check_departures", trace.WithAttributes(attribute.String("chorus.swarm", sw.name)),
		)
		err := sw.forgetSupersededHandles(spanCtx, superseded)
		if bindingsErr != nil {
			err = fmt.Errorf("read swarm bindings: %w", bindingsErr)
		}
		finishSpan(span, errors.Join(err, sw.settleDepartures(spanCtx, now, expired, leaving, forgotten)))
	}
	if err := s.checkChannelCloses(ctx); err != nil {
		_, span := s.tracer.Start(ctx, "chorus.recover_channel_closes")
		finishSpan(span, err)
	}
}

// sweep brings the stored records in line with who is reachable and who is
// still registered. A handle that stopped being reachable (no call and no
// blocking read for longer than the online window) stays reachable if its
// original terminal program still runs. Otherwise it is marked unreachable:
// an agent becomes dormant, and each channel it is subscribed to is told; it
// keeps its role, model, subscriptions and read positions, and its next call
// resumes it where it stopped. A person or local service is no longer
// registered. A leave that stopped partway is finished. A dormant or departed
// handle last seen longer ago than the swarm TTL is forgotten entirely, and so
// is an agent whose handle has since been registered in another swarm (see
// dropSuperseded). Join runs sweep after registering its caller, and
// Service.CheckDepartures does the same work for every open swarm. Each handle
// is settled on its own; sweep returns the joined errors of the handles it
// could not settle.
func (s *swarmHandle) sweep(ctx context.Context, now time.Time) error {
	superseded := s.dropSuperseded(ctx)
	expired, leaving, forgotten := s.departuresDue(now)
	return errors.Join(superseded, s.settleDepartures(ctx, now, expired, leaving, forgotten))
}

// dropSuperseded forgets every agent in s whose handle is bound to another
// swarm. Chorus moves a handle to another swarm only once its registration
// here has ended, but a server older than dormancy moved the handle of an
// agent that had expired here and left its record and subscriptions behind.
// Such a record must not count as a member of its channels, and a message to
// it must not be promised for its next read, since every call under that
// handle now reaches the other swarm. Readers already ignore such a record
// (see swarmHandle.bindings); this removes it, with any channel only it kept.
// Every sweep runs this, including the one Join runs before it
// answers, and so does Service.CheckDepartures. People and local services are
// left alone: they are registered only while they post, so a person posting
// in another swarm is no reason to touch what they posted here.
func (s *swarmHandle) dropSuperseded(ctx context.Context) error {
	bindings, err := s.rosterBindings(ctx, s.state.Map())
	if err != nil {
		return err
	}
	return s.forgetSupersededHandles(ctx, s.supersededHandles(bindings))
}

// supersededHandles returns, sorted, the agents in s that have not ended
// and whose binding in bindings names another swarm or none. An agent that
// left keeps its record, unbound, until the swarm TTL, so the swarm can still
// say when it left.
func (s *swarmHandle) supersededHandles(bindings map[string]string) []string {
	var superseded []string
	for _, k := range s.state.Keys() {
		handle, ok := strings.CutPrefix(k, prefixAgent)
		if !ok || !s.boundElsewhere(bindings, handle) {
			continue
		}
		raw, _ := s.state.Get(k)
		if rec, valid := parseAgentRecord(raw); !valid || rec.ended() {
			continue
		}
		if model, _ := s.state.Get(modelMapKey(handle)); !isHTTPParticipant(model) {
			superseded = append(superseded, handle)
		}
	}
	slices.Sort(superseded)
	return superseded
}

// forgetSupersededHandles forgets each handle in superseded on its own and
// returns the joined errors of those it could not forget.
func (s *swarmHandle) forgetSupersededHandles(ctx context.Context, superseded []string) error {
	var errs []error
	for _, handle := range superseded {
		errs = append(errs, s.forgetSuperseded(ctx, handle))
	}
	return errors.Join(errs...)
}

// forgetSuperseded forgets handle, whose binding names another swarm or none,
// under the handle's registration lease. It checks the binding again under that
// lease, so a handle that registers here again in the meantime is kept.
func (s *swarmHandle) forgetSuperseded(ctx context.Context, handle string) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	bound, err := agentBinding(ctx, s.rdb, handle)
	if err != nil || bound == s.name {
		return err
	}
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before forgetting %q: %w", handle, err)
	}
	raw, ok := s.state.Get(agentMapKey(handle))
	if !ok {
		return nil
	}
	trace.SpanFromContext(ctx).AddEvent("registration superseded", trace.WithAttributes(
		attribute.String("chorus.agent", handle),
		attribute.String("chorus.bound_swarm", bound),
	))
	return s.dropRegistration(ctx, handle, raw)
}

// settleDepartures records expiry and finishes each
// leave in leaving and forgets each handle in forgotten, the three lists
// departuresDue returns. Every entry is judged again under the handle's
// registration lease, so a list that is no longer current does no harm.
func (s *swarmHandle) settleDepartures(
	ctx context.Context, now time.Time, expired []string, leaving []pendingLeave, forgotten []string,
) error {
	var errs []error
	for _, handle := range expired {
		errs = append(errs, s.expire(ctx, handle, now))
	}
	for _, l := range leaving {
		errs = append(errs, s.resumeLeave(ctx, l.handle, l.channel, now))
	}
	for _, handle := range forgotten {
		errs = append(errs, s.forget(ctx, handle, now))
	}
	return errors.Join(errs...)
}

// departuresDue reads this server's copy of the swarm state, without calling
// Redis, and returns what sweep has to settle: expired lists the unmarked
// handles that are no longer reachable and the marked ones whose channels have
// not all been told, leaving the leaves in progress, and forgotten the dormant
// and departed handles last seen longer ago than the swarm TTL. Each list is sorted so that
// a sweep announces departures in the same order on every server.
func (s *swarmHandle) departuresDue(
	now time.Time,
) (expired []string, leaving []pendingLeave, forgotten []string) {
	for _, k := range s.state.Keys() {
		if rest, ok := strings.CutPrefix(k, prefixLeaving); ok {
			if handle, channel, ok := strings.Cut(rest, ":"); ok {
				leaving = append(leaving, pendingLeave{handle: handle, channel: channel})
			}
			continue
		}
		handle, ok := strings.CutPrefix(k, prefixAgent)
		if !ok {
			continue
		}
		raw, _ := s.state.Get(k)
		rec, valid := parseAgentRecord(raw)
		if !valid {
			continue
		}
		switch {
		case rec.InitialChannel != nil && !rec.Forgetting:
			if now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.onlineWindow {
				forgotten = append(forgotten, handle)
			}
		case rec.Gone == "":
			if _, live := parseLiveAgentRecord(now, s.onlineWindow, raw, s.hasActiveWatch(handle)); !live {
				expired = append(expired, handle)
			}
		case rec.Forgetting, now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL && !rec.Untold:
			forgotten = append(forgotten, handle)
		case rec.Untold:
			expired = append(expired, handle)
		}
	}
	slices.Sort(expired)
	slices.Sort(forgotten)
	slices.SortFunc(leaving, func(a, b pendingLeave) int {
		return cmp.Or(strings.Compare(a.handle, b.handle), strings.Compare(a.channel, b.channel))
	})
	return expired, leaving, forgotten
}

// expire records that handle is no longer reachable and tells its channels:
// an agent becomes dormant and stays registered, while a person or local
// service stops being registered. It holds the handle's registration lease,
// the one Join holds during registration, so it never marks a handle
// that is registering at the same moment. A handle whose bound terminal process Herdr
// still verifies is refreshed instead (see keepRunningTerminal).
//
// The expiry is decided first and announced second. One conditional write
// replaces the record that was judged with one that says "expired, channels
// not yet told". It takes effect only if the record still holds the value that
// was judged: a registration that a blocking read refreshed through another
// server in the meantime wins, and nothing is announced. From that write on
// the handle is unreachable for every server, so a line is never published
// about a member that is still reachable. The channels are told next, and a last
// write clears "not yet told". If the server stops before that, the next check
// on any server resumes here; appendDeparture then finds the lines already
// written and adds no second one. People and local services get no line: they
// read on the dashboard and are registered only while they post.
func (s *swarmHandle) expire(
	ctx context.Context, handle string, now time.Time,
) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before expiring %q: %w", handle, err)
	}
	key := agentMapKey(handle)
	raw, _ := s.state.Get(key)
	rec, valid := parseAgentRecord(raw)
	switch {
	case !valid:
		return nil
	case rec.Gone == "":
		if _, live := parseLiveAgentRecord(now, s.onlineWindow, raw, s.hasActiveWatch(handle)); live {
			return nil
		}
		if kept, err := s.keepRunningTerminal(ctx, handle, now); err != nil || kept {
			return err
		}
		model, _ := s.state.Get(modelMapKey(handle))
		rec.Gone, rec.Untold = goneExpired, !isHTTPParticipant(model)
		encoded, err := encodeAgentRecord(rec)
		if err != nil {
			return err
		}
		_, _, updated, err := s.state.TestAndSetEx(ctx, key, raw, encoded)
		if err != nil {
			return fmt.Errorf("record expiry of %q: %w", handle, err)
		}
		if updated && rec.Untold {
			trace.SpanFromContext(ctx).AddEvent("registration dormant", trace.WithAttributes(
				attribute.String("chorus.agent", handle),
			))
		}
		if !updated || !rec.Untold {
			return nil
		}
		raw = encoded
	case !rec.Untold:
		return nil
	}
	if _, err := s.changeWatch(ctx, handle, "forget"); err != nil {
		return err
	}

	channels, _ := s.state.GetValues(subMapKey(handle))
	slices.Sort(channels)
	for _, channel := range channels {
		if err := s.announceDeparture(ctx, handle, channel, goneExpired, rec.LastSeenUnix); err != nil {
			return err
		}
	}
	rec.Untold = false
	encoded, err := encodeAgentRecord(rec)
	if err != nil {
		return err
	}
	if _, _, _, err := s.state.TestAndSetEx(ctx, key, raw, encoded); err != nil {
		return fmt.Errorf("record that the channels of %q were told: %w", handle, err)
	}
	return nil
}

// forget deletes what the swarm kept about a dormant or departed handle last
// seen longer ago than the swarm TTL, or finishes a deletion that stopped
// partway (see dropRegistration). forget holds the
// handle's registration lease, so the handle cannot register again while it
// runs, and it does nothing when the record is no longer the one it was
// called for.
func (s *swarmHandle) forget(ctx context.Context, handle string, now time.Time) error {
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm state before forgetting %q: %w", handle, err)
	}
	key := agentMapKey(handle)
	raw, _ := s.state.Get(key)
	rec, valid := parseAgentRecord(raw)
	if valid && rec.InitialChannel != nil && !rec.Forgetting {
		if now.Sub(time.Unix(rec.LastSeenUnix, 0)) <= s.onlineWindow {
			return nil
		}
		owner, matched, err := s.ownerIdentity(ctx, rec.Origin.Terminal, s.name, handle)
		if err != nil || matched && owner == rec.Origin.Owner {
			return nil
		}
		return s.dropRegistration(ctx, handle, raw)
	}
	due := rec.Gone != "" && now.Sub(time.Unix(rec.LastSeenUnix, 0)) > s.swarmTTL
	if !valid || !due && !rec.Forgetting {
		return nil
	}
	return s.dropRegistration(ctx, handle, raw)
}

// dropRegistration deletes what the swarm kept about handle, whose record
// reads raw. One conditional write decides first: it marks the record as
// being forgotten (agentRecord.Forgetting) only while it still reads raw. A call that resumes the dormant agent at the
// same moment either lands before that write, and nothing is dropped, or
// after it, and is refused (see touchAgent), so no call is answered for a
// registration whose read positions are being deleted. Then it removes each
// channel subscription, removing a channel that no other registered handle
// is subscribed to (see dropSubscription), then the role, model and channel
// read positions, the binding to this swarm when it still names this swarm,
// and last the record. The record goes last because it is what sweep looks
// for: if a step fails, the next sweep, or a join of the handle, finds the
// marked record and finishes. The caller holds handle's registration lease
// with synchronized state.
func (s *swarmHandle) dropRegistration(ctx context.Context, handle, raw string) error {
	if rec, _ := parseAgentRecord(raw); !rec.Forgetting {
		rec.Gone, rec.Untold, rec.Forgetting = cmp.Or(rec.Gone, goneExpired), false, true
		encoded, err := encodeAgentRecord(rec)
		if err != nil {
			return err
		}
		// A send either stores its message before retirement or discovers
		// the marked registration while holding the same inbox lease.
		inboxCtx, release, err := s.acquireTargetLease(ctx, "@"+handle)
		if err != nil {
			return err
		}
		_, _, updated, err := s.state.TestAndSetEx(inboxCtx, agentMapKey(handle), raw, encoded)
		release()
		if err != nil {
			return fmt.Errorf("mark %q as being forgotten: %w", handle, err)
		}
		if !updated {
			return nil
		}
		raw = encoded
	}
	if err := s.endDepartures(ctx, handle, handle+" was forgotten"); err != nil {
		return err
	}
	channels, _ := s.state.GetValues(subMapKey(handle))
	for _, channel := range slices.Sorted(slices.Values(channels)) {
		if err := s.dropSubscription(ctx, handle, channel); err != nil {
			return err
		}
	}
	if err := s.dropMembership(ctx, handle); err != nil {
		return err
	}
	if err := unbindParticipant(ctx, s.rdb, handle, s.name); err != nil {
		return err
	}
	if _, err := s.state.TestAndDelete(ctx, agentMapKey(handle), raw); err != nil {
		return fmt.Errorf("forget agent %q: %w", handle, err)
	}
	return nil
}
