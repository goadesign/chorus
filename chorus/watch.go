// This file implements the command-line watch delivery and confirmation.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	genwatch "github.com/goadesign/chorus/gen/watch"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	goa "goa.design/goa/v3/pkg"
	"goa.design/pulse/streaming"
)

// watchService confirms reads separately from delivering text to the CLI.
type watchService struct {
	// svc owns the swarm lookup and durable read positions.
	svc *Service
}

// Collect uses the same unread selection as MCP Read and leaves it unread
// until the command confirms that it printed the text.
func (w *watchService) Collect(
	ctx context.Context, p *genwatch.CollectPayload,
) (result *genwatch.CollectResult, err error) {
	ctx, span := startToolSpan(ctx, w.svc.tracer, "watch.collect", "", p.Agent)
	defer func() { finishWatchSpan(span, err) }()

	sw, err := w.svc.resolveMCPAgentSwarm(ctx, p.Agent)
	if err != nil {
		return nil, watchCallerError(err)
	}
	span.SetAttributes(attribute.String("chorus.swarm", sw.name))
	from := ""
	if p.From != nil {
		from = *p.From
	}
	batch, err := sw.readOrWait(ctx, p.Agent, from, p.WaitSec, p.Limit, p.MentionsOnly, sw.collectUnread)
	if err != nil {
		return nil, watchCallerError(err)
	}
	if len(batch.lines) == 0 {
		return &genwatch.CollectResult{Outcome: genwatch.NewOutcomeNoMessages("none")}, nil
	}
	positions := make([]*genwatch.WatchPosition, len(batch.cursors))
	for i, position := range batch.cursors {
		positions[i] = &genwatch.WatchPosition{
			Target:     position.target,
			After:      position.after,
			Through:    position.through,
			Generation: position.generation,
		}
	}
	return &genwatch.CollectResult{
		Outcome: genwatch.NewOutcomeDelivery(&genwatch.OutcomeBranchDelivery{
			Text: formatReadOutput(batch.lines),
			Confirmation: &genwatch.WatchConfirmation{
				Swarm:     sw.name,
				Positions: positions,
			},
		}),
	}, nil
}

// Confirm marks printed messages as read. Membership, stream lifetime, and
// intervening reads can make a position redundant or stale.
func (w *watchService) Confirm(ctx context.Context, p *genwatch.ConfirmPayload) (err error) {
	ctx, span := startToolSpan(ctx, w.svc.tracer, "watch.confirm", p.Confirmation.Swarm, p.Agent)
	defer func() { finishWatchSpan(span, err) }()

	sw, err := w.svc.resolveMCPAgentSwarm(ctx, p.Agent)
	if err != nil {
		return watchCallerError(err)
	}
	if p.Confirmation.Swarm != sw.name {
		return watchCallerError(fmt.Errorf("%w: delivery belongs to a different swarm", errInvalidCallerState))
	}
	for _, position := range p.Confirmation.Positions {
		if position.Through <= position.After ||
			(strings.HasPrefix(position.Target, "@") && position.Target != "@"+p.Agent) {
			return watchCallerError(fmt.Errorf("%w: invalid watch position for %s", errInvalidCallerState, position.Target))
		}
	}
	for _, position := range p.Confirmation.Positions {
		if err := sw.confirmWatchPosition(ctx, p.Agent, position); err != nil {
			return err
		}
	}
	return nil
}

// watchCallerError maps membership conflicts to the generated transport error.
func watchCallerError(err error) error {
	if errors.Is(err, errInvalidCallerState) {
		return genwatch.MakeInvalidCaller(err)
	}
	return err
}

// watchOriginPolicy applies the same browser Origin rule as the MCP listener
// while allowing command-line callers to address a remote Chorus daemon.
func watchOriginPolicy(origins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(origins))
	for _, origin := range origins {
		if origin != "" {
			allowed[origin] = struct{}{}
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !viewOriginAllowed(req, allowed) {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// finishWatchSpan treats a reported caller conflict as an expected outcome.
func finishWatchSpan(span trace.Span, err error) {
	var serviceErr *goa.ServiceError
	if errors.As(err, &serviceErr) && serviceErr.Name == "invalid_caller" {
		span.End()
		return
	}
	finishSpan(span, err)
}

// confirmWatchPosition owns the check and write on the current target. A
// position taken from a replaced channel cannot advance its replacement.
func (s *swarmHandle) confirmWatchPosition(
	ctx context.Context, agent string, position *genwatch.WatchPosition,
) error {
	ctx, release, err := s.acquireTargetLease(ctx, position.Target)
	if err != nil {
		return err
	}
	defer release()
	if err := s.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync state before confirming %s: %w", position.Target, err)
	}
	if strings.HasPrefix(position.Target, "#") {
		subs, _ := s.state.GetValues(subMapKey(agent))
		if !slices.Contains(subs, position.Target) {
			return nil
		}
	}
	key := cursorMapKey(agent, position.Target)
	before, exists := s.state.Get(key)
	head, _ := s.state.Get(headMapKey(position.Target))
	current := parseSeq(before)
	if current < position.After || current >= position.Through || position.Through > parseSeq(head) {
		return nil
	}

	stream, err := s.openStream(position.Target)
	if err != nil {
		return err
	}
	// Only the generation is needed. Open a read-only replay window over at
	// most one existing event, so confirmation still works after trimming.
	reader, err := stream.NewReplayReader(ctx, "0-0", streaming.ReplayReaderOptions{
		MaxEvents:     1,
		MaxBytes:      math.MaxInt64,
		BlockDuration: time.Millisecond,
	})
	if errors.Is(err, streaming.ErrReplayPositionUnavailable) || errors.Is(err, streaming.ErrStreamNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open stream to confirm %s: %w", position.Target, err)
	}
	reader.Close()
	if stream.Generation() != position.Generation {
		return nil
	}
	return s.advanceWatchCursor(ctx, key, before, exists, position)
}

// advanceWatchCursor uses Pulse's conditional writes so a concurrent MCP read
// can advance the position without an older confirmation replacing its work.
func (s *swarmHandle) advanceWatchCursor(
	ctx context.Context, key, before string, exists bool, position *genwatch.WatchPosition,
) error {
	after := strconv.Itoa(position.Through)
	for {
		if exists {
			previous, present, updated, err := s.state.TestAndSetEx(ctx, key, before, after)
			if err != nil {
				return fmt.Errorf("confirm cursor %s: %w", key, err)
			}
			if updated {
				break
			}
			before, exists = previous, present
		} else {
			added, err := s.state.SetIfNotExists(ctx, key, after)
			if err != nil {
				return fmt.Errorf("confirm first cursor %s: %w", key, err)
			}
			if added {
				break
			}
			if err := s.state.Sync(ctx); err != nil {
				return fmt.Errorf("sync newly created cursor %s: %w", key, err)
			}
			before, exists = s.state.Get(key)
		}
		if current := parseSeq(before); current < position.After || current >= position.Through {
			return nil
		}
	}
	return s.state.Sync(ctx)
}
