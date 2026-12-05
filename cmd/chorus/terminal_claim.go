// This file supplies the terminal identity on local Chorus requests.
package main

import (
	"net/http"
	"os"

	"github.com/goadesign/chorus/chorus"
)

// terminalClaimTransport adds a terminal claim only to the request that
// actually reaches a loopback server. The client never copies the claim to a
// redirect because the original request's headers remain unmodified.
type terminalClaimTransport struct {
	// next sends the request after the terminal claim is applied.
	next http.RoundTripper
}

// terminalIDEnv is set by Herdr to the address of the program's terminal.
const terminalIDEnv = "HC_TERMINAL_ID"

// RoundTrip forwards the request with this program's Herdr terminal address
// when the server is local and the program runs in a Herdr terminal.
func (t terminalClaimTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if address := os.Getenv(terminalIDEnv); address != "" && chorus.IsLoopbackHost(req.URL.Host) {
		req = req.Clone(req.Context())
		req.Header.Set(chorus.TerminalHeader, address)
	}
	return t.next.RoundTrip(req)
}
