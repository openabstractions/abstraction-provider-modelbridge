//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/snapshot"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	loan "github.com/openabstractions/abstraction-storage/go/abstraction/storage/loan"
	"github.com/openabstractions/abstraction-storage/go/modelpack"
	"golang.org/x/sys/windows"
)

// Architect ruling 2026-12-06, 1: a folder model's digest is the one
// inventoryd's on-demand hash recorded, and residencyd proves it at fill. A
// file rewritten after its digest was recorded, with its size and held-file
// stamp kept, refuses the Borrow and lends nothing. Its digest leaves the
// record, so the next listing hashes the file again and the next Borrow finds
// no published digest. The file is marked damaged in OA's model catalogue,
// as a file read by its path, for the runtime to tell the person.
func TestResidencydNeverLendsAFileRewrittenAfterItsDigestWasRecorded(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil {
		t.Skip("Program proof unavailable")
	}
	home, folder := t.TempDir(), t.TempDir()
	values := map[string]string{"LOCALAPPDATA": t.TempDir()}
	weights := filepath.Join(folder, "chat.gguf")
	body := modelBytes(t)
	if err := os.WriteFile(weights, body, 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "inventoryd.json")
	if err := os.WriteFile(config, []byte(`{"extra_roots":[{"store":"chat","path":`+quoteJSON(folder)+`}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := source.LoadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	env := source.Env{GOOS: runtime.GOOS, Home: home, Config: cfg, Getenv: func(k string) string { return values[k] }}
	record := env.DigestRecordPath()
	info, err := os.Stat(weights)
	if err != nil {
		t.Fatal(err)
	}
	inventoryd := source.NewDigests(record)
	if err := inventoryd.Request(weights, info.Size(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	inventoryd.Wait()
	env.Digests = source.NewDigestReader(record)
	sum := sha256.Sum256(body)
	var model string
	for _, m := range snapshot.Take(env, snapshot.Adapters()).Page.Manifests {
		if m.Manifest.Store == "chat" && m.Manifest.Addressing == content.AddressingName && len(m.Manifest.Entries) == 1 &&
			m.Manifest.Entries[0].Digest == "sha256:"+hex.EncodeToString(sum[:]) {
			model = m.Manifest.ID
		}
	}
	if model == "" {
		t.Fatal("the folder store publishes no name-addressed manifest with the recorded digest")
	}

	other := append([]byte(nil), body...)
	other[len(other)-1] ^= 0xff
	rewriteKeepingStamp(t, weights, other)
	if _, ok := source.NewDigestReader(record).Recorded(weights, info.Size(), info.ModTime()); !ok {
		t.Skip("this volume does not keep a rewritten file's stamp")
	}

	store := filepath.Join(values["LOCALAPPDATA"], "openabstractions", "runtime-v1", "models", "catalogue")
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		t.Fatal(err)
	}
	catalogue, err := modelpack.OpenCatalogue(modelpack.CatalogueOptions{Context: t.Context(), Dir: store, KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	f := startResidencyd(t, home, values, "--config", config)
	f.set(model, true)
	got, err := f.client.Borrow(model, "chat engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome == loan.BorrowOutcomeLent || got.Loan != nil {
		t.Fatalf("Borrow of a rewritten file = %+v, %v", got, err)
	}
	if e, ok := catalogue.Lookup("sha256:" + hex.EncodeToString(sum[:])); !ok || !e.PathReaders || len(e.Representations) != 1 ||
		!e.Representations[0].Damaged || !strings.EqualFold(e.Representations[0].Path, weights) {
		t.Fatalf("the disproved file's catalogue entry: %+v, %v", e, ok)
	}
	if _, ok := source.NewDigestReader(record).Recorded(weights, info.Size(), info.ModTime()); ok {
		t.Fatal("the disproved digest stayed recorded")
	}
	got, err = f.client.Borrow(model, "chat engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome == loan.BorrowOutcomeLent || got.Loan != nil {
		t.Fatalf("Borrow after the digest was dropped = %+v, %v", got, err)
	}
	if out := f.stop(); strings.Count(out, "failed its proof") != 1 {
		t.Fatalf("residencyd logged %q", out)
	}
}

func quoteJSON(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}

// fileBasicInfo is FILE_BASIC_INFO.
type fileBasicInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
	FileAttributes                                          uint32
	_                                                       uint32
}

// rewriteKeepingStamp writes body over path in place and sets its times back,
// so its identity, size and times, the held-file stamp, are what they were.
func rewriteKeepingStamp(t *testing.T, path string, body []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	var basic fileBasicInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(body, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		t.Fatal(err)
	}
}

// A resident folder model whose file is rewritten and hashed again keeps its
// name-addressed id with another digest. The next Borrow refuses and gives
// the stale holding up, and the Borrow after it fills and lends the new bytes.
func TestResidencydRefillsAFolderModelHashedAgain(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil {
		t.Skip("Program proof unavailable")
	}
	home, folder := t.TempDir(), t.TempDir()
	values := map[string]string{"LOCALAPPDATA": t.TempDir()}
	weights := filepath.Join(folder, "chat.gguf")
	config := filepath.Join(t.TempDir(), "inventoryd.json")
	if err := os.WriteFile(config, []byte(`{"extra_roots":[{"store":"chat","path":`+quoteJSON(folder)+`}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := source.LoadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	env := source.Env{GOOS: runtime.GOOS, Home: home, Config: cfg, Getenv: func(k string) string { return values[k] }}
	inventoryd := source.NewDigests(env.DigestRecordPath())
	place := func(body []byte) {
		t.Helper()
		if err := os.WriteFile(weights, body, 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(weights)
		if err != nil {
			t.Fatal(err)
		}
		if err := inventoryd.Request(weights, info.Size(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		inventoryd.Wait()
	}
	first := modelBytes(t)
	place(first)
	var model string
	for _, m := range snapshot.Take(env, snapshot.Adapters()).Page.Manifests {
		if m.Manifest.Store == "chat" {
			model = m.Manifest.ID
		}
	}
	f := startResidencyd(t, home, values, "--config", config)
	f.set(model, true)
	lends := func(want []byte) {
		t.Helper()
		got, err := f.client.Borrow(model, "chat engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
		if err != nil || got.Outcome != loan.BorrowOutcomeLent || got.Loan == nil || len(got.Loan.Parts) != 1 {
			t.Fatalf("Borrow = %+v, %v", got, err)
		}
		defer windows.CloseHandle(windows.Handle(got.Loan.Lease))
		p := got.Loan.Parts[0]
		defer windows.CloseHandle(windows.Handle(p.Handle))
		addr, err := windows.MapViewOfFile(windows.Handle(p.Handle), windows.FILE_MAP_READ, 0, 0, uintptr(p.Length))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.UnmapViewOfFile(addr)
		if !bytes.Equal(unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), p.Length), want) {
			t.Fatal("the lent bytes are not the file's")
		}
		if _, err := f.client.Return(got.Loan.ID); err != nil {
			t.Fatal(err)
		}
	}
	lends(first)
	second := append([]byte(nil), first...)
	second[len(second)-1] ^= 0xff
	place(second)
	if got, err := f.client.Borrow(model, "chat engine", []loan.Delivery{loan.DeliveryMapping}, nil, ""); err != nil || got.Outcome == loan.BorrowOutcomeLent {
		t.Fatalf("Borrow of a stale holding = %+v, %v", got, err)
	}
	lends(second)
}
