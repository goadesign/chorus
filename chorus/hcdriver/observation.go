// This file opens a read-only connection to a local Herdr terminal. The event
// subscription and terminal share one framed connection and close together.
package hcdriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

type (
	// Observation carries the current screen and new output while the same
	// participant owns the terminal. One reader calls Next. Credit may be
	// granted from another goroutine.
	Observation struct {
		conn   io.ReadWriter
		reader *bufio.Reader
		write  sync.Mutex
		events uint32
		output uint32
		// terminal records the verified owner from the subscription response.
		terminal Terminal
		// partial holds the one event line that spans multiple Herdr frames.
		partial []byte
	}

	// TerminalPaint carries either output bytes or a change in the grid size.
	// Output is nil for a size change.
	TerminalPaint struct {
		// Output contains the raw bytes accepted by a terminal renderer.
		Output []byte
		// Cols and Rows are the grid dimensions for a size change.
		Cols, Rows uint16
	}

	// observationReply carries the result of one Herdr JSON-RPC call. The
	// observer sends at most one request at a time.
	observationReply struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}

	// observationFrame is a Herdr packet after the framed hello.
	observationFrame struct {
		channel uint32
		kind    byte
		body    []byte
	}
)

const (
	// Herdr sends a nine-byte little-endian header before each frame body.
	observationData byte = iota
	observationCredit
	observationClose
	observationResize

	// Herdr allows 16 MiB per framed message and 4 MiB of event backlog.
	observationFrameLimit = 16 << 20
	observationEventLimit = 4 << 20
)

// ErrTerminalUnavailable means a browser cannot verify a live participant
// binding. It also signals a binding lost before the first paint.
var ErrTerminalUnavailable = errors.New("participant has no verified local terminal")

// ObservableHandles reads one local Herdr inventory for the dashboard view.
// Every available handle has exactly one live, verified foreground owner.
func (b *Bindings) ObservableHandles(ctx context.Context, swarm string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, b.changeTimeout)
	defer cancel()
	terms, err := b.hc.Terminals(ctx, false)
	if err != nil {
		return nil, err
	}
	owners := b.observationOwners(terms, swarm)
	available := make(map[string]bool, len(owners))
	for handle, term := range owners {
		available[handle] = term.Address != ""
	}
	return available, nil
}

// Observe establishes the caller-owned connection in framed mode and checks
// the participant before asking Herdr for output. The caller closes conn when
// the pane closes or setup times out.
func (b *Bindings) Observe(
	conn io.ReadWriter, swarm, handle string,
) (*Observation, TerminalPaint, error) {
	o := &Observation{conn: conn, reader: bufio.NewReaderSize(conn, 64<<10)}
	// The hello request and reply are plain JSON lines. All later traffic is framed.
	const hello = `{"jsonrpc":"2.0","id":1,"method":"hello","params":{"framed":true}}` + "\n"
	if _, err := io.WriteString(conn, hello); err != nil {
		return nil, TerminalPaint{}, fmt.Errorf("write Herdr hello: %w", err)
	}
	line, err := o.reader.ReadSlice('\n')
	if err != nil {
		return nil, TerminalPaint{}, fmt.Errorf("read Herdr hello: %w", err)
	}
	var helloResult struct{ Framed bool }
	if err := decodeObservationReply(line, 1, &helloResult); err != nil {
		return nil, TerminalPaint{}, err
	}
	if !helloResult.Framed {
		return nil, TerminalPaint{}, errors.New("Herdr did not enter framed mode")
	}

	// Obtain the first matching inventory and its continued changes atomically.
	var sub struct {
		Channel   uint32
		Terminals []Terminal
	}
	filter := map[string]any{"labels": map[string]string{swarmLabel: swarm, handleLabel: handle}}
	if err := o.call(2, "events.subscribe", filter, &sub); err != nil {
		return nil, TerminalPaint{}, fmt.Errorf("subscribe to Herdr terminal: %w", err)
	}
	o.terminal = b.observationOwners(sub.Terminals, swarm)[handle]
	if o.terminal.Address == "" {
		return nil, TerminalPaint{}, ErrTerminalUnavailable
	}
	if sub.Channel == 0 {
		return nil, TerminalPaint{}, errors.New("Herdr did not open an event channel")
	}
	o.events = sub.Channel

	// Recheck the terminal identity and owner returned by attach before sending
	// its size or initial paint to the dashboard.
	var attached struct {
		Channel  uint32
		Terminal struct {
			Terminal
			Cols, Rows uint16
		}
	}
	params := map[string]any{
		"terminal": o.terminal.Address, "observe": true, "history": 200,
		"resize_notifications": true, "cols": 80, "rows": 24,
	}
	if err := o.call(3, "terminal.attach", params, &attached); err != nil {
		if err == io.EOF {
			return nil, TerminalPaint{}, ErrTerminalUnavailable
		}
		return nil, TerminalPaint{}, fmt.Errorf("attach to Herdr terminal: %w", err)
	}
	term := attached.Terminal.Terminal
	if term.Address != o.terminal.Address || !labelsMatch(term, swarm, handle) ||
		boundProcessIdentity(term) != boundProcessIdentity(o.terminal) || !b.canObserve(term) {
		return nil, TerminalPaint{}, ErrTerminalUnavailable
	}
	if attached.Channel == 0 || attached.Channel == o.events ||
		attached.Terminal.Cols == 0 || attached.Terminal.Rows == 0 {
		return nil, TerminalPaint{}, errors.New("Herdr returned an invalid terminal attachment")
	}
	o.output = attached.Channel
	return o, TerminalPaint{Cols: attached.Terminal.Cols, Rows: attached.Terminal.Rows}, nil
}

// observationOwners uses the same foreground proof for the roster and the
// stream. A second live terminal with the same labels defeats uniqueness.
func (b *Bindings) observationOwners(terms []Terminal, swarm string) map[string]Terminal {
	owners := make(map[string]Terminal)
	for _, term := range terms {
		handle := term.Labels[handleLabel]
		if term.Labels[swarmLabel] != swarm || !handleName.MatchString(handle) {
			continue
		}
		verified := b.canObserve(term)
		if !verified && !b.running(term) {
			continue
		}
		_, duplicate := owners[handle]
		if duplicate || !verified {
			owners[handle] = Terminal{}
			continue
		}
		owners[handle] = term
	}
	return owners
}

// canObserve requires the foreground process to be the same one Chorus
// originally bound, even if the terminal has since run other programs.
func (b *Bindings) canObserve(term Terminal) bool {
	pid, identity := boundPID(term), boundProcessIdentity(term)
	return term.Address != "" && !strings.Contains(term.Address, "/") &&
		term.PID != nil && roleRunning(term, b.shell) &&
		term.Foreground != nil && term.Foreground.PID == pid &&
		identity != "" && b.processIdentity(pid) == identity
}

// Next returns the next paint. EOF denotes a closed terminal or a binding the
// event stream can no longer verify. A dropped Herdr connection is an error.
func (o *Observation) Next() (TerminalPaint, error) {
	for {
		frame, err := o.readFrame()
		if err != nil {
			return TerminalPaint{}, err
		}
		switch frame.channel {
		case o.events:
			if err := o.checkEventFrame(frame); err != nil {
				return TerminalPaint{}, err
			}
		case o.output:
			switch {
			case frame.kind == observationClose:
				return TerminalPaint{}, io.EOF
			case frame.kind == observationData && len(frame.body) > 0:
				return TerminalPaint{Output: frame.body}, nil
			case frame.kind == observationResize && len(frame.body) == 4:
				cols := binary.LittleEndian.Uint16(frame.body)
				rows := binary.LittleEndian.Uint16(frame.body[2:])
				if cols == 0 || rows == 0 {
					return TerminalPaint{}, errors.New("Herdr returned an empty terminal grid")
				}
				return TerminalPaint{Cols: cols, Rows: rows}, nil
			default:
				return TerminalPaint{}, errors.New("Herdr returned an invalid terminal frame")
			}
		default:
			return TerminalPaint{}, errors.New("Herdr sent data on an unexpected channel")
		}
	}
}

// Credit acknowledges rendered terminal bytes. Nothing from the browser is
// written to Herdr as terminal input.
func (o *Observation) Credit(n uint32) error {
	return o.grant(o.output, n)
}

// call sends one framed JSON-RPC request. The event subscription can deliver
// ownership changes while the attach reply is still on its way.
func (o *Observation) call(id int, method string, params any, result any) error {
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if err != nil {
		return err
	}
	if err := o.writeFrame(0, observationData, req); err != nil {
		return err
	}
	for {
		frame, err := o.readFrame()
		if err != nil {
			return err
		}
		if frame.channel == 0 && frame.kind == observationData {
			return decodeObservationReply(frame.body, id, result)
		}
		if o.events == 0 || frame.channel != o.events {
			return errors.New("Herdr sent a reply on an unexpected channel")
		}
		if err := o.checkEventFrame(frame); err != nil {
			return err
		}
	}
}

// checkEventFrame validates completed lines before returning credit for them.
func (o *Observation) checkEventFrame(frame observationFrame) error {
	if frame.kind == observationClose {
		return io.EOF
	}
	if frame.kind != observationData || len(o.partial)+len(frame.body) > observationEventLimit {
		return errors.New("Herdr returned an invalid terminal event frame")
	}
	data := frame.body
	if len(o.partial) != 0 {
		data = append(o.partial, data...)
		o.partial = nil
	}
	for len(data) > 0 {
		line, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			o.partial = data
			break
		}
		if err := o.checkEvent(line); err != nil {
			return err
		}
		data = rest
	}
	return o.grant(o.events, uint32(len(frame.body)))
}

// checkEvent ends an observation at the first change to its selected owner.
// A missed notification cannot prove ownership held while events were lost.
func (o *Observation) checkEvent(line []byte) error {
	var notice struct {
		Method string
		Params struct {
			Type     string
			Terminal string
			Data     json.RawMessage
		}
	}
	if err := json.Unmarshal(line, &notice); err != nil {
		return fmt.Errorf("decode Herdr terminal event: %w", err)
	}
	switch notice.Method {
	case "missed":
		return io.EOF
	case "heartbeat":
		return nil
	case "event":
	default:
		return errors.New("Herdr returned an unknown terminal notification")
	}
	if strings.Contains(notice.Params.Terminal, "/") {
		return nil
	}
	if notice.Params.Terminal != o.terminal.Address {
		// The subscription includes only terminals with the participant's labels.
		// A new local terminal holding those labels makes the match ambiguous.
		switch notice.Params.Type {
		case "created", "restarted", "labels":
			return io.EOF
		}
		return nil
	}
	switch notice.Params.Type {
	case "created", "restarted", "lost", "finished", "removed":
		return io.EOF
	case "foreground":
		var fg *Foreground
		if err := json.Unmarshal(notice.Params.Data, &fg); err != nil {
			return err
		}
		if fg == nil || fg.PID != o.terminal.Foreground.PID {
			return io.EOF
		}
	case "labels":
		var change struct{ Labels map[string]string }
		if err := json.Unmarshal(notice.Params.Data, &change); err != nil {
			return err
		}
		for _, key := range []string{swarmLabel, handleLabel, boundLabel, processIdentityLabel} {
			if change.Labels[key] != o.terminal.Labels[key] {
				return io.EOF
			}
		}
	}
	return nil
}

// grant encodes Herdr's little-endian byte acknowledgement.
func (o *Observation) grant(channel, n uint32) error {
	var credit [4]byte
	binary.LittleEndian.PutUint32(credit[:], n)
	return o.writeFrame(channel, observationCredit, credit[:])
}

// readFrame keeps connection errors distinct from a normal stream closure.
func (o *Observation) readFrame() (observationFrame, error) {
	var header [9]byte
	if _, err := io.ReadFull(o.reader, header[:]); err != nil {
		return observationFrame{}, fmt.Errorf("read Herdr frame header: %w", err)
	}
	size := binary.LittleEndian.Uint32(header[5:])
	if size > observationFrameLimit {
		return observationFrame{}, fmt.Errorf("Herdr frame is too large: %d bytes", size)
	}
	f := observationFrame{channel: binary.LittleEndian.Uint32(header[:]), kind: header[4], body: make([]byte, size)}
	if _, err := io.ReadFull(o.reader, f.body); err != nil {
		return observationFrame{}, fmt.Errorf("read Herdr frame body: %w", err)
	}
	return f, nil
}

// writeFrame serializes JSON-RPC calls and credits from both streams.
func (o *Observation) writeFrame(channel uint32, kind byte, body []byte) error {
	var header [9]byte
	binary.LittleEndian.PutUint32(header[:], channel)
	header[4] = kind
	binary.LittleEndian.PutUint32(header[5:], uint32(len(body)))
	o.write.Lock()
	defer o.write.Unlock()
	if _, err := o.conn.Write(header[:]); err != nil {
		return fmt.Errorf("write Herdr frame header: %w", err)
	}
	if _, err := o.conn.Write(body); err != nil {
		return fmt.Errorf("write Herdr frame body: %w", err)
	}
	return nil
}

// decodeObservationReply validates the response to the one in-flight request.
// Herdr errors and frames are kept out of the browser and error attributes.
func decodeObservationReply(data []byte, id int, result any) error {
	var reply observationReply
	if err := json.Unmarshal(data, &reply); err != nil {
		return fmt.Errorf("decode Herdr reply: %w", err)
	}
	if reply.ID != id || len(reply.Result) == 0 ||
		len(reply.Error) != 0 && !bytes.Equal(reply.Error, []byte("null")) {
		return fmt.Errorf("Herdr rejected observation request %d", id)
	}
	if err := json.Unmarshal(reply.Result, result); err != nil {
		return fmt.Errorf("decode Herdr observation result: %w", err)
	}
	return nil
}
