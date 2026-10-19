package bridge_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// A model in a store that an engine package serves to the runtime's
// inventory resolves to its file: no adapter here discovers the store, and
// the page the inventory lists for it names the model.
func TestAModelInAStoreAPackageServesIsLent(t *testing.T) {
	models := filepath.Join(t.TempDir(), "models")
	file := filepath.Join(models, "checkpoints", "sd15.safetensors")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("\x08\x00\x00\x00\x00\x00\x00\x00{}      "), 0o644); err != nil {
		t.Fatal(err)
	}
	asked := ""
	src := &bridge.LocalStores{Adapters: []source.Adapter{}, Served: func(store string) (content.SourcePage, error) {
		asked = store
		return content.SourcePage{
			Stores: []content.Store{{Name: "comfyui", Program: "comfyui", Locator: models, Present: true, Placement: content.PlacementLocal}},
			Manifests: []content.ManifestHolders{{Manifest: content.Manifest{Store: "comfyui", ID: "comfyui:checkpoints/sd15.safetensors",
				Kind:    "abstraction.model/descriptor@1",
				Entries: []content.Entry{{Role: "weights", Locator: "checkpoints/sd15.safetensors", Size: 16, MediaType: "application/vnd.safetensors"}}}}},
			Complete: true,
		}, nil
	}}
	object, err := src.Resolve("comfyui", "checkpoints/sd15.safetensors", everyKind)
	if err != nil || asked != "comfyui" || object.Path != file {
		t.Fatalf("object %+v, %v (asked %q)", object, err, asked)
	}
	if root := src.Root("comfyui"); root != models {
		t.Fatalf("root %q", root)
	}
}
