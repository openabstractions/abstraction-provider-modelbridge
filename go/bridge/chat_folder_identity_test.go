package bridge_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/adapters/extra"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
)

func TestLocalStoresResolvesFilesInsideTheApprovedChatFolder(t *testing.T) {
	src, approved, store := approvedChatFolder(t)
	model, err := src.Resolve(store, "fixture.gguf", bridge.FileOnly)
	if err != nil || model.Store != store || model.Binding.Kind != bridge.BindFile || model.Locator != "fixture.gguf" {
		t.Fatalf("resolve approved weights: %+v, %v", model, err)
	}
	projector, ok := src.Projector(model)
	if !ok || projector.Binding.Kind != bridge.BindFile || projector.Locator != "mmproj-F16.gguf" {
		t.Fatalf("resolve approved projector: %+v, %t", projector, ok)
	}
	root, err := fileid.Open(t.Context(), fileid.Self, src.Root(store), fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	expectedRoot, err := fileid.Resolve(t.Context(), fileid.Self, approved, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil || !root.FileID().Equal(expectedRoot) {
		t.Fatalf("resolved store differs from the approved folder: %v", err)
	}
	// Hold each object in this fixture to verify the binding and the path's
	// current identity. Resolve itself returns a path, with no retained handle.
	for _, object := range []bridge.Object{model, projector} {
		t.Run(object.Locator, func(t *testing.T) {
			opt := fileid.Options{Read: true, Links: fileid.RefuseLinks}
			held, err := root.Beneath(object.Locator, opt)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			bound, err := fileid.Resolve(t.Context(), fileid.Self, object.Binding.Path, opt)
			if err != nil || !held.FileID().Equal(bound) {
				t.Fatalf("binding differs from the held file under the approved folder: %v", err)
			}
			where, err := held.Relate(root)
			if err != nil || where.Kind != fileid.RelationInside {
				t.Fatalf("held file is outside the approved folder: %+v, %v", where, err)
			}
			info, err := held.File().Stat()
			if err != nil || !info.Mode().IsRegular() || info.Size() != object.Binding.Length {
				t.Fatalf("binding does not describe the held regular file: %+v, %v", info, err)
			}
		})
	}
}

func TestLocalStoresRefusesAnApprovedChatFolderWithAnObsoleteKey(t *testing.T) {
	src, _, store := approvedChatFolder(t)
	otherKey, err := identity.FileKey(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src.Env.Config.ExtraRoots[0].ExpectedFileKey = otherKey
	if got, err := src.Resolve(store, "fixture.gguf", bridge.FileOnly); !errors.Is(err, bridge.ErrUnknownObject) || got.Binding.Path != "" {
		t.Fatalf("an obsolete expected key still produced a file binding: %+v, %v", got, err)
	}
}

func approvedChatFolder(t *testing.T) (*bridge.LocalStores, string, string) {
	t.Helper()
	dir := t.TempDir()
	key, err := identity.FileKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("directory-file:" + key))
	store := "oa-chat-" + hex.EncodeToString(sum[:12])
	root, err := source.NewSetupInventoryRoot(dir, store)
	if err != nil {
		t.Fatal(err)
	}
	config, err := source.SetupInventoryRootConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	env := source.Env{GOOS: runtime.GOOS, Home: t.TempDir(), Getenv: func(string) string { return "" }}
	if err := json.Unmarshal(config, &env.Config); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"fixture.gguf": textModel(2048), "mmproj-F16.gguf": projector(2048)} {
		if err := os.WriteFile(filepath.Join(root.Path, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &bridge.LocalStores{Env: env, Adapters: []source.Adapter{extra.New()}}, root.Path, store
}
