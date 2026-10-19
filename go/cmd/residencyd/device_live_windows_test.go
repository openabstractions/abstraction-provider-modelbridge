//go:build windows && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-kit/go/modelfiles"
	"github.com/openabstractions/abstraction-provider-kit/go/residency"
	res "github.com/openabstractions/abstraction-resource/go/client"
	loan "github.com/openabstractions/abstraction-storage/go/abstraction/storage/loan"
	"golang.org/x/sys/windows"
)

// liveVulkan gates the test that uses the GPU. It allocates under 128 MiB
// of device memory, keeps every submission one copy of at most 64 MiB, and
// stops at the first timeout or lost device.
const liveVulkan = "OA_LIVE_VULKAN"

// gpuLock takes the worktree's GPU lock file exclusively, waiting while
// another worker holds it, and removes it when the test ends.
func gpuLock(t *testing.T, purpose string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no worktree root above the test's folder")
		}
		dir = parent
	}
	lock := filepath.Join(dir, ".forks", "gpu.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Minute)
	for {
		f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%s (pid %d, %s)\n", purpose, os.Getpid(), time.Now().Format(time.RFC3339))
			f.Close()
			t.Cleanup(func() { os.Remove(lock) })
			return
		}
		if !errors.Is(err, os.ErrExist) || time.Now().After(deadline) {
			t.Fatalf("GPU lock %s: %v", lock, err)
		}
		time.Sleep(5 * time.Second)
	}
}

// writeGGUF writes a GGUF version 3 file of F32 tensors of the given sizes
// in MiB, with random data, and answers its bytes' digest and length.
func writeGGUF(t *testing.T, path string, mib []int) (string, int64) {
	t.Helper()
	var head bytes.Buffer
	le := func(v any) { binary.Write(&head, binary.LittleEndian, v) }
	head.WriteString("GGUF")
	le(uint32(3))
	le(uint64(len(mib)))
	le(uint64(0))
	var off uint64
	for i, n := range mib {
		name := fmt.Sprintf("blk.%d.weight", i)
		le(uint64(len(name)))
		head.WriteString(name)
		le(uint32(1))
		le(uint64(n << 20 / 4))
		le(uint32(0))
		le(off)
		off += uint64(n << 20)
	}
	for head.Len()%32 != 0 {
		head.WriteByte(0)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	w := io.MultiWriter(f, h)
	if _, err := w.Write(head.Bytes()); err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 1<<20)
	for range off >> 20 {
		rand.Read(block)
		if _, err := w.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), int64(head.Len()) + int64(off)
}

// limitedDevice is the production device with a smaller largest
// allocation, so one small model needs several allocations and a 64 MiB
// chunk spans two of them. It keeps every allocation it made, which the
// damage hook writes one byte of.
type limitedDevice struct {
	vulkanDevice
	max    int64
	mu     sync.Mutex
	allocs []residency.Allocation
}

func (d *limitedDevice) MaxAllocationSize() int64 {
	return min(d.max, d.vulkanDevice.MaxAllocationSize())
}

func (d *limitedDevice) Allocate(n int64) (residency.Allocation, error) {
	a, err := d.vulkanDevice.Allocate(n)
	if err == nil {
		d.mu.Lock()
		d.allocs = append(d.allocs, a)
		d.mu.Unlock()
	}
	return a, err
}

type liveGroups struct {
	program string
	mu      sync.Mutex
	calls   []string
}

func (g *liveGroups) record(call string) (res.GroupChangeResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
	return res.GroupChangeResult{Outcome: res.GroupChangeOutcomeApplied, Borrowers: 1}, nil
}

func (g *liveGroups) AddBorrower(_ context.Context, holding, lease, program string) (res.GroupChangeResult, error) {
	if !identity.SameSubjectProgram(program, g.program) {
		return g.record("refused " + holding + " " + lease + " " + program)
	}
	return g.record("add " + holding + " " + lease)
}
func (g *liveGroups) RemoveBorrower(_ context.Context, holding, lease string) (res.GroupChangeResult, error) {
	return g.record("remove " + holding + " " + lease)
}
func (g *liveGroups) YieldBorrowers(_ context.Context, holding, reason string) (res.GroupChangeResult, error) {
	return g.record("yield " + holding + " " + reason)
}

func (g *liveGroups) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// KIT-MR9 to KIT-MR11 and KIT-MR14 on the GPU (card:0) through the
// production device, tensor table and transport: a GGUF model of 145 MiB is
// lent to this process as a read-only file-backed weights mapping and four
// device parts of whole tensors (a 50 MiB tensor stays in the mapping
// alone), each with the digest of its own bytes; a device handle cannot be
// raised past its read-only access; the borrower's lease joins the card
// lease's group. The damage hook flips one byte of an allocation: after a
// GPU reset the next borrow re-checks every chunk, refills the damaged one
// from the file, asks the borrowers to yield with reason damaged, and is
// lent the repaired bytes.
func TestLiveDeviceHoldingLendsReadOnlyDevicePartsAndRepairsDamage(t *testing.T) {
	if os.Getenv(liveVulkan) != "1" {
		t.Skip("set OA_LIVE_VULKAN=1 to use the GPU")
	}
	if err := identity.CanEver(listen.Program); err != nil {
		t.Skip("Program proof unavailable")
	}
	gpuLock(t, "residencyd device holding")
	dir := t.TempDir()
	path := filepath.Join(dir, "model.gguf")
	digest, length := writeGGUF(t, path, []int{30, 30, 20, 50, 10, 4, 1})
	model := "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte("live device manifest")); return s[:] }())
	weights := residency.Part{Role: "weights", Digest: digest, Length: length,
		Extent: modelfiles.Extent{Path: path, Packed: length, Length: length}}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	authorize, err := residency.EngineProviders(self)
	if err != nil {
		t.Fatal(err)
	}
	var dev *limitedDevice
	open := openCard("card:0")
	groups := &liveGroups{program: identity.CanonicalProgramPath(filepath.Clean(self))}
	var leases []string
	hold := func(_ context.Context, resource string, n int64, label string) (residency.HoldingLease, error) {
		leases = append(leases, resource)
		t.Logf("lease %d on %s: %d bytes, %q", len(leases), resource, n, label)
		return residency.HoldingLease{Lease: fmt.Sprintf("lease-%d", len(leases)), Release: func() {}}, nil
	}
	lender := residency.New(residency.Options{
		Resolver: staticResolver{model: {weights}}, Authorize: authorize, Logf: t.Logf,
		Hold: hold, Memory: "memory", Card: "card:0", Groups: groups, TensorStarts: tensorStarts,
		OpenDevice: func() (residency.Device, error) {
			d, err := open()
			if err != nil {
				return nil, err
			}
			dev = &limitedDevice{vulkanDevice: d.(vulkanDevice), max: 48 << 20}
			return dev, nil
		},
	})
	defer lender.Close()
	endpoint := fmt.Sprintf(`\\.\pipe\residencyd-live-%d-%d`, os.Getpid(), pipeNames.Add(1))
	host, err := residency.Listen(endpoint, lender)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- host.Serve(ctx) }()
	defer func() {
		cancel()
		<-served
	}()
	client := loan.NewBorrowingClient(listen.FrameClient{Endpoint: endpoint}.WithDefaults(2*time.Minute, residency.MaxFrameBytes))
	accepts := []loan.Delivery{loan.DeliveryMapping, loan.DeliveryDevice}
	vk := []loan.DeviceHandle{loan.DeviceHandleVkNt}

	started := time.Now()
	got, err := client.Borrow(model, "test engine", accepts, vk, "engine-lease")
	if err != nil || got.Outcome != loan.BorrowOutcomeLent || got.Loan == nil {
		t.Fatalf("Borrow = %+v, %v", got, err)
	}
	t.Logf("first borrow (open, fill and prove %d bytes): %v", length, time.Since(started))
	if dev == nil {
		t.Fatal("no device was opened")
	}
	copies, longest, copySize := dev.d.Stats()
	t.Logf("device %s: %d copies, longest %v, copy size %d MiB", dev.d.PhysicalDevice().Name, copies, longest, copySize>>20)
	defer closeLoan(got.Loan)
	l := got.Loan
	if l.Residence != loan.ResidenceDevice || !l.Proven || len(l.Parts) != 5 {
		t.Fatalf("the loan %+v, want a weights mapping and four device parts", l)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	w := l.Parts[0]
	if w.Delivery != loan.DeliveryMapping || *w.Backing != loan.BackingFile || w.Offset != 0 || w.Length != length || w.Digest != digest {
		t.Fatalf("the weights mapping %+v", w)
	}
	addr, err := windows.MapViewOfFile(windows.Handle(w.Handle), windows.FILE_MAP_READ, 0, 0, uintptr(length))
	if err != nil {
		t.Fatalf("mapping the weights: %v", err)
	}
	same := bytes.Equal(unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), length), file)
	windows.UnmapViewOfFile(addr)
	if !same {
		t.Fatal("the weights mapping's bytes differ from the file")
	}
	head := int64(len(file)) - (145 << 20)
	wantSpans := [][2]int64{{head, 30 << 20}, {head + 30<<20, 30 << 20}, {head + 60<<20, 20 << 20}, {head + 130<<20, 15 << 20}}
	for i, p := range l.Parts[1:] {
		if p.Delivery != loan.DeliveryDevice || *p.Device != loan.DeviceHandleVkNt || p.Writable || p.Backing != nil ||
			p.Offset != wantSpans[i][0] || p.Length != wantSpans[i][1] {
			t.Fatalf("device part %d = %+v, want bytes %v", i, p, wantSpans[i])
		}
		s := sha256.Sum256(file[p.Offset : p.Offset+p.Length])
		if p.Digest != "sha256:"+hex.EncodeToString(s[:]) {
			t.Fatalf("device part %d's digest is not its bytes'", i)
		}
		for _, access := range []uint32{windows.GENERIC_ALL, windows.GENERIC_WRITE, windows.WRITE_DAC} {
			var up windows.Handle
			if err := windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(p.Handle), windows.CurrentProcess(), &up, access, false, 0); err == nil {
				windows.CloseHandle(up)
				t.Fatalf("device part %d's handle was raised to access 0x%x", i, access)
			}
		}
	}
	if !slices.Equal(leases, []string{"card:0"}) || !slices.Contains(groups.seen(), "add lease-1 engine-lease") {
		t.Fatalf("leases %v, group calls %v", leases, groups.seen())
	}

	// The damage hook: one byte of the second allocation flips, inside
	// chunk 0, which spans the first two allocations.
	dev.mu.Lock()
	target := dev.allocs[1]
	dev.mu.Unlock()
	var was bytes.Buffer
	if err := dev.ReadBack(target, 4096, 1, &was); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.FillRange(target, 4096, 1, bytes.NewReader([]byte{was.Bytes()[0] ^ 0xff}), 0, nil); err != nil {
		t.Fatal(err)
	}
	lender.GPUReset("test hook")
	started = time.Now()
	again, err := client.Borrow(model, "test engine", accepts, vk, "engine-lease")
	if err != nil || again.Outcome != loan.BorrowOutcomeLent || again.Loan == nil {
		t.Fatalf("Borrow after the damage = %+v, %v", again, err)
	}
	defer closeLoan(again.Loan)
	t.Logf("borrow after the reset (re-check, refill and prove one chunk): %v", time.Since(started))
	if !slices.Contains(groups.seen(), "yield lease-1 damaged") {
		t.Fatalf("group calls %v, want the card lease's borrowers asked to yield", groups.seen())
	}
	var now bytes.Buffer
	if err := dev.ReadBack(target, 4096, 1, &now); err != nil {
		t.Fatal(err)
	}
	if now.Bytes()[0] != was.Bytes()[0] {
		t.Fatal("the damaged byte was not refilled")
	}
	copies, longest, copySize = dev.d.Stats()
	t.Logf("after the repair: %d copies, longest %v, copy size %d MiB", copies, longest, copySize>>20)
}

func closeLoan(l *loan.Loan) {
	for _, p := range l.Parts {
		windows.CloseHandle(windows.Handle(p.Handle))
	}
	windows.CloseHandle(windows.Handle(l.Lease))
}

// staticResolver answers fixed parts per manifest id.
type staticResolver map[string][]residency.Part

func (s staticResolver) Parts(_ context.Context, model string) ([]residency.Part, error) {
	parts, ok := s[model]
	if !ok {
		return nil, residency.ErrUnknownModel
	}
	return parts, nil
}
