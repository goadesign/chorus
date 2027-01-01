package chorus

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/goadesign/chorus/chorus/internal/caller"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type (
	// terminalFailureTracer observes the label-operation spans of a service.
	terminalFailureTracer struct {
		trace.Tracer
		recorded map[string]*terminalFailureSpan
	}

	// terminalFailureSpan records the outcome of one Herdr exchange.
	terminalFailureSpan struct {
		trace.Span
		err  error
		code codes.Code
	}

	// failedTerminalClient returns an outage instead of a label lookup.
	failedTerminalClient struct {
		hcdriver.LabelClient
		err error
	}
)

// TestTerminalBrowserEndings distinguishes expected browser disconnects from
// a failed server operation so a closed pane does not produce an error span.
func TestTerminalBrowserEndings(t *testing.T) {
	outage := errors.New("failed to encode terminal output")
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "normal close", err: &websocket.CloseError{Code: websocket.CloseNormalClosure}, want: errTerminalClientEnded},
		{name: "closed tab", err: &websocket.CloseError{Code: websocket.CloseAbnormalClosure}, want: errTerminalClientEnded},
		{name: "browser stopped reading", err: &net.OpError{Op: "write", Err: net.ErrClosed}, want: errTerminalClientEnded},
		{name: "incomplete browser read", err: io.ErrUnexpectedEOF, want: errTerminalClientEnded},
		{name: "server failure", err: outage, want: outage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.ErrorIs(t, terminalBrowserError(tc.err), tc.want)
		})
	}
}

// TestTerminalFailuresAreTraced verifies the bind, leave check and release
// attempts record actual Herdr errors on separate spans while calls proceed.
func TestTerminalFailuresAreTraced(t *testing.T) {
	outage := errors.New("test Herdr outage")
	tracer := &terminalFailureTracer{
		Tracer:   noop.NewTracerProvider().Tracer("test"),
		recorded: make(map[string]*terminalFailureSpan),
	}
	svc := &Service{
		tracer:           tracer,
		terminalBindings: hcdriver.NewBindings(failedTerminalClient{err: outage}, "zsh", func(int) bool { return true }, func(int) string { return "" }),
	}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil).WithContext(t.Context())
	req.RemoteAddr = "127.0.0.1:41000"
	req.Header.Set(TerminalHeader, "t1")
	handler := caller.HTTP(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		claim, err := svc.bindTerminal(ctx, "work", "api", false)
		require.NoError(t, err)
		assert.True(t, claim.unavailable)
		assert.Nil(t, claim.assigned)
		require.NoError(t, svc.checkTerminalLeave(ctx, "work", "api"))
		svc.releaseTerminal(ctx, "work", "api")
	}))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	for _, name := range []string{"chorus.hc.bind", "chorus.hc.check_leave", "chorus.hc.release_binding"} {
		span := tracer.recorded[name]
		require.NotNil(t, span, name)
		assert.ErrorIs(t, span.err, outage, name)
		assert.Equal(t, codes.Error, span.code, name)
	}
}

// Start observes an operation without installing a process-wide tracer.
func (t *terminalFailureTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	ctx, span := t.Tracer.Start(ctx, name, opts...)
	recorded := &terminalFailureSpan{Span: span}
	t.recorded[name] = recorded
	return trace.ContextWithSpan(ctx, recorded), recorded
}

// RecordError retains the exchange error reported by the service.
func (s *terminalFailureSpan) RecordError(err error, _ ...trace.EventOption) { s.err = err }

// SetStatus retains the outcome assigned by the service.
func (s *terminalFailureSpan) SetStatus(code codes.Code, _ string) { s.code = code }

// Terminal reports the simulated failure of a single record lookup.
func (f failedTerminalClient) Terminal(context.Context, string) (hcdriver.Terminal, bool, error) {
	return hcdriver.Terminal{}, false, f.err
}

// Terminals reports the simulated failure of a terminal list lookup.
func (f failedTerminalClient) Terminals(context.Context, bool) ([]hcdriver.Terminal, error) {
	return nil, f.err
}
