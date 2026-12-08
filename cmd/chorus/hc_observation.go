// This file connects a browser observation to Herdr through hc connect.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
)

type (
	// hcObservationConnection owns one hc process and its two pipe ends.
	hcObservationConnection struct {
		io.Reader
		io.Writer
		// close unblocks in-flight reads and writes and reaps the process.
		close func() error
	}
)

// observeConnection opens a transparent byte transport. The caller negotiates
// framed mode and owns the helper until it closes the connection.
func (hc hcConnect) observeConnection(ctx context.Context) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, hc.binary, "connect")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open Herdr input: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return nil, fmt.Errorf("open Herdr output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start Herdr connection: %w", err)
	}
	return &hcObservationConnection{
		Reader: stdout,
		Writer: stdin,
		close: func() error {
			cancel()
			err := errors.Join(stdin.Close(), stdout.Close())
			// Closing the pane intentionally terminates the helper. A wait
			// failure apart from the process's exit still matters to cleanup.
			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				err = errors.Join(err, waitErr)
			}
			return err
		},
	}, nil
}

// Close terminates the helper and waits for it to exit.
func (c *hcObservationConnection) Close() error {
	return c.close()
}
