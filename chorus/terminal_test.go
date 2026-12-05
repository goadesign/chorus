package chorus

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestTerminalRequestAcceptsOnlyLoopback verifies the peer check shared by
// the watch and MCP routes independent of Herdr's label behavior.
func TestTerminalRequestAcceptsOnlyLoopback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		peer    string
		headers []string
		want    string
	}{
		{name: "local", peer: "127.0.0.1:41000", headers: []string{"t9"}, want: "t9"},
		{name: "IPv6 local", peer: "[::1]:41000", headers: []string{"t9"}, want: "t9"},
		{name: "remote peer", peer: "192.0.2.1:41000", headers: []string{"t9"}},
		{name: "ambiguous claim", peer: "127.0.0.1:41000", headers: []string{"t9", "t8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := terminalRequest(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				assert.Equal(t, tc.want, requestTerminal(req.Context()))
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
