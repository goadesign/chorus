// This file opens and closes the shared state of one swarm.
package chorus

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"goa.design/pulse/rmap"
)

type (
	// swarmHandle encapsulates the Pulse replicated map and Redis stream/semaphore
	// naming conventions for a single isolated agent swarm.
	swarmHandle struct {
		// name is the URL-safe swarm identifier.
		name string
		// rdb is the shared Redis client used for streams and semaphores.
		rdb *redis.Client
		// state is the in-memory replicated map ("chorus:<swarm>:state").
		state *rmap.Map
		// swarmTTL is the sliding expiration applied to state and message streams.
		swarmTTL time.Duration
		// streamMaxLen is the maximum messages retained per channel or DM stream.
		streamMaxLen int
		// onlineWindow is the duration since last activity within which a handle remains reachable.
		onlineWindow time.Duration
		// clock returns the current time for presence timestamps and heartbeats.
		clock func() time.Time
		// onLeft lets the daemon release a terminal after a final leave is saved.
		onLeft func(context.Context, string, string)
		// verifyTerminal asks Herdr whether the process bound to a handle's
		// terminal still runs, before that handle's expiry is recorded.
		verifyTerminal func(context.Context, string, string) (bool, error)
		// ownerIdentity checks the particular Herdr program a pending join names.
		ownerIdentity func(context.Context, string, string, string) (string, bool, error)
		// watchMu guards watching.
		watchMu sync.Mutex
		// watching tracks agent handles with an active blocking watch on this swarm handle.
		watching map[string]*activeWatch
	}
)

// openSwarm joins the Pulse replicated map backing the named swarm and returns
// its handle.
func openSwarm(
	ctx context.Context,
	rdb *redis.Client,
	name string,
	swarmTTL time.Duration,
	streamMaxLen int,
	onlineWindow time.Duration,
	clock func() time.Time,
	onLeft func(context.Context, string, string),
	verifyTerminal func(context.Context, string, string) (bool, error),
	ownerIdentity func(context.Context, string, string, string) (string, bool, error),
) (*swarmHandle, error) {
	state, err := rmap.Join(ctx, swarmStateMapName(name), rdb, rmap.WithSlidingTTL(swarmTTL))
	if err != nil {
		return nil, fmt.Errorf("join swarm %q state map: %w", name, err)
	}
	return &swarmHandle{
		name:           name,
		rdb:            rdb,
		state:          state,
		swarmTTL:       swarmTTL,
		streamMaxLen:   streamMaxLen,
		onlineWindow:   onlineWindow,
		clock:          clock,
		onLeft:         onLeft,
		verifyTerminal: verifyTerminal,
		ownerIdentity:  ownerIdentity,
		watching:       make(map[string]*activeWatch),
	}, nil
}

// close stops the swarm's replicated map subscription.
func (s *swarmHandle) close() {
	s.state.Close()
}
