//go:build darwin || linux

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRunWatchStopsWhenOutputReaderCloses keeps the launcher alive and closes
// its output reader during a blocked collect. Both the command and the HTTP
// request must exit even when nobody sends a message.
func TestRunWatchStopsWhenOutputReaderCloses(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			t.Error(err)
			return
		}
		close(requestStarted)
		select {
		case <-req.Context().Done():
			close(requestCanceled)
		case <-ctx.Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(stop)

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { reader.Close() })
	done := make(chan error, 1)
	go func() {
		defer writer.Close()
		done <- runWatch([]string{"api", "-addr", server.Listener.Addr().String(), "-wait", "10s"}, writer)
	}()
	select {
	case <-requestStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not start collecting")
	}
	require.NoError(t, reader.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("watch kept waiting after its output reader closed")
	}
	select {
	case <-requestCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the server did not observe the canceled collect")
	}
}
