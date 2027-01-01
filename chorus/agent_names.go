// This file assigns readable agent names before a participant first joins.
package chorus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"goa.design/pulse/rmap"
)

type (
	// allocatedAgentName tells the requesting MCP client exactly what to pass
	// to its first Join. The claim is private to that tool exchange.
	allocatedAgentName struct {
		Agent     string    `json:"agent"`
		NameClaim string    `json:"name_claim"`
		ExpiresAt time.Time `json:"expires_at"`
	}

	// nameReservation authorizes a manual caller or an assigned terminal to
	// join the named swarm during the first-use window. After a successful
	// Join, Registration identifies the only registration eligible for replay.
	nameReservation struct {
		Swarm        string `json:"swarm"`
		ClaimDigest  string `json:"claim_digest,omitempty"`
		Attempt      string `json:"attempt,omitempty"`
		Registration string `json:"registration,omitempty"`
	}

	// nameAdmission records whether this caller proved an issued name and
	// whether Join still has to publish its first registration.
	nameAdmission struct {
		issued      bool
		firstJoin   bool
		reservation *nameReservation
	}
)

const (
	// nameCounterPrefix keeps the last decided number for each stem across swarms.
	nameCounterPrefix = "chorus:agent-name-counter:"
	// nameSkips keeps only numbers the allocator left to legacy callers.
	nameSkips = "chorus:agent-name-skips"
	// nameReservationPrefix stores each first-use record for one online window.
	nameReservationPrefix = "chorus:agent-name-reservation:"
)

// reserveLaunchName holds a spelling for the accepted dashboard attempt. It
// creates no participant; the assigned terminal prepares it through the
// existing launch path before the coding client runs.
func (s *Service) reserveLaunchName(ctx context.Context, swarm, attempt string) (string, error) {
	return s.reserveAgentName(ctx, "peer", nameReservation{Swarm: swarm, Attempt: attempt})
}

// reserveManualName returns a private claim because a manual caller can use
// Chorus without a terminal or a client-specific conversation identifier.
func (s *Service) reserveManualName(ctx context.Context, swarm, stem string) (allocatedAgentName, error) {
	claim := rand.Text()
	agent, err := s.reserveAgentName(ctx, stem, nameReservation{
		Swarm: swarm, ClaimDigest: nameClaimDigest(claim),
	})
	if err != nil {
		return allocatedAgentName{}, err
	}
	return allocatedAgentName{Agent: agent, NameClaim: claim, ExpiresAt: s.clock().UTC().Add(s.onlineWindow)}, nil
}

// reserveAgentName decides one candidate at a time. The counter advances
// together with either the reservation or an explicit record that the number
// was skipped. A skipped number remains available to an explicit caller.
func (s *Service) reserveAgentName(ctx context.Context, stem string, wanted nameReservation) (string, error) {
	encoded, err := json.Marshal(wanted)
	if err != nil {
		return "", err
	}
	for {
		last, err := s.rdb.Get(ctx, nameCounterPrefix+stem).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return "", fmt.Errorf("read the last decided agent name: %w", err)
		}
		if last == math.MaxInt64 {
			return "", fmt.Errorf("%w: this role has no remaining names; choose another short role", errInvalidCallerState)
		}
		name := stem + "-" + strconv.FormatInt(last+1, 10)
		reserved, err := s.reserveNameCandidate(ctx, stem, name, last, wanted.Swarm, encoded)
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
			occupied, err = s.retainedNameReference(ctx, swarm, name)
			if err != nil {
				return err
			}
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, nameCounterPrefix+stem, last+1, 0)
			if occupied {
				pipe.SAdd(ctx, nameSkips, name)
			} else {
				pipe.Set(ctx, nameReservationPrefix+name, reservation, s.onlineWindow)
			}
			return nil
		})
		reserved = !occupied && err == nil
		return err
	}, nameCounterPrefix+stem, agentSwarmHashKey)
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
	for key, value := range state.Map() {
		if handle, ok := strings.CutPrefix(key, prefixAgent); ok && strings.EqualFold(handle, name) {
			return true, nil
		}
		if key == headMapKey("@"+name) && parseSeq(value) > 0 {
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

// issuedAgentName distinguishes a number Chorus handed out from a spelling
// it skipped. Case variants of an issued name cannot claim another identity.
func issuedAgentName(ctx context.Context, rdb *redis.Client, handle string) (bool, error) {
	stem, number, ok := numberedAgentName(handle)
	if !ok {
		return false, nil
	}
	pipe := rdb.TxPipeline()
	last := pipe.Get(ctx, nameCounterPrefix+stem)
	skipped := pipe.SIsMember(ctx, nameSkips, strings.ToLower(handle))
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return false, err
	}
	decided, err := last.Int64()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	wasSkipped, err := skipped.Result()
	return number <= decided && !wasSkipped, err
}

// numberedAgentName recognizes exactly the spellings the allocator can use.
// Twelve ASCII letters, a hyphen and a signed 64-bit positive decimal suffix
// fit inside the existing 32-byte handle budget.
func numberedAgentName(handle string) (stem string, number int64, valid bool) {
	stem, suffix, ok := strings.Cut(strings.ToLower(handle), "-")
	if !ok || len(stem) < 1 || len(stem) > 12 {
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

// readNameReservation loads a live first-use claim or its replay record.
func readNameReservation(ctx context.Context, rdb *redis.Client, handle string) (nameReservation, error) {
	raw, err := rdb.Get(ctx, nameReservationPrefix+handle).Bytes()
	if err != nil {
		return nameReservation{}, err
	}
	var reservation nameReservation
	err = json.Unmarshal(raw, &reservation)
	return reservation, err
}

// nameClaimDigest keeps the first-use proof itself out of Redis.
func nameClaimDigest(claim string) string {
	digest := sha256.Sum256([]byte(claim))
	return hex.EncodeToString(digest[:])
}

// accepts proves that the manual caller holds this reservation for its swarm.
func (r nameReservation) accepts(swarm, claim string) bool {
	return r.Swarm == swarm && r.ClaimDigest != "" &&
		subtle.ConstantTimeCompare([]byte(r.ClaimDigest), []byte(nameClaimDigest(claim))) == 1
}

// acceptIssuedRecipient refuses a provisional or forgotten issued name.
// Direct messages may reach a joined agent that is still retained after
// departure. A lead must also be a current subscriber of the named channel.
func (s *swarmHandle) acceptIssuedRecipient(ctx context.Context, handle, channel string) (bool, error) {
	issued, err := issuedAgentName(ctx, s.rdb, handle)
	if err != nil || !issued {
		return issued, err
	}
	raw, _ := s.state.Get(agentMapKey(handle))
	record, _ := parseAgentRecord(raw)
	if strings.ToLower(handle) != handle || !record.IssuedName || record.Forgetting {
		return false, fmt.Errorf("%w: issued agent %q has not joined this swarm", errInvalidCallerState, handle)
	}
	if channel != "" {
		subs, _ := s.state.GetValues(subMapKey(handle))
		if !slices.Contains(subs, channel) || !s.isRegistered(handle) {
			return false, fmt.Errorf("%w: issued agent %q has not joined %s", errInvalidCallerState, handle, channel)
		}
	}
	return true, nil
}

// admitName checks an issued spelling against its first-use proof or an
// existing issued registration in this swarm. A supplied claim never gains
// permission to act as an explicit or differently registered participant.
func (s *Service) admitName(
	ctx context.Context, handle, swarm, model, claim string, record agentRecord, joining bool,
) (nameAdmission, error) {
	issued, err := issuedAgentName(ctx, s.rdb, handle)
	if err != nil {
		return nameAdmission{}, err
	}
	if !issued && claim == "" {
		return nameAdmission{}, nil
	}
	if !issued || strings.ToLower(handle) != handle || isHTTPParticipant(model) {
		return nameAdmission{}, fmt.Errorf("%w: use the exact agent name that Chorus reserved", errInvalidCallerState)
	}
	if claim != "" {
		reserved, err := readNameReservation(ctx, s.rdb, handle)
		if errors.Is(err, redis.Nil) {
			if record.IssuedName && !record.Forgetting {
				return nameAdmission{}, fmt.Errorf("%w: the name claim expired; join again with the same name and omit the claim", errInvalidCallerState)
			}
			return nameAdmission{}, fmt.Errorf("%w: the name claim expired; allocate a new name before joining", errInvalidCallerState)
		}
		if err != nil {
			return nameAdmission{}, err
		}
		if !joining || !reserved.accepts(swarm, claim) || record.Forgetting ||
			(reserved.Registration != "" && reserved.Registration != record.RegistrationID) {
			return nameAdmission{}, fmt.Errorf("%w: the name claim does not permit this registration", errInvalidCallerState)
		}
		return nameAdmission{issued: true, firstJoin: !record.IssuedName, reservation: &reserved}, nil
	}
	if record.IssuedName && !record.Forgetting {
		return nameAdmission{issued: true}, nil
	}
	if joining && record.InitialChannel != nil && record.Origin != nil && record.Origin.LaunchAttempt != "" {
		return nameAdmission{issued: true, firstJoin: true}, nil
	}
	return nameAdmission{}, fmt.Errorf("%w: this issued name has not joined here; use its original claim or allocate a new name", errInvalidCallerState)
}

// redeemNameReservation limits retries to the original registration and
// retains the original deadline. The first registration can be published only
// after this comparison and update commit together.
func (s *swarmHandle) redeemNameReservation(
	ctx context.Context, handle, registration string, expected nameReservation,
) error {
	key := nameReservationPrefix + handle
	return s.rdb.Watch(ctx, func(tx *redis.Tx) error {
		raw, err := tx.Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			return fmt.Errorf("%w: the name claim expired; allocate a new name before joining", errInvalidCallerState)
		}
		if err != nil {
			return err
		}
		var current nameReservation
		if err = json.Unmarshal(raw, &current); err != nil {
			return err
		}
		if current != expected {
			return fmt.Errorf("%w: the name claim no longer permits this registration", errInvalidCallerState)
		}
		current.Registration = registration
		encoded, err := json.Marshal(current)
		if err != nil {
			return err
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.SetArgs(ctx, key, encoded, redis.SetArgs{Mode: "XX", KeepTTL: true})
			return nil
		})
		return err
	}, key)
}
