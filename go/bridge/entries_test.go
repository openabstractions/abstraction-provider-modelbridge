package bridge_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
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
		env.Config.ComfyUI = append(env.Config.ComfyUI, dir)
	}
	env.Digests.Wait()
	ids := map[string]int{}
	for _, m := range snapshot.Take(env, snapshot.Adapters()).Page.Manifests {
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
	if _, err := bridge.NewLocalStores(env).Entries(id, source.LentRoles...); !errors.Is(err, bridge.ErrAmbiguousObject) {
		t.Fatalf("Entries = %v, want ambiguous", err)
	}
}
