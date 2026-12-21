// This file gives the external tests of package chorus_test access to the
// parts of an upgrade they must control: how long a Service saving the
// answers of earlier dashboard replies waits for an inbox's send lease, and
// that lease itself.
package chorus

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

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
