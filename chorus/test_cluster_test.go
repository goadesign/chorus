// This file starts private Redis and HTTP replicas and drives MCP calls in tests.
package chorus_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genmcpchorusclient "github.com/goadesign/chorus/gen/jsonrpc/mcp_chorus/client"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"
)

type (
	// testCluster manages a shared Redis instance and one or more Chorus HTTP
	// server replicas for multi-agent integration tests.
	testCluster struct {
		// t is the owning test handle.
		t *testing.T
		// rdb is the Redis client connected to the test Redis server.
		rdb *redis.Client
		// replicas holds the active Chorus HTTP server replicas sharing rdb.
		replicas []*testReplica
		// clockMu guards now.
		clockMu sync.Mutex
		// now is the synthetic clock time shared across replicas in the cluster.
		now time.Time
	}

	// testReplica is a single Chorus Service and HTTP server instance.
	testReplica struct {
		// svc is the Chorus Service instance for this replica.
		svc *chorus.Service
		// httpServer is the in-process HTTP server serving POST /mcp.
		httpServer *httptest.Server
		// mcpClient is the generated Goa-AI MCP 2026-07-28 client targeting httpServer.
		mcpClient *genmcpchorusclient.Client
	}

	// emulatedAgent simulates an LLM agent connected to a Chorus replica via
	// POST /mcp. It discovers tool schemas via tools/list, validates outgoing
	// arguments against the model-visible InputSchema, and parses compact Chorus
	// wire responses to drive coordination decisions.
	emulatedAgent struct {
		// t is the owning test handle.
		t *testing.T
		// swarm is the swarm namespace passed in tool arguments (or "" to use the default swarm).
		swarm string
		// handle is the agent's handle (without '@').
		handle string
		// replica is the Chorus server replica this agent is connected to.
		replica *testReplica
		// schemas maps tool names to their advertised JSON Schema properties.
		schemas map[string]map[string]any
	}

	// parsedSendResult represents the structured information an LLM extracts
	// from a Chorus "send" wire response.
	parsedSendResult struct {
		// target is the destination echoed in "sent <target>#<seq>".
		target string
		// seq is the sequence number assigned to the sent message.
		seq int
		// unread holds any piggybacked messages returned under "--- unread ---".
		unread []parsedMessage
	}

	// parsedMessage represents a single channel or direct message parsed from
	// Chorus's compact line-oriented wire format.
	parsedMessage struct {
		// raw is the unparsed wire line.
		raw string
		// target is "#channel" for channel posts or "@me" for direct messages.
		target string
		// seq is the message's sequence number within target.
		seq int
		// replyTo is the referenced sequence number when "↩#<n>" is present, or 0.
		replyTo int
		// sender is the author's handle (without '@'). It is empty for a
		// departure line, which no participant sent.
		sender string
		// text is the message body.
		text string
		// channel is, on a direct message, the channel it belongs to, or "".
		channel string
	}

	// claimedTerminalTransport forwards the request as a local client claiming
	// the Herdr terminal it runs inside.
	claimedTerminalTransport struct {
		http.RoundTripper
		// address is the terminal reported by the simulated client.
		address string
	}

	// unavailableTerminalLabels supplies errors at the daemon's Herdr boundary.
	unavailableTerminalLabels struct{}
)

var (
	// errTerminalUnavailable represents an outage before Herdr applies a label change.
	errTerminalUnavailable = errors.New("Herdr is unavailable")

	// sharedRedisAddr holds the address of the Redis server started by TestMain.
	sharedRedisAddr string

	// channelMsgRegex matches "#chan#14 @sender: text", "#chan#14↩#12 @sender: text",
	// "#chan#14 @sender (human): text", and pinned manifest lines "pin #chan#1 @sender: text".
	channelMsgRegex = regexp.MustCompile(`^(?:pin )?(#[a-zA-Z0-9_-]+)#(\d+)(?:↩#(\d+))? @([a-zA-Z0-9_-]+)(?: \(human\))?: (.*)$`)

	// dmMsgRegex matches "@sender->me#3: text", "@sender->me#3↩#2: text", and "@sender (human)->me#3: text".
	dmMsgRegex = regexp.MustCompile(`^@([a-zA-Z0-9_-]+)(?: \(human\))?->me#(\d+)(?:↩#(\d+))?(?: \((#[a-zA-Z0-9_-]+)\))?: (.*)$`)

	// departureMsgRegex matches the line Chorus appends when a member is gone:
	// "#chan#15 ! api became unreachable" and
	// "#chan#16 ! db left #chan".
	departureMsgRegex = regexp.MustCompile(`^(#[a-zA-Z0-9_-]+)#(\d+) ! (.*)$`)
)

// TestMain boots a shared local redis-server instance for all integration tests
// in chorus_test and tears it down after the suite finishes.
func TestMain(m *testing.M) {
	addr, cleanup, err := startSharedRedis()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start test redis: %v\n", err)
		os.Exit(1)
	}
	sharedRedisAddr = addr
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// newTestCluster flushes the shared Redis database and starts numReplicas
// Chorus HTTP server replicas sharing Redis and a synthetic clock.
func newTestCluster(t *testing.T, numReplicas int, opts []chorus.Option, origins ...string) *testCluster {
	t.Helper()

	rdb := redis.NewClient(&redis.Options{Addr: sharedRedisAddr})
	t.Cleanup(func() {
		_ = rdb.Close()
	})
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("FlushDB failed: %v", err)
	}

	cluster := &testCluster{
		t:   t,
		rdb: rdb,
		now: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC),
	}

	baseOpts := []chorus.Option{
		chorus.WithClock(cluster.currentTime),
	}
	baseOpts = append(baseOpts, opts...)

	for range numReplicas {
		svc, err := chorus.New(rdb, baseOpts...)
		if err != nil {
			t.Fatalf("chorus.New: %v", err)
		}
		httpSrv := httptest.NewServer(chorus.NewHTTPHandler(svc, origins...))
		parsedURL, err := url.Parse(httpSrv.URL)
		if err != nil {
			t.Fatalf("parse replica URL: %v", err)
		}
		mcpClient := genmcpchorusclient.NewClient(
			parsedURL.Scheme,
			parsedURL.Host,
			httpSrv.Client(),
			goahttp.RequestEncoder,
			goahttp.ResponseDecoder,
			false,
		)
		rep := &testReplica{
			svc:        svc,
			httpServer: httpSrv,
			mcpClient:  mcpClient,
		}
		cluster.replicas = append(cluster.replicas, rep)
		t.Cleanup(func() {
			httpSrv.Close()
			_ = svc.Close()
		})
	}
	return cluster
}

// parseWireMessages extracts all channel and direct message lines from a Chorus
// wire response (skipping headers like "joined #arch (head #2)" or "none").
func parseWireMessages(t *testing.T, raw string) []parsedMessage {
	t.Helper()

	if raw == "" || raw == "none" {
		return nil
	}
	var out []parsedMessage
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "--- unread ---" || line == "Call read for more unread messages." ||
			strings.HasPrefix(line, "joined ") ||
			strings.HasPrefix(line, "members: ") ||
			strings.HasPrefix(line, "! watch:") {
			continue
		}
		if m := channelMsgRegex.FindStringSubmatch(line); m != nil {
			seq, _ := strconv.Atoi(m[2])
			replyTo, _ := strconv.Atoi(m[3])
			out = append(out, parsedMessage{
				raw:     line,
				target:  m[1],
				seq:     seq,
				replyTo: replyTo,
				sender:  m[4],
				text:    m[5],
			})
			continue
		}
		if m := departureMsgRegex.FindStringSubmatch(line); m != nil {
			seq, _ := strconv.Atoi(m[2])
			out = append(out, parsedMessage{raw: line, target: m[1], seq: seq, text: m[3]})
			continue
		}
		if m := dmMsgRegex.FindStringSubmatch(line); m != nil {
			seq, _ := strconv.Atoi(m[2])
			replyTo, _ := strconv.Atoi(m[3])
			out = append(out, parsedMessage{
				raw:     line,
				target:  "@me",
				seq:     seq,
				replyTo: replyTo,
				sender:  m[1],
				channel: m[4],
				text:    m[5],
			})
			continue
		}
		t.Fatalf("unrecognized Chorus message wire line: %q", line)
	}
	return out
}

// joinUnreadLines selects the messages a joining session actually reads,
// excluding the recent preview and its wake instructions.
func joinUnreadLines(t *testing.T, joined string) []string {
	t.Helper()
	_, unread, hasUnread := strings.Cut(joined, "\n--- unread ---\n")
	require.True(t, hasUnread, "expected join to deliver unread messages")
	unread, _, _ = strings.Cut(unread, "\n! watch:")
	return strings.Split(unread, "\n")
}

// startSharedRedis starts an isolated Redis server for the test binary using:
//  1. REDIS_ADDR if explicitly provided by the environment,
//  2. a local "redis-server" subprocess on a free loopback port if installed, or
//  3. an ephemeral "docker run redis:7-alpine" container if redis-server is absent.
func startSharedRedis() (string, func(), error) {
	if envAddr := os.Getenv("REDIS_ADDR"); envAddr != "" {
		return envAddr, func() {}, nil
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("allocate free port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	if redisBin, err := exec.LookPath("redis-server"); err == nil {
		tmpDir, err := os.MkdirTemp("", "chorus-redis-*")
		if err != nil {
			return "", nil, err
		}
		cmd := exec.Command(
			redisBin,
			"--bind", "127.0.0.1",
			"--port", strconv.Itoa(port),
			"--save", "",
			"--appendonly", "no",
			"--dir", tmpDir,
			"--loglevel", "warning",
		)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Start(); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("start redis-server: %w", err)
		}
		cleanup := func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			_ = os.RemoveAll(tmpDir)
		}
		if err := waitForRedis(addr); err != nil {
			cleanup()
			return "", nil, err
		}
		return addr, cleanup, nil
	}

	out, err := exec.Command(
		"docker", "run", "--rm", "-d",
		"-p", fmt.Sprintf("127.0.0.1:%d:6379", port),
		"redis:7-alpine",
		"redis-server", "--save", "", "--appendonly", "no",
	).CombinedOutput()
	if err != nil {
		return "", nil, fmt.Errorf("start redis container (%s): %w", strings.TrimSpace(string(out)), err)
	}
	containerID := strings.TrimSpace(string(out))
	cleanup := func() {
		_ = exec.Command("docker", "rm", "-f", containerID).Run()
	}
	if err := waitForRedis(addr); err != nil {
		cleanup()
		return "", nil, err
	}
	return addr, cleanup, nil
}

// waitForRedis pings addr until Redis responds or 10 seconds elapse.
func waitForRedis(addr string) error {
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer func() {
		_ = client.Close()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := client.Ping(ctx).Err()
		cancel()
		if err == nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("redis at %s did not become ready within 10s", addr)
}

// newAgent creates an emulatedAgent bound to replicaIdx and discovers the
// server's MCP tool schemas via tools/list.
func (c *testCluster) newAgent(replicaIdx int, swarm, handle string) *emulatedAgent {
	c.t.Helper()
	rep := c.replicas[replicaIdx]

	listAny, err := rep.mcpClient.ToolsList()(context.Background(), &genmcpchorus.ToolsListPayload{})
	if err != nil {
		c.t.Fatalf("ToolsList for @%s in %s failed: %v", handle, swarm, err)
	}
	listRes := listAny.(*genmcpchorus.ToolsListResult)

	schemas := make(map[string]map[string]any, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		if len(tool.OutputSchema) != 0 {
			c.t.Fatalf("tool %q must omit OutputSchema, got %s", tool.Name, string(tool.OutputSchema))
		}
		var parsed struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &parsed); err != nil {
			c.t.Fatalf("unmarshal InputSchema for %q: %v", tool.Name, err)
		}
		schemas[tool.Name] = parsed.Properties
	}

	return &emulatedAgent{
		t:       c.t,
		swarm:   swarm,
		handle:  handle,
		replica: rep,
		schemas: schemas,
	}
}

// currentTime returns the cluster's synthetic clock time.
func (c *testCluster) currentTime() time.Time {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.now
}

// advanceClock advances the cluster's synthetic clock by d.
func (c *testCluster) advanceClock(d time.Duration) {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	c.now = c.now.Add(d)
}

// withIdentity supplies the declared identity fields not set by the caller.
func (a *emulatedAgent) withIdentity(toolName string, args map[string]any) map[string]any {
	merged := make(map[string]any, len(args)+2)
	for k, v := range args {
		merged[k] = v
	}
	props := a.schemas[toolName]
	if _, ok := merged["agent"]; !ok && props["agent"] != nil {
		merged["agent"] = a.handle
	}
	if _, ok := merged["model"]; !ok && props["model"] != nil {
		merged["model"] = "test-model"
	}
	if _, ok := merged["swarm"]; !ok && props["swarm"] != nil {
		swarm := a.swarm
		if swarm == "" {
			swarm = "default"
		}
		merged["swarm"] = swarm
	}
	return merged
}

// call validates args against the tool's discovered InputSchema, invokes
// tools/call over HTTP, asserts that StructuredContent is omitted, and returns
// the plain-text wire output.
func (a *emulatedAgent) call(toolName string, args map[string]any) string {
	a.t.Helper()
	raw := a.callWithWatchHint(toolName, args)
	if toolName == "read" || toolName == "join" {
		log, _, _ := strings.Cut(raw, "\n! watch:")
		return log
	}
	return raw
}

// callWithWatchHint preserves the full MCP result for tests of wake instructions.
func (a *emulatedAgent) callWithWatchHint(toolName string, args map[string]any) string {
	a.t.Helper()
	args = a.withIdentity(toolName, args)

	props, ok := a.schemas[toolName]
	if !ok {
		a.t.Fatalf("agent @%s attempted to call unknown tool %q", a.handle, toolName)
	}
	for k := range args {
		if _, declared := props[k]; !declared {
			a.t.Fatalf("agent @%s passed undeclared argument %q to tool %q", a.handle, k, toolName)
		}
	}

	rawArgs, err := json.Marshal(args)
	if err != nil {
		a.t.Fatalf("marshal tool args: %v", err)
	}
	resAny, err := a.replica.mcpClient.ToolsCall()(context.Background(), &genmcpchorus.ToolsCallPayload{
		Name:      toolName,
		Arguments: rawArgs,
	})
	if err != nil {
		a.t.Fatalf("ToolsCall(%s) for @%s in %s failed: %v", toolName, a.handle, a.swarm, err)
	}
	res := resAny.(*genmcpchorus.ToolsCallResult)
	complete, ok := res.Outcome.AsComplete()
	if !ok {
		a.t.Fatalf("expected completed tool outcome for %s", toolName)
	}
	if complete.IsError != nil && *complete.IsError {
		errText := ""
		if len(complete.Content) > 0 && complete.Content[0].Text != nil {
			errText = *complete.Content[0].Text
		}
		a.t.Fatalf("tool %s returned IsError=true: %s", toolName, errText)
	}
	if len(complete.StructuredContent) != 0 {
		a.t.Fatalf("tool %s must omit StructuredContent, got %s", toolName, string(complete.StructuredContent))
	}
	if len(complete.Content) != 1 || complete.Content[0].Type != "text" || complete.Content[0].Text == nil {
		a.t.Fatalf("tool %s must return 1 text block, got %+v", toolName, complete.Content)
	}
	return *complete.Content[0].Text
}

// callExpectingError invokes toolName with invalid arguments, asserts that
// the MCP server rejects the call, and returns the rejection's text.
func (a *emulatedAgent) callExpectingError(toolName string, args map[string]any) string {
	a.t.Helper()
	args = a.withIdentity(toolName, args)

	rawArgs, err := json.Marshal(args)
	if err != nil {
		a.t.Fatalf("marshal tool args: %v", err)
	}
	resAny, err := a.replica.mcpClient.ToolsCall()(context.Background(), &genmcpchorus.ToolsCallPayload{
		Name:      toolName,
		Arguments: rawArgs,
	})
	if err != nil {
		return err.Error()
	}
	res := resAny.(*genmcpchorus.ToolsCallResult)
	complete, ok := res.Outcome.AsComplete()
	if ok && complete.IsError != nil && *complete.IsError {
		if len(complete.Content) > 0 && complete.Content[0].Text != nil {
			return *complete.Content[0].Text
		}
		return ""
	}
	a.t.Fatalf("expected error from tool %s with args %v, but call succeeded", toolName, args)
	return ""
}

// send invokes the "send" tool and parses both the sent acknowledgement
// ("sent <target>#<seq>") and any piggybacked "--- unread ---" message lines.
func (a *emulatedAgent) send(to, text string, replyTo int) parsedSendResult {
	a.t.Helper()

	args := map[string]any{
		"to":   to,
		"text": text,
	}
	if replyTo > 0 {
		args["reply_to"] = replyTo
	}
	raw := a.call("send", args)
	header, unreadBlock, hasUnread := strings.Cut(raw, "\n--- unread ---\n")
	header, _, _ = strings.Cut(header, "\n")
	if !strings.HasPrefix(header, "sent ") {
		a.t.Fatalf("unexpected send header %q in response:\n%s", header, raw)
	}
	targetSeq := strings.TrimPrefix(header, "sent ")
	// A direct message that belongs to a channel ends with " (#channel)".
	targetSeq, _, _ = strings.Cut(targetSeq, " ")
	hashIdx := strings.LastIndexByte(targetSeq, '#')
	if hashIdx <= 0 {
		a.t.Fatalf("missing #<seq> in send header %q", header)
	}
	seq, err := strconv.Atoi(targetSeq[hashIdx+1:])
	if err != nil {
		a.t.Fatalf("invalid sequence in send header %q: %v", header, err)
	}

	var unread []parsedMessage
	if hasUnread {
		unread = parseWireMessages(a.t, unreadBlock)
	}
	return parsedSendResult{
		target: targetSeq[:hashIdx],
		seq:    seq,
		unread: unread,
	}
}

// RoundTrip adds a local terminal claim without mutating the caller's request.
func (t claimedTerminalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	claimed := req.Clone(req.Context())
	claimed.Header.Set(chorus.TerminalHeader, t.address)
	return t.RoundTripper.RoundTrip(claimed)
}

// Terminal fails to load the requesting terminal's record.
func (unavailableTerminalLabels) Terminal(context.Context, string) (hcdriver.Terminal, bool, error) {
	return hcdriver.Terminal{}, false, errTerminalUnavailable
}

// Terminals fails to load Herdr's terminal list.
func (unavailableTerminalLabels) Terminals(context.Context, bool) ([]hcdriver.Terminal, error) {
	return nil, errTerminalUnavailable
}

// SetLabels fails to write labels while Herdr is unavailable.
func (unavailableTerminalLabels) SetLabels(context.Context, string, map[string]string) error {
	return errTerminalUnavailable
}
