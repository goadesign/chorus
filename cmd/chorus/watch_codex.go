// This file offers one fixed notification to the local Codex conversation
// after Chorus records that the idle watch may attempt it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"time"

	"github.com/goadesign/chorus/chorus"
	genwatchclient "github.com/goadesign/chorus/gen/http/watch/client"
	genwatch "github.com/goadesign/chorus/gen/watch"
	"github.com/google/uuid"
	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"
)

const (
	// codexWakeCue tells the intended conversation to fetch its own unread messages.
	codexWakeCue = "[Chorus notification] Check your unread messages with Chorus read."
	// codexQueueTimeout bounds startup and the single queue submission.
	codexQueueTimeout = 30 * time.Second
	// codexOwnerRetryDelay gives Herdr time to recover before another claim
	// starts a terminal lookup.
	codexOwnerRetryDelay = time.Second
)

// runCodexWatch claims one notification for the invoking conversation, then
// exits after attempting to queue the fixed cue. It reconnects only while
// waiting for a grant. A lost grant stays recorded by Chorus and cannot lead
// to a second offer for that position. Queue submission is attempted once.
func runCodexWatch(
	ctx context.Context, baseURL *url.URL, agent, from string, wait time.Duration,
	rearmCommand string, out io.Writer,
) error {
	if !chorus.IsLoopbackHost(baseURL.Host) {
		return errors.New("chorus watch -codex requires a local Chorus server")
	}
	thread := os.Getenv("CODEX_THREAD_ID")
	id, err := uuid.Parse(thread)
	if err != nil || id == uuid.Nil || id.String() != thread {
		return errors.New("chorus watch -codex requires a valid CODEX_THREAD_ID from the local Codex session")
	}
	codex, err := exec.LookPath("codex")
	if err != nil {
		return fmt.Errorf("find Codex for chorus watch -codex: %w", err)
	}

	// A local grant must come directly from the configured server.
	client := genwatchclient.NewClient(
		baseURL.Scheme,
		baseURL.Host,
		watchHTTPClient{&http.Client{
			Transport: terminalClaimTransport{http.DefaultTransport},
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}},
		goahttp.RequestEncoder,
		goahttp.ResponseDecoder,
		false,
	)
	claim := client.ClaimWake()
	payload := &genwatch.ClaimWakePayload{Agent: agent, ThreadID: thread}
	if lifetime := processLifetime(os.Getpid()); lifetime != "" {
		payload.ProcessLifetime = &lifetime
	}
	if from != "" {
		payload.From = &from
	}
	deadline := time.Now().Add(wait)
	var (
		reconnect watchReconnect
		armed     bool
	)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return writeWatchOutput(out, fmt.Sprintf(
				"No notification queued. Before ending another turn, run `%s`.", rearmCommand,
			))
		}
		payload.WaitSec = watchWaitSeconds(remaining)
		if !armed {
			// Probe briefly on the first claim so Chorus verifies the caller
			// and admits the watch before confirming that the turn may end.
			payload.WaitSec = 1
		}
		requestWait := min(remaining, time.Duration(payload.WaitSec)*time.Second+watchRequestGrace)
		claimCtx, cancel := context.WithTimeout(ctx, requestWait)
		raw, err := claim(claimCtx, payload)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(deadline) {
				continue
			}
			if reconnect.retryClaim(ctx, deadline, err) {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("Chorus did not return a Codex wake grant. Use Chorus read to recover messages: %w", err)
		}
		reconnect = watchReconnect{}
		if raw.(*genwatch.ClaimWakeResult).Granted && time.Now().Before(deadline) {
			break
		}
		if !armed && time.Now().Before(deadline) {
			armed = true
			if err := writeWatchOutput(out, fmt.Sprintf(
				"Idle wake armed for @%s. You can end this turn.", agent,
			)); err != nil {
				return err
			}
		}
	}

	// The grant may already be durable even if the subprocess or its reply fails.
	queueCtx, cancel := context.WithTimeout(ctx, codexQueueTimeout)
	defer cancel()
	if err := exec.CommandContext(queueCtx, codex, "queue", "--thread", thread, "--message", codexWakeCue).Run(); err != nil {
		if queueCtx.Err() != nil {
			err = errors.Join(err, queueCtx.Err())
		}
		return fmt.Errorf("Codex queue acceptance could not be confirmed. Use Chorus read to recover messages: %w", err)
	}
	return writeWatchOutput(out, "Codex accepted a Chorus notification. Messages stay unread until Chorus read.")
}

// retryClaim waits before retrying an eligible claim failure. A temporary
// terminal lookup failure can recover until the requested watch ends. Its
// reply proves the daemon is reachable and ends the previous interruption.
func (r *watchReconnect) retryClaim(ctx context.Context, deadline time.Time, err error) bool {
	if watchLeaseLost(err) || watchInUse(err) {
		return r.wait(ctx, deadline, err)
	}
	var serviceErr *goa.ServiceError
	if errors.As(err, &serviceErr) {
		if serviceErr.Name != "watch_owner_unavailable" || !serviceErr.Temporary {
			return false
		}
		*r = watchReconnect{}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(codexOwnerRetryDelay, time.Until(deadline))):
			return true
		}
	}
	var clientErr *goahttp.ClientError
	return errors.As(err, &clientErr) && clientErr.Retryable() && r.wait(ctx, deadline, err)
}
