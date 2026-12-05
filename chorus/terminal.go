// This file applies local Herdr claims to the participant they accompany.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"

	"github.com/goadesign/chorus/chorus/hcdriver"
)

// terminalContextKey stores the terminal address accepted by the HTTP server.
type terminalContextKey struct{}

// TerminalHeader identifies the claiming terminal on a loopback HTTP request.
const TerminalHeader = "Chorus-Terminal"

// WithTerminalBindings enables Herdr label management on the running daemon.
// Services without a driver leave terminal labels under their current owner.
func WithTerminalBindings(bindings *hcdriver.Bindings) Option {
	return func(s *Service) {
		s.terminalBindings = bindings
	}
}

// terminalRequest passes through all callers and accepts a terminal claim
// only from the local machine.
func terminalRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		values := req.Header.Values(TerminalHeader)
		if len(values) == 1 && values[0] != "" {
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

// bindTerminal delegates an accepted claim to the daemon's Herdr driver. The
// caller holds the handle lease while it changes or uses the registration.
func (s *Service) bindTerminal(ctx context.Context, swarm, handle string) error {
	address := requestTerminal(ctx)
	if s.terminalBindings == nil || address == "" {
		return nil
	}
	err := s.terminalBindings.Bind(ctx, address, swarm, handle)
	if errors.Is(err, hcdriver.ErrHandleBound) {
		return fmt.Errorf("%w: %w", errInvalidCallerState, err)
	}
	return err
}

// resolveTerminalAgent uses the ordinary lookup for unclaimed requests. A
// terminal claim holds the handle lease through validation and binding, so a
// reader cannot put labels back after the participant has left.
func (s *Service) resolveTerminalAgent(ctx context.Context, handle string) (*swarmHandle, error) {
	if s.terminalBindings == nil || requestTerminal(ctx) == "" {
		return s.resolveMCPAgentSwarm(ctx, handle)
	}
	ctx, release, err := acquireHandleLease(ctx, s.rdb, handle)
	if err != nil {
		return nil, err
	}
	defer release()
	sw, err := s.resolveMCPAgentSwarm(ctx, handle)
	if err != nil {
		return nil, err
	}
	if err := s.bindTerminal(ctx, sw.name, handle); err != nil {
		return nil, err
	}
	return sw, nil
}

// releaseTerminalOnLeave removes a daemon-made binding when all of the
// handle's remaining channels are being left. The caller holds the handle
// lease until the departure is saved.
func (s *Service) releaseTerminalOnLeave(
	ctx context.Context, sw *swarmHandle, handle string, channels []string,
) error {
	if s.terminalBindings == nil {
		return nil
	}
	subs, _ := sw.state.GetValues(subMapKey(handle))
	for _, channel := range subs {
		if !slices.Contains(channels, channel) {
			return nil
		}
	}
	return s.terminalBindings.Release(ctx, requestTerminal(ctx), sw.name, handle)
}
