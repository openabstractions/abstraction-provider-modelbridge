package bridge

import (
	"fmt"
	"path"
	"slices"

	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// BoundEntry is one entry of a manifest bound on this machine: its manifest
// role, its digest and size as the store published them, and where its
// bytes lie (MODELBRIDGE-L19). It is provider-side data.
type BoundEntry struct {
	Role    string
	Digest  string
	Size    int64
	Binding ObjectBinding
}

// Entries binds each entry of the manifest whose id is id, in the first
// store in report order that publishes it, for the entries whose role is
// in roles. The id is the manifest id alone: no name or locator matches. An
// id no store publishes is ErrUnknownObject, and so is a manifest none of
// whose entries has one of roles. A pickle entry is ErrPickle
// (MODELBRIDGE-L20). An entry with no digest is bound with Digest empty.
// A name-addressed id does not cover its digests: when two stores publish
// the id with different digests on those entries, the id is
// ErrAmbiguousObject and no store is bound (architect ruling 2026-12-06, 1).
func (l *LocalStores) Entries(id string, roles ...string) ([]BoundEntry, error) {
	result := l.take()
	roots := map[string]string{}
	for _, s := range result.Page.Stores {
		roots[s.Name] = s.Locator
	}
	var published []content.Manifest
	for _, m := range result.Page.Manifests {
		if m.Manifest.ID == id && roots[m.Manifest.Store] != "" {
			published = append(published, m.Manifest)
		}
	}
	for _, m := range published[min(1, len(published)):] {
		if !slices.Equal(lentDigests(m, roles), lentDigests(published[0], roles)) {
			return nil, fmt.Errorf("%w: stores %s and %s publish manifest %s with different digests", ErrAmbiguousObject, published[0].Store, m.Store, id)
		}
	}
	for _, m := range published {
		var out []BoundEntry
		for _, e := range m.Entries {
			if e.Locator == "" || !slices.Contains(roles, e.Role) {
				continue
			}
			if source.IsPickle("", path.Base(e.Locator)) {
				return nil, fmt.Errorf("%w: %s in store %s is a pickle, which OA never loads", ErrPickle, e.Locator, m.Store)
			}
			b, err := nativeBinding(roots[m.Store], e.Locator, e.Size)
			if err != nil {
				return nil, err
			}
			out = append(out, BoundEntry{Role: e.Role, Digest: e.Digest, Size: e.Size, Binding: b})
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("%w: no store publishes manifest %s with an entry it lends", ErrUnknownObject, id)
}

// lentDigests is the role and digest of each of m's entries whose role is in
// roles, in manifest order.
func lentDigests(m content.Manifest, roles []string) []string {
	var out []string
	for _, e := range m.Entries {
		if e.Locator != "" && slices.Contains(roles, e.Role) {
			out = append(out, e.Role+" "+e.Digest)
		}
	}
	return out
}

// ManifestsWith is the ids of the manifests a store here publishes one of
// whose entries in roles has digest and is bound to a file, sorted, without
// repeats.
func (l *LocalStores) ManifestsWith(digest string, roles ...string) []string {
	result := l.take()
	roots := map[string]string{}
	for _, s := range result.Page.Stores {
		roots[s.Name] = s.Locator
	}
	var ids []string
	for _, m := range result.Page.Manifests {
		if roots[m.Manifest.Store] == "" {
			continue
		}
		for _, e := range m.Manifest.Entries {
			if e.Locator != "" && e.Digest == digest && slices.Contains(roles, e.Role) {
				ids = append(ids, m.Manifest.ID)
				break
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
