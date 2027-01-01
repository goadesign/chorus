// This file lets external tests exercise a dashboard name reservation and
// control the send lease used to save answers from earlier dashboard replies.
package chorus

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// ReserveLaunchNameForTest reserves the dashboard attempt's name without
// starting a terminal, so tests can isolate the naming rules across servers.
func (s *Service) ReserveLaunchNameForTest(ctx context.Context, swarm, attempt string) (string, error) {
	return s.reserveLaunchName(ctx, swarm, attempt)
}

// SetEarlierAnswersLeaseWait sets how long New, or a swarm's first open,
// waits for an inbox's send lease while it saves the answers of earlier
// dashboard replies, and returns a function that restores the previous wait.
// Tests that call it must not run in parallel.
func SetEarlierAnswersLeaseWait(wait time.Duration) (restore func()) {
	previous := earlierAnswersLeaseWait
	earlierAnswersLeaseWait = wait
	return func() { earlierAnswersLeaseWait = previous }
}

// HoldTargetLease takes the send lease of target in swarm, as a send does,
// and keeps it until release is called.
func HoldTargetLease(ctx context.Context, rdb *redis.Client, swarm, target string) (release func(), err error) {
	_, release, err = acquireLease(ctx, rdb, semaphoreName(swarm, target))
	return release, err
}
