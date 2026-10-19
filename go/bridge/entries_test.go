package bridge_test

import (
	"fmt"

	"errors"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/adapters/tree"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/snapshot"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
)

// Architect ruling 2026-12-06, 1: a name-addressed id does not cover its
// digests. Two ComfyUI installations that publish one id with different
// recorded digests make it ambiguous, and no store is bound for it.
func TestEntriesRefusesAnIDTwoStoresPublishWithOtherDigests(t *testing.T) {
	base := t.TempDir()
	env := source.Env{GOOS: runtime.GOOS, Home: filepath.Join(base, "home"), Getenv: func(string) string { return "" }}
	env.Digests = source.NewDigests("")
	var installs []string
	for i, install := range []string{"first", "second"} {
		dir := filepath.Join(base, install)
		file := filepath.Join(dir, "models", "checkpoints", "chat.safetensors")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.py"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte{'w', byte(i)}, 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.Digests.Request(file, info.Size(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		installs = append(installs, dir)
	}
	adapters := []source.Adapter{comfyuiStores(installs)}
	env.Digests.Wait()
	ids := map[string]int{}
	for _, m := range snapshot.Take(env, adapters).Page.Manifests {
		ids[m.Manifest.ID]++
	}
	var id string
	for candidate, n := range ids {
		if n == 2 {
			id = candidate
		}
	}
	if id == "" {
		t.Fatalf("the two installations publish no shared id: %v", ids)
	}
	if _, err := (&bridge.LocalStores{Env: env, Adapters: adapters}).Entries(id, source.LentRoles...); !errors.Is(err, bridge.ErrAmbiguousObject) {
		t.Fatalf("Entries = %v, want ambiguous", err)
	}
}

// comfyuiStores reads each installation's models folder as a ComfyUI store
// named by the scheme comfyui, the way the ComfyUI package serves them.
type comfyuiStores []string

func (comfyuiStores) Program() string { return "comfyui" }

func (c comfyuiStores) Discover(env source.Env) source.Discovery {
	var d source.Discovery
	for i, dir := range c {
		name := "comfyui"
		if i > 0 {
			name = fmt.Sprintf("comfyui#%d", i+1)
		}
		d.Stores = append(d.Stores, source.NewStore(name, "comfyui", filepath.Join(dir, "models"), "test installation"))
	}
	return d
}

func (comfyuiStores) Observe(loc content.Store, env source.Env) source.StoreObservation {
	return tree.Observe(loc, env, tree.Options{Scheme: "comfyui", Holder: "comfyui", Purpose: source.PurposeInstalled, Index: "models tree"})
}
