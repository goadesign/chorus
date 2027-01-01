// This file assigns readable agent names before a participant first joins.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
	"goa.design/pulse/rmap"
)

type (
	// nameReservation ties an issued name to a dashboard start in one swarm.
	nameReservation struct {
		Swarm   string `json:"swarm"`
		Attempt string `json:"attempt"`
	}

	// issuedNameState tells registration whether Chorus issued a spelling and
	// whether its first join has saved the participant's subscriptions.
	issuedNameState string
)

const (
	// nameStemLength reserves room for a hyphen and a positive int64 suffix.
	nameStemLength = 12
	// nameCounterPrefix keeps the last decided number for each stem across swarms.
	nameCounterPrefix = "chorus:agent-name-counter:"
	// nameExceptions records only skipped numbers and issued names still
	// waiting for first use. Completed names need no entry beyond the counter.
	nameExceptions = "chorus:agent-name-exceptions"
	// nameReservationPrefix stores each first-use record for one online window.
	nameReservationPrefix = "chorus:agent-name-reservation:"
	// unissuedName and skippedName leave the spelling to existing explicit callers.
	unissuedName issuedNameState = ""
	skippedName  issuedNameState = "skipped"
	// awaitingFirstJoin keeps an issued name private until its first join completes.
	awaitingFirstJoin issuedNameState = "awaiting-join"
	// issuedAndJoined allows ordinary registration under the exact issued spelling.
	issuedAndJoined issuedNameState = "joined"
)

// reserveLaunchName holds a spelling for the accepted dashboard attempt. It
// advances the counter with each reservation or skip. The assigned terminal
// prepares the participant before the coding client runs.
func (s *Service) reserveLaunchName(ctx context.Context, swarm, attempt string) (string, error) {
	encoded, err := json.Marshal(nameReservation{Swarm: swarm, Attempt: attempt})
	if err != nil {
		return "", err
	}
	return s.reserveAgentName(ctx, "peer", swarm, encoded)
}

// reserveAgentName decides the next unoccupied name for stem on the shared
// counter. A dashboard start also saves the launch attempt that can claim it.
func (s *Service) reserveAgentName(ctx context.Context, stem, swarm string, reservation []byte) (string, error) {
	for {
		last, err := s.rdb.Get(ctx, nameCounterPrefix+stem).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return "", fmt.Errorf("read the last decided agent name: %w", err)
		}
		if last == math.MaxInt64 {
			return "", fmt.Errorf("%w: no agent names remain for %q", errInvalidCallerState, stem)
		}
		name := stem + "-" + strconv.FormatInt(last+1, 10)
		reserved, err := s.reserveNameCandidate(ctx, stem, name, last, swarm, reservation)
		if errors.Is(err, redis.TxFailedErr) {
			continue
		}
		if err != nil {
			return "", err
		}
		if reserved {
			return name, nil
		}
	}
}

// reserveNameCandidate serializes with an explicit registration of any
// spelling of this name and with publication into its exact inbox. The Redis
// transaction also checks the counter and global bindings at commit, so a
// displaced attempt cannot overwrite a newer reservation or participant.
func (s *Service) reserveNameCandidate(
	ctx context.Context, stem, name string, last int64, swarm string, reservation []byte,
) (bool, error) {
	ctx, releaseName, err := acquireHandleLease(ctx, s.rdb, name)
	if err != nil {
		return false, err
	}
	defer releaseName()
	ctx, releaseSpelling, err := acquireSpellingLease(ctx, s.rdb, name)
	if err != nil {
		return false, err
	}
	defer releaseSpelling()
	ctx, releaseInbox, err := acquireLease(ctx, s.rdb, semaphoreName(swarm, "@"+name))
	if err != nil {
		return false, err
	}
	defer releaseInbox()

	var reserved bool
	err = s.rdb.Watch(ctx, func(tx *redis.Tx) error {
		current, err := tx.Get(ctx, nameCounterPrefix+stem).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if current != last {
			return redis.TxFailedErr
		}
		handles, err := tx.HKeys(ctx, agentSwarmHashKey).Result()
		if err != nil {
			return err
		}
		occupied := false
		for _, handle := range handles {
			if strings.EqualFold(handle, name) {
				occupied = true
				break
			}
		}
		if !occupied {
			fields, err := tx.HKeys(ctx, agentNamesHash).Result()
			if err != nil {
				return err
			}
			for _, field := range fields {
				original, owner := strings.CutPrefix(field, "owner:")
				if field == spellingField(name) || (owner && strings.EqualFold(original, name)) {
					occupied = true
					break
				}
			}
		}
		if !occupied {
			occupied, err = s.retainedNameReference(ctx, swarm, name)
			if err != nil {
				return err
			}
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, nameCounterPrefix+stem, last+1, 0)
			if occupied {
				pipe.HSet(ctx, nameExceptions, name, string(skippedName))
			} else {
				pipe.HSet(ctx, nameExceptions, name, string(awaitingFirstJoin))
				if reservation != nil {
					pipe.Set(ctx, nameReservationPrefix+name, reservation, s.onlineWindow)
				}
			}
			return nil
		})
		reserved = !occupied && err == nil
		return err
	}, nameCounterPrefix+stem, agentSwarmHashKey, agentNamesHash)
	if err != nil {
		return false, fmt.Errorf("decide agent name %q: %w", name, err)
	}
	return reserved, nil
}

// retainedNameReference checks only the requested swarm. It uses a temporary
// read of that swarm so an allocation cannot open an unused swarm permanently.
func (s *Service) retainedNameReference(ctx context.Context, swarm, name string) (bool, error) {
	state, err := rmap.Join(ctx, swarmStateMapName(swarm), s.rdb, rmap.WithSlidingTTL(s.swarmTTL))
	if err != nil {
		return false, err
	}
	defer state.Close()
	return snapshotRetainsName(state.Map(), name)
}

// snapshotRetainsName checks the state records that reserve a spelling
// even before a registration receives its first message.
func snapshotRetainsName(state map[string]string, name string) (bool, error) {
	for key, value := range state {
		if handle, ok := strings.CutPrefix(key, prefixAgent); ok && strings.EqualFold(handle, name) {
			return true, nil
		}
		if inbox, ok := strings.CutPrefix(key, prefixHead+"@"); ok && strings.EqualFold(inbox, name) && parseSeq(value) > 0 {
			return true, nil
		}
		if strings.HasPrefix(key, prefixPin) {
			var pin messageEvent
			if err := json.Unmarshal([]byte(value), &pin); err != nil {
				return false, fmt.Errorf("read the current pin before reserving an agent name: %w", err)
			}
			if lead, ok := declaredLead(pin.Text); ok && strings.EqualFold(lead, name) {
				return true, nil
			}
		}
	}
	return false, nil
}

// readIssuedName checks the global decision for a spelling. Swarm records can
// expire independently of the decision, including when its agent already joined.
func readIssuedName(ctx context.Context, rdb *redis.Client, handle string) (issuedNameState, error) {
	stem, number, ok := numberedAgentName(handle)
	if !ok {
		return unissuedName, nil
	}
	pipe := rdb.TxPipeline()
	last := pipe.Get(ctx, nameCounterPrefix+stem)
	exception := pipe.HGet(ctx, nameExceptions, strings.ToLower(handle))
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return unissuedName, err
	}
	decided, err := last.Int64()
	if errors.Is(err, redis.Nil) || err == nil && number > decided {
		return unissuedName, nil
	}
	if err != nil {
		return unissuedName, err
	}
	value, err := exception.Result()
	if errors.Is(err, redis.Nil) {
		return issuedAndJoined, nil
	}
	if err != nil {
		return unissuedName, err
	}
	switch issuedNameState(value) {
	case skippedName:
		return unissuedName, nil
	case awaitingFirstJoin:
		return awaitingFirstJoin, nil
	default:
		return unissuedName, fmt.Errorf("unexpected agent name state for %q", handle)
	}
}

// numberedAgentName recognizes exactly the spellings the allocator can use.
// Twelve ASCII letters, a hyphen and a signed 64-bit positive decimal suffix
// fit inside the existing 32-byte handle budget.
func numberedAgentName(handle string) (stem string, number int64, valid bool) {
	stem, suffix, ok := strings.Cut(strings.ToLower(handle), "-")
	if !ok || len(stem) < 1 || len(stem) > nameStemLength {
		return "", 0, false
	}
	for _, c := range stem {
		if c < 'a' || c > 'z' {
			return "", 0, false
		}
	}
	number, err := strconv.ParseInt(suffix, 10, 64)
	return stem, number, err == nil && number > 0 && strconv.FormatInt(number, 10) == suffix
}

// agentNameStem uses the first word of ASCII letters in the role. Roles
// without one use peer, and every stem fits the numbered handle contract.
func agentNameStem(role string) string {
	words := strings.FieldsFunc(strings.ToLower(role), func(r rune) bool { return r < 'a' || r > 'z' })
	if len(words) == 0 {
		return "peer"
	}
	return words[0][:min(len(words[0]), nameStemLength)]
}

// readNameReservation loads the dashboard start that may claim this name.
func readNameReservation(ctx context.Context, rdb *redis.Client, handle string) (nameReservation, error) {
	raw, err := rdb.Get(ctx, nameReservationPrefix+handle).Bytes()
	if err != nil {
		return nameReservation{}, err
	}
	var reservation nameReservation
	err = json.Unmarshal(raw, &reservation)
	return reservation, err
}

// acceptIssuedRecipient refuses addresses whose issued names have no way to
// return. Dormant agents still receive direct messages. A lead must also
// be a current subscriber of the named channel.
func (s *swarmHandle) acceptIssuedRecipient(ctx context.Context, handle, channel string) (bool, error) {
	state, err := readIssuedName(ctx, s.rdb, handle)
	if err != nil || state == unissuedName {
		return false, err
	}
	raw, _ := s.state.Get(agentMapKey(handle))
	record, _ := parseAgentRecord(raw)
	if state != issuedAndJoined || strings.ToLower(handle) != handle || !record.IssuedName {
		return false, fmt.Errorf("%w: issued agent %q has not joined this swarm", errInvalidCallerState, handle)
	}
	if record.ended() {
		return false, fmt.Errorf("%w: @%s's registration ended and its name is retired. Check who for an agent to contact", errInvalidCallerState, handle)
	}
	if channel != "" {
		subs, _ := s.state.GetValues(subMapKey(handle))
		if !slices.Contains(subs, channel) || !s.isRegistered(handle) {
			return false, fmt.Errorf("%w: issued agent %q has not joined %s", errInvalidCallerState, handle, channel)
		}
	}
	return true, nil
}

// admitName reports whether Chorus issued the name. A retained issued name
// can resume its registration. Only the Join that owns a first assignment or
// a prepared dashboard launch can claim a name that has never joined.
func (s *Service) admitName(
	ctx context.Context, name participantName, model string, record agentRecord,
) (bool, error) {
	handle := name.handle
	state, err := readIssuedName(ctx, s.rdb, handle)
	if err != nil {
		return false, err
	}
	if state == unissuedName {
		return false, nil
	}
	if strings.ToLower(handle) != handle || isHTTPParticipant(model) {
		return false, fmt.Errorf("%w: use the exact agent name that Chorus reserved", errInvalidCallerState)
	}
	if !record.Forgetting && record.InitialChannel != nil &&
		record.Origin != nil && record.Origin.LaunchAttempt != "" {
		return true, nil
	}
	if state == issuedAndJoined {
		if record.IssuedName && !record.ended() {
			return true, nil
		}
		return false, fmt.Errorf("%w: Chorus already issued %q. Open a new terminal with Add agent, or join independently with another name", errHandleInUse, handle)
	}
	if name.firstJoin {
		return true, nil
	}
	return false, fmt.Errorf("%w: this issued name has not joined here; use the terminal opened for it or choose a different name", errInvalidCallerState)
}
