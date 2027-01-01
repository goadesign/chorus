// This file releases names only after their former registration and retained
// history no longer need them. Reuse checks the data, not a separate timer.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"
)

// releaseUnusedNames lets a new claim reuse the names of an owner whose data
// has expired. The caller holds the contested spelling's lease. No lease for
// the old participant is taken: the transaction rechecks its binding and the
// saved name history before releasing its names.
func (s *Service) releaseUnusedNames(ctx context.Context, name string) error {
	address, err := resolveAgentName(ctx, s.rdb, name, false)
	if err != nil {
		return err
	}
	if address.Names.FirstID == "" {
		address, err = resolveAgentName(ctx, s.rdb, name, true)
		if err != nil || address.Names.FirstID == "" {
			return err
		}
	}
	bound, err := agentBinding(ctx, s.rdb, address.Key)
	if err != nil || bound != "" {
		return err
	}
	retained, err := s.retainedAgentHistory(ctx, address)
	if err != nil || retained {
		return err
	}
	for {
		err = s.rdb.Watch(ctx, func(tx *redis.Tx) error {
			active, err := tx.HExists(ctx, agentSwarmHashKey, address.Key).Result()
			if err != nil || active {
				return err
			}
			names, err := namesOf(ctx, tx, address.Key)
			if err != nil || names.FirstID != address.Names.FirstID {
				return err
			}
			fields := []string{agentNameField(address.Key)}
			for _, spelling := range names.Spellings {
				field := spellingField(spelling)
				owner, err := tx.HGet(ctx, agentNamesHash, field).Result()
				if err != nil && !errors.Is(err, redis.Nil) {
					return err
				}
				if owner == address.Key {
					fields = append(fields, field)
				}
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.HDel(ctx, agentNamesHash, fields...)
				return nil
			})
			return err
		}, agentNamesHash, agentSwarmHashKey)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
}

// retainedAgentHistory checks the swarm's saved references and streams. A
// departed roster row, a pin, or a retained message still reserves the
// spelling, including a message this participant sent to someone else's inbox.
func (s *Service) retainedAgentHistory(ctx context.Context, address agentAddress) (bool, error) {
	sw, err := openSwarm(ctx, s.rdb, address.Names.Swarm, s.swarmTTL, s.streamMaxLen, s.onlineWindow,
		s.clock, s.releaseTerminal, s.verifyBoundProcess, s.ownerIdentity)
	if err != nil {
		return false, fmt.Errorf("read retired agent's history: %w", err)
	}
	defer sw.close()
	snap := sw.state.Map()
	if address.Names.FirstID == "" {
		if retained, err := snapshotRetainsName(snap, address.Key); err != nil || retained {
			return retained, err
		}
	}
	if _, exists := snap[agentMapKey(address.Key)]; exists {
		return true, nil
	}
	inbox, _, err := sw.snapshotTarget(ctx, "@"+address.Key)
	if err != nil || len(inbox) != 0 {
		return len(inbox) != 0, err
	}
	for key, raw := range snap {
		if strings.HasPrefix(key, prefixPin) {
			pin, ok := readChannelPin(raw)
			if !ok || address.hasMessage(pin) {
				return true, nil
			}
		}
		target, channel := strings.CutPrefix(key, prefixChannel)
		if !channel {
			// A send can save its entry and stop before publishing the head.
			var sequenced bool
			target, sequenced = strings.CutPrefix(key, prefixSeq)
			if !sequenced || !strings.HasPrefix(target, "@") || target == "@"+address.Key {
				continue
			}
		}
		events, _, err := sw.snapshotTarget(ctx, target)
		if err != nil {
			return false, err
		}
		messages, undecoded, err := storedMessages(ctx, events, target)
		if err != nil {
			return false, err
		}
		if undecoded != 0 {
			return true, nil
		}
		for _, message := range messages {
			if address.hasMessage(message.messageEvent) {
				return true, nil
			}
		}
	}
	return false, nil
}

// hasMessage reports whether the retained message still refers to this
// address. A broadcast to every member does not keep a departed name alive.
func (a agentAddress) hasMessage(message messageEvent) bool {
	addressees := message.addressees()
	for _, spelling := range a.Names.Spellings {
		if strings.EqualFold(message.Sender, spelling) || strings.EqualFold(message.SenderName, spelling) ||
			strings.EqualFold(message.ReplyToSender, spelling) || strings.EqualFold(message.IssuedLead, spelling) {
			return true
		}
		for _, name := range addressees {
			if strings.EqualFold(name, spelling) {
				return true
			}
		}
		if message.Audience != nil {
			for _, recipient := range message.Audience.Recipients {
				if strings.EqualFold(recipient, spelling) {
					return true
				}
			}
		}
	}
	return false
}
