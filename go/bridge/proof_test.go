package bridge_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/privatedir"
	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
)

// namedFixture is a store whose one model the inventory names by sum, a
// recorded digest whose stamp is current.
func namedFixture(t *testing.T, sum string) (*bridge.LocalStores, engine, string, string) {
	t.Helper()
	src, eng, ledgerPath := descriptorFixture(t, "family")
	adapter := src.Adapters[0].(descriptorStore)
	adapter.store.Placement = content.PlacementLocal
	src.Adapters[0] = adapter
	file := filepath.Join(adapter.store.Locator, "model.gguf")
	opened, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	stamp, _, err := identity.FileStamp(opened)
	opened.Close()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "private")
	if err := privatedir.Ensure(dir); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "digests.json")
	data, err := json.Marshal(map[string]any{"version": 3, "files": []map[string]any{{"path": file, "size": info.Size(),
		"modified": info.ModTime().UTC().Format(time.RFC3339Nano), "stamp": stamp, "sha256": sum}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, data, 0o600); err != nil {
		t.Fatal(err)
	}
	src.Env.Digests = source.NewDigests(record)
	return src, eng, ledgerPath, file
}

func weightsSum() string {
	sum := sha256.Sum256([]byte("weights"))
	return hex.EncodeToString(sum[:])
}

// A file whose inventory record agrees with its held stamp is lent at
// once. In a folder only trusted accounts can write nothing is read.
func TestALendOfARecordedFileInATrustedFolderReadsNothing(t *testing.T) {
	src, eng, ledgerPath, _ := namedFixture(t, weightsSum())
	var hashes atomic.Int32
	bridge.SetHashing(t, func(string) { hashes.Add(1) }, nil, true)
	b := bridge.New(src, open(t, ledgerPath), bridge.OSLinker(), eng)
	if got := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false); got.Outcome != wire.LendOutcomeLent {
		t.Fatalf("lend: %+v", got)
	}
	if n := hashes.Load(); n != 0 {
		t.Fatalf("a recorded file in a trusted folder was read %d times", n)
	}
}

// In a folder others can write, a recorded file is lent while its hash
// runs alongside: the lend does not wait for it.
func TestALendAnswersWhileItsHashRunsAlongside(t *testing.T) {
	src, eng, ledgerPath, _ := namedFixture(t, weightsSum())
	started, release, ended := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	bridge.SetHashing(t, func(string) {
		started <- struct{}{}
		<-release
	}, func(string) { ended <- struct{}{} }, false)
	b := bridge.New(src, open(t, ledgerPath), bridge.OSLinker(), eng)
	got := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false)
	if got.Outcome != wire.LendOutcomeLent {
		close(release)
		t.Fatalf("lend: %+v", got)
	}
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("no hash ran alongside the lend")
	}
	close(release)
	select {
	case <-ended:
	case <-t.Context().Done():
		t.Fatal("the hash alongside never ended")
	}
	if _, ok := src.ContentProof("jan", "manifest-1"); !ok {
		t.Fatal("a matching hash dropped the inventory's record")
	}
}

// A hash alongside a lend that finds other bytes than the recorded digest
// ends the file's linked lends: the bridge's link leaves the list and the
// engine's folder, the source file is untouched, the inventory's record is
// dropped, and a new lend answers unknown_object until the inventory has
// hashed the file again.
func TestAMismatchAlongsideALendEndsItsLends(t *testing.T) {
	src, eng, ledgerPath, file := namedFixture(t, strings.Repeat("a", 64))
	reports := make(chan [2]string, 1)
	src.Damage = func(path, digest string) { reports <- [2]string{path, digest} }
	ended := make(chan struct{}, 1)
	bridge.SetHashing(t, nil, func(string) { ended <- struct{}{} }, false)
	b := bridge.New(src, open(t, ledgerPath), bridge.OSLinker(), eng)
	got := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false)
	if got.Outcome != wire.LendOutcomeLent || got.Lend == nil {
		t.Fatalf("lend: %+v", got)
	}
	select {
	case <-ended:
	case <-t.Context().Done():
		t.Fatal("the hash alongside never ended")
	}
	if page := b.Lends("", 10); len(page.Lends) != 0 {
		t.Fatalf("the disproved lend is still listed: %+v", page.Lends)
	}
	if _, err := os.Lstat(got.Lend.Link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the disproved link is still in the engine's folder: %v", err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "weights" {
		t.Fatalf("the source file changed: %q %v", data, err)
	}
	select {
	case got := <-reports:
		if got != [2]string{file, strings.Repeat("a", 64)} {
			t.Fatalf("the damage report named %q", got)
		}
	default:
		t.Fatal("the disproved file was not reported to the inventory's owner")
	}
	if again := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false); again.Outcome != wire.LendOutcomeUnknownObject {
		t.Fatalf("a lend before the inventory hashed the file again: %+v", again)
	}
	// The inventory's owner answers the report by hashing the file again.
	rechecked := make(chan struct{})
	if err := src.Env.Digests.Recheck(file, func(string, string) { close(rechecked) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rechecked:
	case <-t.Context().Done():
		t.Fatal("the owner's hash never ended")
	}
	proof, ok := src.ContentProof("jan", "manifest-1")
	if !ok || proof.Digest != "sha256:"+weightsSum() {
		t.Fatalf("after the mismatch the file is listed as %+v %v, want its new digest", proof, ok)
	}
	if again := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false); again.Outcome != wire.LendOutcomeLent {
		t.Fatalf("a lend after the inventory hashed the file again: %+v", again)
	}
	sealed, err := bridge.HeldSealed(file)
	if err != nil {
		t.Fatal(err)
	}
	if sealed {
		// The owner's hash recorded the sealed file's binding: the lend
		// trusts it and hashes nothing alongside.
		return
	}
	select {
	case <-ended:
	case <-t.Context().Done():
		t.Fatal("the second hash alongside never ended")
	}
}

// unstamped is a source whose digest record never agrees with the held file.
type unstamped struct{ *bridge.LocalStores }

func (unstamped) HeldDigest(*os.File, string) (string, bool) { return "", false }

// A file no record agrees with is hashed before its lend answers. The hash
// runs to its end when the lend stops waiting, and its result is recorded:
// the next lend reads nothing.
func TestAHashBeforeALendRunsOnWhenTheLendStops(t *testing.T) {
	stores, eng, ledgerPath, _ := namedFixture(t, weightsSum())
	var hashes atomic.Int32
	started, release := make(chan struct{}, 1), make(chan struct{})
	bridge.SetHashing(t, func(string) {
		if hashes.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
	}, nil, true)
	b := bridge.New(unstamped{stores}, open(t, ledgerPath), bridge.OSLinker(), eng)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan wire.LendResult, 1)
	go func() { done <- b.Lend(ctx, "jan", "manifest-1", "lmstudio", false) }()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("the lend never hashed")
	}
	cancel()
	if got := <-done; got.Outcome != wire.LendOutcomeUnavailable {
		close(release)
		t.Fatalf("a lend that stopped waiting: %+v", got)
	}
	close(release)
	if got := b.Lend(t.Context(), "jan", "manifest-1", "lmstudio", false); got.Outcome != wire.LendOutcomeLent {
		t.Fatalf("lend after the hash: %+v", got)
	}
	if n := hashes.Load(); n != 1 {
		t.Fatalf("the file was hashed %d times, want once", n)
	}
}
