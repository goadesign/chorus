// The name directory keeps the public names of renamed registrations. A name
// can change without moving the registration, its inbox, or its read positions.
package chorus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type (
	// agentNames records the spellings owned by one registration. The first
	// registration ID distinguishes this name history if the original key can
	// be used again after its history expires.
	agentNames struct {
		Swarm     string   `json:"swarm"`
		FirstID   string   `json:"first_id"`
		Current   string   `json:"current"`
		Spellings []string `json:"spellings"`
	}

	// agentAddress is the original registration key a caller addressed. A
	// legacy registration with no rename has no separate name record.
	agentAddress struct {
		Key   string
		Names agentNames
	}
)

// agentNamesHash contains current names and lookups by spelling. They are
// changed in the same Redis transaction, so a new spelling is usable as soon
// as it appears in the roster.
const agentNamesHash = "chorus:agent-names"

// agentNameLookup reads the name and its owner in one Redis call. Only new
// spellings use the folded lookup. Original keys can differ only in case on
// an older server, and both keep their registration and exact spelling.
var agentNameLookup = redis.NewScript(`
local key = redis.call('HGET', KEYS[1], ARGV[1])
if key then return {key, redis.call('HGET', KEYS[1], 'owner:' .. key)} end
if ARGV[2] == '' then return {} end
local names = redis.call('HGET', KEYS[1], 'owner:' .. ARGV[2])
if not names then return {} end
return {ARGV[2], names}
`)

// acquireSpellingLease orders a claim on a public spelling before any
// terminal label is written. A caller can already hold its participant lease,
// but never takes a second participant lease for the new name.
func acquireSpellingLease(ctx context.Context, db *redis.Client, name string) (context.Context, func(), error) {
	return acquireLease(ctx, db, "chorus:spelling:"+strings.ToLower(name))
}

// checkNewParticipantSpelling refuses original keys and names reserved for
// renamed participants. Existing addresses go through resolveAgentName.
func checkNewParticipantSpelling(ctx context.Context, db redis.Cmdable, key string) error {
	fields, err := db.HMGet(ctx, agentNamesHash, agentNameField(key), spellingField(key)).Result()
	if err != nil {
		return err
	}
	if fields[0] != nil || fields[1] != nil {
		return fmt.Errorf("%w: %q belongs to a current or retained name. Check who or choose another name", errHandleInUse, key)
	}
	return nil
}

// changeAgentName commits the displayed name and the address that points to
// it together. The caller holds the original participant and inbox leases.
// The watched keys also serialize with claims on other participant keys.
func (s *Service) changeAgentName(
	ctx context.Context, sw *swarmHandle, key, current, requested string,
) (agentNames, bool, error) {
	keys := []string{agentNamesHash, agentSwarmHashKey}
	if stem, _, numbered := numberedAgentName(requested); numbered {
		keys = append(keys, nameCounterPrefix+stem, nameExceptions)
	}
	var names agentNames
	var changed bool
	for {
		err := s.rdb.Watch(ctx, func(tx *redis.Tx) error {
			bound, err := tx.HGet(ctx, agentSwarmHashKey, key).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			if bound != sw.name {
				return fmt.Errorf("%w: this registration changed; call join before renaming", errInvalidCallerState)
			}
			names, err = namesOf(ctx, tx, key)
			if err != nil {
				return err
			}
			if names.Swarm != "" && names.Swarm != sw.name {
				return fmt.Errorf("%w: this name belongs to a retained registration in another swarm", errHandleInUse)
			}
			if names.Current == requested {
				return nil
			}
			if names.Current != current {
				return fmt.Errorf("%w: your current name is @%s; use it to rename", errInvalidCallerState, names.Current)
			}
			if !slices.Contains(names.Spellings, requested) {
				if err := s.checkRenameSpelling(ctx, tx, key, requested); err != nil {
					return err
				}
				names.Spellings = append(names.Spellings, requested)
			}
			names.Current = requested
			if names.FirstID == "" {
				raw, _ := sw.state.Get(agentMapKey(key))
				record, _ := parseAgentRecord(raw)
				names.Swarm, names.FirstID = sw.name, record.RegistrationID
				if names.FirstID == "" {
					names.FirstID = uuid.NewString()
				}
			}
			raw, err := json.Marshal(names)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.HSet(ctx, agentNamesHash, agentNameField(key), raw)
				if requested != key {
					pipe.HSet(ctx, agentNamesHash, spellingField(requested), key)
				}
				pipe.Publish(ctx, sw.viewEvents(), key)
				return nil
			})
			changed = err == nil
			return err
		}, keys...)
		if errors.Is(err, redis.TxFailedErr) {
			continue
		}
		return names, changed, err
	}
}

// checkRenameSpelling rejects names already owned by a participant or issued
// by the numbered allocator. The Redis transaction watches those claims.
func (s *Service) checkRenameSpelling(ctx context.Context, tx *redis.Tx, key, requested string) error {
	inUse := fmt.Errorf("%w: the name %q is already in use or retained", errHandleInUse, requested)
	if strings.EqualFold(requested, "all") {
		return inUse
	}
	exists, err := tx.HExists(ctx, agentNamesHash, spellingField(requested)).Result()
	if err != nil {
		return err
	}
	if exists {
		return inUse
	}
	for _, hash := range []string{agentSwarmHashKey, agentNamesHash} {
		fields, err := tx.HKeys(ctx, hash).Result()
		if err != nil {
			return err
		}
		for _, field := range fields {
			other := field
			if hash == agentNamesHash {
				var owner bool
				other, owner = strings.CutPrefix(field, "owner:")
				if !owner {
					continue
				}
			}
			if other != key && strings.EqualFold(other, requested) {
				return inUse
			}
		}
	}
	issued, err := readIssuedName(ctx, s.rdb, requested)
	if err != nil {
		return err
	}
	if issued != unissuedName {
		return inUse
	}
	retained, err := s.retainedNameInAnySwarm(ctx, requested)
	if err != nil {
		return err
	}
	if retained {
		return inUse
	}
	return nil
}

// retainedNameInAnySwarm checks the v1.19.5 history that predates the name
// directory. A swarm with no remaining members can still keep a mailbox or
// pin, so its state may no longer appear in the active registration index.
// Discover those Pulse map keys read-only, in batches, without opening them
// for the service lifetime. This runs only for a proposed new spelling.
func (s *Service) retainedNameInAnySwarm(ctx context.Context, name string) (bool, error) {
	const prefix, suffix = "map:chorus:", ":state:content"
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, prefix+"*"+suffix, 100).Result()
		if err != nil {
			return false, fmt.Errorf("find swarms retaining names: %w", err)
		}
		for _, key := range keys {
			swarm := strings.TrimSuffix(strings.TrimPrefix(key, prefix), suffix)
			if swarm == "" || strings.ContainsRune(swarm, ':') {
				continue
			}
			address := agentAddress{Key: name, Names: agentNames{Swarm: swarm, Spellings: []string{name}}}
			retained, err := s.retainedAgentHistory(ctx, address)
			if err != nil || retained {
				return retained, err
			}
		}
		if next == 0 {
			return false, nil
		}
		cursor = next
	}
}

// agentNameField identifies the current and earlier names of an original key.
func agentNameField(key string) string { return "owner:" + key }

// spellingField identifies the owner of a spelling that participates in rename.
func spellingField(name string) string { return "spelling:" + strings.ToLower(name) }

// resolveAgentName is the entry lookup for participant addresses. Exact
// addresses keep the case rules of Join and Send. A mention can resolve the
// same spelling after folding its case. Older data uses the name as its key.
func resolveAgentName(ctx context.Context, db *redis.Client, name string, mention bool) (agentAddress, error) {
	original := name
	if mention {
		original = ""
	}
	fields, err := agentNameLookup.Run(ctx, db, []string{agentNamesHash}, spellingField(name), original).StringSlice()
	if err != nil {
		return agentAddress{}, fmt.Errorf("look up agent name %q: %w", name, err)
	}
	if len(fields) == 0 {
		return agentAddress{Key: name}, nil
	}
	if len(fields) != 2 || fields[0] == "" || fields[1] == "" {
		return agentAddress{}, fmt.Errorf("agent name %q has no saved owner", name)
	}
	names, err := decodeAgentNames(fields[1])
	if err != nil {
		return agentAddress{}, fmt.Errorf("read names for agent %q: %w", fields[0], err)
	}
	if !mention && !slices.Contains(names.Spellings, name) {
		// Legacy registrations may differ only in letter case. Owning the
		// spelling used by a mention does not take over an exact address.
		return agentAddress{Key: name}, nil
	}
	return agentAddress{Key: fields[0], Names: names}, nil
}

// namesOf reads a registration's display names without resolving a supplied
// spelling again. The original key is also the name of an unrenamed agent.
func namesOf(ctx context.Context, db redis.Cmdable, key string) (agentNames, error) {
	raw, err := db.HGet(ctx, agentNamesHash, agentNameField(key)).Result()
	if errors.Is(err, redis.Nil) {
		return agentNames{Current: key, Spellings: []string{key}}, nil
	}
	if err != nil {
		return agentNames{}, fmt.Errorf("read names for agent %q: %w", key, err)
	}
	return decodeAgentNames(raw)
}

// publicName names an agent in a new notice. A registration in another
// swarm cannot rename a participant in this swarm's retained history.
func (s *swarmHandle) publicName(ctx context.Context, key string) (string, error) {
	names, err := namesOf(ctx, s.rdb, key)
	if err != nil {
		return "", err
	}
	if names.Swarm != s.name {
		return key, nil
	}
	return names.Current, nil
}

// swarmDisplayNames returns the public names for the original keys a view
// already needs. Earlier swarm history keeps its own names when a key moves.
func (s *swarmHandle) swarmDisplayNames(ctx context.Context, handles []string) (map[string]string, error) {
	if len(handles) == 0 {
		return nil, nil
	}
	fields := make([]string, len(handles))
	for i, key := range handles {
		fields[i] = agentNameField(key)
	}
	values, err := s.rdb.HMGet(ctx, agentNamesHash, fields...).Result()
	if err != nil {
		return nil, fmt.Errorf("read public names in swarm %q: %w", s.name, err)
	}
	names := make(map[string]string)
	for i, value := range values {
		if value == nil {
			continue
		}
		raw, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("invalid public name for %q", handles[i])
		}
		entry, err := decodeAgentNames(raw)
		if err != nil {
			return nil, err
		}
		if s.name == entry.Swarm && handles[i] != entry.Current {
			names[handles[i]] = entry.Current
		}
	}
	return names, nil
}

// decodeAgentNames rejects a damaged record instead of giving its names to
// an unrelated registration.
func decodeAgentNames(raw string) (agentNames, error) {
	var names agentNames
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return agentNames{}, fmt.Errorf("decode saved agent names: %w", err)
	}
	if names.Swarm == "" || names.FirstID == "" || names.Current == "" ||
		!slices.Contains(names.Spellings, names.Current) {
		return agentNames{}, errors.New("invalid saved agent names")
	}
	return names, nil
}
