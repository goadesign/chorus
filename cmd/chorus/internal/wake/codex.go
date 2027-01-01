// Package wake submits a notification to the local coding client after
// Chorus grants one wake attempt.
package wake

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

const (
	// codexWakeCue tells the intended conversation to fetch its unread messages.
	codexWakeCue = "[Chorus notification] Check your unread messages with Chorus read."
	// codexQueueTimeout bounds startup and the single queue submission.
	codexQueueTimeout = 30 * time.Second
)

// QueueCodex submits the fixed unread cue once to an already selected thread.
// The grant may be durable even when the subprocess or its reply fails.
func QueueCodex(ctx context.Context, executable, thread string) error {
	queueCtx, cancel := context.WithTimeout(ctx, codexQueueTimeout)
	defer cancel()
	if err := exec.CommandContext(queueCtx, executable, "queue", "--thread", thread, "--message", codexWakeCue).Run(); err != nil {
		if queueCtx.Err() != nil {
			err = errors.Join(err, queueCtx.Err())
		}
		return fmt.Errorf("Codex queue acceptance could not be confirmed. Use Chorus read to recover messages: %w", err)
	}
	return nil
}
