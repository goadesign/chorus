// Package chorus coordinates agents across isolated swarms with Pulse and Redis.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/goadesign/chorus/chorus/internal/caller"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

type (
	// Service implements genchorus.Service, coordinating multiple agents across
	// isolated swarms using Pulse replicated maps, streams, and semaphores.
	Service struct {
		// rdb is the shared Redis client backing all Pulse primitives.
		rdb *redis.Client
		// swarmTTL is the sliding TTL applied to swarm replicated maps and streams.
		swarmTTL time.Duration
		// streamMaxLen is the maximum number of messages retained per stream.
		streamMaxLen int
		// onlineWindow is the inactivity duration after which an idle agent is no longer reachable.
		onlineWindow time.Duration
		// clock returns the current time; injectable for deterministic tests.
		clock func() time.Time
		// tracer records OpenTelemetry spans for Chorus tool invocations.
		tracer trace.Tracer
		// terminalBindings is present only when the running daemon owns Herdr labels.
		terminalBindings *hcdriver.Bindings
		// terminalTitles presents a name in the registered program's desktop pane.
		terminalTitles TerminalTitles
		// watchProcessMatches verifies the local watch's ancestry for a bound owner.
		watchProcessMatches func(process, owner string) caller.ProcessMatch
		// terminalObservation opens a dedicated connection for each browser pane.
		terminalObservation func(context.Context) (io.ReadWriteCloser, error)
		// agentLauncher starts agents beside a verified channel team in Herdr.
		agentLauncher AgentLauncher
		// mu guards swarms and closed.
		mu sync.Mutex
		// swarms holds active per-swarm replicated map handles keyed by swarm name.
		swarms map[string]*swarmHandle
		// closed reports whether Close has been called.
		closed bool
	}

	// Option configures a Service instance at construction time.
	Option func(*Service)
)

const (
	// defaultSwarmTTL is the default sliding TTL for swarm state and streams.
	defaultSwarmTTL = 24 * time.Hour

	// defaultStreamMaxLen is the default maximum retained messages per channel or DM stream.
	defaultStreamMaxLen = 500

	// defaultOnlineWindow is the default inactivity window after which an
	// agent is no longer reachable and becomes dormant.
	defaultOnlineWindow = 5 * time.Minute

	// healthPingTimeout bounds the Redis ping executed during GET /healthz probes.
	healthPingTimeout = 500 * time.Millisecond
)

var (
	// ErrServerStopping marks HTTP request cancellation caused by daemon
	// shutdown. HTTP hosts use it as the cancellation cause of their base context.
	ErrServerStopping = errors.New("Chorus is shutting down")
)

// New constructs a Chorus Service backed by rdb. Callers should invoke Close
// when shutting down to release active Pulse replicated map subscriptions.
//
// In this release, New first saves the answers of exact dashboard replies
// that an earlier release published, so their questions stay answered once
// the replies are trimmed or expire. It does so in every swarm that a binding
// or a retained channel closure names. A swarm that nothing names is
// converted when this Service first opens it for a later join or post, for
// the replies still retained then. Construct the Service before serving any
// request, and stop servers of the earlier release first. The step reads
// each inbox's retained messages once, and the person's own inbox once more
// for its questions, so it takes as long as their number needs. It fails
// when Redis cannot be read or another server keeps an inbox's send lease
// for more than 30 seconds; New then returns the error and no Service, and a
// later New completes the step.
func New(rdb *redis.Client, opts ...Option) (*Service, error) {
	if rdb == nil {
		return nil, errors.New("chorus: redis client is required")
	}
	svc := &Service{
		rdb:          rdb,
		swarmTTL:     defaultSwarmTTL,
		streamMaxLen: defaultStreamMaxLen,
		onlineWindow: defaultOnlineWindow,
		clock:        time.Now,
		tracer:       otel.Tracer(instrumentationName),
		swarms:       make(map[string]*swarmHandle),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	if svc.swarmTTL <= 0 {
		return nil, errors.New("chorus: swarm TTL must be positive")
	}
	if svc.streamMaxLen <= 0 {
		return nil, errors.New("chorus: stream max length must be positive")
	}
	if svc.onlineWindow <= 0 {
		return nil, errors.New("chorus: online window must be positive")
	}
	if svc.clock == nil {
		return nil, errors.New("chorus: clock function must not be nil")
	}
	if svc.terminalObservation != nil && svc.terminalBindings == nil {
		return nil, errors.New("chorus: terminal observation requires Herdr bindings")
	}
	// New has no caller context: the step's only wait, for an inbox's send
	// lease, carries its own bound.
	if err := svc.saveEarlierAnswers(context.Background()); err != nil {
		return nil, fmt.Errorf("chorus: save the answers of earlier dashboard replies: %w", err)
	}
	return svc, nil
}

// WithSwarmTTL configures the sliding expiration for swarm state and message
// streams. Dashboard acknowledgements are part of the swarm state.
func WithSwarmTTL(ttl time.Duration) Option {
	return func(s *Service) {
		s.swarmTTL = ttl
	}
}

// WithStreamMaxLen configures the maximum number of messages retained in each
// channel or direct-message stream.
func WithStreamMaxLen(maxLen int) Option {
	return func(s *Service) {
		s.streamMaxLen = maxLen
	}
}

// WithOnlineWindow configures how long an agent remains reachable after its
// last call, watcher heartbeat, or verified terminal presence check. After
// that an agent becomes dormant but stays registered and subscribed.
func WithOnlineWindow(window time.Duration) Option {
	return func(s *Service) {
		s.onlineWindow = window
	}
}

// WithClock overrides the time source used for agent liveness timestamps.
func WithClock(clock func() time.Time) Option {
	return func(s *Service) {
		s.clock = clock
	}
}

// Close stops all active Pulse replicated map subscriptions owned by s.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	handles := make([]*swarmHandle, 0, len(s.swarms))
	for _, h := range s.swarms {
		handles = append(handles, h)
	}
	clear(s.swarms)
	s.mu.Unlock()

	for _, h := range handles {
		h.close()
	}
	return nil
}

// Ping verifies connectivity to the backing Redis instance with a short bounded
// timeout, returning an error if the service is closed or Redis is unreachable.
func (s *Service) Ping(ctx context.Context) error {
	if s == nil || s.rdb == nil {
		return errors.New("chorus: service or redis client is nil")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("chorus: service is closed")
	}
	s.mu.Unlock()

	pingCtx, cancel := context.WithTimeout(ctx, healthPingTimeout)
	defer cancel()
	return s.rdb.Ping(pingCtx).Err()
}
