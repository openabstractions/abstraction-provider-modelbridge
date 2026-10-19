//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	lend2 "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend2"
	"golang.org/x/sys/windows"
)

// An engine that may borrow a store's manifest borrows one of its files
// by the file's digest from residencyd and maps that file's bytes alone.
// Once the right is taken away, the digest of a file the store holds and a
// digest no store holds get the same refusal, byte for byte with the
// requested digest set aside, and nothing the caller reads names the
// manifest. The digest lookup runs through the local stores' ManifestsWith.
func TestEngineBorrowsAHeldModelByFileDigest(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil {
		t.Skip("Program proof unavailable")
	}
	home := t.TempDir()
	body := modelBytes(t)
	model, _ := ollamaStore(t, home, body)
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	f := startResidencyd(t, home, nil, "--config", "")
	c := lend2.NewLendingClient(listen.FrameClient{Endpoint: f.endpoint}.WithContext(t.Context()))
	accepts := []lend2.Delivery{lend2.DeliveryMapping}
	closeResult := func(r lend2.LendResult) {
		if r.Ended != nil {
			windows.CloseHandle(windows.Handle(*r.Ended))
		}
		if r.Loan != nil {
			for _, p := range r.Loan.Parts {
				windows.CloseHandle(windows.Handle(p.Handle))
			}
			windows.CloseHandle(windows.Handle(r.Loan.Lease))
		}
	}
	readable := func(what string, v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), model) {
			t.Errorf("%s names the manifest: %s", what, b)
		}
		return string(b)
	}

	f.set(model, true)
	got, err := c.Lend("", digest, "pytorch-engine", accepts, nil, "")
	if err != nil || got.Outcome != lend2.LendOutcomeLent || got.Loan == nil || got.Loan.Object != digest || len(got.Loan.Parts) != 1 {
		t.Fatalf("the file's Lend = %+v, %v", got, err)
	}
	readable("the loan", got)
	p := got.Loan.Parts[0]
	if p.Digest != digest || p.Length != int64(len(body)) || p.Delivery != lend2.DeliveryMapping {
		t.Fatalf("the lent part %+v", p)
	}
	addr, err := windows.MapViewOfFile(windows.Handle(p.Handle), windows.FILE_MAP_READ, 0, 0, uintptr(p.Length))
	if err != nil {
		t.Fatal(err)
	}
	same := bytes.Equal(unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), p.Length), body)
	windows.UnmapViewOfFile(addr)
	if !same {
		t.Fatal("the lent section's bytes differ from the store's file")
	}
	page, err := c.Loans("", 64)
	if err != nil {
		t.Fatal(err)
	}
	readable("the loan list", page)
	closeResult(got)

	f.set(model, false)
	present, err := c.Lend("", digest, "pytorch-engine", accepts, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	closeResult(present)
	absentSum := sha256.Sum256([]byte("no store holds this"))
	absentDigest := "sha256:" + hex.EncodeToString(absentSum[:])
	absent, err := c.Lend("", absentDigest, "pytorch-engine", accepts, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	closeResult(absent)
	if present.Outcome == lend2.LendOutcomeLent || present.Loan != nil {
		t.Fatalf("a caller without the right was lent the file: %+v", present)
	}
	present.Ended, absent.Ended = nil, nil
	a := strings.ReplaceAll(readable("the refusal of the held file", present), digest, "<digest>")
	b := strings.ReplaceAll(readable("the refusal of an absent file", absent), absentDigest, "<digest>")
	if a != b {
		t.Fatalf("a caller without the right tells a held file from an absent one:\n%s\n%s", a, b)
	}
	if !reflect.DeepEqual(present.Refusal, absent.Refusal) {
		t.Fatalf("the two refusals differ: %+v and %+v", present.Refusal, absent.Refusal)
	}
	// residencyd's own log, which no caller reads, names the holdings it
	// keeps by their manifest; the refused digests never appear in it.
	if out := f.stop(); strings.Contains(out, absentDigest) {
		t.Fatalf("residencyd's log names the refused digest: %s", out)
	}
}
