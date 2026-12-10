// This file applies local Herdr claims to the participant they accompany.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"go.opentelemetry.io/otel/trace"
)

// terminalContextKey stores the terminal address accepted by the HTTP server.
type terminalContextKey struct{}

// TerminalHeader identifies the claiming terminal on a loopback HTTP request.
const TerminalHeader = "Chorus-Terminal"

// localTerminalAddress matches the IDs Herdr puts in HC_TERMINAL_ID. Its
// address encoder maps a positive uint32 to t, a digit from 1 to 9, and up
// to six digits from its 30-symbol alphabet.
var localTerminalAddress = regexp.MustCompile(`^t[1-9][0-9bcdfghjkmnpqrstvwxyz]{0,6}$`)

// WithTerminalBindings enables Herdr label management on the running daemon.
// Services without a driver leave terminal labels under their current owner.
func WithTerminalBindings(bindings *hcdriver.Bindings) Option {
	return func(s *Service) {
		s.terminalBindings = bindings
	}
}

// managedTerminalCheck starts one observation for all the candidates a sweep
// checks. An embedded server without Herdr labels can only expire agents.
func (s *Service) managedTerminalCheck() hcdriver.TerminalPresenceCheck {
	if s.terminalBindings == nil {
		return nil
	}
	return s.terminalBindings.ManagedTerminalCheck()
}

// terminalRequest passes through all callers and accepts a terminal claim
// only from the local machine.
func terminalRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		values := req.Header.Values(TerminalHeader)
		if len(values) == 1 && localTerminalAddress.MatchString(values[0]) {
			peer, _, err := net.SplitHostPort(req.RemoteAddr)
			if err == nil && net.ParseIP(peer).IsLoopback() {
				req = req.WithContext(context.WithValue(req.Context(), terminalContextKey{}, values[0]))
			}
		}
		next.ServeHTTP(w, req)
	})
}

// requestTerminal reads the accepted claim. An absent address needs no bind.
func requestTerminal(ctx context.Context) string {
	address, _ := ctx.Value(terminalContextKey{}).(string)
	return address
}

// bindTerminal delegates an accepted claim to the daemon's Herdr driver. A
// refused claim fails the call. If Herdr is unreachable, nonblocking requests
// can proceed, but a blocking request cannot take the watch slot until Chorus
// can establish its owner. The caller holds the handle lease during this check.
func (s *Service) bindTerminal(
	ctx context.Context, swarm, handle string, blocking bool,
) (*hcdriver.AssignedTerminal, error) {
	address := requestTerminal(ctx)
	if s.terminalBindings == nil || address == "" {
		return nil, nil
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.bind")
	owner, err := s.terminalBindings.Claim(ctx, address, swarm, handle)
	if refusal := finishTerminalClaim(span, err); refusal != nil {
		return nil, refusal
	}
	if blocking && err != nil {
		return nil, errors.New("could not verify the terminal for a blocking watch")
	}
	return owner, nil
}

// checkTerminalLeave protects the live terminal's subscription from another
// terminal using the same handle. The caller holds the handle lease.
func (s *Service) checkTerminalLeave(ctx context.Context, swarm, handle string) error {
	address := requestTerminal(ctx)
	if s.terminalBindings == nil || address == "" {
		return nil
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.check_leave")
	return finishTerminalClaim(span, s.terminalBindings.CheckLeave(ctx, address, swarm, handle))
}

// resolveTerminalAgent uses the ordinary lookup for unclaimed requests. A
// terminal claim holds the handle lease through validation and binding, so a
// reader cannot put labels back after the participant has left.
func (s *Service) resolveTerminalAgent(
	ctx context.Context, handle string, blocking bool,
) (*swarmHandle, *hcdriver.AssignedTerminal, error) {
	if s.terminalBindings == nil || requestTerminal(ctx) == "" {
		sw, err := s.resolveMCPAgentSwarm(ctx, handle)
		return sw, nil, err
	}
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	sw, err := s.resolveMCPAgentSwarm(ctx, handle)
	if err != nil {
		return nil, nil, err
	}
	owner, err := s.bindTerminal(ctx, sw.name, handle, blocking)
	if err != nil {
		return nil, nil, err
	}
	return sw, owner, nil
}

// releaseTerminal cleans up daemon-made bindings after a final departure is
// saved. The caller still holds the handle lease, so a rejoin has to wait for
// the cleanup attempt. A Herdr failure cannot undo the departure.
func (s *Service) releaseTerminal(ctx context.Context, swarm, handle string) {
	if s.terminalBindings == nil {
		return
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.release_binding")
	finishSpan(span, s.terminalBindings.Release(ctx, swarm, handle))
}

// finishTerminalClaim reports confirmed invalid claims to the caller and
// records Herdr failures on the operation span.
func finishTerminalClaim(span trace.Span, err error) error {
	if errors.Is(err, hcdriver.ErrHandleBound) || errors.Is(err, hcdriver.ErrAssignedIdentity) ||
		errors.Is(err, hcdriver.ErrTerminalGone) {
		span.End()
		return fmt.Errorf("%w: %w", errInvalidCallerState, err)
	}
	finishSpan(span, err)
	return nil
}
