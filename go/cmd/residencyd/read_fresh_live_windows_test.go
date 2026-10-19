//go:build windows

package main

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// TestLiveViewReadsComeFromTheDisk proves where the bytes of each read way
// come from: it writes a fresh file unbuffered, so no page of it is cached,
// and reads each stretch once, by one way, comparing the volume's bytes
// read (IOCTL_DISK_PERFORMANCE, every process's) with the bytes copied. A
// ratio near 1 or above is the disk; well below 1 is a cache. It also
// reports the process's working set after each way. OA_LIVE_FILL_READS=1
// and OA_LIVE_FILL_DIR, a folder on the volume to measure, run it;
// OA_LIVE_FILL_GB sizes the file (12).
func TestLiveViewReadsComeFromTheDisk(t *testing.T) {
	dir := os.Getenv("OA_LIVE_FILL_DIR")
	if os.Getenv("OA_LIVE_FILL_READS") != "1" || dir == "" {
		t.Skip("set OA_LIVE_FILL_READS=1 and OA_LIVE_FILL_DIR")
	}
	gb := 12
	fmt.Sscan(os.Getenv("OA_LIVE_FILL_GB"), &gb)
	const readers, piece = 12, int64(16 << 20)
	path := filepath.Join(dir, fmt.Sprintf("oa-fresh-%d.bin", time.Now().UnixNano()))
	size := int64(gb) << 30 / (readers * piece) * (readers * piece)
	writeUnbuffered(t, path, size)
	defer os.Remove(path)
	extent := modelfiles.Extent{Path: path, Packed: size, Length: size}
	ways := []string{"no section", "a section held", "a section held, other pages cached", "view, prefetched", "view per piece, unmapped after"}
	// The file's last GiB is read through the file cache before the
	// "other pages cached" way, as a download or an engine's mapping
	// leaves pages of the file cached; no other way reads it.
	const cached = int64(1 << 30)
	rounds := int((size - cached) / (readers * piece * 4) / int64(len(ways)))
	rounds = min(rounds, 5)
	stretch := (size - cached) / int64(rounds*len(ways)) / (readers * piece) * (readers * piece)
	lane := stretch / readers
	took := map[string][]float64{}
	ratio := map[string][]float64{}
	ws := map[string][]float64{}
	run := 0
	for round := range rounds {
		for k := range ways {
			way := ways[(round+k)%len(ways)]
			base := int64(run) * stretch
			run++
			if way == "a section held, other pages cached" {
				readCached(t, path, size-cached, cached)
			}
			before := diskBytesRead(t, path)
			gbs, set := readFresh(t, path, extent, way, base, lane, readers, piece)
			read := diskBytesRead(t, path) - before
			took[way] = append(took[way], gbs)
			ratio[way] = append(ratio[way], float64(read)/float64(stretch))
			ws[way] = append(ws[way], float64(set)/(1<<20))
		}
	}
	t.Logf("%.2f GB per run of a fresh file, %d readers of %d MiB, %d rounds:", float64(stretch)/1e9, readers, piece>>20, rounds)
	med := func(v []float64) (float64, float64, float64) {
		s := slices.Clone(v)
		slices.Sort(s)
		return s[len(s)/2], s[0], s[len(s)-1]
	}
	for _, way := range ways {
		m, lo, hi := med(took[way])
		r, rlo, rhi := med(ratio[way])
		w, _, whi := med(ws[way])
		t.Logf("  %-34s median %5.2f GB/s (%.2f-%.2f); disk read / copied median %.2f (%.2f-%.2f); working set after median %.0f MiB, most %.0f",
			way, m, lo, hi, r, rlo, rhi, w, whi)
	}
}

// writeUnbuffered writes size bytes of random data to path, bypassing the
// file cache.
func writeUnbuffered(t *testing.T, path string, size int64) {
	t.Helper()
	p, _ := windows.UTF16PtrFromString(path)
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.CREATE_NEW, windows.FILE_FLAG_NO_BUFFERING|windows.FILE_FLAG_WRITE_THROUGH, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	block := make([]byte, 64<<20+4096)
	skip := (4096 - int(uintptr(unsafe.Pointer(&block[0]))%4096)) % 4096
	b := block[skip : skip+64<<20]
	rand.Read(b)
	for at := int64(0); at < size; at += int64(len(b)) {
		// Each block differs, so no device stores two alike.
		copy(b[:8], unsafe.Slice((*byte)(unsafe.Pointer(&at)), 8))
		var n uint32
		if err := windows.WriteFile(h, b[:min(int64(len(b)), size-at)], &n, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// readCached reads n bytes of path at off through the file cache.
func readCached(t *testing.T, path string, off, n int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 16<<20)
	for at := off; at < off+n; at += int64(len(buf)) {
		if _, err := f.ReadAt(buf, at); err != nil {
			t.Fatal(err)
		}
	}
}

// diskBytesRead is the bytes the volume holding path has read since boot.
func diskBytesRead(t *testing.T, path string) int64 {
	t.Helper()
	vol := `\\.\` + strings.TrimSuffix(filepath.VolumeName(path), `\`)
	p, _ := windows.UTF16PtrFromString(vol)
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var perf struct {
		bytesRead, bytesWritten int64
		rest                    [72]byte
	}
	var n uint32
	if err := windows.DeviceIoControl(h, 0x70020, nil, 0, (*byte)(unsafe.Pointer(&perf)), uint32(unsafe.Sizeof(perf)), &n, nil); err != nil {
		t.Fatal(err)
	}
	return perf.bytesRead
}

var procMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// readFresh reads readers lanes of lane bytes from base the given way and
// answers GB/s and the process's working set after the reads.
func readFresh(t *testing.T, path string, extent modelfiles.Extent, way string, base, lane int64, readers int, piece int64) (float64, uint64) {
	t.Helper()
	var view uintptr
	var sectionOf windows.Handle
	perPiece := way == "view per piece, unmapped after"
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
		if perPiece {
			sectionOf = section
		} else if view, err = windows.MapViewOfFile(section, windows.FILE_MAP_READ, 0, 0, 0); err != nil {
			t.Fatal(err)
		} else {
			defer windows.UnmapViewOfFile(view)
		}
	}
	fromView := strings.HasPrefix(way, "view")
	mapped := *(*unsafe.Pointer)(unsafe.Pointer(&view))
	var mu sync.Mutex
	var failed error
	var wg sync.WaitGroup
	began := time.Now()
	for w := range readers {
		wg.Go(func() {
			var r *modelfiles.RegionReader
			if !fromView {
				var err error
				if r, err = modelfiles.OpenRegion(extent); err != nil {
					mu.Lock()
					failed = err
					mu.Unlock()
					return
				}
				defer r.Close()
			}
			buf := make([]byte, piece)
			for at := base + int64(w)*lane; at < base+int64(w+1)*lane; at += piece {
				if perPiece {
					// One view of the piece alone; unmapping it takes its
					// pages out of the working set.
					v, err := windows.MapViewOfFile(sectionOf, windows.FILE_MAP_READ, uint32(at>>32), uint32(at), uintptr(piece))
					if err != nil {
						mu.Lock()
						failed = err
						mu.Unlock()
						return
					}
					src := *(*unsafe.Pointer)(unsafe.Pointer(&v))
					entry := [2]uintptr{v, uintptr(piece)}
					prefetch.Call(uintptr(windows.CurrentProcess()), 1, uintptr(unsafe.Pointer(&entry)), 0)
					copy(buf, unsafe.Slice((*byte)(src), piece))
					windows.UnmapViewOfFile(v)
					continue
				}
				if fromView {
					src := unsafe.Add(mapped, at)
					entry := [2]uintptr{uintptr(src), uintptr(piece)}
					prefetch.Call(uintptr(windows.CurrentProcess()), 1, uintptr(unsafe.Pointer(&entry)), 0)
					copy(buf, unsafe.Slice((*byte)(src), piece))
					continue
				}
				if _, err := r.ReadAt(buf, at); err != nil {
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
	gbs := float64(lane*int64(readers)) / 1e9 / time.Since(began).Seconds()
	// PROCESS_MEMORY_COUNTERS: cb, PageFaultCount, PeakWorkingSetSize,
	// WorkingSetSize, and the rest.
	var mem struct {
		cb, faults       uint32
		peak, workingSet uintptr
		rest             [6]uintptr
	}
	mem.cb = uint32(unsafe.Sizeof(mem))
	procMemoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&mem)), uintptr(mem.cb))
	return gbs, uint64(mem.workingSet)
}
