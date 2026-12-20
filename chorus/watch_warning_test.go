package chorus_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
)

// warningCall receives a response from the other replica without blocking the test driver.
type warningCall struct {
	result any
	err    error
}

// watchReadProbe observes the Redis batch for addressed peers and can fail it.
type watchReadProbe struct {
	redis.Hook
	store   *redis.Client
	swarm   string
	fail    bool
	batches atomic.Int32
	peers   atomic.Int32
	late    atomic.Bool
}

// TestSendUsesWatchStatusBeforePublication checks that a recipient's watch can
// signal and finish during the reply wait without generating a missing-watch
// notice for the message that woke it.
func TestSendUsesWatchStatusBeforePublication(t *testing.T) {
	for _, readAndReply := range []bool{true, false} {
		name := "confirmed but unread"
		if readAndReply {
			name = "read and replied"
		}
		t.Run(name, func(t *testing.T) {
			checkWatchStatusDuringSend(t, readAndReply)
		})
	}
}

// TestSendBatchesWatchStatus verifies that a long message checks every named
// agent in one batch before storage, even when that advisory query fails.
func TestSendBatchesWatchStatus(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "available"
		if fail {
			name = "unavailable"
		}
		t.Run(name, func(t *testing.T) {
			cluster := newTestCluster(t, 1, nil)
			const swarm, channel = "watch-batch", "#work"
			const peers = 24
			lead := cluster.newAgent(0, swarm, "lead")
			join := map[string]any{"channels": []string{channel}}
			lead.call("join", join)
			mentions := make([]string, 0, peers)
			var first *emulatedAgent
			for i := range peers {
				handle := fmt.Sprintf("peer%02d", i)
				peer := cluster.newAgent(0, swarm, handle)
				peer.call("join", join)
				mentions = append(mentions, "@"+handle)
				if i == 0 {
					first = peer
				}
			}
			probe := &watchReadProbe{Hook: &redisFault{}, store: cluster.rdb, swarm: swarm, fail: fail}
			cluster.rdb.AddHook(probe)

			text := strings.Join(mentions, " ") + " " + strings.Repeat("review ", 2100)
			out := lead.call("send", map[string]any{"to": channel, "text": text})
			require.Contains(t, out, "sent #work#1")
			require.EqualValues(t, 1, probe.batches.Load())
			require.EqualValues(t, peers, probe.peers.Load())
			require.False(t, probe.late.Load(), "the message was already stored when Redis checked the watches")
			if fail {
				require.Equal(t, []string{"! watch status unavailable"}, noticeLines(out))
			} else {
				require.Len(t, noticeLines(out), peers)
				require.Contains(t, out, "! no chorus watch running at send: @peer00 (saved for its next read)")
			}
			require.Contains(t, first.call("read", map[string]any{"from": channel}), "@lead: @peer00 @peer01")
		})
	}
}

// ProcessPipelineHook observes the peer leases before allowing Redis to answer.
func (p *watchReadProbe) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		var peers int32
		for _, command := range commands {
			args := command.Args()
			if command.Name() == "hget" && len(args) == 3 &&
				strings.HasPrefix(fmt.Sprint(args[1]), "chorus:"+p.swarm+":watch:peer") && args[2] == "until" {
				peers++
			}
		}
		if peers == 0 {
			return next(ctx, commands)
		}
		p.batches.Add(1)
		p.peers.Add(peers)
		length, err := p.store.XLen(ctx, "pulse:stream:chorus:"+p.swarm+":chan:work").Result()
		if err != nil {
			return err
		}
		if length > 0 {
			p.late.Store(true)
		}
		if p.fail {
			return errors.New("fixture refuses recipient watch status")
		}
		return next(ctx, commands)
	}
}

// checkWatchStatusDuringSend uses the same blocking Collect and Confirm requests as
// the CLI, with a separate replica sending and waiting for a reply.
func checkWatchStatusDuringSend(t *testing.T, readAndReply bool) {
	t.Helper()
	cluster := newTestCluster(t, 2, nil)
	const swarm, channel = "watch-warning", "#watch"
	lead := cluster.newAgent(0, swarm, "lead")
	api := cluster.newAgent(1, swarm, "api")
	for _, agent := range []*emulatedAgent{lead, api} {
		agent.call("join", map[string]any{"channels": []string{channel}})
	}
	lead.call("read", map[string]any{})
	api.call("read", map[string]any{})

	server := cluster.replicas[1].httpServer
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	watch := genwatchclient.NewClient(
		base.Scheme, base.Host, server.Client(), goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
	)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	collected := make(chan warningCall, 1)
	go func() {
		result, err := watch.Collect()(ctx, &genwatch.CollectPayload{
			Agent: "api", WaitSec: 8, Limit: 20, Fresh: true, MentionsOnly: true,
		})
		collected <- warningCall{result: result, err: err}
	}()
	require.Eventually(t, func() bool {
		view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
		for _, agent := range view.Agents {
			if agent.Handle == "api" {
				return agent.Watching
			}
		}
		return false
	}, 2*time.Second, 15*time.Millisecond)

	args, err := json.Marshal(map[string]any{
		"agent": "lead", "to": channel, "text": "@api exact test message", "wait_sec": 3,
	})
	require.NoError(t, err)
	sent := make(chan warningCall, 1)
	go func() {
		result, err := cluster.replicas[0].mcpClient.ToolsCall()(ctx, &genmcpchorus.ToolsCallPayload{
			Name: "send", Arguments: args,
		})
		sent <- warningCall{result: result, err: err}
	}()

	observation := awaitWarningCall(t, ctx, collected)
	delivery, ok := observation.(*genwatch.CollectResult).Outcome.AsDelivery()
	require.True(t, ok, "the already active CLI watch must receive the send")
	require.Contains(t, delivery.Text, "#watch: 1 new")
	require.NotNil(t, delivery.Confirmation.WatchToken)
	require.Len(t, delivery.Confirmation.Positions, 1)
	position := delivery.Confirmation.Positions[0]
	require.Equal(t, channel, position.Target)
	require.Equal(t, position.After+1, position.Through, "the signal covers the one send")
	_, err = watch.Confirm()(ctx, &genwatch.ConfirmPayload{Agent: "api", Confirmation: delivery.Confirmation})
	require.NoError(t, err)
	select {
	case <-sent:
		t.Fatal("the sender finished before the watcher confirmed its signal")
	default:
	}
	if readAndReply {
		unread := api.call("read", map[string]any{"from": channel})
		require.Contains(t, unread, "@lead: @api exact test message")
		api.send(channel, "I read the exact test message", position.Through)
	}
	result := awaitWarningCall(t, ctx, sent).(*genmcpchorus.ToolsCallResult)
	complete, ok := result.Outcome.AsComplete()
	require.True(t, ok)
	require.Len(t, complete.Content, 1)
	require.NotNil(t, complete.Content[0].Text)
	wire := *complete.Content[0].Text
	require.Contains(t, wire, "sent #watch#")
	if readAndReply {
		require.Contains(t, wire, "I read the exact test message")
	} else {
		require.NotContains(t, wire, "--- unread ---")
	}
	require.Empty(t, noticeLines(wire), "the watch was already waiting when this message was published")

	if !readAndReply {
		cluster.advanceClock(2*time.Minute + time.Second)
		stale := lead.call("send", map[string]any{"to": channel, "text": "@api do you still see the earlier message?"})
		require.Contains(t, stale, "! notified, messages unread: @api")
		api.call("read", map[string]any{"from": channel})
	}
	later := lead.call("send", map[string]any{"to": channel, "text": "@api a later message without a watch"})
	require.Equal(t, []string{"! no chorus watch running at send: @api (saved for its next read)"}, noticeLines(later))
	unknown := lead.call("send", map[string]any{"to": "@nobody", "text": "not registered"})
	require.Equal(t, []string{"! unknown handle: @nobody (no record in this swarm)"}, noticeLines(unknown))
}

// awaitWarningCall keeps a failed fixture bounded without masking transport errors.
func awaitWarningCall(t *testing.T, ctx context.Context, responses <-chan warningCall) any {
	t.Helper()
	select {
	case reply := <-responses:
		require.NoError(t, reply.err)
		return reply.result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}
