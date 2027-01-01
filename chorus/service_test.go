// This file exercises generated MCP routes and tool results through agent sessions.
package chorus_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	"github.com/redis/go-redis/v9"
)

// TestMCPProtocolAndValidationFlows verifies the GET /healthz probe, MCP
// discovery and tool schemas at POST /mcp, default swarm resolution, Origin
// header enforcement, and boundary input validation.
func TestMCPProtocolAndValidationFlows(t *testing.T) {
	c := newTestCluster(t, 1, nil, "https://allowed.example.com")
	replica := c.replicas[0]
	ctx := context.Background()

	// 1. Verify GET /healthz liveness probe and X-Chorus-Version header.
	healthResp, err := replica.httpServer.Client().Get(replica.httpServer.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /healthz, got %d", healthResp.StatusCode)
	}
	if gotVer := healthResp.Header.Get("X-Chorus-Version"); gotVer != genmcpchorus.APIVersion {
		t.Fatalf("expected X-Chorus-Version %q from /healthz, got %q", genmcpchorus.APIVersion, gotVer)
	}

	// 2. Verify server/discover and tools/list schemas via generated MCP client.
	discoverAny, err := replica.mcpClient.ServerDiscover()(ctx, &genmcpchorus.DiscoverPayload{})
	if err != nil {
		t.Fatalf("ServerDiscover failed: %v", err)
	}
	discoverRes := discoverAny.(*genmcpchorus.DiscoverResult)
	if discoverRes.Capabilities == nil || discoverRes.Capabilities.Tools == nil {
		t.Fatalf("expected tools capability in ServerDiscover, got %+v", discoverRes)
	}

	lead := c.newAgent(0, "", "lead")
	wantTools := []string{"swarm_directory", "who", "join", "leave", "send", "read", "complete_channel_close"}
	if len(lead.schemas) != len(wantTools) {
		t.Fatalf("expected %d tools, got %d", len(wantTools), len(lead.schemas))
	}
	for _, name := range wantTools {
		props, ok := lead.schemas[name]
		if !ok {
			t.Fatalf("missing tool %q in tools/list", name)
		}
		unnamed := name == "swarm_directory"
		if _, hasAgent := props["agent"]; hasAgent == unnamed {
			t.Fatalf("tool %q has unexpected 'agent' property in InputSchema: %v", name, hasAgent)
		}
		_, hasSwarm := props["swarm"]
		if name == "who" || name == "join" || unnamed {
			if !hasSwarm {
				t.Fatalf("tool %q missing 'swarm' property in InputSchema", name)
			}
		} else if hasSwarm {
			t.Fatalf("tool %q must not expose 'swarm' property in InputSchema", name)
		}
	}
	for _, name := range []string{"read", "send"} {
		wait, ok := lead.schemas[name]["wait_sec"].(map[string]any)
		if !ok {
			t.Fatalf("tool %q missing 'wait_sec' property in InputSchema", name)
		}
		desc, _ := wait["description"].(string)
		if !strings.Contains(desc, "Use 0 while a watch is running.") {
			t.Errorf("tool %q wait_sec should explain how to read without blocking the active watcher, got %q", name, desc)
		}
	}
	whoModelDesc, _ := lead.schemas["who"]["model"].(map[string]any)["description"].(string)
	joinModelDesc, _ := lead.schemas["join"]["model"].(map[string]any)["description"].(string)
	if whoModelDesc == "" || whoModelDesc != joinModelDesc {
		t.Fatalf("expected identical non-empty model description on who and join, got %q vs %q", whoModelDesc, joinModelDesc)
	}
	if !strings.Contains(whoModelDesc, "per the chorus skill") || !strings.Contains(whoModelDesc, "'GPT-6'") {
		t.Fatalf("expected model description to reference chorus skill and forbid bare 'GPT-6', got %q", whoModelDesc)
	}

	// Verify who registers @lead in the specified swarm.
	defaultWho := lead.call("who", map[string]any{
		"role": "Default Swarm Lead",
	})
	if !strings.Contains(defaultWho, "@lead (Default Swarm Lead)\n") {
		t.Fatalf("expected default swarm who output to contain @lead, got:\n%s", defaultWho)
	}

	// 3. Verify legacy MCP 2025-11-25 initialize & ping compatibility at POST /mcp.
	initResp := postRawJSONRPC(t, replica.httpServer.URL+"/mcp", "", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-llm-host", "version": "1.0.0"},
		},
	})
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for legacy initialize, got %d", initResp.StatusCode)
	}
	_ = initResp.Body.Close()

	pingResp := postRawJSONRPC(t, replica.httpServer.URL+"/mcp", "", "2025-11-25", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if pingResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for legacy ping, got %d", pingResp.StatusCode)
	}
	_ = pingResp.Body.Close()

	// 4. Verify HTTP Origin guard (allowed origin vs disallowed origin) and HTTP method guard.
	allowedResp := postRawJSONRPC(t, replica.httpServer.URL+"/mcp", "https://allowed.example.com", "2025-11-25", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "ping",
	})
	if allowedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected allowed Origin to return 200, got %d", allowedResp.StatusCode)
	}
	_ = allowedResp.Body.Close()

	forbiddenResp := postRawJSONRPC(t, replica.httpServer.URL+"/mcp", "https://evil.example.com", "2025-11-25", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "ping",
	})
	if forbiddenResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected disallowed Origin to return 403 Forbidden, got %d", forbiddenResp.StatusCode)
	}
	_ = forbiddenResp.Body.Close()

	getReq, err := http.NewRequest(http.MethodGet, replica.httpServer.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}
	getResp, err := replica.httpServer.Client().Do(getReq)
	if err != nil {
		t.Fatalf("do GET request: %v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected GET on MCP endpoint to return 405 Method Not Allowed, got %d", getResp.StatusCode)
	}

	// 5. Verify input validation errors on malformed tool arguments.
	lead.callExpectingError("join", map[string]any{
		"channels": []string{"missing_hash_prefix"},
	})
	lead.callExpectingError("send", map[string]any{
		"to":   "neither_channel_nor_agent",
		"text": "hello",
	})
	lead.callExpectingError("send", map[string]any{
		"to":   "@api",
		"text": "cannot pin a direct message",
		"pin":  true,
	})
	lead.callExpectingError("send", map[string]any{
		"to":   "#auth",
		"text": strings.Repeat("🚀", 16001),
	})
	lead.callExpectingError("read", map[string]any{
		"from": "@dm_not_allowed_in_from",
	})
	lead.callExpectingError("read", map[string]any{
		"wait_sec": 601,
	})
	lead.callExpectingError("read", map[string]any{
		"limit": 0,
	})
	lead.callExpectingError("who", map[string]any{
		"agent": "@invalid-agent-handle",
	})
	lead.callExpectingError("who", map[string]any{
		"swarm": "invalid/swarm",
	})

	// 6. Verify identity, channel membership, and single-active-watch enforcement.
	lead.call("join", map[string]any{
		"channels": []string{"#auth"},
	})
	atCap := strings.Repeat("🚀", 15999) + "x"
	lead.call("send", map[string]any{
		"to":   "@lead",
		"text": atCap,
	})
	if got := lead.call("read", map[string]any{"wait_sec": 0}); got != "none" {
		t.Fatalf("expected self-DM cursor to advance, got %q", got)
	}
	observer := c.newAgent(0, "", "observer")
	observer.call("join", map[string]any{"channels": []string{"#auth"}})
	lead.call("send", map[string]any{
		"to":   "@observer",
		"text": atCap,
	})
	if got := observer.call("read", map[string]any{"wait_sec": 0}); !strings.HasSuffix(got, ": "+atCap) {
		t.Fatalf("expected 16000-character multibyte message to round-trip intact, got len=%d", len(got))
	}
	observer.call("leave", map[string]any{"channels": []string{"#auth"}})
	// The members that stay are told that @observer left.
	if got := lead.call("read", map[string]any{}); got != "#auth#1 ! observer left #auth" {
		t.Fatalf("expected the line announcing that @observer left, got %q", got)
	}
	ghost := c.newAgent(0, "", "ghost")
	ghost.callExpectingError("read", map[string]any{})
	ghost.callExpectingError("send", map[string]any{
		"to":   "@lead",
		"text": "unregistered dm",
	})
	ghost.callExpectingError("leave", map[string]any{
		"channels": []string{"#auth"},
	})
	lead.callExpectingError("send", map[string]any{
		"to":   "#unjoined",
		"text": "must join channel before sending",
	})
	lead.callExpectingError("read", map[string]any{
		"from": "#unjoined",
	})

	// A legacy blocking read keeps the exclusive wait slot and can receive
	// messages. It does not count as an armed CLI watcher.
	watchStarted := make(chan struct{})
	watchDone := make(chan string, 1)
	go func() {
		close(watchStarted)
		watchDone <- lead.call("read", map[string]any{
			"wait_sec": 2,
		})
	}()
	<-watchStarted
	time.Sleep(40 * time.Millisecond)

	lead.callExpectingError("read", map[string]any{
		"wait_sec": 5,
	})
	if got := lead.call("read", map[string]any{"wait_sec": 0}); got != "none" {
		t.Fatalf("expected non-blocking read during active watch to return 'none', got %q", got)
	}
	activeSendRaw := lead.call("send", map[string]any{
		"to":   "#auth",
		"text": "posting while my watch is active",
	})
	if !strings.Contains(activeSendRaw, "Run `chorus watch lead` as a background command") {
		t.Fatalf("expected the CLI hint during a blocking MCP read, got:\n%s", activeSendRaw)
	}

	peer := c.newAgent(0, "", "peer")
	peer.call("join", map[string]any{
		"channels": []string{"#auth"},
	})
	peer.send("#auth", "wake @lead from active watch", 0)
	if got := <-watchDone; !strings.Contains(got, "wake @lead from active watch") {
		t.Fatalf("expected active watch to wake on peer message, got %q", got)
	}

	unarmedSendRaw := lead.call("send", map[string]any{
		"to":   "#auth",
		"text": "posting after watch exited without re-arming",
	})
	if !strings.Contains(unarmedSendRaw, "Run `chorus watch lead` as a background command") {
		t.Fatalf("expected send without active watch to include re-arm hint, got:\n%s", unarmedSendRaw)
	}

	// Verify send with wait_sec > 0 blocks until a peer replies and returns the
	// reply in the same send response.
	sendWaitCh := make(chan string, 1)
	go func() {
		sendWaitCh <- lead.call("send", map[string]any{
			"to":       "#auth",
			"text":     "@peer ready for review?",
			"wait_sec": 3,
		})
	}()
	time.Sleep(60 * time.Millisecond)
	peer.send("#auth", "@lead LGTM!", 0)
	if got := <-sendWaitCh; !strings.Contains(got, "--- unread ---\n#auth#") || !strings.Contains(got, "@peer: @lead LGTM!") {
		t.Fatalf("expected send(wait_sec=3) to return peer reply under --- unread ---, got:\n%s", got)
	}
}

// TestHealthzAndPing verifies that Service.Ping and GET /healthz report 200 OK
// when Redis is healthy and 503 Service Unavailable when the service is closed
// or its Redis connection is lost, and that New refuses to build a service
// while Redis is unreachable, since it reads Redis before it serves.
func TestHealthzAndPing(t *testing.T) {
	// 1. Healthy service backed by shared test Redis.
	rdb := redis.NewClient(&redis.Options{Addr: sharedRedisAddr})
	defer func() { _ = rdb.Close() }()
	svc, err := chorus.New(rdb)
	if err != nil {
		t.Fatalf("chorus.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	srv := httptest.NewServer(chorus.NewHTTPHandler(svc))
	defer srv.Close()

	if err := svc.Ping(context.Background()); err != nil {
		t.Fatalf("svc.Ping failed on healthy Redis: %v", err)
	}
	resp, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /healthz, got %d", resp.StatusCode)
	}
	if gotVer := resp.Header.Get("X-Chorus-Version"); gotVer != genmcpchorus.APIVersion {
		t.Fatalf("expected X-Chorus-Version %q on /healthz, got %q", genmcpchorus.APIVersion, gotVer)
	}

	// 2. Closed service returns 503.
	_ = svc.Close()
	if err := svc.Ping(context.Background()); err == nil {
		t.Fatal("expected svc.Ping to fail on closed service")
	}
	respClosed, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed on closed service: %v", err)
	}
	_ = respClosed.Body.Close()
	if respClosed.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from /healthz on closed service, got %d", respClosed.StatusCode)
	}

	// 3. A service whose Redis connection is lost after New returns 503.
	lostRDB := redis.NewClient(&redis.Options{Addr: sharedRedisAddr})
	lostSvc, err := chorus.New(lostRDB)
	if err != nil {
		t.Fatalf("chorus.New: %v", err)
	}
	defer func() { _ = lostSvc.Close() }()
	lostSrv := httptest.NewServer(chorus.NewHTTPHandler(lostSvc))
	defer lostSrv.Close()
	if err := lostRDB.Close(); err != nil {
		t.Fatalf("close the service's Redis client: %v", err)
	}
	if err := lostSvc.Ping(context.Background()); err == nil {
		t.Fatal("expected lostSvc.Ping to fail once its Redis connection is lost")
	}
	respLost, err := lostSrv.Client().Get(lostSrv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed after the Redis connection was lost: %v", err)
	}
	_ = respLost.Body.Close()
	if respLost.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from /healthz after the Redis connection was lost, got %d", respLost.StatusCode)
	}

	// 4. New refuses to build a service while Redis is unreachable.
	deadRDB := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = deadRDB.Close() }()
	deadSvc, err := chorus.New(deadRDB)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected chorus.New to fail on unreachable Redis, got %v", err)
	}
	if deadSvc != nil {
		t.Fatal("expected no service from chorus.New on unreachable Redis")
	}
}

// TestEmulatedLLMAgentSwarmWorkflow simulates four LLM agents (@lead, @db,
// @api, and @qa) collaborating across two Chorus server replicas to design,
// implement, and verify a feature using who, join, send, read, and leave.
func TestEmulatedLLMAgentSwarmWorkflow(t *testing.T) {
	// Deploy a 2-replica Chorus cluster sharing Redis to verify cross-replica
	// state replication, distributed semaphore fencing, and cross-node wakeups.
	c := newTestCluster(t, 2, nil)
	swarm := "feature-auth"

	// Four emulated LLM agents connected across the two Chorus replicas:
	// - @lead and @qa connect to replica 0
	// - @db and @api connect to replica 1
	lead := c.newAgent(0, swarm, "lead")
	db := c.newAgent(1, swarm, "db")
	api := c.newAgent(1, swarm, "api")
	qa := c.newAgent(0, swarm, "qa")

	// Turn 1: @lead creates #arch and #release on replica 0 and posts the spec.
	joinLead := lead.call("join", map[string]any{
		"channels": []string{"#arch", "#release"},
		"topic":    "Auth v2 architecture and release gate",
		"role":     "Tech Lead",
	})
	if !strings.Contains(joinLead, "joined #arch (head #0)") || !strings.Contains(joinLead, "joined #release (head #0)") {
		t.Fatalf("unexpected join output for @lead:\n%s", joinLead)
	}

	specSend := lead.send("#arch", "spec: add users.session_version column and /v2/login endpoint", 0)
	if specSend.seq != 1 || len(specSend.unread) != 0 {
		t.Fatalf("expected #arch#1 with 0 unread, got %+v", specSend)
	}

	// Turn 2: @db on replica 1 calls who(), parses the wire directory to discover
	// #arch and @lead, joins #arch, reads the tail message (#arch#1), and replies.
	whoDB := db.call("who", map[string]any{
		"role": "Database Engineer",
	})
	if !strings.Contains(whoDB, "@lead (Tech Lead) [") {
		t.Fatalf("@db on replica 1 did not see @lead from replica 0:\n%s", whoDB)
	}
	if !strings.Contains(whoDB, "#arch [unsub, head #1] - Auth v2 architecture and release gate") {
		t.Fatalf("@db on replica 1 did not see #arch head #1:\n%s", whoDB)
	}

	joinDBLines := parseWireMessages(t, db.call("join", map[string]any{
		"channels": []string{"#arch"},
	}))
	if len(joinDBLines) != 1 || joinDBLines[0].seq != 1 || joinDBLines[0].sender != "lead" {
		t.Fatalf("expected @db join tail to contain #arch#1 from @lead, got %+v", joinDBLines)
	}

	// @db replies to the spec message (#arch#1) it parsed from the join tail.
	dbReply := db.send("#arch", "migration 012 applied: users.session_version added", joinDBLines[0].seq)
	if dbReply.seq != 2 {
		t.Fatalf("expected @db reply to be #arch#2, got #%d", dbReply.seq)
	}

	// Turn 3: @lead on replica 0 sends a DM to @api; in the same turn, @lead
	// automatically receives @db's #arch#2 reply from replica 1!
	leadDMSend := lead.send("@api", "please wire /v2/login now that migration 012 is live", 0)
	if leadDMSend.seq != 1 {
		t.Fatalf("expected @api#1 DM sequence, got #%d", leadDMSend.seq)
	}
	if len(leadDMSend.unread) != 1 || leadDMSend.unread[0].target != "#arch" || leadDMSend.unread[0].seq != 2 || leadDMSend.unread[0].replyTo != 1 {
		t.Fatalf("expected @lead send to piggyback #arch#2↩#1 from @db, got %+v", leadDMSend.unread)
	}

	// Turn 4: @api on replica 1 joins #arch and #release, while @qa on replica 0
	// joins #arch (advancing its watermark to #2) and starts a blocking
	// read(from="#arch", wait_sec=5) waiting for @api's update.
	apiJoin := api.call("join", map[string]any{
		"channels": []string{"#arch", "#release"},
		"role":     "API Engineer",
	})
	apiJoinMsgs := parseWireMessages(t, apiJoin)
	if len(apiJoinMsgs) != 2 || apiJoinMsgs[1].seq != 2 || !strings.Contains(apiJoin, "1 unread. Call read") {
		t.Fatalf("expected @api join to include the #arch tail and one waiting message, got %q", apiJoin)
	}
	apiInbox := parseWireMessages(t, api.call("read", nil))
	if len(apiInbox) != 1 || apiInbox[0].target != "@me" || apiInbox[0].seq != 1 {
		t.Fatalf("expected @api read to deliver @lead's direct message, got %+v", apiInbox)
	}

	qaJoinMsgs := parseWireMessages(t, qa.call("join", map[string]any{
		"channels": []string{"#arch", "#release"},
		"role":     "QA Engineer",
	}))
	if len(qaJoinMsgs) != 2 || qaJoinMsgs[1].seq != 2 {
		t.Fatalf("expected @qa join tail to include #arch#1 and #arch#2, got %+v", qaJoinMsgs)
	}

	qaWakeCh := make(chan []parsedMessage, 1)
	go func() {
		raw := qa.call("read", map[string]any{
			"from":     "#arch",
			"wait_sec": 5,
		})
		qaWakeCh <- parseWireMessages(t, raw)
	}()
	time.Sleep(40 * time.Millisecond)

	// @api posts #arch#3 on replica 1. The send does not redeliver the
	// direct message it received from read.
	apiArchSend := api.send("#arch", "/v2/login handler implemented and ready for QA", apiJoinMsgs[1].seq)
	if apiArchSend.seq != 3 {
		t.Fatalf("expected #arch#3, got #%d", apiArchSend.seq)
	}
	if len(apiArchSend.unread) != 0 {
		t.Fatalf("expected @api send to have no unread messages, got %+v", apiArchSend.unread)
	}

	// @api replies to the direct message from read.
	apiDMReply := api.send("@"+apiInbox[0].sender, "ack, /v2/login is up", apiInbox[0].seq)
	if apiDMReply.seq != 1 || len(apiDMReply.unread) != 0 {
		t.Fatalf("expected @lead#1 with no unread, got %+v", apiDMReply)
	}

	// Verify @qa on replica 0 woke up immediately with only the new delta (#arch#3)
	// after @api published on replica 1.
	select {
	case qaMsgs := <-qaWakeCh:
		if len(qaMsgs) != 1 || qaMsgs[0].seq != 3 || qaMsgs[0].sender != "api" {
			t.Fatalf("expected @qa wakeup to deliver delta #arch#3 from @api, got %+v", qaMsgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("@qa blocking read on replica 0 did not wake up after @api published on replica 1")
	}

	// Turn 5: @lead on replica 0 starts a blocking read(wait_sec=5) across all
	// subscribed channels and DMs. Since @api already sent @lead a DM (#1), @lead
	// immediately drains that DM without blocking!
	leadImmediate := parseWireMessages(t, lead.call("read", map[string]any{
		"wait_sec": 5,
	}))
	if len(leadImmediate) != 2 || leadImmediate[0].target != "@me" || leadImmediate[1].target != "#arch" || leadImmediate[1].seq != 3 {
		t.Fatalf("expected @lead read to return @api's DM and #arch#3, got %+v", leadImmediate)
	}

	// Now @lead is caught up and blocks waiting for @qa's release sign-off.
	leadReleaseCh := make(chan []parsedMessage, 1)
	go func() {
		raw := lead.call("read", map[string]any{
			"wait_sec": 5,
		})
		leadReleaseCh <- parseWireMessages(t, raw)
	}()
	time.Sleep(40 * time.Millisecond)

	// @qa posts sign-off to #release.
	qaReleaseSend := qa.send("#release", "QA suite passed 42/42 checks, ship it", 0)
	if qaReleaseSend.seq != 1 {
		t.Fatalf("expected #release#1, got #%d", qaReleaseSend.seq)
	}

	select {
	case leadMsgs := <-leadReleaseCh:
		if len(leadMsgs) != 1 || leadMsgs[0].target != "#release" || leadMsgs[0].seq != 1 || leadMsgs[0].sender != "qa" {
			t.Fatalf("expected @lead wakeup with #release#1 from @qa, got %+v", leadMsgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("@lead blocking read did not wake up on #release#1")
	}

	// Turn 6: @db and @api leave #arch and verify clean unsubscription.
	if got := db.call("leave", map[string]any{"channels": []string{"#arch"}}); got != "left #arch" {
		t.Fatalf("unexpected leave response: %q", got)
	}
	// The line telling #arch that @db left is its message #4.
	whoDBAfter := db.call("who", map[string]any{})
	if !strings.Contains(whoDBAfter, "#arch [unsub, head #4]") {
		t.Fatalf("expected #arch to be marked unsub after leave, got:\n%s", whoDBAfter)
	}
}

// postRawJSONRPC sends a raw JSON-RPC HTTP POST request with optional Origin
// and MCP-Protocol-Version headers to verify protocol-level transport guards.
func postRawJSONRPC(t *testing.T, endpoint, origin, protocolVersion string, body any) *http.Response {
	t.Helper()

	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal JSON-RPC body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new HTTP request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post JSON-RPC request: %v", err)
	}
	return resp
}
