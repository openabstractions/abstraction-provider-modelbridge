package bridge_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
)

// A picture set the Setup picture store pins is one manifest whose entries
// are its diffusion model, text encoder and VAE. Each part's own locator
// resolves to that part's file, whichever manifest the store lists first.
func TestResolveASetPartByItsOwnLocator(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pt"), 0o700); err != nil {
		t.Fatal(err)
	}
	var files []source.PinnedFile
	var paths []string
	for _, role := range []string{"diffusion_model", "text_encoder", "vae"} {
		header := []byte(fmt.Sprintf(`{"__metadata__":{"text":"the held %s"}}`, role))
		body := append(binary.LittleEndian.AppendUint64(nil, uint64(len(header))), header...)
		path := "pt/held-" + role + ".safetensors"
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), body, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, source.PinnedFile{Path: path, Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256(body)), Role: role})
		paths = append(paths, path)
	}
	env := source.Env{GOOS: runtime.GOOS, Home: t.TempDir(), Getenv: func(string) string { return "" }, IgnoreEnvironmentRoots: true,
		Config: source.Config{ExtraRoots: []source.ExtraRoot{{Store: source.SetupPictureStore, Path: root, Files: files,
			Models: []source.PinnedModel{{Name: "held-set", Files: paths}}}}}}
	stores := bridge.NewLocalStores(env)
	for _, f := range files {
		object, err := stores.Resolve(source.SetupPictureStore, f.Path, bridge.FileOnly)
		if err != nil {
			t.Fatalf("resolve %s: %v", f.Path, err)
		}
		if want := filepath.Join(root, filepath.FromSlash(f.Path)); object.Path != want || object.Locator != f.Path {
			t.Errorf("the %s part %s resolves to %s (%s)", f.Role, f.Path, object.Path, object.Locator)
		}
	}
}
