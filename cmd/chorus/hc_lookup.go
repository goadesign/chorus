// This file reuses a framed Herdr connection for fresh terminal lookups.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
)

// hcLookupSession owns one hc connect process and the requests sent through
// it. A new process has a new session. Its predecessor's replies cannot be
// delivered to it, even when it uses the same numeric request IDs.
type hcLookupSession struct {
	// ctx owns the helper lifetime and carries the first connection failure.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// ready publishes input once Herdr accepts framed mode.
	ready chan struct{}
	input hcLookupInput
	// writing serializes complete frames while allowing canceled waiters to leave.
	writing chan struct{}
	// mu protects request ID assignment and the pending reply table.
	mu sync.Mutex
	// nextID is the last assigned ID. A reply beyond it is a protocol error.
	nextID int
	// pending holds reply slots until the reader or caller removes them.
	pending map[int]chan hcPacket
}

// hcLookupInput can interrupt a blocked write and report how much reached the pipe.
type hcLookupInput interface {
	io.Writer
	SetWriteDeadline(time.Time) error
}

const (
	// hcLookupHeader is Herdr's channel, kind, and byte count header. This
	// connection uses only channel zero and DATA, both encoded as zero.
	hcLookupHeader = 9
	// hcLookupMaxPayload is the Herdr wire limit, checked before allocation.
	hcLookupMaxPayload = 16 << 20
	// hcLookupReconnectDelay uses the same retry cadence as the Herdr observer.
	hcLookupReconnectDelay = time.Second
)

// startLookups publishes the first connection attempt before the server can
// accept a lookup. Its cleanup stops and reaps the helper before returning.
func (hc hcConnect) startLookups(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	first := newHCLookupSession(ctx)
	hc.lookup.Store(first)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hc.runLookups(ctx, first)
	}()
	return func() {
		cancel()
		<-done
	}
}

// runLookups opens a new helper when an exchange ends. A failed exchange stays
// visible until the next attempt starts, and no RPC is replayed.
func (hc hcConnect) runLookups(ctx context.Context, session *hcLookupSession) {
	for ctx.Err() == nil {
		err := hc.exchange(session.ctx, "hello", struct {
			Framed bool `json:"framed"`
		}{Framed: true}, session.receive)
		session.cancel(err)
		if ctx.Err() != nil {
			return
		}
		_, span := otel.Tracer("goa.design/chorus").Start(ctx, "chorus.hc.lookup_connection")
		err = context.Cause(session.ctx)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()

		timer := time.NewTimer(hcLookupReconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		session = newHCLookupSession(ctx)
		hc.lookup.Store(session)
	}
}

// newHCLookupSession prepares the request table for one connection attempt.
func newHCLookupSession(parent context.Context) *hcLookupSession {
	ctx, cancel := context.WithCancelCause(parent)
	return &hcLookupSession{
		ctx: ctx, cancel: cancel, ready: make(chan struct{}),
		writing: make(chan struct{}, 1), pending: make(map[int]chan hcPacket),
	}
}

// call uses this session once. Cancellation while awaiting a reply retires
// just that request. It can still finish on the Herdr side.
func (s *hcLookupSession) call(ctx context.Context, method string, params any) (hcPacket, error) {
	select {
	case <-ctx.Done():
		return hcPacket{}, fmt.Errorf("wait for hc %s connection: %w", method, context.Cause(ctx))
	case <-s.ctx.Done():
		return hcPacket{}, fmt.Errorf("wait for hc %s connection: %w", method, context.Cause(s.ctx))
	case <-s.ready:
	}

	// Register before writing so the reader can deliver an immediate reply.
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	reply := make(chan hcPacket, 1)
	s.pending[id] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	data, err := json.Marshal(hcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return hcPacket{}, fmt.Errorf("encode hc %s request: %w", method, err)
	}
	if err := s.write(ctx, data); err != nil {
		return hcPacket{}, fmt.Errorf("write hc %s: %w", method, err)
	}

	written := time.Now()
	select {
	case <-ctx.Done():
		err := context.Cause(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w (reply wait %dms)", err, time.Since(written).Milliseconds())
		}
		return hcPacket{}, fmt.Errorf("read hc %s reply: %w", method, err)
	case <-s.ctx.Done():
		return hcPacket{}, fmt.Errorf("read hc %s reply: %w", method, context.Cause(s.ctx))
	case packet := <-reply:
		return packet, nil
	}
}

// write holds the pipe for one complete frame. A canceled caller can interrupt
// the write, and a partial frame ends the connection.
func (s *hcLookupSession) write(ctx context.Context, data []byte) error {
	if len(data) > hcLookupMaxPayload {
		return errors.New("request exceeds the Herdr frame limit")
	}
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	case s.writing <- struct{}{}:
	}
	defer func() { <-s.writing }()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := context.Cause(s.ctx); err != nil {
		return err
	}

	frame := make([]byte, hcLookupHeader, hcLookupHeader+len(data))
	binary.LittleEndian.PutUint32(frame[5:], uint32(len(data)))
	frame = append(frame, data...)
	setDeadline := func(deadline time.Time) {
		if err := s.input.SetWriteDeadline(deadline); err != nil {
			s.cancel(fmt.Errorf("set hc lookup write deadline: %w", err))
		}
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		setDeadline(time.Now())
		close(interrupted)
	})
	n, err := s.input.Write(frame)
	if !stop() {
		// Wait for the callback and clear its deadline while this call still
		// owns the pipe. A later writer cannot inherit the expired deadline.
		<-interrupted
		setDeadline(time.Time{})
	}
	if n != len(frame) && err == nil {
		err = io.ErrShortWrite
	}
	// A deadline can leave the stream at either frame boundary. Partial
	// frames and other pipe errors require a fresh connection.
	atBoundary := n == 0 || n == len(frame)
	if err != nil && (!atBoundary || !errors.Is(err, os.ErrDeadlineExceeded)) {
		s.cancel(err)
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// receive publishes a negotiated connection and reads its replies until the
// helper closes or sends a malformed frame.
func (s *hcLookupSession) receive(hello hcPacket, input *os.File, output io.Reader) error {
	if hello.Error != nil {
		return fmt.Errorf("hc hello: %s", hello.Error.Message)
	}
	var negotiation struct {
		Framed bool `json:"framed"`
	}
	if err := json.Unmarshal(hello.Result, &negotiation); err != nil {
		return fmt.Errorf("decode hc hello: %w", err)
	}
	if hello.JSONRPC != "2.0" || !negotiation.Framed {
		return errors.New("hc hello did not accept framed lookups")
	}
	s.input = input
	close(s.ready)

	for {
		reply, err := readHCLookupReply(output)
		if err != nil {
			return fmt.Errorf("read hc lookup frame: %w", err)
		}
		s.mu.Lock()
		running := s.pending[reply.ID]
		delete(s.pending, reply.ID)
		unexpected := reply.ID > s.nextID
		s.mu.Unlock()
		if unexpected {
			return fmt.Errorf("hc lookup sent an unexpected reply ID %d", reply.ID)
		}
		if running != nil {
			running <- reply
		}
	}
}

// readHCLookupReply reads one channel-zero DATA frame containing an RPC reply.
// Check its advertised size before reading the payload.
func readHCLookupReply(r io.Reader) (hcPacket, error) {
	var header [hcLookupHeader]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return hcPacket{}, err
	}
	length := binary.LittleEndian.Uint32(header[5:])
	if binary.LittleEndian.Uint32(header[:4]) != 0 || header[4] != 0 || length > hcLookupMaxPayload {
		return hcPacket{}, errors.New("invalid Herdr lookup frame header")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return hcPacket{}, err
	}
	var reply hcPacket
	if err := json.Unmarshal(payload, &reply); err != nil {
		return hcPacket{}, err
	}
	hasError := reply.Error != nil
	hasResult := len(reply.Result) > 0
	if reply.JSONRPC != "2.0" || reply.ID <= 0 || reply.Method != "" || hasError == hasResult {
		return hcPacket{}, errors.New("invalid Herdr lookup reply")
	}
	return reply, nil
}
