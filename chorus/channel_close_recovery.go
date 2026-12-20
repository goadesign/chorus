// Channel close recovery only follows pointers saved by a close operation.
// It verifies the committed generation before doing work or retiring a pointer.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"
	"goa.design/pulse/rmap"
)

// checkChannelCloses completes notices interrupted by a process exit and
// retires discovery pointers when the corresponding stream expires.
func (s *Service) checkChannelCloses(ctx context.Context) error {
	entries, err := s.rdb.HGetAll(ctx, closingChannelsHash).Result()
	if err != nil {
		return fmt.Errorf("list channel closes for recovery: %w", err)
	}
	var failures []error
	for key, generation := range entries {
		swarm, channel, ok := strings.Cut(key, ":")
		if !ok {
			continue
		}
		if err := s.checkChannelClose(ctx, swarm, channel, generation); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// checkChannelClose opens a swarm replica only when there is saved work to
// finish, and acquires the channel lease before any mutation.
func (s *Service) checkChannelClose(ctx context.Context, swarm, channel, generation string) error {
	probe := &swarmHandle{name: swarm, rdb: s.rdb, swarmTTL: s.swarmTTL, streamMaxLen: s.streamMaxLen}
	current, err := probe.currentChannelGeneration(ctx, channel)
	if err != nil {
		return err
	}
	fields, err := rmap.ReadFields(ctx, swarmStateMapName(swarm), s.rdb, channelCloseKey(channel))
	if err != nil {
		return err
	}
	rec, err := readChannelClose(fields[channelCloseKey(channel)])
	if err != nil {
		return err
	}
	if rec.Generation == generation && (current == generation || current == "") {
		if rec.ArchivedAt != 0 {
			retained, err := probe.archivedHistoryRetained(ctx, channel, rec)
			if err != nil || retained {
				return err
			}
			sw, err := s.swarm(ctx, swarm)
			if err != nil {
				return err
			}
			return sw.retireClosePointer(ctx, channel, generation)
		}
		if rec.closing() || !rec.NoticeDone {
			sw, err := s.swarm(ctx, swarm)
			if err != nil {
				return err
			}
			return sw.recoverChannelClose(ctx, channel, generation)
		}
	}
	return probe.retireClosePointer(ctx, channel, generation)
}

// recoverChannelClose rechecks the exact indexed lifetime before publishing.
func (s *swarmHandle) recoverChannelClose(ctx context.Context, channel, expected string) error {
	ctx, unlock, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer unlock()
	generation, rec, err := s.currentChannelClose(ctx, channel)
	if errors.Is(err, errCloseChannelMissing) {
		return nil
	}
	if err != nil || generation != expected && !(generation == "" && rec.Generation == expected) {
		return err
	}
	if _, err := s.settleChannelClose(ctx, channel, rec); err != nil {
		return err
	}
	return nil
}

// retireClosePointer rechecks the pointer, decision, and stream under the
// same channel lease the writer holds. It removes no retained history.
func (s *swarmHandle) retireClosePointer(ctx context.Context, channel, generation string) error {
	ctx, unlock, err := s.acquireTargetLease(ctx, channel)
	if err != nil {
		return err
	}
	defer unlock()
	key := s.name + ":" + channel
	fields, err := rmap.ReadFields(ctx, swarmStateMapName(s.name), s.rdb, channelCloseKey(channel))
	if err != nil {
		return err
	}
	rec, err := readChannelClose(fields[channelCloseKey(channel)])
	if err != nil {
		return err
	}
	current, err := s.currentChannelGeneration(ctx, channel)
	if err != nil {
		return err
	}
	indexed, err := s.rdb.HGet(ctx, closingChannelsHash, key).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	if err != nil || indexed != generation {
		return err
	}
	currentClose := rec.Generation == generation && (current == generation || current == "")
	if currentClose && rec.ArchivedAt == 0 && (rec.closing() || !rec.NoticeDone) {
		return nil
	}
	if currentClose && rec.ArchivedAt != 0 {
		retained, err := s.archivedHistoryRetained(ctx, channel, rec)
		if err != nil || retained {
			return err
		}
		// The archive is no longer readable. Retire its old topic, pin and
		// subscriptions before a later Join can establish a new lifetime.
		if s.state == nil {
			return nil
		}
		if err := s.state.Sync(ctx); err != nil {
			return fmt.Errorf("sync expired archive: %w", err)
		}
		if err := s.purgeChannel(ctx, channel, s.state.Map()); err != nil {
			return err
		}
	}
	if err := s.rdb.HDel(ctx, closingChannelsHash, key).Err(); err != nil {
		return fmt.Errorf("retire channel close pointer: %w", err)
	}
	return nil
}
