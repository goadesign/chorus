// This file adapts hc connect's JSON-RPC protocol to the Chorus driver.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/goadesign/chorus/chorus"
	"github.com/goadesign/chorus/chorus/hcdriver"
)

type (
	// hcConnect connects to the local terminal owner. Lookups share one
	// connection. Label changes and event subscribers open their own.
	hcConnect struct {
		// binary is hc or herdr-core on the server's PATH.
		binary string
		// lookup points to the current helper, including while it starts.
		lookup *atomic.Pointer[hcLookupSession]
	}

	// hcRequest is a JSON-RPC request sent to an hc connect process.
	hcRequest struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}

	// hcPacket decodes responses and event notifications from hc connect.
	hcPacket struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Method  string          `json:"method"`
		Result  json.RawMessage `json:"result"`
		Params  json.RawMessage `json:"params"`
		Error   *struct {
			Message string `json:"message"`
			Data    struct {
				Kind string `json:"kind"`
			} `json:"data"`
		} `json:"error"`
	}

	// hcSnapshot replaces all terminal facts at startup or after missed events.
	hcSnapshot struct {
		// Seq excludes notifications already represented in Terminals.
		Seq uint64 `json:"seq"`
		// Terminals lists the current records from the core.
		Terminals []hcdriver.Terminal `json:"terminals"`
	}

	// hcEvent identifies a delta for one terminal.
	hcEvent struct {
		// Seq identifies the notification within this connection's state.
		Seq uint64 `json:"seq"`
		// Type selects the shape of Data.
		Type string `json:"type"`
		// Terminal is the address whose facts changed.
		Terminal string `json:"terminal"`
		// Data remains raw until the specific terminal event is applied.
		Data json.RawMessage `json:"data"`
	}
)

// Subscribe opens the plain event stream. hc's label filter compares exact
// values, so this connection receives all local terminal label changes and
// lets the driver pick terminals carrying both Chorus labels.
func (hc hcConnect) Subscribe(ctx context.Context, emit func(hcdriver.Update)) error {
	err := hc.exchange(ctx, "events.subscribe", struct{}{}, func(reply hcPacket, _ *os.File, remaining io.Reader) error {
		var snap hcSnapshot
		if err := json.Unmarshal(reply.Result, &snap); err != nil {
			return fmt.Errorf("decode hc terminal snapshot: %w", err)
		}
		terminals := make(map[string]hcdriver.Terminal, len(snap.Terminals))
		loadHCSnapshot(snap, terminals, emit)
		seq := snap.Seq
		decoder := json.NewDecoder(remaining)
		for {
			var packet hcPacket
			if err := decoder.Decode(&packet); err != nil {
				return fmt.Errorf("read hc terminal events: %w", err)
			}
			switch packet.Method {
			case "missed":
				var replacement hcSnapshot
				if err := json.Unmarshal(packet.Params, &replacement); err != nil {
					return fmt.Errorf("decode replacement hc snapshot: %w", err)
				}
				seq = replacement.Seq
				loadHCSnapshot(replacement, terminals, emit)
			case "event":
				var event hcEvent
				if err := json.Unmarshal(packet.Params, &event); err != nil {
					return fmt.Errorf("decode hc terminal event: %w", err)
				}
				if event.Seq > seq {
					if err := applyHCEvent(terminals, event, emit); err != nil {
						return fmt.Errorf("apply hc terminal event %q: %w", event.Type, err)
					}
					seq = event.Seq
				}
			}
		}
	})
	return err
}

// Terminal reads one record by address. A removed terminal is an expected
// absence and cannot receive a label change.
func (hc hcConnect) Terminal(ctx context.Context, address string) (hcdriver.Terminal, bool, error) {
	params := struct {
		Terminal string `json:"terminal"`
	}{Terminal: address}
	reply, err := hc.lookup.Load().call(ctx, "terminal.get", params)
	if err != nil {
		return hcdriver.Terminal{}, false, err
	}
	if reply.Error != nil {
		if reply.Error.Data.Kind == "not_found" {
			return hcdriver.Terminal{}, false, nil
		}
		return hcdriver.Terminal{}, false, fmt.Errorf("hc terminal.get: %s", reply.Error.Message)
	}
	var result hcdriver.Terminal
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		return hcdriver.Terminal{}, false, fmt.Errorf("decode hc terminal: %w", err)
	}
	return result, true, nil
}

// Terminals returns the terminal records used to decide and verify a label
// change. It does not retain a separate inventory in Chorus.
func (hc hcConnect) Terminals(ctx context.Context, all bool) ([]hcdriver.Terminal, error) {
	params := struct {
		All bool `json:"all"`
	}{All: all}
	reply, err := hc.lookup.Load().call(ctx, "terminal.list", params)
	if err != nil {
		return nil, err
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("hc terminal.list: %s", reply.Error.Message)
	}
	var result struct {
		Terminals []hcdriver.Terminal `json:"terminals"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		return nil, fmt.Errorf("decode hc terminal list: %w", err)
	}
	return result.Terminals, nil
}

// SetLabels applies the supplied labels in one Herdr request, preserving all
// other terminal labels.
func (hc hcConnect) SetLabels(ctx context.Context, address string, labels map[string]string) error {
	params := struct {
		Terminal string            `json:"terminal"`
		Labels   map[string]string `json:"labels"`
	}{Terminal: address, Labels: labels}
	err := hc.exchange(ctx, "terminal.label", params, func(reply hcPacket, _ *os.File, _ io.Reader) error {
		if reply.Error != nil {
			return fmt.Errorf("hc terminal.label: %s", reply.Error.Message)
		}
		return nil
	})
	return err
}

// localHCDriver opens no connection. It builds the shared label owner for the
// service and the background driver when a local Herdr client is installed.
func localHCDriver() (hcConnect, *hcdriver.Bindings) {
	program, err := exec.LookPath("hc")
	if err != nil {
		program, err = exec.LookPath("herdr-core")
		if err != nil {
			return hcConnect{}, nil
		}
	}
	hc := newHCConnect(program)
	return hc, hcdriver.NewBindings(hc, os.Getenv("SHELL"), processAlive, processIdentity)
}

// newHCConnect prepares the shared connection slot without starting a helper.
func newHCConnect(binary string) hcConnect {
	return hcConnect{binary: binary, lookup: new(atomic.Pointer[hcLookupSession])}
}

// processAlive checks a PID from the local Herdr core without signaling it.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processIdentityToken makes a bound process comparable across Chorus
// restarts without putting the host's boot ID in a Herdr label.
func processIdentityToken(pid int, boot, start string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d:%s:%s", pid, boot, start)))
}

// startHCDriver runs while the Chorus HTTP listener is serving, if hc is
// installed. The returned function waits for shutdown after canceling ctx.
func startHCDriver(
	ctx context.Context, hc hcConnect, bindings *hcdriver.Bindings, svc *chorus.Service, onlineWindow time.Duration,
) func() {
	if bindings == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	stopLookups := hc.startLookups(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hcdriver.Run(ctx, hc, svc, bindings, onlineWindow)
	}()
	return func() {
		cancel()
		<-done
		stopLookups()
	}
}

// loadHCSnapshot discards facts lost on the old stream or missed because the
// consumer fell behind.
func loadHCSnapshot(
	snap hcSnapshot, terminals map[string]hcdriver.Terminal, emit func(hcdriver.Update),
) {
	clear(terminals)
	for _, terminal := range snap.Terminals {
		terminals[terminal.Address] = terminal
	}
	emit(hcdriver.Update{Snapshot: true, Terminals: snap.Terminals})
}

// applyHCEvent updates the fields the driver uses. Other terminal events are
// outside the terminal inventory used by Chorus.
func applyHCEvent(
	terminals map[string]hcdriver.Terminal, event hcEvent, emit func(hcdriver.Update),
) error {
	term := terminals[event.Terminal]
	switch event.Type {
	case "created", "restarted":
		term = hcdriver.Terminal{}
		if err := json.Unmarshal(event.Data, &term); err != nil {
			return err
		}
	case "foreground":
		var data *hcdriver.Foreground
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return err
		}
		term.Foreground = data
	case "labels":
		var data struct {
			Labels map[string]string
			Record *hcdriver.Terminal
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return err
		}
		if data.Record != nil {
			term = *data.Record
		}
		term.Labels = data.Labels
	case "lost", "finished":
		// Preserve label ownership so a lost or ended program can be unbound.
		term.State = event.Type
		term.PID = nil
		term.Foreground = nil
	case "removed":
		term = hcdriver.Terminal{Address: event.Terminal}
	default:
		return nil
	}
	if term.Address == "" {
		return nil
	}
	if event.Type == "removed" {
		delete(terminals, term.Address)
	} else {
		terminals[term.Address] = term
	}
	emit(hcdriver.Update{Terminals: []hcdriver.Terminal{term}})
	return nil
}

// exchange starts hc connect and reads the first plain reply. The receiver
// owns the rest of the exchange before the helper is closed and reaped.
func (hc hcConnect) exchange(
	ctx context.Context, method string, params any, receive func(hcPacket, *os.File, io.Reader) error,
) error {
	setupStarted := time.Now()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, hc.binary, "connect")
	// Own the write end so a lookup can interrupt a blocked write with a deadline.
	childInput, stdin, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("open hc input: %w", err)
	}
	defer stdin.Close()
	cmd.Stdin = childInput
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		childInput.Close()
		return fmt.Errorf("open hc output: %w", err)
	}
	err = cmd.Start()
	childInput.Close()
	if err != nil {
		return hcExchangeDeadline(fmt.Errorf("start hc connect: %w", err),
			setupStarted, time.Time{}, time.Time{})
	}
	helperStarted := time.Now()
	// Stop and reap the helper even when it continues waiting after a reply.
	defer cmd.Wait()
	defer cancel(nil)
	// The reply is read before Wait. Close our pipe ends on cancellation so a
	// descendant cannot keep I/O blocked. Stop the callback before normal cleanup.
	stopClosing := context.AfterFunc(ctx, func() {
		stdin.Close()
		stdout.Close()
	})
	defer stopClosing()
	var handshake *time.Timer
	if method == "events.subscribe" || method == "hello" {
		handshake = time.AfterFunc(15*time.Second, func() { cancel(context.DeadlineExceeded) })
		defer handshake.Stop()
	}
	if err := json.NewEncoder(stdin).Encode(hcRequest{"2.0", 1, method, params}); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return hcExchangeDeadline(fmt.Errorf("write hc %s: %w", method, err),
			setupStarted, helperStarted, time.Time{})
	}
	requestWritten := time.Now()
	// The first reply is a JSON line. Consume its newline before passing the
	// buffered stream to the receiver, which may expect a binary frame next.
	output := bufio.NewReader(stdout)
	line, err := output.ReadBytes('\n')
	var reply hcPacket
	if err == nil {
		err = json.Unmarshal(line, &reply)
	}
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return hcExchangeDeadline(fmt.Errorf("read hc %s reply: %w", method, err),
			setupStarted, helperStarted, requestWritten)
	}
	if handshake != nil {
		handshake.Stop()
	}
	if reply.ID != 1 {
		return fmt.Errorf("unexpected hc %s reply ID %d", method, reply.ID)
	}
	if reply.Error != nil && method == "events.subscribe" {
		return fmt.Errorf("hc events.subscribe: %s", reply.Error.Message)
	}
	if reply.Error == nil && len(reply.Result) == 0 {
		return errors.New("hc response has no result")
	}
	return receive(reply, stdin, output)
}

// hcExchangeDeadline adds elapsed times to the deadline error before the
// helper is reaped. An unset time marks a stage that did not complete. The
// request write puts bytes in the pipe. Reply wait includes the helper
// starting up, connecting to Herdr, and returning Herdr's response.
func hcExchangeDeadline(err error, setupStarted, helperStarted, requestWritten time.Time) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if helperStarted.IsZero() {
		return fmt.Errorf("%w (helper setup %dms)", err, time.Since(setupStarted).Milliseconds())
	}
	setup := helperStarted.Sub(setupStarted).Milliseconds()
	if requestWritten.IsZero() {
		return fmt.Errorf("%w (helper setup %dms, request write %dms)",
			err, setup, time.Since(helperStarted).Milliseconds())
	}
	return fmt.Errorf("%w (helper setup %dms, request write %dms, reply wait %dms)",
		err, setup, requestWritten.Sub(helperStarted).Milliseconds(), time.Since(requestWritten).Milliseconds())
}
