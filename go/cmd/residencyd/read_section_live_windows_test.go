//go:build windows

package main

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// TestLiveReadsBesideASection tells whether a section of the weights file,
// as the lender holds through a fill, slows the fill's unbuffered reads:
// 12 readers of 16 MiB pieces, alternating rounds of each way, each run on
// its own stretch of OA_LIVE_FILL_MODEL so no way reads bytes another put
// in a cache. OA_LIVE_FILL_READS=1 runs it; OA_LIVE_FILL_ROUNDS sets the
// rounds (5).
func TestLiveReadsBesideASection(t *testing.T) {
	path := os.Getenv("OA_LIVE_FILL_MODEL")
	if os.Getenv("OA_LIVE_FILL_READS") != "1" || path == "" {
		t.Skip("set OA_LIVE_FILL_READS=1 and OA_LIVE_FILL_MODEL to a GGUF")
	}
	rounds := 5
	fmt.Sscan(os.Getenv("OA_LIVE_FILL_ROUNDS"), &rounds)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	extent := modelfiles.Extent{Path: path, Packed: info.Size(), Length: info.Size()}
	const readers, piece = 12, int64(16 << 20)
	ways := []string{"no section", "a section held", "a view mapped", "readers opened before the section", "copied from a mapped view", "copied from a view, prefetched"}
	runs := int64(rounds * len(ways))
	stretch := info.Size() / runs / (readers * piece) * (readers * piece)
	if stretch == 0 {
		t.Fatal("the file is too small for the runs")
	}
	lane := stretch / readers
	took := map[string][]float64{}
	run := 0
	// Each round starts one way later, so no way always reads first.
	for round := range rounds {
		for k := range ways {
			way := ways[(round+k)%len(ways)]
			base := int64(run) * stretch
			run++
			gbs := readWay(t, path, extent, way, base, lane, readers, piece)
			took[way] = append(took[way], gbs)
		}
		// Each round's ways side by side, as GB/s.
		var line string
		for _, way := range ways {
			line += fmt.Sprintf(" %.2f", took[way][round])
		}
		t.Logf("round %d:%s", round+1, line)
	}
	t.Logf("%.2f GB per run, %d readers of %d MiB, %d rounds:", float64(stretch)/1e9, readers, piece>>20, rounds)
	for _, way := range ways {
		v := slices.Clone(took[way])
		slices.Sort(v)
		t.Logf("  %-36s median %5.2f GB/s, range %5.2f-%5.2f; in order %v", way, v[len(v)/2], v[0], v[len(v)-1], took[way])
	}
}

// prefetch is PrefetchVirtualMemory.
var prefetch = windows.NewLazySystemDLL("kernel32.dll").NewProc("PrefetchVirtualMemory")

// readWay reads readers lanes of lane bytes from base the given way and
// answers GB/s.
func readWay(t *testing.T, path string, extent modelfiles.Extent, way string, base, lane int64, readers int, piece int64) float64 {
	t.Helper()
	open := func() []*modelfiles.RegionReader {
		rs := make([]*modelfiles.RegionReader, readers)
		for i := range rs {
			r, err := modelfiles.OpenRegion(extent)
			if err != nil {
				t.Fatal(err)
			}
			rs[i] = r
		}
		return rs
	}
	var rs []*modelfiles.RegionReader
	if way == "readers opened before the section" {
		rs = open()
	}
	var view uintptr
	if way != "no section" {
		p, _ := windows.UTF16PtrFromString(path)
		h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		section, err := windows.CreateFileMapping(h, nil, windows.PAGE_READONLY, 0, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(section)
		if way == "a view mapped" || way == "copied from a mapped view" || way == "copied from a view, prefetched" {
			if view, err = windows.MapViewOfFile(section, windows.FILE_MAP_READ, 0, 0, 0); err != nil {
				t.Fatal(err)
			}
			defer windows.UnmapViewOfFile(view)
		}
	}
	fromView := way == "copied from a mapped view" || way == "copied from a view, prefetched"
	if rs == nil && !fromView {
		rs = open()
	}
	defer func() {
		for _, r := range rs {
			r.Close()
		}
	}()
	// The view's address as a pointer, read without a uintptr conversion.
	mapped := *(*unsafe.Pointer)(unsafe.Pointer(&view))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed error
	began := time.Now()
	for w := range readers {
		wg.Go(func() {
			buf := make([]byte, piece)
			for at := base + int64(w)*lane; at < base+int64(w+1)*lane; at += piece {
				var err error
				if way == "copied from a view, prefetched" {
					// The memory manager reads the piece in large reads
					// before the copy faults it in page by page.
					entry := [2]uintptr{uintptr(unsafe.Add(mapped, at)), uintptr(piece)}
					prefetch.Call(uintptr(windows.CurrentProcess()), 1, uintptr(unsafe.Pointer(&entry)), 0)
				}
				if fromView {
					copy(buf, unsafe.Slice((*byte)(unsafe.Add(mapped, at)), piece))
				} else {
					_, err = rs[w].ReadAt(buf, at)
				}
				if err != nil {
					mu.Lock()
					failed = err
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	if failed != nil {
		t.Fatal(failed)
	}
	return float64(lane*int64(readers)) / 1e9 / time.Since(began).Seconds()
}
