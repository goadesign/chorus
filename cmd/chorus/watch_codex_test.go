// This file checks that only a native grant can start the local queue command.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCodexWatchQueuesOneFixedCueAfterGrant exercises the CLI and generated
// HTTP client with a fake Codex executable.
func TestCodexWatchQueuesOneFixedCueAfterGrant(t *testing.T) {
	type reply struct {
		status  int
		caller  string
		granted bool
		drop    bool
	}
	quiet := reply{status: http.StatusOK}
	grant := reply{status: http.StatusOK, granted: true}
	ownerUnavailable := reply{status: http.StatusConflict, caller: "watch_owner_unavailable"}
	daemonUnavailable := reply{status: http.StatusServiceUnavailable}
	for _, tc := range []struct {
		name            string
		terminal        string
		replies         []reply
		queueExit       string
		boundedWait     bool
		repeatLast      bool
		reconnectWindow time.Duration
		wantQueue       bool
		wantArmed       bool
		wantError       string
	}{
		{name: "granted", replies: []reply{quiet, grant}, queueExit: "0", wantQueue: true, wantArmed: true},
		{name: "granted immediately", replies: []reply{grant}, queueExit: "0", wantQueue: true},
		{
			name: "lost grant stays quiet until later work", replies: []reply{{drop: true}, quiet, grant},
			queueExit: "0", wantQueue: true, wantArmed: true,
		},
		{
			name: "daemon restart and elapsed lease",
			replies: []reply{
				{status: http.StatusServiceUnavailable},
				{status: http.StatusConflict, caller: "watch_lease_lost"},
				grant,
			},
			queueExit: "0", wantQueue: true,
		},
		{
			name:            "recover owner after the daemon reconnect window",
			replies:         []reply{ownerUnavailable, ownerUnavailable, grant},
			reconnectWindow: 100 * time.Millisecond,
			queueExit:       "0", wantQueue: true,
		},
		{
			name:            "owner still unverified at watch deadline",
			replies:         []reply{ownerUnavailable},
			reconnectWindow: 500 * time.Millisecond,
			queueExit:       "0",
			repeatLast:      true,
		},
		{
			name:            "an ownership timeout ends the preceding daemon outage",
			replies:         []reply{daemonUnavailable, ownerUnavailable, daemonUnavailable, grant},
			queueExit:       "0",
			reconnectWindow: 500 * time.Millisecond,
			wantQueue:       true,
		},
		{
			name: "daemon fault", replies: []reply{{status: http.StatusInternalServerError}},
			queueExit: "0", wantError: "Use Chorus read",
		},
		{
			name:      "thread or registration refused",
			terminal:  "t1",
			replies:   []reply{ownerUnavailable, {status: http.StatusConflict, caller: "invalid_caller"}},
			queueExit: "0", wantError: "watch claim failed",
		},
		{
			name: "old daemon", replies: []reply{{status: http.StatusNotFound}},
			queueExit: "0", wantError: "requires a matching Chorus server version",
		},
		{
			name: "queue fails after grant", replies: []reply{quiet, grant},
			queueExit: "1", wantQueue: true, wantArmed: true, wantError: "queue acceptance could not be confirmed",
		},
		{name: "watch deadline", replies: []reply{quiet}, queueExit: "0", boundedWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := t.TempDir()
			queueLog := filepath.Join(fixture, "attempts")
			// Record each argument on its own line without running Codex.
			stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$QUEUE_TEST_LOG\"\nexit " + tc.queueExit + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(fixture, "codex"), []byte(stub), 0o700))
			t.Setenv("PATH", fixture)
			t.Setenv("QUEUE_TEST_LOG", queueLog)
			const thread = "18b6e467-893b-4e5b-ae6a-bfd2798e5153"
			t.Setenv("CODEX_THREAD_ID", thread)
			t.Setenv(terminalIDEnv, tc.terminal)
			lifetime := processLifetime(os.Getpid())

			var claims atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, genwatchclient.ClaimWakeWatchPath(), r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, tc.terminal, r.Header.Get(chorus.TerminalHeader))
				assert.Equal(t, lifetime, r.Header.Get("Chorus-Watch-Process"))
				var payload genwatchclient.ClaimWakeRequestBody
				if err := json.NewDecoder(r.Body).Decode(&payload); !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "api", payload.Agent)
				assert.Equal(t, thread, payload.ThreadID)
				attempt := claims.Add(1)
				if attempt == 1 {
					assert.Equal(t, 1, payload.WaitSec, "initial claim must probe briefly before reporting armed")
				} else {
					assert.GreaterOrEqual(t, payload.WaitSec, 1)
					assert.LessOrEqual(t, payload.WaitSec, 3)
				}
				if assert.NotNil(t, payload.From) {
					assert.Equal(t, "#build", *payload.From)
				}
				if !tc.repeatLast && !assert.LessOrEqual(t, int(attempt), len(tc.replies)) {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if tc.boundedWait {
					// The real watch decoder reads through EOF before waiting,
					// so the HTTP server can observe a client disconnect.
					_, err := io.Copy(io.Discard, r.Body)
					if !assert.NoError(t, err) {
						return
					}
					// Simulate a connected daemon that never returns a grant.
					<-r.Context().Done()
					return
				}
				next := tc.replies[min(int(attempt), len(tc.replies))-1]
				if next.drop {
					// The server has handled the claim, but its reply is lost.
					conn, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						assert.NoError(t, conn.Close())
					}
					return
				}
				if next.status == http.StatusServiceUnavailable && next.caller == "" {
					http.Error(w, "daemon restarting", next.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if next.caller != "" {
					w.Header().Set("goa-error", next.caller)
				}
				w.WriteHeader(next.status)
				switch {
				case next.status == http.StatusOK:
					_, err := fmt.Fprintf(w, `{"granted":%t}`, next.granted)
					assert.NoError(t, err)
				case next.caller != "":
					_, err := fmt.Fprintf(
						w,
						`{"name":%q,"id":"fixture","message":"watch claim failed","temporary":%t,"timeout":false,"fault":false}`,
						next.caller, next.caller == "watch_lease_lost" || next.caller == "watch_owner_unavailable",
					)
					assert.NoError(t, err)
				}
			}))
			t.Cleanup(server.Close)

			var output bytes.Buffer
			wait := "3s"
			if tc.boundedWait {
				wait = "1s"
			}
			if tc.repeatLast {
				wait = "2s"
			}
			if tc.reconnectWindow > 0 {
				previous := watchReconnectWindow
				watchReconnectWindow = tc.reconnectWindow
				t.Cleanup(func() { watchReconnectWindow = previous })
			}
			start := time.Now()
			err := runWatch(
				[]string{"-codex", "-addr", server.Listener.Addr().String(), "-from", "#build", "-wait", wait, "api"},
				&output,
			)
			switch {
			case tc.repeatLast:
				assert.GreaterOrEqual(t, time.Since(start), 2*time.Second)
				assert.Less(t, time.Since(start), 3*time.Second)
				require.NoError(t, err)
				assert.Contains(t, output.String(), "No notification queued")
			case tc.boundedWait:
				require.NoError(t, err)
				assert.Contains(t, output.String(), "No notification queued")
				assert.Less(t, time.Since(start), 3*time.Second)
			case tc.wantError == "":
				require.NoError(t, err)
				assert.Contains(t, output.String(), "Codex accepted a Chorus notification")
			default:
				require.ErrorContains(t, err, tc.wantError)
				if tc.replies[len(tc.replies)-1].caller == "invalid_caller" {
					assert.NotContains(t, err.Error(), "Use Chorus read")
				}
			}
			const armedLine = "Idle wake armed for @api. You can end this turn."
			if tc.wantArmed {
				assert.Contains(t, output.String(), armedLine)
			} else {
				assert.NotContains(t, output.String(), armedLine)
			}
			if tc.repeatLast {
				assert.Greater(t, claims.Load(), int32(1))
			} else {
				assert.Equal(t, int32(len(tc.replies)), claims.Load())
			}
			content, err := os.ReadFile(queueLog)
			if tc.wantQueue {
				require.NoError(t, err)
				want := "queue\n--thread\n" + thread + "\n--message\n" +
					"[Chorus notification] Check your unread messages with Chorus read.\n"
				assert.Equal(t, want, string(content))
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist, "unexpected queue attempt: %s", content)
			}
		})
	}
}

// TestCodexWatchRequiresBlockingDirectedWait keeps text-only options out of an
// idle handoff that can start a Codex turn.
func TestCodexWatchRequiresBlockingDirectedWait(t *testing.T) {
	for _, option := range []string{"-wait=0", "-mentions=false", "-limit=10"} {
		t.Run(option, func(t *testing.T) {
			err := runWatch([]string{"-codex", "-addr", "127.0.0.1:1", option, "api"}, &bytes.Buffer{})
			assert.ErrorContains(t, err, "requires a positive -wait")
		})
	}
}

// TestCodexWatchRequiresCanonicalRuntimeThread rejects unusable local identity
// before asking Chorus for a wake.
func TestCodexWatchRequiresCanonicalRuntimeThread(t *testing.T) {
	for _, thread := range []string{
		"",
		"18B6E467-893B-4E5B-AE6A-BFD2798E5153",
		"00000000-0000-0000-0000-000000000000",
		"reply-thread-name",
	} {
		t.Run(thread, func(t *testing.T) {
			t.Setenv("CODEX_THREAD_ID", thread)
			err := runWatch([]string{"-codex", "-addr", "127.0.0.1:1", "api"}, &bytes.Buffer{})
			assert.ErrorContains(t, err, "requires a valid CODEX_THREAD_ID")
		})
	}
}
