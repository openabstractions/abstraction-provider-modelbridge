package bridge_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/snapshot"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
)

// A GGUF in LM Studio's models folder whose file name states no
// quantisation carries the id the inventory gives it, which its header's
// file type shapes. A model host's local stores, built from an environment
// that names no header cache, resolve that same id.
func TestLocalStoresResolveTheInventorysIDForAGGUF(t *testing.T) {
	home := t.TempDir()
	folder := filepath.Join(home, ".lmstudio", "models", "oa-check", "smollm2-135m")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "smollm2-135m.gguf")
	if err := os.WriteFile(file, ggufHeader(map[string]string{"general.architecture": "llama", "general.type": "model",
		"general.basename": "SmolLM2", "general.size_label": "135M", "general.finetune": "Instruct"}, map[string]uint32{"llama.context_length": 8192, "general.file_type": 7}), 0o600); err != nil {
		t.Fatal(err)
	}
	host := source.Env{GOOS: runtime.GOOS, Home: home, Getenv: func(string) string { return "" }}
	inventory := host
	inventory.Headers = source.NewHeaders()
	id := ""
	for _, m := range snapshot.Take(inventory, snapshot.Adapters()).Page.Manifests {
		if m.Manifest.Store == "lmstudio" {
			id = m.Manifest.ID
		}
	}
	if id == "" {
		t.Fatal("the inventory found no LM Studio model")
	}
	if object, ok := resolve(bridge.NewLocalStores(host), "lmstudio", id); !ok || object.Path != file {
		t.Fatalf("the model host's stores resolve the inventory's %s as %+v, %v", id, object, ok)
	}
}
