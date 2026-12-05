// This file tests watch confirmation against the retained message state.
package chorus_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/goadesign/chorus/chorus"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
)

// TestWatchConfirmation exercises a real server and Redis because stream
// generation and message trimming are storage contracts.
func TestWatchConfirmation(t *testing.T) {
	const allowedOrigin = "http://chorus.example.test"
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(2)}, allowedOrigin)
	server := cluster.replicas[0].httpServer
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	client := genwatchclient.NewClient(
		base.Scheme, base.Host, server.Client(), goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
	)
	ctx := t.Context()
	lead := cluster.newAgent(0, "watch", "lead")
	api := cluster.newAgent(0, "watch", "api")
	channel := "#watch"
	channels := map[string]any{"channels": []string{channel}}
	filter := map[string]any{"from": channel}
	for _, peer := range []*emulatedAgent{lead, api} {
		peer.call("join", channels)
	}

	// The channel can retain newer messages while the delivery's last entry
	// is trimmed. Confirmation still advances to the printed sequence.
	lead.send(channel, "first", 0)
	delivery, err := client.Collect()(ctx, &genwatch.CollectPayload{Agent: "api", From: &channel, Limit: 2})
	require.NoError(t, err)
	collected, ok := delivery.(*genwatch.CollectResult).Outcome.AsDelivery()
	require.True(t, ok)
	require.Equal(t, "#watch#1 @lead: first", collected.Text)
	lead.send(channel, "second", 0)
	lead.send(channel, "third", 0)
	receipt := &genwatch.ConfirmPayload{Agent: "api", Confirmation: collected.Confirmation}
	_, err = client.Confirm()(ctx, receipt)
	require.NoError(t, err)
	view, _ := getView(t, server.URL, "watch", "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.Len(t, view.Channels[0].Positions, 2)
	assert.Equal(t, "api", view.Channels[0].Positions[0].Handle)
	assert.Equal(t, 1, view.Channels[0].Positions[0].ReadSeq)

	// An ordinary MCP read can move ahead before the CLI retries its confirm.
	assert.Contains(t, api.call("read", filter), "#watch#3 @lead: third")
	_, err = client.Confirm()(ctx, receipt)
	require.NoError(t, err)
	assert.Equal(t, "none", api.call("read", filter))

	// Recreating the channel returns its sequence to one. An old delivery
	// with the same sequence still belongs to the destroyed stream.
	for _, peer := range []*emulatedAgent{lead, api} {
		peer.call("leave", channels)
	}
	for _, peer := range []*emulatedAgent{lead, api} {
		peer.call("join", channels)
	}
	lead.send(channel, "replacement", 0)
	_, err = client.Confirm()(ctx, receipt)
	require.NoError(t, err)
	assert.Equal(t, "#watch#1 @lead: replacement", api.call("read", filter))

	// Browser requests must meet the same Origin policy as MCP. In particular,
	// a simple cross-origin request can omit Content-Type and skip preflight.
	for _, route := range []struct {
		path   string
		body   string
		status int
	}{
		{"/watch/collect", `{"agent":"api","wait_sec":0,"limit":2,"mentions_only":false}`, http.StatusOK},
		{"/watch/confirm", `{"agent":"api","confirmation":{"swarm":"watch","positions":[{"target":"#watch","after":0,"through":2,"generation":"1"}]}}`, http.StatusNoContent},
	} {
		for _, tc := range []struct {
			name    string
			origins []string
			allowed bool
		}{
			{name: "command-line", allowed: true},
			{name: "allowed browser", origins: []string{allowedOrigin}, allowed: true},
			{name: "foreign browser", origins: []string{"http://foreign.example.test"}},
			{name: "empty Origin", origins: []string{""}},
			{name: "multiple Origins", origins: []string{allowedOrigin, allowedOrigin}},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+route.path, strings.NewReader(route.body))
				require.NoError(t, err)
				req.Host = "chorus.example.test"
				for _, origin := range tc.origins {
					req.Header.Add("Origin", origin)
				}
				response, err := server.Client().Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, response.Body.Close()) })
				want := http.StatusForbidden
				if tc.allowed {
					want = route.status
				}
				assert.Equal(t, want, response.StatusCode)
			})
		}
	}
}
