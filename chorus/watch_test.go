// This file tests watch confirmation against the retained message state.
package chorus_test

import (
	"net/http"
	"net/url"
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
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithStreamMaxLen(2)})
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
}
