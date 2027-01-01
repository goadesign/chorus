// This file tests the terminal metadata accepted by the caller adapter.
package caller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestTerminalRequestAcceptsOnlyLoopback verifies the watch and MCP routes
// only accept a single local terminal address from a loopback peer.
func TestTerminalRequestAcceptsOnlyLoopback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		peer    string
		headers []string
		want    string
	}{
		{name: "local", peer: "127.0.0.1:41000", headers: []string{"t9"}, want: "t9"},
		{name: "IPv6 local", peer: "[::1]:41000", headers: []string{"t9"}, want: "t9"},
		{name: "multi-character address", peer: "127.0.0.1:41000", headers: []string{"t17b"}, want: "t17b"},
		{name: "remote peer", peer: "192.0.2.1:41000", headers: []string{"t9"}},
		{name: "ambiguous claim", peer: "127.0.0.1:41000", headers: []string{"t9", "t8"}},
		{name: "unexpanded variable", peer: "127.0.0.1:41000", headers: []string{"${HC_TERMINAL_ID}"}},
		{name: "outside Herdr", peer: "127.0.0.1:41000", headers: []string{""}},
		{name: "remote terminal", peer: "127.0.0.1:41000", headers: []string{"remote/t1"}},
		{name: "terminal name", peer: "127.0.0.1:41000", headers: []string{"draft"}},
		{name: "oversize", peer: "127.0.0.1:41000", headers: []string{"t10000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := HTTP(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				assert.Equal(t, tc.want, Terminal(req.Context()))
			}))
			req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
			req.RemoteAddr = tc.peer
			for _, value := range tc.headers {
				req.Header.Add(TerminalHeader, value)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
}
