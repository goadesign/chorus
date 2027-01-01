// This file verifies native watch grants through the HTTP endpoints and Redis.
package chorus_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"
)

// terminalProofAfterClaim makes Herdr unavailable immediately after it saves
// the original terminal binding, before any second lookup in the same Join.
type terminalProofAfterClaim struct {
	*terminalInventory
}

// transientTerminalLookup fails one named lookup after the earlier calls have succeeded.
type transientTerminalLookup struct {
	*terminalInventory
	lookupsBeforeTimeout atomic.Int32
}

// TestNativeWakeRecoversFromUnverifiedOwner covers the first ownership check,
// the next request after a quiet wait, and the check immediately before a grant.
func TestNativeWakeRecoversFromUnverifiedOwner(t *testing.T) {
	for _, phase := range []string{"initial", "renewal", "before grant"} {
		t.Run(phase, func(t *testing.T) {
			const swarm, worker, terminal = "native-wake-owner-timeout", "worker", "t1"
			const message = "The owner must verify before claiming this work."
			const pid = 11
			start := strings.Repeat("1", 64)
			owner := strconv.Itoa(pid) + ":" + start
			caller := "22:" + strings.Repeat("2", 64)
			term := testAgentTerminal(terminal, pid)
			term.Labels = map[string]string{
				"chorus.swarm": swarm, "chorus.handle": worker, hcdriver.AssignedIdentityLabel: "true",
			}
			inventory := &transientTerminalLookup{terminalInventory: &terminalInventory{
				records: map[string]hcdriver.Terminal{terminal: term},
			}}
			var processReplaced atomic.Bool
			bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
				if processReplaced.Load() {
					return strings.Repeat("3", 64)
				}
				return start
			})
			c := newTestCluster(t, 1, []chorus.Option{
				chorus.WithTerminalBindings(bindings),
				chorus.WithWatchProcessMatcher(func(process, bound string) chorus.WatchProcessMatch {
					if process == caller && bound == owner {
						return chorus.WatchProcessMatched
					}
					return chorus.WatchProcessOutsideOwner
				}),
			})
			lead := c.newAgent(0, swarm, "lead")
			agent := c.newAgent(0, swarm, worker)
			join := map[string]any{"channels": []string{"#work"}}
			lead.call("join", join)
			server := c.replicas[0].httpServer
			httpClient := server.Client()
			transport := httpClient.Transport
			httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: terminal}
			require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")
			httpClient.Transport = transport
			claim := nativeWatchClient(t, server).ClaimWake()
			payload := &genwatch.ClaimWakePayload{
				Agent: worker, ThreadID: codexRoot, ProcessLifetime: &caller, WaitSec: 1,
			}
			if phase == "renewal" {
				result, err := claim(t.Context(), payload)
				require.NoError(t, err)
				require.False(t, result.(*genwatch.ClaimWakeResult).Granted)
			}

			var timeout error
			if phase == "before grant" {
				payload.WaitSec = 5
				claimDone := make(chan error, 1)
				go func() {
					_, err := claim(t.Context(), payload)
					claimDone <- err
				}()
				watchKey := "chorus:" + swarm + ":watch:" + worker
				require.Eventually(t, func() bool {
					return c.rdb.HGet(t.Context(), watchKey, "owner").Val() != ""
				}, 3*time.Second, 10*time.Millisecond)
				inventory.lookupsBeforeTimeout.Store(1)
				lead.send("@"+worker, message, 0)
				select {
				case timeout = <-claimDone:
				case <-time.After(6 * time.Second):
					t.Fatal("the watch did not report unavailable ownership")
				}
				payload.WaitSec = 1
			} else {
				lead.send("@"+worker, message, 0)
				inventory.lookupsBeforeTimeout.Store(1)
				_, timeout = claim(t.Context(), payload)
			}
			var unverified *goa.ServiceError
			require.ErrorAs(t, timeout, &unverified)
			assert.Equal(t, "watch_owner_unavailable", unverified.Name)
			assert.True(t, unverified.Temporary, "one failed lookup must allow another claim")
			assert.Contains(t, unverified.Message, "context deadline exceeded")

			result, err := claim(t.Context(), payload)
			require.NoError(t, err)
			require.True(t, result.(*genwatch.ClaimWakeResult).Granted, "the failed check must not save an offer")
			result, err = claim(t.Context(), payload)
			require.NoError(t, err)
			require.False(t, result.(*genwatch.ClaimWakeResult).Granted, "the message was offered exactly once")
			httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: terminal}
			assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), message)
			if phase == "renewal" {
				// This time Herdr answers and proves that the saved program ended.
				processReplaced.Store(true)
				httpClient.Transport = transport
				_, err := claim(t.Context(), payload)
				var refused *goa.ServiceError
				require.ErrorAs(t, err, &refused)
				assert.Equal(t, "invalid_caller", refused.Name)
				assert.False(t, refused.Temporary)
			}
		})
	}
}

// TestNativeWakeOfferDoesNotRead proves that one cue can lead to an ordinary
// read across a burst, and that a second replica cannot re-offer the same work.
func TestNativeWakeOfferDoesNotRead(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm, worker, channel = "native-wake-offer", "worker", "#work"
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(0, swarm, worker)
	join := map[string]any{"channels": []string{channel}}
	lead.call("join", join)
	codexCall(t, agent, codexRoot, "join", join, false)
	first := nativeWatchClient(t, c.replicas[0].httpServer)
	second := nativeWatchClient(t, c.replicas[1].httpServer)
	payload := &genwatch.ClaimWakePayload{
		Agent: worker, ThreadID: codexRoot, WaitSec: 1,
		ProcessLifetime: new("22:" + strings.Repeat("2", 64)),
	}

	lead.send(channel, "Passive project news.", 0)
	result, err := first.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, result.(*genwatch.ClaimWakeResult).Granted)

	lead.send("@"+worker, "One direct task.", 0)
	lead.send(channel, "@worker one channel task.", 0)
	result, err = first.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	require.True(t, result.(*genwatch.ClaimWakeResult).Granted)
	contents := codexCall(t, agent, codexRoot, "read", nil, false)
	assert.Contains(t, contents, "One direct task.")
	assert.Contains(t, contents, "one channel task.")
	empty, _, _ := strings.Cut(codexCall(t, agent, codexRoot, "read", nil, false), "\n! watch:")
	assert.Equal(t, "none", empty)

	result, err = second.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, result.(*genwatch.ClaimWakeResult).Granted)

	lead.send(channel, "@worker another task after rearm.", 0)
	payload.From = new(channel)
	result, err = second.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	require.True(t, result.(*genwatch.ClaimWakeResult).Granted)
	result, err = first.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, result.(*genwatch.ClaimWakeResult).Granted)

	// An offered cue has no notification time. A text watcher can print a
	// fresh notice for that same position and record a real print time.
	c.advanceClock(3 * time.Minute)
	assert.NotContains(t, lead.call("who", nil), "notified, messages unread")
	raw, err := first.Collect()(t.Context(), &genwatch.CollectPayload{
		Agent: worker, From: new(channel), WaitSec: 1, Limit: 20, MentionsOnly: true, Fresh: true,
	})
	require.NoError(t, err)
	delivery, ok := raw.(*genwatch.CollectResult).Outcome.AsDelivery()
	require.True(t, ok)
	_, err = first.Confirm()(t.Context(), &genwatch.ConfirmPayload{Agent: worker, Confirmation: delivery.Confirmation})
	require.NoError(t, err)
	c.advanceClock(3 * time.Minute)
	assert.Contains(t, lead.call("who", nil), "notified, messages unread")
	assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "another task after rearm.")
}

// TestNativeWakeLostOfferReply leaves one durable offer even when the caller
// cannot tell whether its grant was saved. Another replica must not re-offer
// that message, and Read still gets it.
func TestNativeWakeLostOfferReply(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm, worker = "native-wake-unknown", "worker"
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(1, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	codexCall(t, agent, codexRoot, "join", join, false)
	first := nativeWatchClient(t, c.replicas[0].httpServer)
	payload := &genwatch.ClaimWakePayload{Agent: worker, ThreadID: codexRoot, WaitSec: 1}

	lead.send("@"+worker, "Retained despite the lost reply.", 0)
	loseNextRedisReply(c, "ann:"+worker+":@"+worker)
	_, err := first.ClaimWake()(t.Context(), payload)
	require.Error(t, err)

	// Start a new service after the lost reply, with no in-memory watch state.
	reopened, err := chorus.New(c.rdb, chorus.WithClock(c.currentTime))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	server := httptest.NewServer(chorus.NewHTTPHandler(reopened))
	t.Cleanup(server.Close)
	second := nativeWatchClient(t, server)
	result, err := second.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, result.(*genwatch.ClaimWakeResult).Granted)
	assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "Retained despite the lost reply.")
}

// TestNativeWakeRejectsStaleSelection interrupts the gap between selecting
// unread work and claiming it. A racing read or a lost lease cannot grant.
func TestNativeWakeRejectsStaleSelection(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm, worker = "native-wake-stale", "worker"
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(1, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	codexCall(t, agent, codexRoot, "join", join, false)
	client := nativeWatchClient(t, c.replicas[0].httpServer)
	payload := &genwatch.ClaimWakePayload{Agent: worker, ThreadID: codexRoot, WaitSec: 1}
	const inbox = "pulse:stream:chorus:" + swarm + ":dm:" + worker + ":lifecycle"

	lead.send("@"+worker, "The racing read gets this.", 0)
	beforeNextRedisCommand(c, inbox, func() {
		assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "The racing read gets this.")
	})
	result, err := client.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, result.(*genwatch.ClaimWakeResult).Granted)

	lead.send("@"+worker, "The lost watch leaves this unread.", 0)
	beforeNextRedisCommand(c, inbox, func() {
		err := c.rdb.Del(t.Context(), "chorus:"+swarm+":watch:"+worker).Err()
		assert.NoError(t, err)
	})
	_, err = client.ClaimWake()(t.Context(), payload)
	var lost *goa.ServiceError
	require.ErrorAs(t, err, &lost)
	assert.Equal(t, "watch_lease_lost", lost.Name)
	assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "The lost watch leaves this unread.")
}

// TestNativeWakeRequiresLocalPeer checks the TCP peer before looking up an
// owned registration. A Host header alone does not make a request local.
func TestNativeWakeRequiresLocalPeer(t *testing.T) {
	c := newTestCluster(t, 1, nil)
	handler := chorus.NewHTTPHandler(c.replicas[0].svc)
	body := `{"agent":"worker","thread_id":"` + codexRoot + `","wait_sec":1}`
	req := httptest.NewRequest(http.MethodPost, "http://localhost"+genwatchclient.ClaimWakeWatchPath(), strings.NewReader(body))
	req.RemoteAddr = "192.0.2.1:9876"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Chorus-Watch-Process", "22:"+strings.Repeat("2", 64))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	assert.Equal(t, http.StatusForbidden, response.Code)
}

// TestNativeWakeVerifiesThreadBeforeBinding proves that a mismatched local
// watch cannot claim a terminal, while the registered thread can use it.
func TestNativeWakeVerifiesThreadBeforeBinding(t *testing.T) {
	const swarm, worker = "native-wake-terminal", "worker"
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": testAgentTerminal("t1", 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, strconv.Itoa)
	c := newTestCluster(t, 2, []chorus.Option{chorus.WithTerminalBindings(bindings)})
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(0, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	codexCall(t, agent, codexRoot, "join", join, false)

	server := c.replicas[1].httpServer
	httpClient := server.Client()
	httpClient.Transport = claimedTerminalTransport{RoundTripper: httpClient.Transport, address: "t1"}
	client := nativeWatchClient(t, server)
	payload := &genwatch.ClaimWakePayload{Agent: worker, ThreadID: codexChild, WaitSec: 1}
	_, err := client.ClaimWake()(t.Context(), payload)
	var refused *goa.ServiceError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "invalid_caller", refused.Name)
	_, matched, err := bindings.OwnerIdentity(t.Context(), "t1", swarm, worker)
	require.NoError(t, err)
	assert.False(t, matched)

	lead.send("@"+worker, "For the registered thread.", 0)
	payload.ThreadID = codexRoot
	result, err := client.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	require.True(t, result.(*genwatch.ClaimWakeResult).Granted)
	bound := c.newAgent(1, swarm, worker)
	assert.Contains(t, codexCall(t, bound, codexRoot, "read", nil, false), "For the registered thread.")
}

// TestNativeWakeRechecksCallerAncestry proves that a managed watch may use its
// process lifetime in place of an absent header but cannot ignore a supplied
// header or claim work after losing its relationship to the owner.
func TestNativeWakeRechecksCallerAncestry(t *testing.T) {
	const swarm, worker = "native-wake-process", "worker"
	const refusal = "resume the owning Codex conversation or join with a different Chorus handle"
	const retry = "rerun the same command in this Codex conversation with tty omitted or set to false"
	const outside = "codex --no-daemon resume " + codexRoot
	owner := "11:" + strings.Repeat("1", 64)
	caller := "22:" + strings.Repeat("2", 64)
	otherCaller := "33:" + strings.Repeat("3", 64)
	ttyCaller := "44:" + strings.Repeat("4", 64)
	term := testAgentTerminal("t1", 11)
	term.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": worker, hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{"t1": term}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return strings.Repeat("1", 64)
	})
	var owns atomic.Bool
	owns.Store(true)
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithTerminalBindings(bindings),
		chorus.WithWatchProcessMatcher(func(process, terminal string) chorus.WatchProcessMatch {
			if !owns.Load() || terminal != owner {
				return chorus.WatchProcessOutsideOwner
			}
			switch process {
			case caller:
				return chorus.WatchProcessMatched
			case ttyCaller:
				return chorus.WatchProcessDifferentTerminal
			default:
				return chorus.WatchProcessOutsideOwner
			}
		}),
	})
	server := c.replicas[0].httpServer
	httpClient := server.Client()
	transport := httpClient.Transport
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(0, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}
	require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")
	client := nativeWatchClient(t, server)
	payload := &genwatch.ClaimWakePayload{
		Agent: worker, ThreadID: codexRoot, ProcessLifetime: &caller, WaitSec: 5,
	}
	for _, test := range []struct{ address, message string }{{"t2", outside}, {"", refusal}} {
		httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: test.address}
		_, err := client.ClaimWake()(t.Context(), payload)
		var refused *goa.ServiceError
		require.ErrorAs(t, err, &refused)
		assert.Equal(t, "invalid_caller", refused.Name)
		assert.Contains(t, refused.Message, test.message)
		if test.address == "t2" {
			assert.NotContains(t, refused.Message, retry)
		}
	}

	// An inherited terminal header must not bypass ancestry verification for a
	// detached command runner or a nested controlling terminal.
	httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}
	payload.ProcessLifetime = &otherCaller
	_, err := client.ClaimWake()(t.Context(), payload)
	require.ErrorContains(t, err, outside)
	assert.NotContains(t, err.Error(), retry)
	payload.ProcessLifetime = &ttyCaller
	_, err = client.ClaimWake()(t.Context(), payload)
	require.ErrorContains(t, err, retry)
	assert.NotContains(t, err.Error(), outside)

	body := `{"agent":"worker","thread_id":"` + codexRoot + `","wait_sec":1}`
	req := httptest.NewRequest(http.MethodPost, "http://localhost"+genwatchclient.ClaimWakeWatchPath(), strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:9876"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Add("Chorus-Watch-Process", caller)
	req.Header.Add("Chorus-Watch-Process", otherCaller)
	response := httptest.NewRecorder()
	chorus.NewHTTPHandler(c.replicas[0].svc).ServeHTTP(response, req)
	require.Equal(t, http.StatusConflict, response.Code)
	require.Contains(t, response.Body.String(), refusal)

	// Without a terminal header, separate-TTY and outside-owner failures must
	// each report their matching recovery advice.
	httpClient.Transport = transport
	payload.ProcessLifetime = &ttyCaller
	_, err = client.ClaimWake()(t.Context(), payload)
	require.ErrorContains(t, err, retry)
	assert.NotContains(t, err.Error(), refusal)
	assert.NotContains(t, err.Error(), outside)

	payload.ProcessLifetime = &otherCaller
	_, err = client.ClaimWake()(t.Context(), payload)
	require.ErrorContains(t, err, outside)
	assert.NotContains(t, err.Error(), retry)
	assert.NotContains(t, err.Error(), refusal)
	payload.ProcessLifetime = &caller

	// Change process ancestry after registration but before submitting work.
	claimDone := make(chan error, 1)
	go func() {
		_, err := client.ClaimWake()(t.Context(), payload)
		claimDone <- err
	}()
	watchKey := "chorus:" + swarm + ":watch:" + worker
	require.Eventually(t, func() bool {
		return c.rdb.HGet(t.Context(), watchKey, "owner").Val() != ""
	}, 3*time.Second, 10*time.Millisecond)
	owns.Store(false)
	lead.send("@"+worker, "Unread after the caller changed parents.", 0)
	select {
	case err := <-claimDone:
		require.ErrorContains(t, err, refusal)
	case <-time.After(6 * time.Second):
		t.Fatal("watch did not refuse the changed caller")
	}

	// The failed grant must not reserve the saved message.
	owns.Store(true)
	result, err := client.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.True(t, result.(*genwatch.ClaimWakeResult).Granted)
	httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t1"}
	assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "Unread after the caller changed parents.")
}

// TestNativeWakeAfterHerdrRecovers checks what the same conversation can do
// when the first Join had no process proof and Herdr later verifies its owner.
func TestNativeWakeAfterHerdrRecovers(t *testing.T) {
	t.Run("no proof at join", func(t *testing.T) {
		verifyNativeWakeAfterHerdrRecovers(t, false, false)
	})
	t.Run("same-session join", func(t *testing.T) {
		verifyNativeWakeAfterHerdrRecovers(t, true, false)
	})
	t.Run("replacement at the original address", func(t *testing.T) {
		verifyNativeWakeAfterHerdrRecovers(t, false, true)
	})
}

// TestNativeWakeRetainsProofFromJoin checks that a successful Herdr claim
// suffices even when a second terminal lookup would fail during that Join.
func TestNativeWakeRetainsProofFromJoin(t *testing.T) {
	t.Run("new binding", func(t *testing.T) { verifyWakeRetainsProofFromJoin(t, false) })
	t.Run("PID-only binding", func(t *testing.T) { verifyWakeRetainsProofFromJoin(t, true) })
}

// verifyWakeRetainsProofFromJoin makes Herdr unavailable after the claim writes
// either a new binding or the missing process start for an existing PID.
func verifyWakeRetainsProofFromJoin(t *testing.T, bound bool) {
	t.Helper()
	const swarm, worker, terminal = "native-wake-join-proof", "worker", "t1"
	const pid = 11
	start := strings.Repeat("1", 64)
	owner := strconv.Itoa(pid) + ":" + start
	caller := "22:" + strings.Repeat("2", 64)
	term := testAgentTerminal(terminal, pid)
	term.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": worker, hcdriver.AssignedIdentityLabel: "true",
	}
	if bound {
		term.Labels["chorus.bound"] = strconv.Itoa(pid) + ":assigned"
	}
	inventory := &terminalProofAfterClaim{&terminalInventory{
		records: map[string]hcdriver.Terminal{terminal: term},
	}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return start
	})
	cluster := newTestCluster(t, 2, []chorus.Option{
		chorus.WithTerminalBindings(bindings),
		chorus.WithWatchProcessMatcher(func(process, bound string) chorus.WatchProcessMatch {
			if process == caller && bound == owner {
				return chorus.WatchProcessMatched
			}
			return chorus.WatchProcessOutsideOwner
		}),
	})
	lead := cluster.newAgent(0, swarm, "lead")
	agent := cluster.newAgent(1, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	server := cluster.replicas[1].httpServer
	httpClient := server.Client()
	transport := httpClient.Transport
	httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: terminal}
	require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")

	inventory.mu.Lock()
	lookupUnavailable := inventory.unavailable
	inventory.unavailable = false
	inventory.mu.Unlock()
	require.True(t, lookupUnavailable, "the claim must have written the process labels")
	httpClient.Transport = transport
	lead.send("@"+worker, "Work after the turn ends.", 0)
	result, err := nativeWatchClient(t, server).ClaimWake()(t.Context(), &genwatch.ClaimWakePayload{
		Agent: worker, ThreadID: codexRoot, ProcessLifetime: &caller, WaitSec: 1,
	})
	require.NoError(t, err)
	require.True(t, result.(*genwatch.ClaimWakeResult).Granted)
}

// verifyNativeWakeAfterHerdrRecovers drives the real wake route after normal
// work, with an optional verified Join or replacement at the original address.
func verifyNativeWakeAfterHerdrRecovers(t *testing.T, rejoin, replaced bool) {
	t.Helper()
	const swarm, worker, channel = "native-wake-herdr-recovery", "worker", "#work"
	const terminal, pid = "t1", 11
	start := strings.Repeat("1", 64)
	owner := strconv.Itoa(pid) + ":" + start
	caller := "22:" + strings.Repeat("2", 64)
	term := testAgentTerminal(terminal, pid)
	term.Labels = map[string]string{
		"chorus.swarm": swarm, "chorus.handle": worker, hcdriver.AssignedIdentityLabel: "true",
	}
	inventory := &terminalInventory{
		records:     map[string]hcdriver.Terminal{terminal: term},
		unavailable: true,
	}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return start
	})
	cluster := newTestCluster(t, 2, []chorus.Option{
		chorus.WithTerminalBindings(bindings),
		chorus.WithWatchProcessMatcher(func(process, bound string) chorus.WatchProcessMatch {
			if process == caller && bound == owner {
				return chorus.WatchProcessMatched
			}
			return chorus.WatchProcessOutsideOwner
		}),
	})
	lead := cluster.newAgent(0, swarm, "lead")
	agent := cluster.newAgent(1, swarm, worker)
	join := map[string]any{"channels": []string{channel}}
	lead.call("join", join)
	server := cluster.replicas[1].httpServer
	httpClient := server.Client()
	transport := httpClient.Transport
	httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: terminal}
	require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")

	// Normal work can bind a program after the initial failure.
	inventory.mu.Lock()
	if replaced {
		replacementPID := pid + 1
		term.PID = &replacementPID
		term.Foreground.PID = replacementPID
		inventory.records[terminal] = term
		owner = strconv.Itoa(replacementPID) + ":" + start
	}
	inventory.unavailable = false
	inventory.mu.Unlock()
	lead.send("@"+worker, "Work after Herdr recovers.", 0)
	require.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "Work after Herdr recovers.")
	actualOwner, matched, err := bindings.OwnerIdentity(t.Context(), terminal, swarm, worker)
	require.NoError(t, err)
	require.True(t, matched)
	require.Equal(t, owner, actualOwner)
	if rejoin {
		require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")
	}

	// The background command has process proof and no terminal address header.
	httpClient.Transport = transport
	lead.send("@"+worker, "Work after the turn ends.", 0)
	client := nativeWatchClient(t, server)
	payload := &genwatch.ClaimWakePayload{
		Agent: worker, ThreadID: codexRoot, ProcessLifetime: &caller, WaitSec: 1,
	}
	result, err := client.ClaimWake()(t.Context(), payload)
	if !rejoin {
		require.ErrorContains(t, err,
			"Join again from the same Codex conversation on the original Herdr terminal")
		var refused *goa.ServiceError
		require.ErrorAs(t, err, &refused)
		assert.Equal(t, "invalid_caller", refused.Name)
		assert.False(t, refused.Temporary)
		assert.Contains(t, err.Error(), "keep this turn active on one plain watch")
		assert.NotContains(t, err.Error(), "tty omitted or set to false")
		httpClient.Transport = claimedTerminalTransport{RoundTripper: transport, address: "t2"}
		_, err = client.ClaimWake()(t.Context(), payload)
		require.ErrorContains(t, err, "codex --no-daemon resume "+codexRoot)
		assert.NotContains(t, err.Error(), "tty omitted or set to false")
		assert.NotContains(t, err.Error(), "Join again")
		return
	}
	require.NoError(t, err)
	require.True(t, result.(*genwatch.ClaimWakeResult).Granted)
}

// TestNativeWakeRefusesDetachedRunnerWhenAdoptingTerminal checks the two-claim
// handoff when Join carried no terminal header and the watch supplies one. A
// detached or nested-TTY watch must fail on the very first claim before any
// labels are written, while a matching descendant succeeds across both claims.
func TestNativeWakeRefusesDetachedRunnerWhenAdoptingTerminal(t *testing.T) {
	const swarm, worker, terminal = "native-wake-adopt-terminal", "worker", "t1"
	const retry = "rerun the same command in this Codex conversation with tty omitted or set to false"
	const outside = "codex --no-daemon resume " + codexRoot
	start := strings.Repeat("1", 64)
	owner := "11:" + start
	caller := "22:" + strings.Repeat("2", 64)
	otherCaller := "33:" + strings.Repeat("3", 64)
	ttyCaller := "44:" + strings.Repeat("4", 64)
	inventory := &terminalInventory{records: map[string]hcdriver.Terminal{terminal: testAgentTerminal(terminal, 11)}}
	bindings := hcdriver.NewBindings(inventory, "zsh", func(int) bool { return true }, func(int) string {
		return start
	})
	c := newTestCluster(t, 1, []chorus.Option{
		chorus.WithTerminalBindings(bindings),
		chorus.WithWatchProcessMatcher(func(process, bound string) chorus.WatchProcessMatch {
			if bound != owner {
				return chorus.WatchProcessOutsideOwner
			}
			switch process {
			case caller:
				return chorus.WatchProcessMatched
			case ttyCaller:
				return chorus.WatchProcessDifferentTerminal
			default:
				return chorus.WatchProcessOutsideOwner
			}
		}),
	})
	lead := c.newAgent(0, swarm, "lead")
	agent := c.newAgent(0, swarm, worker)
	join := map[string]any{"channels": []string{"#work"}}
	lead.call("join", join)
	// Join without Chorus-Terminal so origin.Terminal starts empty.
	require.Contains(t, codexCall(t, agent, codexRoot, "join", join, false), "joined #work")

	server := c.replicas[0].httpServer
	httpClient := server.Client()
	httpClient.Transport = claimedTerminalTransport{RoundTripper: httpClient.Transport, address: terminal}
	client := nativeWatchClient(t, server)

	for _, tc := range []struct {
		name, process, want, forbid string
	}{
		{name: "detached runner", process: otherCaller, want: outside, forbid: retry},
		{name: "separate controlling terminal", process: ttyCaller, want: retry, forbid: outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.process
			_, err := client.ClaimWake()(t.Context(), &genwatch.ClaimWakePayload{
				Agent: worker, ThreadID: codexRoot, ProcessLifetime: &p, WaitSec: 1,
			})
			var refused *goa.ServiceError
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, "invalid_caller", refused.Name)
			assert.Contains(t, refused.Message, tc.want)
			assert.NotContains(t, refused.Message, tc.forbid)
			_, matched, err := bindings.OwnerIdentity(t.Context(), terminal, swarm, worker)
			require.NoError(t, err)
			assert.False(t, matched, "refused terminal adoption must not label the pane")
			inventory.mu.Lock()
			assert.Empty(t, inventory.records[terminal].Labels["chorus.handle"])
			inventory.mu.Unlock()
		})
	}

	// A matching descendant succeeds on claim 1 (adopting the pane) and on claim 2.
	payload := &genwatch.ClaimWakePayload{
		Agent: worker, ThreadID: codexRoot, ProcessLifetime: &caller, WaitSec: 1,
	}
	first, err := client.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.False(t, first.(*genwatch.ClaimWakeResult).Granted)
	lead.send("@"+worker, "Accepted on claim 2.", 0)
	second, err := client.ClaimWake()(t.Context(), payload)
	require.NoError(t, err)
	assert.True(t, second.(*genwatch.ClaimWakeResult).Granted)
	assert.Contains(t, codexCall(t, agent, codexRoot, "read", nil, false), "Accepted on claim 2.")
}

// SetLabels leaves the test with a saved binding but no follow-up Herdr read.
func (f *terminalProofAfterClaim) SetLabels(ctx context.Context, address string, labels map[string]string) error {
	if err := f.terminalInventory.SetLabels(ctx, address, labels); err != nil {
		return err
	}
	f.mu.Lock()
	f.unavailable = true
	f.mu.Unlock()
	return nil
}

// Terminal returns one simulated Herdr deadline, then resumes real fixture lookups.
func (f *transientTerminalLookup) Terminal(ctx context.Context, address string) (hcdriver.Terminal, bool, error) {
	if f.lookupsBeforeTimeout.Add(-1) == 0 {
		return hcdriver.Terminal{}, false, context.DeadlineExceeded
	}
	return f.terminalInventory.Terminal(ctx, address)
}

// nativeWatchClient uses the watch endpoint on a replica of the test service.
func nativeWatchClient(t *testing.T, server *httptest.Server) *genwatchclient.Client {
	t.Helper()
	address, err := url.Parse(server.URL)
	require.NoError(t, err)
	return genwatchclient.NewClient(address.Scheme, address.Host, server.Client(), goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
}
