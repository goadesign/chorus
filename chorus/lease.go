// This file holds Redis leases while a registration or publication is changing.
package chorus

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/semaphore"
)

const (
	// publishLeaseTTL bounds how long a crashed replica can hold a target's
	// 1-slot publication semaphore before Redis automatically reclaims it.
	publishLeaseTTL = 15 * time.Second

	// publishHeartbeatInterval sets how often an active publication lease renews
	// its expiry in Redis.
	publishHeartbeatInterval = 5 * time.Second
)

// acquireLease waits for the single-holder Redis lease called name and returns
// a context that is cancelled if the lease is lost, plus the function that
// gives the lease back. A server that stops while holding the lease loses it
// after publishLeaseTTL. Use the returned context for the work done under the
// lease and defer release as soon as acquisition succeeds.
func acquireLease(ctx context.Context, rdb *redis.Client, name string) (context.Context, func(), error) {
	sem, err := semaphore.New(
		rdb,
		name,
		1,
		semaphore.WithLeaseTTL(publishLeaseTTL),
		semaphore.WithHeartbeatInterval(publishHeartbeatInterval),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create lease %s: %w", name, err)
	}
	lease, err := sem.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire lease %s: %w", name, err)
	}
	release := func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishHeartbeatInterval)
		defer cancel()
		if err := lease.Release(releaseCtx); err != nil {
			// The lease expires on its own if Redis cannot release it. A result
			// already saved under the lease remains valid.
			trace.SpanFromContext(ctx).RecordError(fmt.Errorf("release lease %s: %w", name, err))
		}
	}
	return lease.Context(), release, nil
}

// acquireTargetLease gives a caller exclusive use of the channel or inbox while
// it checks and updates that target. Use the returned context for the work so a
// lost lease cancels it, and defer release as soon as acquisition succeeds.
func (s *swarmHandle) acquireTargetLease(ctx context.Context, target string) (context.Context, func(), error) {
	return acquireLease(ctx, s.rdb, semaphoreName(s.name, target))
}
