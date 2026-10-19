package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"github.com/openabstractions/abstraction-provider-kit/go/residency"
	"github.com/openabstractions/abstraction-provider-kit/go/residency/vulkan"
	"github.com/openabstractions/abstraction-resource/go/holder"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/gguf"
)

// openCard opens the Vulkan device of card, the adapter the resource
// service names card:<n> matched by LUID (KIT-MR9).
func openCard(card string) func() (residency.Device, error) {
	return func() (residency.Device, error) {
		luid, err := residency.CardAdapter(card)
		if err != nil {
			return nil, err
		}
		d, err := vulkan.Open(luid)
		if err != nil {
			return nil, fmt.Errorf("the Vulkan device of %s: %w", card, err)
		}
		return vulkanDevice{d}, nil
	}
}

// vulkanDevice is the kit's vulkan Device as model residency uses it. A
// lost device or a copy whose fence did not signal reads
// residency.ErrDeviceGone: the vulkan Device takes no more copies after
// either (KIT-MR11).
type vulkanDevice struct{ d *vulkan.Device }

type vulkanAllocation struct{ a *vulkan.Allocation }

func gone(err error) error {
	if errors.Is(err, vulkan.ErrDeviceLost) || errors.Is(err, vulkan.ErrTimeout) {
		return fmt.Errorf("%w: %w", residency.ErrDeviceGone, err)
	}
	return err
}

func allocationOf(a residency.Allocation) (*vulkan.Allocation, error) {
	va, ok := a.(vulkanAllocation)
	if !ok {
		return nil, errors.New("residencyd: an allocation of another device")
	}
	return va.a, nil
}

func (v vulkanDevice) MaxAllocationSize() int64 { return v.d.MaxAllocationSize() }

func (v vulkanDevice) Allocate(size int64) (residency.Allocation, error) {
	a, err := v.d.Allocate(size)
	if err != nil {
		return nil, gone(err)
	}
	return vulkanAllocation{a}, nil
}

func (v vulkanDevice) FillRange(a residency.Allocation, off, n int64, src io.ReaderAt, at int64, sink io.Writer) ([sha256.Size]byte, error) {
	va, err := allocationOf(a)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	sum, err := v.d.FillRange(va, off, n, src, at, sink)
	return sum, gone(err)
}

func (v vulkanDevice) Upload(a residency.Allocation, off int64, b []byte) error {
	va, err := allocationOf(a)
	if err != nil {
		return err
	}
	return gone(v.d.Upload(va, off, b))
}

func (v vulkanDevice) ReadBack(a residency.Allocation, off, n int64, w io.Writer) error {
	va, err := allocationOf(a)
	if err != nil {
		return err
	}
	return gone(v.d.ReadBack(va, off, n, w))
}

func (v vulkanDevice) Close() error { return v.d.Close() }

func (a vulkanAllocation) Size() int64              { return a.a.Size() }
func (a vulkanAllocation) Export() (uintptr, error) { return a.a.Export() }
func (a vulkanAllocation) Free() error              { return a.a.Free() }

// tensorStarts reads the absolute data offsets of a GGUF object's tensors
// in file order (gguf ReadTensors, KIT-MR9).
func tensorStarts(r io.ReaderAt, size int64) ([]int64, error) {
	tensors, err := gguf.ReadTensors(r, size)
	if err != nil {
		return nil, err
	}
	starts := make([]int64, len(tensors))
	for i, t := range tensors {
		starts[i] = t.Offset
	}
	return starts, nil
}

// resetSignal hears the GPU resets residencyd's fault handling records
// (resource RES-G1, RES-G2) and asks the lender to re-check its device
// holdings before their next loans (KIT-MR11). Residency runs no engine,
// so a reset loses none.
type resetSignal struct{ lender *residency.Lender }

func (r resetSignal) LoseAll(why string) []holder.Lost {
	r.lender.GPUReset(why)
	return nil
}
