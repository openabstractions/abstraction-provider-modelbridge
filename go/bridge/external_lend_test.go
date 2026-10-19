package bridge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
)

// TestExternalEngineLendLinksInPlace lends one stored file to LM Studio and to
// Lemonade and checks each engine receives the same file, never a copy.
func TestExternalEngineLendLinksInPlace(t *testing.T) {
	for _, kind := range []string{"lmstudio", "lemonade"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			weights := filepath.Join(root, "store", "fixture-model.gguf")
			if err := os.MkdirAll(filepath.Dir(weights), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(weights, []byte("GGUF inert fixture bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "home", ".lmstudio", "models"), 0700); err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/set" {
					w.WriteHeader(http.StatusOK)
					return
				}
				http.NotFound(w, r)
			}))
			defer upstream.Close()
			ledger, err := bridge.OpenLedger(filepath.Join(root, "state", "lends.json"))
			if err != nil {
				t.Fatal(err)
			}
			var engine bridge.Engine = bridge.LMStudio{Env: source.Env{Home: filepath.Join(root, "home"), Getenv: func(string) string { return "" }}}
			if kind == "lemonade" {
				engine = bridge.Lemonade{Directory: filepath.Join(root, "lent", "lemonade"), Base: upstream.URL, Client: upstream.Client()}
			}
			src := store{name: "fixture", root: filepath.Dir(weights), objects: map[string]string{"object": filepath.Base(weights)}}
			lent := bridge.New(src, ledger, bridge.OSLinker(), engine).Lend(context.Background(), "fixture", "object", kind, false)
			if lent.Outcome != wire.LendOutcomeLent || lent.Lend == nil || lent.Lend.Kind == wire.LinkCopy {
				t.Fatal(lent)
			}
			if same, err := identity.SameFile(weights, lent.Lend.Link); err != nil || !same {
				t.Fatal("lend copied or replaced the object", same, err)
			}
		})
	}
}
