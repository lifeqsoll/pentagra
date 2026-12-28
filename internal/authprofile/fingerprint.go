package authprofile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

// Fingerprint returns a stable digest of the normalized, non-secret profile
// configuration. Credential reference names participate in the digest so a
// resume cannot silently bind a saved actor alias to a different account.
// The digest does not expose the references or credential values.
func (profile Profile) Fingerprint() (string, error) {
	profile.Actors = append([]Actor(nil), profile.Actors...)
	profile.OptionalSeeds = append([]ObjectSeed(nil), profile.OptionalSeeds...)
	profile.FunctionAccess = append([]FunctionAccessExpectation(nil), profile.FunctionAccess...)
	for index := range profile.OptionalSeeds {
		profile.OptionalSeeds[index].ObjectIDs = append([]string(nil), profile.OptionalSeeds[index].ObjectIDs...)
	}
	for index := range profile.FunctionAccess {
		profile.FunctionAccess[index].AllowRoles = append([]string(nil), profile.FunctionAccess[index].AllowRoles...)
		profile.FunctionAccess[index].DenyRoles = append([]string(nil), profile.FunctionAccess[index].DenyRoles...)
	}
	normalized, err := normalize(profile)
	if err != nil {
		return "", err
	}
	sort.Slice(normalized.Actors, func(i, j int) bool { return normalized.Actors[i].ID < normalized.Actors[j].ID })
	for index := range normalized.OptionalSeeds {
		sort.Strings(normalized.OptionalSeeds[index].ObjectIDs)
	}
	sort.Slice(normalized.OptionalSeeds, func(i, j int) bool {
		left, right := normalized.OptionalSeeds[i], normalized.OptionalSeeds[j]
		if left.ActorID != right.ActorID {
			return left.ActorID < right.ActorID
		}
		if left.ObjectSet != right.ObjectSet {
			return left.ObjectSet < right.ObjectSet
		}
		return strings.Join(left.ObjectIDs, "\x00") < strings.Join(right.ObjectIDs, "\x00")
	})
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}
