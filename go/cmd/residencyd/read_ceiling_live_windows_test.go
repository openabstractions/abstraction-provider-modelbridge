//go:build windows

package main

import (
	"crypto/sha256"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// TestLiveReadCeiling measures what the disk gives a fill and which of the
// fill's stages holds it back, without the GPU: unbuffered reads of the
// first 22 GB of OA_LIVE_FILL_MODEL (the Heretic model's device share) in
// lanes, at the fill's piece and stream count and at others, then at the
// fill's shape with the work a fill does beside reading: hashing each
// piece, copying it once as an upload copies, and both. OA_LIVE_FILL_READS=1
// runs it.
func TestLiveReadCeiling(t *testing.T) {
	path := os.Getenv("OA_LIVE_FILL_MODEL")
	if os.Getenv("OA_LIVE_FILL_READS") != "1" || path == "" {
		t.Skip("set OA_LIVE_FILL_READS=1 and OA_LIVE_FILL_MODEL to a GGUF")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	extent := modelfiles.Extent{Path: path, Packed: info.Size(), Length: info.Size()}
	total := min(info.Size(), 22<<30)
	const (
		hashing = 1 << iota
		copying
	)
	run := func(name string, readers int, piece int64, work int) {
		lane := total / int64(readers) / piece * piece
		var failed atomic.Value
		var readNs, workNs atomic.Int64
		var wg sync.WaitGroup
		started := time.Now()
		for w := range readers {
			wg.Go(func() {
				r, err := modelfiles.OpenRegion(extent)
				if err != nil {
					failed.Store(err)
					return
				}
				defer r.Close()
				buf := make([]byte, piece)
				var staging []byte
				if work&copying != 0 {
					staging = make([]byte, piece)
				}
				for at := int64(w) * lane; at < int64(w+1)*lane; at += piece {
					began := time.Now()
					if _, err := r.ReadAt(buf, at); err != nil {
						failed.Store(err)
						return
					}
					read := time.Now()
					readNs.Add(int64(read.Sub(began)))
					if work&copying != 0 {
						copy(staging, buf)
					}
					if work&hashing != 0 {
						sha256.Sum256(buf)
					}
					workNs.Add(int64(time.Since(read)))
				}
			})
		}
		wg.Wait()
		if err, _ := failed.Load().(error); err != nil {
			t.Fatal(err)
		}
		d := time.Since(started)
		moved := lane * int64(readers)
		t.Logf("%-44s %2d readers of %3d MiB: %6.2f s, %5.2f GB/s; per reader reading %.0f%%, other work %.0f%% of the time",
			name, readers, piece>>20, d.Seconds(), float64(moved)/1e9/d.Seconds(),
			100*float64(readNs.Load())/float64(readers)/float64(d), 100*float64(workNs.Load())/float64(readers)/float64(d))
	}
	t.Logf("%.1f GB of %s, read unbuffered (no file cache)", float64(total)/1e9, path)
	for _, c := range []struct {
		readers int
		piece   int64
	}{{12, 16 << 20}, {24, 16 << 20}, {32, 16 << 20}, {16, 32 << 20}, {32, 32 << 20}, {16, 64 << 20}, {64, 4 << 20}} {
		run("read alone", c.readers, c.piece, 0)
	}
	run("read, hashed (as the fill)", 12, 16<<20, hashing)
	run("read, copied once (as an upload)", 12, 16<<20, copying)
	run("read, copied and hashed (the fill without GPU)", 12, 16<<20, hashing|copying)
	run("read, copied and hashed", 24, 16<<20, hashing|copying)
	// The lender holds a section of the file through the fill, and a
	// borrower maps a view of it; a read that bypasses the file cache may
	// first have the cache manager flush the range of a file with a section.
	withSection(t, path, false, func() { run("read alone, a section of the file held", 12, 16<<20, 0) })
	withSection(t, path, true, func() { run("read alone, a view of the file mapped", 12, 16<<20, 0) })
	run("read alone, again without a section", 12, 16<<20, 0)
}

// withSection runs f while a read-only section of path is held, with a
// view of the whole file mapped when view is set.
func withSection(t *testing.T, path string, view bool, f func()) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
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
	if view {
		at, err := windows.MapViewOfFile(section, windows.FILE_MAP_READ, 0, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.UnmapViewOfFile(at)
	}
	f()
}
