package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-identity/go/privatedir"
	"github.com/openabstractions/abstraction-identity/go/trustedpath"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
)

// contentProver is a source that names some of its objects by a digest,
// answers the digest its record holds for a file held open, and reports a
// file that no longer matches its digest. LocalStores is one.
type contentProver interface {
	ContentProof(store, id string) (content.Object, bool)
	HeldDigest(f *os.File, path string) (string, bool)
	ReportDamage(path, digest string) bool
}

// proof is a file a lend answers for under its digest: held with read
// sharing only until the lend is made, with the binding read from that
// handle.
type proof struct {
	path    string
	file    *os.File
	binding string
	digest  string
}

func (p *proof) close() {
	if p != nil {
		//unchecked: a read-only handle; closing it releases the hold
		p.file.Close()
	}
}

// changed reports whether the held file's binding is no longer the one read
// when it was proved.
func (p *proof) changed() bool {
	if p == nil || p.binding == "" {
		return false
	}
	binding, _, err := heldBinding(p.file)
	return err != nil || binding != p.binding
}

// hashing and hashEnded, set by tests only, are called as a hash of path
// starts and after it ended; trustedFolder, set by tests only, answers the
// trusted-in-place check.
var (
	hashing       func(path string)
	hashEnded     func(path string)
	trustedFolder func(path string) bool
)

// prove shows that the file a lend would answer for holds the digest its
// source names, the way the product proves a load: verified once is
// trusted, and a lend waits for a hash only when nothing recorded agrees
// with the file. An object the source names by no digest answers nil and
// is lent as before.
//   - The file is held with read sharing only and its binding read from
//     that handle. It agrees when the binding record names this binding
//     with the digest, or the source's digest record, the result of a full
//     hash, still matches the held file's stamp.
//   - A file that agrees answers at once. In a folder only trusted
//     accounts can write, nothing more runs. In a folder others can write
//     a hash runs alongside: once for a sealed file, whose binding is
//     recorded when the hash matches, and at every lend for an unsealed
//     one. A mismatch drops the source's record and writes a log line.
//   - A file that does not agree is hashed before the lend answers. The
//     hash runs to its end, also when its callers stop waiting, and its
//     result is recorded.
func (b *Bridge) prove(ctx context.Context, store, id string) (*proof, *wire.LendResult) {
	prover, ok := b.source.(contentProver)
	if !ok {
		return nil, nil
	}
	evidence, named := prover.ContentProof(store, id)
	object, err := b.source.Resolve(store, id, FileOnly)
	if err != nil {
		return nil, nil
	}
	refuse := func(outcome wire.LendOutcome, detail string) (*proof, *wire.LendResult) {
		r := refuseLend(outcome, detail)
		return nil, &r
	}
	if b.stillUnproved(object.Path, evidence.Digest, named) {
		return refuse(wire.LendOutcomeUnknownObject, fmt.Sprintf("no object %s in store %s holds the bytes it was listed with; it is hashed again", id, store))
	}
	if !named {
		return nil, nil
	}
	f, err := openHeld(object.Path)
	if err != nil {
		return refuse(wire.LendOutcomeUnavailable, fmt.Sprintf("the file store %s holds for %s cannot be held for reading", store, id))
	}
	p := &proof{path: object.Path, file: f, digest: evidence.Digest}
	binding, sealed, bindErr := heldBinding(f)
	if bindErr == nil {
		p.binding = binding
	} else {
		sealed = false
	}
	trusted := trustedInPlace(object.Path)
	recorded := b.bindings.matches(object.Path, p.binding, evidence.Digest)
	if recorded && (sealed || trusted) {
		return p, nil
	}
	sum, stamped := prover.HeldDigest(f, object.Path)
	if recorded || (stamped && "sha256:"+sum == evidence.Digest) {
		if trusted {
			b.bindings.put(object.Path, p.binding, evidence.Digest)
			return p, nil
		}
		b.proveAlongside(prover, store, id, object.Path, p.binding, evidence.Digest, sealed)
		return p, nil
	}
	hashedBinding, digest, err := b.hashShared(ctx, object.Path, p.binding)
	switch {
	case err != nil && ctx.Err() != nil:
		p.close()
		return refuse(wire.LendOutcomeUnavailable, "the lend ended before its file was hashed: "+ctx.Err().Error())
	case err != nil:
		p.close()
		return refuse(wire.LendOutcomeUnavailable, fmt.Sprintf("the file store %s holds for %s cannot be read", store, id))
	case hashedBinding != p.binding || p.changed():
		p.close()
		return refuse(wire.LendOutcomeUnavailable, fmt.Sprintf("the file store %s holds for %s changed while it was hashed", store, id))
	case digest != evidence.Digest:
		p.close()
		b.disproved(prover, store, id, object.Path, evidence.Digest, digest)
		return refuse(wire.LendOutcomeUnknownObject, fmt.Sprintf("no object %s in store %s holds the bytes it was listed with", id, store))
	}
	return p, nil
}

// proveAlongside hashes path after the lend answered. A sealed file's
// binding is recorded when the hash matches; a mismatch is reported to the
// inventory's owner and writes a log line.
func (b *Bridge) proveAlongside(prover contentProver, store, id, path, binding, digest string, sealed bool) {
	go func() {
		hashedBinding, sum, err := b.hashShared(context.Background(), path, binding)
		switch {
		case err != nil:
			slog.Info("the hash alongside a lend stopped; the next lend proves the file again", "store", store, "object", id, "error", err)
		case sum != digest:
			b.disproved(prover, store, id, path, digest, sum)
			b.unlendDisproved(store, id, path, digest)
		case sealed && hashedBinding == binding:
			b.bindings.put(path, binding, digest)
		}
		if hashEnded != nil {
			hashEnded(path)
		}
	}()
}

// stillUnproved reports whether path was found holding other bytes than
// the digest it was lent under and its source names it by no new digest.
// A new digest clears the mark.
func (b *Bridge) stillUnproved(path, digest string, named bool) bool {
	b.runsMu.Lock()
	defer b.runsMu.Unlock()
	old, marked := b.unproved[path]
	if !marked {
		return false
	}
	if named && digest != old {
		delete(b.unproved, path)
		return false
	}
	return true
}

// unlendDisproved marks path unproved and ends its linked lends through
// Unlend: the bridge's own link and folders go, the person's file stays. A
// copy stays lent, since its bytes were hashed while they were written.
func (b *Bridge) unlendDisproved(store, id, path, digest string) {
	b.runsMu.Lock()
	if b.unproved == nil {
		b.unproved = map[string]string{}
	}
	b.unproved[path] = digest
	b.runsMu.Unlock()
	b.mu.Lock()
	var ids []string
	for _, entry := range b.ledger.All() {
		if entry.Store == store && entry.Object == id && entry.Kind != wire.LinkCopy {
			ids = append(ids, entry.ID)
		}
	}
	b.mu.Unlock()
	for _, entry := range ids {
		result := b.Unlend(entry)
		slog.Warn("a lend of a file that holds other bytes than its digest is ended", "store", store, "object", id, "entry", entry, "outcome", result.Outcome, "detail", result.Detail)
	}
}

// disproved reports a file that holds other bytes than its digest to the
// inventory's owner and writes a log line. Nothing is removed.
func (b *Bridge) disproved(prover contentProver, store, id, path, recorded, read string) {
	reported := prover.ReportDamage(path, recorded)
	slog.Warn("a lent file holds other bytes than its recorded digest; the inventory hashes it again",
		"store", store, "object", id, "recorded", recorded, "read", read, "reported", reported)
}

// trustedInPlace reports whether the file passes the trusted-in-place check
// for this account and the machine's owners.
func trustedInPlace(path string) bool {
	if trustedFolder != nil {
		return trustedFolder(path)
	}
	return trustedpath.CheckFile(path, trustedpath.Owners{Account: true, SIDs: trustedpath.MachineOwners().SIDs}) == nil
}

// hashRun is one hash of one path under one binding, shared by every lend
// that waits for it.
type hashRun struct {
	done    chan struct{}
	binding string
	sum     string
	err     error
}

// hashShared hashes path from a handle of its own, held with read sharing
// only, and answers the binding read before the hash and read equal after
// it, and the digest. Calls for one path and binding share one run. A
// caller stops waiting when its ctx ends; the run goes on to its end, and
// a matching result is recorded by the binding record.
func (b *Bridge) hashShared(ctx context.Context, path, binding string) (string, string, error) {
	key := path + "\x00" + binding
	b.runsMu.Lock()
	if b.runs == nil {
		b.runs = map[string]*hashRun{}
	}
	r := b.runs[key]
	if r == nil {
		r = &hashRun{done: make(chan struct{})}
		b.runs[key] = r
		go b.runHash(key, path, r)
	}
	b.runsMu.Unlock()
	select {
	case <-r.done:
		return r.binding, r.sum, r.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

func (b *Bridge) runHash(key, path string, r *hashRun) {
	r.binding, r.sum, r.err = hashHeld(context.Background(), path)
	if r.err == nil {
		b.recordHash(path, r.binding, r.sum)
	}
	b.runsMu.Lock()
	if b.runs[key] == r {
		delete(b.runs, key)
	}
	b.runsMu.Unlock()
	close(r.done)
}

// recordHash records a finished hash of path when its source still names
// the file by that digest.
func (b *Bridge) recordHash(path, binding, sum string) {
	b.bindings.put(path, binding, sum)
}

// hashHeld hashes the file at path from a handle held with read sharing
// only. The binding is read before and after the read; a file whose binding
// moved answers an error.
func hashHeld(ctx context.Context, path string) (binding, digest string, err error) {
	f, err := openHeld(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	before, _, bindErr := heldBinding(f)
	if hashing != nil {
		hashing(path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", "", err
	}
	if bindErr == nil {
		after, _, err := heldBinding(f)
		if err != nil || after != before {
			return "", "", errors.New("modelbridge: the file changed while it was hashed")
		}
	}
	return before, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// ctxReader ends a read when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// bindingRecord is the binding each file's bytes were last hashed under and
// the digest they held. It lives in a private folder beside the ledger. A
// record that does not read, or a folder that is not private, is ignored and
// the file is hashed again.
type bindingRecord struct {
	mu     sync.Mutex
	dir    string
	loaded bool
	files  map[string]bindingEntry
}

type bindingEntry struct {
	Path    string `json:"path"`
	Binding string `json:"binding"`
	Digest  string `json:"digest"`
}

type bindingDocument struct {
	Version int            `json:"version"`
	Files   []bindingEntry `json:"files"`
}

const bindingRecordVersion = 1

func newBindingRecord(dir string) *bindingRecord {
	return &bindingRecord{dir: dir, files: map[string]bindingEntry{}}
}

func (r *bindingRecord) file() string { return filepath.Join(r.dir, "bindings.json") }

func (r *bindingRecord) loadLocked() {
	if r.loaded || r.dir == "" {
		return
	}
	r.loaded = true
	if privatedir.CheckDir(r.dir) != nil {
		return
	}
	raw, err := os.ReadFile(r.file())
	if err != nil {
		return
	}
	var doc bindingDocument
	if json.Unmarshal(raw, &doc) != nil || doc.Version != bindingRecordVersion {
		slog.Info("the lend binding record does not read; every named file is hashed again", "file", r.file())
		return
	}
	for _, e := range doc.Files {
		if e.Path != "" && e.Binding != "" && e.Digest != "" {
			r.files[e.Path] = e
		}
	}
}

// matches reports whether path was last hashed under binding and held digest.
func (r *bindingRecord) matches(path, binding, digest string) bool {
	if r == nil || binding == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadLocked()
	e, ok := r.files[path]
	return ok && e.Binding == binding && e.Digest == digest
}

// put records that path's bytes under binding hashed to digest. A failed
// write keeps the entry for this process; the file is hashed again after a
// restart.
func (r *bindingRecord) put(path, binding, digest string) {
	if r == nil || binding == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadLocked()
	r.files[path] = bindingEntry{Path: path, Binding: binding, Digest: digest}
	if r.dir == "" {
		return
	}
	if err := r.saveLocked(); err != nil {
		slog.Info("the lend binding record could not be written; the file is hashed again after a restart", "error", err)
	}
}

func (r *bindingRecord) saveLocked() error {
	if err := privatedir.Ensure(r.dir); err != nil {
		return err
	}
	doc := bindingDocument{Version: bindingRecordVersion, Files: make([]bindingEntry, 0, len(r.files))}
	for _, e := range r.files {
		doc.Files = append(doc.Files, e)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return cas.Change(r.file(), func([]byte) ([]byte, error) { return raw, nil })
}
