package chorus_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
	genchorus "github.com/goadesign/chorus/gen/chorus"
)

// observationLabels exposes a live terminal whose reported foreground can
// change between requests. The test uses this same record for both protocols.
type observationLabels struct {
	hcdriver.LabelClient
	foreground atomic.Int64
}

// TestObserveTerminal exercises the real Goa HTTP and WebSocket route with
// Redis presence and a fake framed Herdr connection. No Herdr process is needed.
func TestObserveTerminal(t *testing.T) {
	cluster := newTestCluster(t, 0, nil)
	labels := &observationLabels{}
	labels.foreground.Store(73)
	bindings := hcdriver.NewBindings(labels, "sh", func(pid int) bool { return pid == 73 }, func(pid int) string {
		if pid == 73 {
			return "start-73"
		}
		return ""
	})
	opened := make(chan struct{}, 4)
	svc, err := chorus.New(cluster.rdb, chorus.WithTerminalBindings(bindings),
		chorus.WithTerminalObservation(func(_ context.Context) (io.ReadWriteCloser, error) {
			conn, core := net.Pipe()
			_ = core.SetDeadline(time.Now().Add(5 * time.Second))
			opened <- struct{}{}
			go serveObservation(t, core, labels.record())
			return conn, nil
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	_, err = svc.Join(t.Context(), &genchorus.JoinPayload{
		Swarm: "work", Agent: "builder", Model: "test-model", Channels: []string{"#team"},
	})
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(nil)
	origin := "http://" + srv.Listener.Addr().String()
	handler := chorus.NewHTTPHandler(svc, origin, "http://localhost:1")
	srv.Config.Handler = handler
	srv.Start()
	t.Cleanup(srv.Close)
	path := "/swarms/work/agents/builder/terminal"

	for _, tc := range []struct {
		name, peer, origin string
		local              net.IP
	}{
		{name: "configured but foreign origin", peer: "127.0.0.1:12345", origin: "http://localhost:1", local: net.IPv4(127, 0, 0, 1)},
		{name: "missing origin", peer: "127.0.0.1:12345", local: net.IPv4(127, 0, 0, 1)},
		{name: "remote peer", peer: "192.0.2.1:12345", origin: origin, local: net.IPv4(127, 0, 0, 1)},
		{name: "non-loopback destination", peer: "127.0.0.1:12345", origin: origin, local: net.IPv4(192, 0, 2, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: tc.local})
			req := httptest.NewRequestWithContext(ctx, "GET", origin+path, nil)
			req.RemoteAddr = tc.peer
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			require.Equal(t, http.StatusForbidden, resp.Code)
			require.Empty(t, opened)
		})
	}

	originHeader := http.Header{"Origin": {origin}}
	dial := func(path string) (*websocket.Conn, *http.Response, error) {
		return websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(origin, "http")+path, originHeader)
	}
	_, refused, err := dial("/swarms/work/agents/unknown/terminal")
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.Equal(t, http.StatusNotFound, refused.StatusCode)
	require.NoError(t, refused.Body.Close())
	require.Empty(t, opened)

	labels.foreground.Store(74)
	view, _ := getView(t, origin, "work", "", 0, http.StatusOK)
	require.Len(t, view.Agents, 1)
	require.False(t, view.Agents[0].TerminalAvailable)
	_, refused, err = dial(path)
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.Equal(t, http.StatusNotFound, refused.StatusCode)
	require.NoError(t, refused.Body.Close())
	require.Len(t, opened, 1, "stale binding was checked against Herdr")

	labels.foreground.Store(73)
	view, _ = getView(t, origin, "work", "", 0, http.StatusOK)
	require.True(t, view.Agents[0].TerminalAvailable)
	conn, response, err := dial(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Equal(t, "private, no-store", response.Header.Get("Cache-Control"))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, size, err := conn.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"event":{"kind":"size","value":{"cols":90,"rows":30}}}`, string(size))
	_, output, err := conn.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"event":{"kind":"output","value":"dGVzdA=="}}`, string(output))
	require.NoError(t, conn.WriteJSON(map[string]int{"bytes": 4}))
	_, closed, err := conn.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"event":{"kind":"closed","value":true}}`, string(closed))
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "%v", err)
}

// Terminals returns the current browser availability inventory.
func (c *observationLabels) Terminals(context.Context, bool) ([]hcdriver.Terminal, error) {
	return []hcdriver.Terminal{c.record()}, nil
}

// record describes one bound participant in both the inventory and framed API.
func (c *observationLabels) record() hcdriver.Terminal {
	pid := 5
	return hcdriver.Terminal{
		Address: "t1", State: "live", PID: &pid,
		Labels: map[string]string{
			"chorus.swarm": "work", "chorus.handle": "builder",
			"chorus.bound": "73", "chorus.process-start": "73:start-73",
		},
		Foreground: &hcdriver.Foreground{PID: int(c.foreground.Load()), Argv: []string{"agent"}},
	}
}

// serveObservation handles the Herdr requests in their wire order. It ends the
// normal stream with a foreground change, independently of browser polling.
func serveObservation(t *testing.T, core net.Conn, term hcdriver.Terminal) {
	defer core.Close()
	reader := bufio.NewReader(core)
	line, err := reader.ReadBytes('\n')
	if !assert.NoError(t, err) {
		return
	}
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":1,"method":"hello","params":{"framed":true}}`, string(line))
	if _, err := io.WriteString(core, `{"jsonrpc":"2.0","id":1,"result":{"framed":true}}`+"\n"); !assert.NoError(t, err) {
		return
	}
	channel, kind, data, err := readTestHerdrFrame(reader)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, uint32(0), channel)
	assert.Zero(t, kind)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":2,"method":"events.subscribe","params":{"labels":{"chorus.swarm":"work","chorus.handle":"builder"}}}`, string(data))
	sub, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "result": map[string]any{"channel": 5, "seq": 9, "terminals": []hcdriver.Terminal{term}},
	})
	if !assert.NoError(t, err) || !assert.NoError(t, writeTestHerdrFrame(core, 0, 0, sub)) {
		return
	}
	channel, kind, data, err = readTestHerdrFrame(reader)
	if term.Foreground.PID != 73 {
		assert.ErrorIs(t, err, io.EOF)
		return
	}
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, uint32(0), channel)
	assert.Zero(t, kind)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":3,"method":"terminal.attach","params":{"terminal":"t1","observe":true,"history":200,"resize_notifications":true,"cols":80,"rows":24}}`, string(data))
	type attachTerminal struct {
		hcdriver.Terminal
		Cols int `json:"cols"`
		Rows int `json:"rows"`
	}
	attach, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "result": map[string]any{"channel": 6, "terminal": attachTerminal{term, 90, 30}},
	})
	if !assert.NoError(t, err) ||
		!assert.NoError(t, writeTestHerdrFrame(core, 0, 0, attach)) ||
		!assert.NoError(t, writeTestHerdrFrame(core, 6, 0, []byte("test"))) {
		return
	}
	channel, kind, data, err = readTestHerdrFrame(reader)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, uint32(6), channel)
	assert.Equal(t, byte(1), kind)
	assert.Equal(t, []byte{4, 0, 0, 0}, data)
	event := `{"jsonrpc":"2.0","method":"event","params":{"type":"foreground","terminal":"t1","seq":10,"data":{"pid":74}}}` + "\n"
	assert.NoError(t, writeTestHerdrFrame(core, 5, 0, []byte(event)))
}

// readTestHerdrFrame decodes the frames sent by Chorus in the fixture.
func readTestHerdrFrame(r io.Reader) (uint32, byte, []byte, error) {
	var header [9]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, 0, nil, err
	}
	body := make([]byte, binary.LittleEndian.Uint32(header[5:]))
	_, err := io.ReadFull(r, body)
	return binary.LittleEndian.Uint32(header[:]), header[4], body, err
}

// writeTestHerdrFrame sends one genuine wire frame with the requested body.
func writeTestHerdrFrame(w io.Writer, channel uint32, kind byte, body []byte) error {
	packet := make([]byte, 9+len(body))
	binary.LittleEndian.PutUint32(packet, channel)
	packet[4] = kind
	binary.LittleEndian.PutUint32(packet[5:], uint32(len(body)))
	copy(packet[9:], body)
	_, err := w.Write(packet)
	return err
}
