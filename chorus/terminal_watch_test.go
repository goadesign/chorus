// This file checks watch ownership through terminal changes and outages.
package chorus_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genchorus "github.com/goadesign/chorus/gen/chorus"
	genviewclient "github.com/goadesign/chorus/gen/http/view/client"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genview "github.com/goadesign/chorus/gen/view"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"
)

// TestWatchBoundChildKeepsItsRegistration uses an unreported agent whose
// terminal root is a shell. Only the bound child's lifetime keeps it present.
func TestWatchBoundChildKeepsItsRegistration(t *testing.T) {
	const swarm, channel, agent = "terminal-presence", "#work", "api"
	const onlineWindow = 2 * time.Second
	term := testAgentTerminal("t1", 73)
	shellPID := 5
	term.PID = &shellPID
	hc := &presenceTerminals{
		terminalInventory: &terminalInventory{records: map[string]hcdriver.Terminal{term.Address: term}},
	}
	var live atomic.Bool
	live.Store(true)
	// processStart is the start identity of whichever process holds PID 73.
	var processStart atomic.Value
	processStart.Store("agent-start")
	bindings := hcdriver.NewBindings(hc, "zsh", func(pid int) bool {
		return pid == shellPID || (pid == 73 && live.Load())
	}, func(pid int) string {
		if pid == 73 && live.Load() {
			return processStart.Load().(string)
		}
		return ""
	})
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithOnlineWindow(onlineWindow),
	})
	server := c.replicas[0].httpServer
	worker := c.newAgent(0, swarm, agent)
	writer := c.newAgent(0, swarm, "lead")
	join := map[string]any{"channels": []string{channel}}
	worker.call("join", join)
	writer.call("join", join)
	writer.send(channel, "@api saved work.", 0)

	ctx := t.Context()
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	httpClient := *server.Client()
	httpClient.Transport = claimedTerminalTransport{RoundTripper: httpClient.Transport, address: term.Address}
	watcher := genwatchclient.NewClient(base.Scheme, base.Host, &httpClient, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
	raw, err := watcher.Collect()(ctx, &genwatch.CollectPayload{Agent: agent, WaitSec: 1, MentionsOnly: true, Limit: 20})
	require.NoError(t, err)
	delivery, ok := raw.(*genwatch.CollectResult).Outcome.AsDelivery()
	require.True(t, ok)
	_, err = watcher.Confirm()(ctx, &genwatch.ConfirmPayload{Agent: agent, Confirmation: delivery.Confirmation})
	require.NoError(t, err)
	current, found, err := hc.Terminal(ctx, term.Address)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "73", current.Labels["chorus.bound"])
	require.Equal(t, "73:agent-start", current.Labels["chorus.process-start"])

	initialSeen := c.currentTime().Unix()
	c.advanceClock(time.Second)
	started, resume := make(chan struct{}, 1), make(chan struct{})
	service := c.replicas[0].svc
	refresh := pausedRegistrationRefresh{Service: service, started: started, resume: resume}
	driverCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		hcdriver.Run(driverCtx, hc, refresh, bindings, onlineWindow)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	// Hold the first refresh before it can save, even though both the
	// subscription and the refresh have already listed the terminal.
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("the driver did not start refreshing the child's registration")
	}
	firstView, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.NotEmpty(t, firstView.Agents)
	require.Equal(t, initialSeen, firstView.Agents[0].LastSeen)
	close(resume)

	viewClient := genviewclient.NewClient(
		base.Scheme, base.Host, server.Client(), goahttp.RequestEncoder, goahttp.ResponseDecoder, false, nil, nil,
	)
	waitForRegistration := func(wantSeen int64) {
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			readCtx, stopReading := context.WithTimeout(ctx, time.Second)
			defer stopReading()
			result, err := viewClient.View()(readCtx, &genview.ViewPayload{Swarm: swarm})
			if !assert.NoError(check, err) {
				return
			}
			view := result.(*genview.SwarmView)
			if assert.NotEmpty(check, view.Agents) {
				assert.Equal(check, agent, view.Agents[0].Handle, "the running child is missing from the roster")
				assert.Equal(check, wantSeen, view.Agents[0].LastSeenUnix)
				assert.False(check, view.Agents[0].WatchingOnThisServer, "the registration check does not start a watch")
			}
		}, 4*time.Second, 10*time.Millisecond)
	}
	// Observe the timestamp in the server's copy before advancing the test clock again.
	for _, advance := range []time.Duration{0, time.Second, time.Second} {
		c.advanceClock(advance)
		waitForRegistration(c.currentTime().Unix())
	}
	cancel()
	<-stopped

	// Try refreshing at the service boundary while Herdr cannot verify the
	// bound child. The driver can skip these attempts.
	lastSeen := c.currentTime().Unix()
	live.Store(false)
	c.advanceClock(time.Second)
	require.NoError(t, service.RefreshTerminalRegistration(ctx, swarm, agent, current))
	view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
	require.NotEmpty(t, view.Agents)
	require.Equal(t, agent, view.Agents[0].Handle, "a recent registration still has time left")
	assert.Equal(t, lastSeen, view.Agents[0].LastSeen)

	// A host that sleeps stops the agent and Chorus together. The child's last
	// call is far older than the window while no refresher ran, but the child
	// still runs, so the refresher and the departure check keep it reachable.
	live.Store(true)
	c.advanceClock(time.Hour)
	require.NoError(t, service.RefreshTerminalRegistration(ctx, swarm, agent, current))
	assertStoredRegistration(t, c, swarm, agent, c.currentTime().Unix(), "")
	c.advanceClock(time.Hour)
	service.CheckDepartures(ctx)
	assertStoredRegistration(t, c, swarm, agent, c.currentTime().Unix(), "")

	// Once the child no longer verifies, the departure check marks the agent
	// dormant. It stays a member, and the child verifying again resumes it.
	dormantAt := c.currentTime().Unix()
	live.Store(false)
	c.advanceClock(time.Hour)
	service.CheckDepartures(ctx)
	assertStoredRegistration(t, c, swarm, agent, dormantAt, "expired")
	view, _ = getView(t, server.URL, swarm, "", 0, http.StatusOK)
	assert.True(t, slices.ContainsFunc(view.Departed, func(member viewDeparted) bool {
		return member.Handle == agent && member.Gone == "expired"
	}), "the dormant agent is listed as not reachable")
	live.Store(true)
	require.NoError(t, service.RefreshTerminalRegistration(ctx, swarm, agent, current))
	unverifiedAt := c.currentTime().Unix()
	assertStoredRegistration(t, c, swarm, agent, unverifiedAt, "")
	// A departure pass chooses candidates from the server's copy. Wait for it
	// to see the resumed registration before simulating the next outage.
	waitForRegistration(unverifiedAt)

	// When Herdr cannot answer, nothing can keep the agent reachable, so the
	// departure check marks it dormant. Its own next request resumes it
	// without a join, with or without its terminal's claim.
	hc.mu.Lock()
	hc.unavailable = true
	hc.mu.Unlock()
	c.advanceClock(time.Hour)
	service.CheckDepartures(ctx)
	assertStoredRegistration(t, c, swarm, agent, unverifiedAt, "expired")
	unclaimed := genwatchclient.NewClient(
		base.Scheme, base.Host, server.Client(), goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
	)
	_, err = unclaimed.Collect()(ctx, &genwatch.CollectPayload{Agent: agent, MentionsOnly: true, Limit: 20})
	require.NoError(t, err, "the dormant agent's own request is accepted")
	assertStoredRegistration(t, c, swarm, agent, c.currentTime().Unix(), "")
}

// TestAssignedTerminalCanReplaceItsWatch proves a restarted assigned
// terminal receives the reply using the original handle and read position.
func TestAssignedTerminalCanReplaceItsWatch(t *testing.T) {
	const swarm = "assigned-work"
	old := testAgentTerminal("t1", 11)
	old.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": "api", hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": old}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
	cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	server := cluster.replicas[0].httpServer
	client := server.Client()
	underlying := client.Transport
	api := cluster.newAgent(0, swarm, "api")
	peer := cluster.newAgent(0, swarm, "peer")
	join := map[string]any{"channels": []string{"#work"}}
	peer.call("join", join)
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
	assert.Contains(t, api.callWithWatchHint("join", join), "Run `chorus watch api` as a background command")
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	collect := func(address string) goa.Endpoint {
		local := &http.Client{Transport: claimedTerminalTransport{RoundTripper: underlying, address: address}}
		return genwatchclient.NewClient(base.Scheme, base.Host, local, goahttp.RequestEncoder, goahttp.ResponseDecoder, false).Collect()
	}
	oldRead := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		_, err := collect("t1")(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 4, Limit: 1, MentionsOnly: true})
		oldRead <- err
	}()
	require.Eventually(t, func() bool {
		view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
		for _, agent := range view.Agents {
			if agent.Handle == "api" {
				return agent.Watching
			}
		}
		return false
	}, time.Second, 10*time.Millisecond)

	replacement := testAgentTerminal("t2", 22)
	replacement.Labels = maps.Clone(old.Labels)
	inventory.mu.Lock()
	inventory.records["t2"] = replacement
	inventory.mu.Unlock()
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t2"}
	api.callExpectingError("join", join)
	cluster.newAgent(0, swarm, "api-2").callExpectingError("join", join)
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
	api.send("#work", "The original can still work", 0)
	assert.Equal(t, "none", api.call("read", map[string]any{}))

	inventory.mu.Lock()
	delete(inventory.records, "t1")
	inventory.mu.Unlock()
	client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t2"}
	assert.Contains(t, api.call("join", join), "joined #work")
	_, err = collect("t1")(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 4, Limit: 1, MentionsOnly: true})
	require.ErrorContains(t, err, "belongs to terminal t2")
	newRead := make(chan error, 1)
	newDelivery := make(chan string, 1)
	go func() {
		result, err := collect("t2")(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 4, Limit: 1, MentionsOnly: true})
		if err == nil {
			if delivery, ok := result.(*genwatch.CollectResult).Outcome.AsDelivery(); ok {
				newDelivery <- delivery.Text
			}
		}
		newRead <- err
	}()
	select {
	case err := <-oldRead:
		require.ErrorContains(t, err, "the assigned watch terminal ended")
	case <-time.After(time.Second):
		t.Fatal("ended terminal's watch still held the slot")
	}
	client.Transport = underlying
	peer.send("@api", "Reply for the replacement", 0)
	select {
	case err := <-newRead:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("replacement did not receive the reply")
	}
	select {
	case message := <-newDelivery:
		assert.Contains(t, message, "@api: 1 new. Call read.")
		assert.Contains(t, api.call("read", map[string]any{}), "Reply for the replacement")
	default:
		t.Fatal("replacement read returned without the reply")
	}
}

// TestAssignedTerminalTakesOverUnverifiedWait covers reconnection after
// Chorus loses its watch state, and a send whose message was already saved.
func TestAssignedTerminalTakesOverUnverifiedWait(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sending       bool
		committedRead bool
	}{
		{name: "read"},
		{name: "send", sending: true},
		{name: "read with a committed cursor", committedRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const swarm = "replacement-watch"
			terminal := testAgentTerminal("t2", 22)
			terminal.Labels = map[string]string{
				"chorus.swarm": swarm, "chorus.handle": "api", hcdriver.AssignedIdentityLabel: "true",
			}
			inventory := &terminalInventory{}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
			cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			replica := cluster.replicas[0]
			cluster.newAgent(0, swarm, "api").call("join", map[string]any{"channels": []string{"#work"}})
			joinedAt := cluster.currentTime().Unix()
			cluster.advanceClock(20 * time.Second)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			type readMarker struct{}
			oldCtx := context.WithValue(ctx, readMarker{}, true)
			type outcome struct {
				text *genchorus.TextResult
				err  error
			}
			previous := make(chan outcome, 1)
			go func() {
				var got outcome
				if tc.sending {
					got.text, got.err = replica.svc.Send(oldCtx, &genchorus.SendPayload{
						Agent: "api", To: "#work", Text: "Already published", WaitSec: 3,
					})
				} else {
					got.text, got.err = replica.svc.Read(oldCtx, &genchorus.ReadPayload{Agent: "api", WaitSec: 3})
				}
				previous <- got
			}()
			server := replica.httpServer
			require.Eventually(t, func() bool {
				view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
				return view.Agents[0].LastSeen > joinedAt &&
					(!tc.sending || len(view.Channels[0].Messages) == 1)
			}, time.Second, 10*time.Millisecond, "the old request holds the slot before the terminal is assigned")
			var oldWait context.Context
			cursorSaved := make(chan struct{})
			finishRead := make(chan struct{})
			finish := sync.OnceFunc(func() { close(finishRead) })
			defer finish()
			if tc.committedRead {
				match := func(ctx context.Context) bool { return ctx.Value(readMarker{}) == true }
				selected := make(chan context.Context, 1)
				cluster.rdb.AddHook(&redisFault{
					arg: "pulse:stream:chorus:" + swarm + ":dm:api:lifecycle", match: match,
					after: func(ctx context.Context) { selected <- ctx },
				})
				cluster.rdb.AddHook(&redisFault{
					arg: "cur:api:@api", match: match,
					after: func(context.Context) {
						close(cursorSaved)
						select {
						case <-finishRead:
						case <-ctx.Done():
						}
					},
				})
				postLocalMessage(t, server.URL, swarm, "you", "human", "@api", "Selected before takeover", "")
				select {
				case oldWait = <-selected:
				case <-ctx.Done():
					t.Fatal("the waiting read did not select the message")
				}
				select {
				case <-cursorSaved:
				case <-ctx.Done():
					t.Fatal("the selected message's cursor was not saved")
				}
			}
			inventory.mu.Lock()
			inventory.records = map[string]hcdriver.Terminal{"t2": terminal}
			inventory.mu.Unlock()
			base, err := url.Parse(server.URL)
			require.NoError(t, err)
			client := server.Client()
			client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t2"}
			collect := genwatchclient.NewClient(
				base.Scheme, base.Host, client, goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
			).Collect()
			first := make(chan error, 1)
			delivered := make(chan string, 1)
			go func() {
				result, err := collect(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 3, Limit: 1, MentionsOnly: true})
				if err == nil {
					if delivery, ok := result.(*genwatch.CollectResult).Outcome.AsDelivery(); ok {
						delivered <- delivery.Text
					}
				}
				first <- err
			}()
			if tc.committedRead {
				require.Eventually(t, func() bool {
					return cluster.rdb.ZCard(ctx, "semaphore:chorus:participant:api:waiters").Val() == 1
				}, time.Second, 10*time.Millisecond, "replacement waits for the registration lease")
				select {
				case <-oldWait.Done():
					t.Fatal("the replacement interrupted the read while its cursor commit held the registration lease")
				default:
				}
				finish()
			}
			select {
			case got := <-previous:
				if tc.sending || tc.committedRead {
					require.NoError(t, got.err)
					require.NotNil(t, got.text)
					require.Len(t, got.text.Content, 1)
					text, ok := got.text.Content[0].Content.AsText()
					require.True(t, ok)
					if tc.sending {
						assert.Contains(t, text.Text, "sent #work#1")
					} else {
						assert.Contains(t, text.Text, "Selected before takeover")
					}
				} else {
					require.ErrorContains(t, got.err, "another watch took over")
				}
			case <-time.After(time.Second):
				t.Fatal("the unverified request kept the slot")
			}
			postLocalMessage(t, server.URL, swarm, "you", "human", "@api", "Only the replacement should read this", "")
			select {
			case err := <-first:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("the replacement did not receive its reply")
			}
			select {
			case text := <-delivered:
				assert.Contains(t, text, "@api: 1 new. Call read.")
				assert.NotContains(t, text, "Selected before takeover")
			default:
				t.Fatal("the replacement returned with no delivery")
			}
		})
	}
}

// TestInheritedTerminalIDKeepsWorking covers programs launched outside Herdr
// from a parent whose environment still contains a removed terminal address.
func TestInheritedTerminalIDKeepsWorking(t *testing.T) {
	for _, core := range []struct {
		name        string
		unavailable bool
	}{
		{name: "core running"},
		{name: "core stopped", unavailable: true},
	} {
		t.Run(core.name, func(t *testing.T) {
			const swarm = "inherited-terminal"
			inventory := &terminalInventory{unavailable: core.unavailable}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
			cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			server := cluster.replicas[0].httpServer
			peer := cluster.newAgent(0, swarm, "peer")
			api := cluster.newAgent(0, swarm, "api")
			join := map[string]any{"channels": []string{"#work"}}
			peer.call("join", join)

			client := server.Client()
			underlying := client.Transport
			client.Transport = claimedTerminalTransport{RoundTripper: underlying, address: "t1"}
			require.Contains(t, api.call("join", join), "joined #work")
			require.Contains(t, api.call("send", map[string]any{
				"to": "#work", "text": "The editor is ready",
			}), "sent #work")
			require.Equal(t, "none", api.call("read", map[string]any{}))
			base, err := url.Parse(server.URL)
			require.NoError(t, err)
			collect := genwatchclient.NewClient(
				base.Scheme, base.Host, client, goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
			).Collect()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			read := make(chan error, 1)
			deliveries := make(chan string, 1)
			go func() {
				raw, err := collect(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 2, Limit: 1, MentionsOnly: true})
				if err == nil {
					if delivery, ok := raw.(*genwatch.CollectResult).Outcome.AsDelivery(); ok {
						deliveries <- delivery.Text
					}
				}
				read <- err
			}()
			require.Eventually(t, func() bool {
				view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
				for _, agent := range view.Agents {
					if agent.Handle == "api" {
						return agent.Watching
					}
				}
				return false
			}, time.Second, 10*time.Millisecond, "the inherited address can start a blocking watch")
			// The peer publishes on a second HTTP client without an inherited
			// claim. The running watch's transport stays immutable.
			postLocalMessage(t, server.URL, swarm, "you", "human", "@api", "Reply for the editor", "")
			select {
			case err := <-read:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("the editor did not receive a direct reply")
			}
			select {
			case text := <-deliveries:
				assert.Contains(t, text, "@api: 1 new. Call read.")
			default:
				t.Fatal("the editor received no delivery")
			}
		})
	}
}

// TestWatchChecksItsTerminalWhenHerdrReturns covers a watch that started
// during an outage, before Chorus could recognize the terminal's assignment.
func TestWatchChecksItsTerminalWhenHerdrReturns(t *testing.T) {
	const swarm = "recover-terminal"
	terminal := testAgentTerminal("t1", 11)
	terminal.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": "owner", hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{
		unavailable: true, records: map[string]hcdriver.Terminal{"t1": terminal},
	}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
	cluster := newTestCluster(t, 1, []chorus.Option{
		chorus.WithTerminalBindings(bindings), chorus.WithOnlineWindow(2 * time.Second),
	})
	server := cluster.replicas[0].httpServer
	cluster.newAgent(0, swarm, "api").call("join", map[string]any{"channels": []string{"#work"}})
	client := server.Client()
	client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t1"}
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	collect := genwatchclient.NewClient(
		base.Scheme, base.Host, client, goahttp.RequestEncoder, goahttp.ResponseDecoder, false,
	).Collect()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	read := make(chan error, 1)
	go func() {
		_, err := collect(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 3, Limit: 1, MentionsOnly: true})
		read <- err
	}()
	require.Eventually(t, func() bool {
		view, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
		return len(view.Agents) == 1 && view.Agents[0].Watching
	}, time.Second, 10*time.Millisecond, "an unavailable terminal can start a watch")
	inventory.mu.Lock()
	inventory.unavailable = false
	inventory.mu.Unlock()
	select {
	case err := <-read:
		require.ErrorContains(t, err, "the main agent must use @owner")
	case <-ctx.Done():
		t.Fatal("the wrong handle kept its watch after Herdr returned")
	}
}

// TestBlockingWatchKeepsTerminalOwners exercises a foreground CLI watch in
// both ordinary and launcher-assigned terminals. The CLI never takes the
// coding program's labels as its own.
func TestBlockingWatchKeepsTerminalOwners(t *testing.T) {
	for _, assigned := range []bool{false, true} {
		name := "ordinary"
		if assigned {
			name = "assigned"
		}
		t.Run(name, func(t *testing.T) {
			const swarm = "terminal-watch"
			term := testAgentTerminal("t1", 11)
			if assigned {
				term.Labels = map[string]string{
					"chorus.swarm": swarm, "chorus.handle": "api", hcdriver.AssignedIdentityLabel: "true",
				}
			}
			inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": term}}
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, unverifiedProcessIdentity)
			cluster := newTestCluster(t, 1, []chorus.Option{chorus.WithTerminalBindings(bindings)})
			server := cluster.replicas[0].httpServer
			client := server.Client()
			client.Transport = claimedTerminalTransport{RoundTripper: client.Transport, address: "t1"}
			owner := cluster.newAgent(0, swarm, "api")
			owner.call("join", map[string]any{"channels": []string{"#work"}})
			before, found, err := inventory.Terminal(t.Context(), "t1")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, "api", before.Labels["chorus.handle"])
			own := before
			own.Foreground = &hcdriver.Foreground{PID: 22, Argv: []string{"chorus", "watch", "api"}}
			inventory.mu.Lock()
			inventory.records["t1"] = own
			inventory.mu.Unlock()
			base, err := url.Parse(server.URL)
			require.NoError(t, err)
			watch := genwatchclient.NewClient(base.Scheme, base.Host, client, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			delivered := make(chan error, 1)
			go func() {
				result, err := watch.Collect()(ctx, &genwatch.CollectPayload{Agent: "api", WaitSec: 2, Limit: 20, MentionsOnly: true})
				if err == nil {
					_, ok := result.(*genwatch.CollectResult).Outcome.AsDelivery()
					if !ok {
						err = errors.New("watch received no signal")
					}
				}
				delivered <- err
			}()
			require.Eventually(t, func() bool {
				doc, _ := getView(t, server.URL, swarm, "", 0, http.StatusOK)
				return len(doc.Agents) == 1 && doc.Agents[0].Watching
			}, time.Second, 10*time.Millisecond)
			postLocalMessage(t, server.URL, swarm, "writer", "human", "@api", "Verify the watch.", "")
			require.NoError(t, <-delivered)
			after, found, err := inventory.Terminal(t.Context(), "t1")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, before.Labels, after.Labels, "watch kept the original program's labels")
		})
	}
}
