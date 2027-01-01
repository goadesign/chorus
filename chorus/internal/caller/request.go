// Package caller reads local request evidence and verifies it against the
// running program. The Chorus service owns the registration and its writes.
package caller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"regexp"

	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	"github.com/google/uuid"
	goa "goa.design/goa/v3/pkg"
)

type (
	// terminalContextKey stores the terminal address accepted by the HTTP server.
	terminalContextKey struct{}
	// watchProcessHeaderKey marks a single process claim on a local request whose
	// terminal header is either absent or a single valid local terminal address.
	watchProcessHeaderKey struct{}
	// localPeerContextKey records the immediate loopback peer checked by HTTP middleware.
	localPeerContextKey struct{}
	// codexThreadContextKey records the originating thread of the current MCP call.
	codexThreadContextKey struct{}
	// watchProcessContextKey stores the local ClaimWake caller's lifetime claim.
	watchProcessContextKey struct{}
)

// TerminalHeader identifies the claiming terminal on a loopback HTTP request.
const TerminalHeader = "Chorus-Terminal"

// localTerminalAddress matches the IDs Herdr puts in HC_TERMINAL_ID. Its
// address encoder maps a positive uint32 to t, a digit from 1 to 9, and up
// to six digits from its 30-symbol alphabet.
var localTerminalAddress = regexp.MustCompile(`^t[1-9][0-9bcdfghjkmnpqrstvwxyz]{0,6}$`)

// HTTP identifies a loopback caller and accepts its local terminal
// address when one is supplied.
func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		peer, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil || !net.ParseIP(peer).IsLoopback() {
			next.ServeHTTP(w, req)
			return
		}
		ctx := context.WithValue(req.Context(), localPeerContextKey{}, true)
		values := req.Header.Values(TerminalHeader)
		hasValidTerminal := len(values) == 1 && localTerminalAddress.MatchString(values[0])
		if hasValidTerminal {
			ctx = context.WithValue(ctx, terminalContextKey{}, values[0])
		}
		if (len(values) == 0 || hasValidTerminal) && len(req.Header.Values("Chorus-Watch-Process")) == 1 {
			ctx = context.WithValue(ctx, watchProcessHeaderKey{}, true)
		}
		next.ServeHTTP(w, req.WithContext(ctx))
	})
}

// Terminal reads the accepted claim. An absent address needs no bind.
func Terminal(ctx context.Context) string {
	address, _ := ctx.Value(terminalContextKey{}).(string)
	return address
}

// MCP reads Codex's request metadata before the generated adapter
// decodes the tool arguments. A thread ID correlates local requests and
// never grants caller authority by itself.
func MCP(next goa.Endpoint) goa.Endpoint {
	return func(ctx context.Context, request any) (any, error) {
		if Local(ctx) {
			var meta struct {
				ThreadID string `json:"threadId"`
			}
			if err := json.Unmarshal(request.(*genmcpchorus.ToolsCallPayload).Meta, &meta); err == nil &&
				CanonicalThreadID(meta.ThreadID) {
				ctx = context.WithValue(ctx, codexThreadContextKey{}, meta.ThreadID)
			}
		}
		return next(ctx, request)
	}
}

// Local reports whether the HTTP adapter verified a loopback TCP peer.
func Local(ctx context.Context) bool {
	local, _ := ctx.Value(localPeerContextKey{}).(bool)
	return local
}

// Thread gives the exact local thread that made the current MCP call.
func Thread(ctx context.Context) string {
	threadID, _ := ctx.Value(codexThreadContextKey{}).(string)
	return threadID
}

// CanonicalThreadID accepts only the lowercase UUID form emitted by Codex.
func CanonicalThreadID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// WithWatchProcess accepts a decoded watch process only when the HTTP
// request carried one eligible process claim from a loopback peer.
func WithWatchProcess(ctx context.Context, lifetime *string) context.Context {
	if lifetime != nil && ctx.Value(watchProcessHeaderKey{}) == true {
		ctx = context.WithValue(ctx, watchProcessContextKey{}, *lifetime)
	}
	return ctx
}

// WatchProcess returns the process claim accepted for this watch request.
func WatchProcess(ctx context.Context) string {
	process, _ := ctx.Value(watchProcessContextKey{}).(string)
	return process
}
