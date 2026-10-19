//go:build windows && (amd64 || arm64)

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	storagefiles "github.com/openabstractions/abstraction-storage/go/modelfiles"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-kit/go/modelfiles"
	"github.com/openabstractions/abstraction-provider-kit/go/residency"
	loan "github.com/openabstractions/abstraction-storage/go/abstraction/storage/loan"
)

// TestLiveFillTiming measures where a device holding's fill of a real
// model spends its time, on the production lender, device, tensor table
// and transport: the disk's sequential floor (parallel unbuffered reads,
// nothing else), one SHA-256 stream, then OA_LIVE_FILL_RUNS fills of the
// model into card:0 by a lender that keeps its span records across runs,
// so the first run is a first fill and the later runs are fills OA has
// recorded. The model file is opened for reading only.
//
// OA_LIVE_VULKAN=1 and OA_LIVE_FILL_MODEL (a GGUF path) run it;
// OA_LIVE_FILL_DIGEST skips hashing the file for its digest.
func TestLiveFillTiming(t *testing.T) {
	path := os.Getenv("OA_LIVE_FILL_MODEL")
	if os.Getenv(liveVulkan) != "1" || path == "" {
		t.Skip("set OA_LIVE_VULKAN=1 and OA_LIVE_FILL_MODEL to a GGUF")
	}
	gpuLock(t, "residencyd fill timing")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	length := info.Size()
	extent := modelfiles.Extent{Path: path, Packed: length, Length: length}
	gb := func(d time.Duration) string {
		return fmt.Sprintf("%.2f s, %.2f GB/s", d.Seconds(), float64(length)/1e9/d.Seconds())
	}

	floor := readAll(t, extent, 16, 16<<20, nil)
	t.Logf("disk floor, 16 unbuffered readers of 16 MiB, no hashing: %s", gb(floor))

	block := make([]byte, 1<<30)
	h := sha256.New()
	started := time.Now()
	h.Write(block)
	one := time.Since(started)
	t.Logf("one SHA-256 stream: %.2f GB/s", 1.073741824/one.Seconds())

	digest := os.Getenv("OA_LIVE_FILL_DIGEST")
	if digest == "" {
		started = time.Now()
		digest = sequentialDigest(t, extent)
		t.Logf("the file's digest %s, hashed in order: %s", digest, gb(time.Since(started)))
	}

	runs := 1
	if n, err := strconv.Atoi(os.Getenv("OA_LIVE_FILL_RUNS")); err == nil && n > 0 {
		runs = n
	}
	model := "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte("live fill timing " + path)); return s[:] }())
	weights := residency.Part{Role: "weights", Digest: digest, Length: length, Extent: extent}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	authorize, err := residency.EngineProviders(self)
	if err != nil {
		t.Fatal(err)
	}
	records, err := storagefiles.OpenSpanRecords(filepath.Join(t.TempDir(), "spans"))
	if err != nil {
		t.Fatal(err)
	}
	var fills []time.Duration
	var parts [][2]int64
	for run := range runs {
		var dev vulkanDevice
		var leases int
		hold := func(_ context.Context, resource string, n int64, label string) (residency.HoldingLease, error) {
			leases++
			return residency.HoldingLease{Lease: fmt.Sprintf("lease-%d", leases), Release: func() {}}, nil
		}
		// The proof behind a first fill ends with its log line; the run
		// waits for it so the next fill finds the record.
		proven := make(chan struct{}, 1)
		logf := func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			t.Log(line)
			if strings.Contains(line, "proven and recorded") || strings.Contains(line, "is damaged") {
				proven <- struct{}{}
			}
		}
		lender := residency.New(residency.Options{
			Resolver: staticResolver{model: {weights}}, Authorize: authorize, Logf: logf, Records: records,
			Hold: hold, Memory: "memory", Card: "card:0", Groups: &liveGroups{}, TensorStarts: tensorStarts,
			OpenDevice: func() (residency.Device, error) {
				d, err := openCard("card:0")()
				if err == nil {
					dev = d.(vulkanDevice)
				}
				return d, err
			},
		})
		endpoint := fmt.Sprintf(`\\.\pipe\residencyd-timing-%d-%d`, os.Getpid(), pipeNames.Add(1))
		host, err := residency.Listen(endpoint, lender)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		served := make(chan error, 1)
		go func() { served <- host.Serve(ctx) }()
		// A borrow may take the run's whole time.
		wait := time.Hour
		if end, ok := t.Deadline(); ok {
			wait = time.Until(end)
		}
		client := loan.NewBorrowingClient(listen.FrameClient{Endpoint: endpoint}.WithDefaults(wait, residency.MaxFrameBytes))
		held := func() uint64 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.HeapSys - m.HeapReleased
		}
		before := held()
		var peak atomic.Uint64
		sampled := make(chan struct{})
		go func() {
			defer close(sampled)
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				peak.Store(max(peak.Load(), held()))
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
		started := time.Now()
		got, err := client.Borrow(model, "test engine", []loan.Delivery{loan.DeliveryMapping, loan.DeliveryDevice},
			[]loan.DeviceHandle{loan.DeviceHandleVkNt}, "engine-lease")
		took := time.Since(started)
		if err != nil || got.Outcome != loan.BorrowOutcomeLent || got.Loan == nil {
			cancel()
			<-sampled
			<-served
			lender.Close()
			t.Fatalf("Borrow = %+v, %v", got, err)
		}
		devices := len(got.Loan.Parts) - 1
		if parts == nil {
			for _, p := range got.Loan.Parts {
				if p.Delivery == loan.DeliveryDevice {
					parts = append(parts, [2]int64{p.Offset, p.Length})
				}
			}
		}
		closeLoan(got.Loan)
		copies, longest, copySize := 0, time.Duration(0), int64(0)
		if dev.d != nil {
			copies, longest, copySize = dev.d.Stats()
		}
		t.Logf("fill %d (%s): %s; %d device parts, residence %s, proven %v; %d copies, longest %v, copy size %d MiB",
			run+1, map[bool]string{true: "recorded", false: "first"}[run > 0], gb(took), devices, got.Loan.Residence, got.Loan.Proven,
			copies, longest, copySize>>20)
		if run == 0 {
			<-proven
			t.Logf("fill 1: proof behind the load ended %s after the borrow began", time.Since(started).Round(time.Millisecond))
		}
		after := held()
		t.Logf("fill %d: Go memory held from the system %d MiB before, peak %d MiB during, %d MiB after",
			run+1, before>>20, peak.Load()>>20, after>>20)
		fills = append(fills, took)
		cancel()
		<-sampled
		<-served
		lender.Close()
	}
	if os.Getenv("OA_LIVE_FILL_PATTERNS") == "1" {
		readPatterns(t, extent, parts)
	}
	if len(fills) > 1 {
		later := slices.Clone(fills[1:])
		slices.Sort(later)
		t.Logf("recorded fills, median of %d: %s", len(later), gb(later[len(later)/2]))
	}
}

// readAll reads extent's bytes with workers unbuffered readers of piece
// bytes each, handing every piece to each when it is not nil, and answers
// the time it took.
func readAll(t *testing.T, extent modelfiles.Extent, workers int, piece int64, each func(i int64, b []byte)) time.Duration {
	t.Helper()
	var next atomic.Int64
	var wg sync.WaitGroup
	errs := make([]error, workers)
	started := time.Now()
	for w := range workers {
		wg.Go(func() {
			r, err := modelfiles.OpenRegion(extent)
			if err != nil {
				errs[w] = err
				return
			}
			defer r.Close()
			buf := make([]byte, piece)
			for {
				i := next.Add(1) - 1
				off := i * piece
				if off >= extent.Length {
					return
				}
				b := buf[:min(piece, extent.Length-off)]
				if _, err := r.ReadAt(b, off); err != nil {
					errs[w] = err
					return
				}
				if each != nil {
					each(i, b)
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return time.Since(started)
}

// sequentialDigest hashes extent in order while 8 readers read ahead.
func sequentialDigest(t *testing.T, extent modelfiles.Extent) string {
	t.Helper()
	const piece = 16 << 20
	n := (extent.Length + piece - 1) / piece
	ready := make([]chan []byte, n)
	for i := range ready {
		ready[i] = make(chan []byte, 1)
	}
	slots := make(chan struct{}, 32)
	h := sha256.New()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range n {
			b := <-ready[i]
			h.Write(b)
			<-slots
		}
	}()
	readAll(t, extent, 8, piece, func(i int64, b []byte) {
		slots <- struct{}{}
		ready[i] <- slices.Clone(b)
	})
	<-done
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// readPatterns reads the device parts' bytes (parts: offset and length in
// the file) in several orders, reading only, so the fill's read rate can be
// told from its uploads.
func readPatterns(t *testing.T, extent modelfiles.Extent, parts [][2]int64) {
	var total int64
	for _, p := range parts {
		total += p[1]
	}
	type piece struct{ off, n int64 }
	split := func(p [2]int64, size int64) []piece {
		var out []piece
		for at := p[0]; at < p[0]+p[1]; at += size {
			out = append(out, piece{at, min(size, p[0]+p[1]-at)})
		}
		return out
	}
	run := func(name string, readers int, queues [][]piece, hash bool) {
		var mu sync.Mutex
		next := 0
		take := func(own int) (piece, bool) {
			mu.Lock()
			defer mu.Unlock()
			if own >= 0 {
				if len(queues[own]) == 0 {
					return piece{}, false
				}
				p := queues[own][0]
				queues[own] = queues[own][1:]
				return p, true
			}
			for range queues {
				q := next % len(queues)
				next++
				if len(queues[q]) > 0 {
					p := queues[q][0]
					queues[q] = queues[q][1:]
					return p, true
				}
			}
			return piece{}, false
		}
		var wg sync.WaitGroup
		var failed atomic.Value
		started := time.Now()
		for w := range readers {
			wg.Go(func() {
				r, err := modelfiles.OpenRegion(extent)
				if err != nil {
					failed.Store(err)
					return
				}
				defer r.Close()
				buf := make([]byte, 64<<20)
				own := -1
				if readers == len(queues) && strings.HasPrefix(name, "lanes") {
					own = w
				}
				for {
					p, ok := take(own)
					if !ok {
						return
					}
					if _, err := r.ReadAt(buf[:p.n], p.off); err != nil {
						failed.Store(err)
						return
					}
					if hash {
						// As the fill hashes: each span, then the part.
						for at := int64(0); at < p.n; at += modelfiles.ChunkSize {
							sha256.Sum256(buf[at:min(at+modelfiles.ChunkSize, p.n)])
						}
						sha256.Sum256(buf[:p.n])
					}
				}
			})
		}
		wg.Wait()
		if err, _ := failed.Load().(error); err != nil {
			t.Fatal(err)
		}
		d := time.Since(started)
		t.Logf("read pattern %s: %d readers, %.2f s, %.2f GB/s", name, readers, d.Seconds(), float64(total)/1e9/d.Seconds())
	}
	for _, size := range []int64{32 << 20, 64 << 20} {
		lanes := func() [][]piece {
			var q [][]piece
			for _, p := range parts {
				q = append(q, split(p, size))
			}
			return q
		}
		order := func() [][]piece {
			var all []piece
			for _, q := range lanes() {
				all = append(all, q...)
			}
			return [][]piece{all}
		}
		mib := size >> 20
		if mib == 32 {
			run("lanes, one reader per part, 32 MiB, hashed as the fill hashes", len(parts), lanes(), true)
		}
		run(fmt.Sprintf("lanes, one reader per part, %d MiB", mib), len(parts), lanes(), false)
		run(fmt.Sprintf("round robin over parts, %d MiB", mib), 16, lanes(), false)
		run(fmt.Sprintf("file order, %d MiB", mib), 16, order(), false)
		run(fmt.Sprintf("file order, %d MiB", mib), 8, order(), false)
	}
}
