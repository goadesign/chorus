// These tests exercise the shared lookup path through a disposable hc helper.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHCLookupParallel proves one helper can serve a list while a get waits.
// The get's deadline leaves the session usable after its late reply.
func TestHCLookupParallel(t *testing.T) {
	bin := t.TempDir()
	program := installHCLookupFixture(t, bin, "hold")
	hc := newHCConnect(program)
	stop := hc.startLookups(t.Context())
	defer stop()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	result := make(chan error, 1)
	go func() {
		_, _, err := hc.Terminal(ctx, "held")
		result <- err
	}()
	pid := lookupFixturePID(t, bin, "waiting")
	queryCtx, end := context.WithTimeout(t.Context(), hcTestWait)
	defer end()
	terms, err := hc.Terminals(queryCtx, false)
	require.NoError(t, err)
	require.Empty(t, terms)
	select {
	case err := <-result:
		t.Fatalf("held lookup returned before cancellation: %v", err)
	default:
	}

	cancel(context.DeadlineExceeded)
	err = lookupTestResult(t, result)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "read hc terminal.get reply: context deadline exceeded (reply wait")
	term, found, err := hc.Terminal(queryCtx, "release")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "release", term.Address)
	assert.Equal(t, pid, lookupFixturePID(t, bin, "helper"))
	stop()
	assert.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "shutdown reaped the helper")
}

// TestHCLookupCanceledAfterCompleteWrite cancels a caller after its frame
// reached the pipe, with another lookup still waiting for its own reply.
func TestHCLookupCanceledAfterCompleteWrite(t *testing.T) {
	bin := t.TempDir()
	hc := newHCConnect(installHCLookupFixture(t, bin, "hold"))
	stop := hc.startLookups(t.Context())
	defer stop()
	queryCtx, endQueries := context.WithTimeout(t.Context(), hcTestWait)
	defer endQueries()
	session := hc.lookup.Load()
	select {
	case <-session.ready:
	case <-session.ctx.Done():
		t.Fatalf("the helper could not start: %v", context.Cause(session.ctx))
	case <-queryCtx.Done():
		t.Fatal("the helper did not start")
	}

	release, returnWrite := context.WithCancel(t.Context())
	defer returnWrite()
	input := &hcCompleteWriteFixture{
		input: session.input, written: make(chan struct{}),
		deadlineSet: make(chan struct{}), release: release.Done(),
	}
	session.input = input
	peer := make(chan error, 1)
	go func() {
		term, found, err := hc.Terminal(queryCtx, "held")
		if err == nil && (!found || term.Address != "held") {
			err = fmt.Errorf("held lookup returned terminal %q, found %t", term.Address, found)
		}
		peer <- err
	}()
	lookupFixturePID(t, bin, "waiting")

	ctx, cancel := context.WithCancel(queryCtx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := hc.Terminal(ctx, "completed")
		result <- err
	}()
	select {
	case <-input.written:
	case <-queryCtx.Done():
		t.Fatal("the caller did not finish writing its frame")
	}
	cancel()
	select {
	case <-input.deadlineSet:
	case <-session.ctx.Done():
	case <-queryCtx.Done():
		t.Fatal("the cancellation did not reach the writer")
	}
	returnWrite()
	require.ErrorIs(t, lookupTestResult(t, result), context.Canceled)
	require.NoError(t, context.Cause(session.ctx), "canceling a complete write must leave the connection open")
	term, found, err := hc.Terminal(queryCtx, "release")
	require.NoError(t, err, "the canceled write must clear its deadline before the next write")
	require.True(t, found)
	assert.Equal(t, "release", term.Address)
	require.NoError(t, lookupTestResult(t, peer))
	assert.Same(t, session, hc.lookup.Load())
}

// TestHCLookupCanceledWrite leaves the helper's pipe blocked on a partial
// frame. Canceling the writer must end the exchange and reap its process.
func TestHCLookupCanceledWrite(t *testing.T) {
	bin := t.TempDir()
	program := installHCLookupFixture(t, bin, "blocked-write")
	hc := newHCConnect(program)
	stop := hc.startLookups(t.Context())
	defer stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := hc.Terminal(ctx, strings.Repeat("x", 1<<20))
		result <- err
	}()
	pid := lookupFixturePID(t, bin, "waiting")
	cancel()
	err := lookupTestResult(t, result)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "write hc terminal.get")
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}, hcTestWait, time.Millisecond, "the partial frame must end and reap the helper before shutdown")
}

// TestHCLookupReconnect rejects a failed connection's request. A later call
// reaches the next process once, with no replay of the earlier request.
func TestHCLookupReconnect(t *testing.T) {
	for _, mode := range []string{"invalid-frame", "disconnected"} {
		t.Run(mode, func(t *testing.T) {
			bin := t.TempDir()
			program := installHCLookupFixture(t, bin, mode)
			hc := newHCConnect(program)
			stop := hc.startLookups(t.Context())
			defer stop()
			earlier := hc.lookup.Load()
			ctx, cancel := context.WithTimeout(t.Context(), hcTestWait)
			defer cancel()

			_, _, err := hc.Terminal(ctx, "earlier")
			require.Error(t, err)
			if mode == "invalid-frame" {
				assert.ErrorContains(t, err, "invalid Herdr lookup frame header")
			} else {
				assert.ErrorIs(t, err, io.EOF)
			}
			require.Eventually(t, func() bool {
				return hc.lookup.Load() != earlier
			}, hcTestWait, time.Millisecond)
			term, found, err := hc.Terminal(ctx, "current")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, "current", term.Address)
			stop()
			calls, err := os.ReadFile(filepath.Join(bin, "lookups"))
			require.NoError(t, err)
			assert.Equal(t, "earlier\ncurrent\n", string(calls))
		})
	}
}

// installHCLookupFixture makes hc connect run this test binary against a
// scratch-only protocol fixture. No installed Herdr service is contacted.
func installHCLookupFixture(t *testing.T, dir, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("CHORUS_TEST_HC_EXEC", exe)
	t.Setenv("CHORUS_TEST_HC_MODE", mode)
	t.Setenv("CHORUS_TEST_HC_ROOT", dir)
	program := filepath.Join(dir, "hc")
	writeExecutable(t, program, []byte(`#!/bin/sh
exec "$CHORUS_TEST_HC_EXEC" -test.run '^TestHCLookupFixtureProcess$'
`))
	return program
}

// hcCompleteWriteFixture pauses the second Write after the real pipe has
// accepted all bytes, before the caller can clean up the cancellation callback.
type hcCompleteWriteFixture struct {
	input       hcLookupInput
	writes      int
	written     chan struct{}
	deadlineSet chan struct{}
	release     <-chan struct{}
}

// Write reports the real pipe's byte count after the test releases it.
func (w *hcCompleteWriteFixture) Write(data []byte) (int, error) {
	n, err := w.input.Write(data)
	w.writes++
	if w.writes == 2 && n == len(data) && err == nil {
		close(w.written)
		<-w.release
	}
	return n, err
}

// SetWriteDeadline signals that the cancellation affected the real pipe.
func (w *hcCompleteWriteFixture) SetWriteDeadline(deadline time.Time) error {
	err := w.input.SetWriteDeadline(deadline)
	if !deadline.IsZero() {
		close(w.deadlineSet)
	}
	return err
}

// TestHCLookupFixtureProcess is the child entry point used by the owning tests.
func TestHCLookupFixtureProcess(t *testing.T) {
	mode := os.Getenv("CHORUS_TEST_HC_MODE")
	if mode == "" {
		return
	}
	if err := serveHCLookupFixture(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// serveHCLookupFixture answers the single plain subscription or label change,
// or negotiates a shared stream. The binding mode serves the restart test.
func serveHCLookupFixture(mode string) error {
	root := os.Getenv("CHORUS_TEST_HC_ROOT")
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	if err != nil {
		return err
	}
	var opening hcPacket
	if err := json.Unmarshal(line, &opening); err != nil {
		return err
	}
	switch opening.Method {
	case "events.subscribe":
		_, err := fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{"seq":0,"terminals":[]}}`)
		if err == nil {
			_, err = io.Copy(io.Discard, in)
		}
		return err
	case "terminal.label":
		if err := os.WriteFile(os.Getenv("CHORUS_TEST_HERDR_LABELS"), line, 0o600); err != nil {
			return err
		}
		_, err := fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		return err
	case "hello":
		if err := os.WriteFile(filepath.Join(root, "helper"), strconv.AppendInt(nil, int64(os.Getpid()), 10), 0o600); err != nil {
			return err
		}
		_, err := fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{"framed":true}}`)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unexpected fixture method %s", opening.Method)
	}
	if mode == "blocked-write" {
		if _, err := in.ReadByte(); err != nil {
			return err
		}
		if err := markHCFixtureWaiting(root); err != nil {
			return err
		}
		time.Sleep(time.Minute)
		return errors.New("fixture write was not canceled")
	}
	return answerHCLookupFrames(in, root, mode)
}

// answerHCLookupFrames returns a list ahead of a held get, delivers that late
// reply before the next fresh get, or breaks the first helper as requested.
func answerHCLookupFrames(in io.Reader, root, mode string) error {
	held := 0
	for {
		var header [9]byte
		if _, err := io.ReadFull(in, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n := binary.LittleEndian.Uint32(header[5:])
		if string(header[:5]) != "\x00\x00\x00\x00\x00" || n > 1<<20 {
			return errors.New("unexpected lookup fixture header")
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(in, body); err != nil {
			return err
		}
		var request struct {
			ID     int
			Method string
			Params struct{ Terminal string }
		}
		if err := json.Unmarshal(body, &request); err != nil {
			return err
		}
		if request.Method == "terminal.list" {
			if err := writeHCFixtureReply(request.ID, `{"terminals":[]}`); err != nil {
				return err
			}
			continue
		}
		address := request.Params.Terminal
		if err := appendHCFixtureLookup(root, address); err != nil {
			return err
		}
		switch address {
		case "held":
			held = request.ID
			if err := markHCFixtureWaiting(root); err != nil {
				return err
			}
			continue
		case "release":
			if err := writeHCFixtureReply(held, `{"address":"held"}`); err != nil {
				return err
			}
		case "earlier":
			if mode == "invalid-frame" {
				_, err := os.Stdout.Write([]byte{0, 0, 0, 0, 0, 1, 0, 0, 1})
				return err
			}
			return nil
		}
		result := fmt.Sprintf(`{"address":%q,"state":"live"}`, address)
		if mode == "binding" {
			pid := os.Getenv("CHORUS_TEST_HERDR_PID")
			result = fmt.Sprintf(`{"address":"t1","state":"live","pid":%s,"foreground":{"pid":%s,"argv":["agent"]}}`, pid, pid)
		}
		if err := writeHCFixtureReply(request.ID, result); err != nil {
			return err
		}
	}
}

// writeHCFixtureReply publishes the fixed channel-zero frame as one write.
func writeHCFixtureReply(id int, result string) error {
	payload := fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"result":%s}`, id, result)
	wire := binary.LittleEndian.AppendUint32(make([]byte, 5, 9+len(payload)), uint32(len(payload)))
	_, err := os.Stdout.Write(append(wire, payload...))
	return err
}

// appendHCFixtureLookup records which requests reached the spawned helper.
func appendHCFixtureLookup(root, address string) error {
	f, err := os.OpenFile(filepath.Join(root, "lookups"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(f, address)
	return errors.Join(writeErr, f.Close())
}

// markHCFixtureWaiting records that the helper has reached a known wait point.
func markHCFixtureWaiting(root string) error {
	return os.WriteFile(filepath.Join(root, "waiting"), strconv.AppendInt(nil, int64(os.Getpid()), 10), 0o600)
}

// lookupFixturePID waits for the fixture to record the process the test owns.
func lookupFixturePID(t *testing.T, dir, name string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(string(b))
		return err == nil && pid > 0
	}, hcTestWait, time.Millisecond)
	return pid
}

// lookupTestResult bounds an asynchronous fixture call.
func lookupTestResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(hcTestWait):
		t.Fatal("timed out waiting for the lookup to return")
		return nil
	}
}
