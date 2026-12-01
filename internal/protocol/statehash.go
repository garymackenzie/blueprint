package protocol

import (
	"crypto/sha256"
	"strconv"
	"strings"
	"unicode/utf8"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// ResourceKeyString is the canonical encoding of a resource key for the
// state hash: "<layer number>\x00<apiVersion>\x00<kind>\x00<namespace>\x00<name>".
// NUL can't appear in a valid key field (ValidResourceKey), so no two keys
// encode alike, even with "/" in names (Redfish paths, files). It must
// never change within a protocol version (ADR-0007).
func ResourceKeyString(k *agentv1.ResourceKey) string {
	return strings.Join([]string{
		strconv.Itoa(int(k.GetLayer())), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(),
	}, "\x00")
}

// MaxLayer is the largest layer number accepted (stored as a smallint).
// Unknown layers up to it are allowed, for newer agents.
const MaxLayer = 32767

// ValidResourceKey reports whether a key and resource version can be stored
// and hashed unambiguously: a layer in 1..MaxLayer, valid UTF-8 without NUL
// in every field, and a non-empty kind and name.
func ValidResourceKey(k *agentv1.ResourceKey, resourceVersion string) bool {
	if k.GetLayer() < 1 || k.GetLayer() > MaxLayer || k.GetKind() == "" || k.GetName() == "" {
		return false
	}
	for _, f := range []string{k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(), resourceVersion} {
		if !utf8.ValidString(f) || strings.ContainsRune(f, 0) {
			return false
		}
	}
	return true
}

// StateHash fingerprints an agent's whole observed state (ADR-0007): the XOR
// of SHA-256("<key>\x00<resourceVersion>") over every resource. It doesn't
// depend on order and can be updated one resource at a time, so the hub
// keeps it current per change instead of re-reading every resource. Keys are
// unique within an agent's state, so no entry cancels another. It detects
// divergence; it is not a security mechanism.
type StateHash [sha256.Size]byte

// resourceDigest is one resource's contribution to the hash.
func resourceDigest(k *agentv1.ResourceKey, resourceVersion string) StateHash {
	return sha256.Sum256([]byte(ResourceKeyString(k) + "\x00" + resourceVersion))
}

// Add includes a resource at a version. Adding the same entry again removes
// it, so replacing a version is Remove(old) then Add(new).
func (h *StateHash) Add(k *agentv1.ResourceKey, resourceVersion string) {
	d := resourceDigest(k, resourceVersion)
	for i := range h {
		h[i] ^= d[i]
	}
}

// Remove takes a resource at a version out of the hash.
func (h *StateHash) Remove(k *agentv1.ResourceKey, resourceVersion string) {
	h.Add(k, resourceVersion) // XOR is its own inverse
}

// Bytes returns the hash as sent in Heartbeat.state_hash and
// StateSnapshot.state_hash.
func (h StateHash) Bytes() []byte { return h[:] }

// HashOf returns the state hash of a set of resources.
func HashOf(resources []*agentv1.Resource) StateHash {
	var h StateHash
	for _, r := range resources {
		h.Add(r.GetKey(), r.GetResourceVersion())
	}
	return h
}

// ParseStateHash converts a wire hash; ok is false if it has the wrong length.
func ParseStateHash(b []byte) (h StateHash, ok bool) {
	if len(b) != len(h) {
		return h, false
	}
	copy(h[:], b)
	return h, true
}
