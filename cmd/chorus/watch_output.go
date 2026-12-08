// This file stops a blocking watch when its output loses its reader.
package main

import (
	"context"
	"io"
	"os"
)

// watchOutputContext cancels collection when a pipe or socket loses its peer.
// Closing the stop pipe releases the kernel wait when the command exits first.
func watchOutputContext(ctx context.Context, out io.Writer) (context.Context, func()) {
	file, ok := out.(*os.File)
	if !ok {
		return ctx, func() {}
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		return ctx, func() {}
	}
	output, err := file.SyscallConn()
	if err != nil {
		return ctx, func() {}
	}
	reader, stop, err := os.Pipe()
	if err != nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var closed bool
		err := output.Control(func(fd uintptr) {
			closed = waitForClosedOutput(int(fd), int(reader.Fd()))
		})
		if err == nil && closed {
			cancel()
		}
	}()
	return ctx, func() {
		stop.Close()
		<-done
		reader.Close()
		cancel()
	}
}
