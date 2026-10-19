//go:build windows

package bridge_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	storage "github.com/openabstractions/abstraction-storage/go"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
	"golang.org/x/sys/windows"
)

// blobSource binds one committed content-store blob under a model file name.
type blobSource struct{ path string }

func (s blobSource) Stores() []string { return []string{"runtime-content"} }

func (s blobSource) Root(name string) string {
	if name == "runtime-content" {
		return filepath.Dir(s.path)
	}
	return ""
}

func (s blobSource) Resolve(name, id string, _ bridge.Accepts) (bridge.Object, error) {
	if name != "runtime-content" || id != "manifest-1" {
		return bridge.Object{}, bridge.ErrUnknownObject
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return bridge.Object{}, bridge.ErrUnknownObject
	}
	file := "SmolLM2-135M-Instruct-Q2_K.gguf"
	return bridge.Object{Store: name, ID: id, Locator: filepath.Base(s.path), Path: s.path,
		Binding: bridge.ObjectBinding{Kind: bridge.BindFile, Path: s.path, Length: info.Size()},
		Family:  bridge.Family(file), File: file, Size: info.Size()}, nil
}

// A committed blob lent by hard link and then unlent keeps
// FILE_ATTRIBUTE_READONLY, so nothing writes the stored bytes afterwards
// (STORAGE-BLOB-READONLY). os.Remove cleared the mark the link shares.
func TestUnlendKeepsCommittedBlobReadOnly(t *testing.T) {
	store, err := storage.NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("GGUF weights")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	ref, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	found, ok := store.Find(digest)
	if !ok {
		t.Fatal("committed blob not found")
	}
	blob := store.Path(found)
	readOnly := func() bool {
		name, err := windows.UTF16PtrFromString(blob)
		if err != nil {
			t.Fatal(err)
		}
		a, err := windows.GetFileAttributes(name)
		if err != nil {
			t.Fatal(err)
		}
		return a&windows.FILE_ATTRIBUTE_READONLY != 0
	}
	if !readOnly() {
		t.Fatal("committed blob lacks FILE_ATTRIBUTE_READONLY")
	}

	base := t.TempDir()
	root := filepath.Join(base, "engine", "models", bridge.LendDirectory)
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	linker := bridge.OSLinker()
	linker.SymlinksRefused = true
	b := bridge.New(blobSource{path: blob}, open(t, filepath.Join(base, "state", "lends.json")), linker,
		engine{name: "lmstudio", root: root})
	lent := b.Lend(context.Background(), "runtime-content", "manifest-1", "lmstudio", false)
	if lent.Outcome != wire.LendOutcomeLent || lent.Lend.Kind != wire.LinkHard {
		t.Fatalf("lend: %s %v: %s", lent.Outcome, lent.Lend, lent.Detail)
	}
	if got := b.Unlend(lent.Lend.ID); got.Outcome != wire.UnlendOutcomeUnlent {
		t.Fatalf("unlend: %s: %s", got.Outcome, got.Detail)
	}
	if _, err := os.Lstat(lent.Lend.Link); !os.IsNotExist(err) {
		t.Fatalf("the lent link survived unlend: %v", err)
	}
	if !readOnly() {
		t.Fatal("unlend cleared the committed blob's FILE_ATTRIBUTE_READONLY")
	}
	if f, err := os.OpenFile(blob, os.O_WRONLY, 0); err == nil {
		_, _ = f.Write([]byte("overwrite"))
		_ = f.Close()
		t.Fatal("the committed blob opened for writing after unlend")
	}
	if got, err := os.ReadFile(blob); err != nil || string(got) != string(body) {
		t.Fatalf("committed bytes after unlend: %q %v", got, err)
	}
}
