//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-kit/go/residency"
	rights "github.com/openabstractions/abstraction-rights/go"
	rwire "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
	"github.com/openabstractions/abstraction-rights/go/authorization"
	rightsclient "github.com/openabstractions/abstraction-rights/go/client"
	"github.com/openabstractions/abstraction-rights/go/service/enforce"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/snapshot"
	"github.com/openabstractions/abstraction-storage-over-local-stores/go/source"
	storage "github.com/openabstractions/abstraction-storage/go"
	loan "github.com/openabstractions/abstraction-storage/go/abstraction/storage/loan"
	"golang.org/x/sys/windows"
)

// pipeNames numbers this process's pipe names. A wall-clock reading repeats
// within one Windows timer tick, and Listen then answers that the name is taken.
var pipeNames atomic.Uint64

// ollamaStore lays out one Ollama tag under home whose weights blob holds
// model, and answers the manifest id the local stores publish for it.
func ollamaStore(t *testing.T, home string, model []byte) (string, map[string][]byte) {
	t.Helper()
	root := filepath.Join(home, ".ollama", "models")
	blobs := map[string][]byte{
		"application/vnd.ollama.image.model":    model,
		"application/vnd.ollama.image.template": []byte("{{ .Prompt }}"),
		"application/vnd.ollama.image.license":  []byte("test license"),
	}
	config := []byte(`{"model_format":"gguf","model_family":"llama"}`)
	if err := os.MkdirAll(filepath.Join(root, "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	digest := func(b []byte) string {
		s := sha256.Sum256(b)
		hexed := hex.EncodeToString(s[:])
		if err := os.WriteFile(filepath.Join(root, "blobs", "sha256-"+hexed), b, 0o644); err != nil {
			t.Fatal(err)
		}
		return "sha256:" + hexed
	}
	var layers bytes.Buffer
	for i, media := range []string{"application/vnd.ollama.image.model", "application/vnd.ollama.image.template", "application/vnd.ollama.image.license"} {
		if i > 0 {
			layers.WriteString(",")
		}
		fmt.Fprintf(&layers, `{"mediaType":%q,"digest":%q,"size":%d}`, media, digest(blobs[media]), len(blobs[media]))
	}
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":%q,"size":%d},"layers":[%s]}`,
		digest(config), len(config), layers.String())
	tag := filepath.Join(root, "manifests", "registry.ollama.ai", "library", "smol", "latest")
	if err := os.MkdirAll(filepath.Dir(tag), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tag, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	result := snapshot.Take(source.Env{GOOS: runtime.GOOS, Home: home, Getenv: func(string) string { return "" }}, snapshot.Adapters())
	for _, m := range result.Page.Manifests {
		if m.Manifest.Store == "ollama" {
			return m.Manifest.ID, map[string][]byte{"weights": model, "template": blobs["application/vnd.ollama.image.template"], "weights.config": config}
		}
	}
	t.Fatalf("the local stores publish no manifest of the Ollama tag: %+v", result.Page.Manifests)
	return "", nil
}

func modelBytes(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 20<<20)
	copy(b, "GGUF")
	for i := 4; i < len(b); i++ {
		b[i] = byte(i * 7)
	}
	return b
}

// residencyd serves loan@1 from the production resolver: a manifest id an
// Ollama store publishes is lent as read-only sections whose bytes are the
// store's, in the borrowing process (this test), with no path in the loan.
// Its roles are the lent ones (weights, weights.config, template); a
// license is never lent. A manifest id no store publishes is unknown_model.
// residencydFixture is residencyd serve running in this process over home,
// with this test as its starting runtime, its only borrower and the Rights
// listener whose policy set writes.
type residencydFixture struct {
	endpoint   string
	client     *loan.BorrowingClient
	policyPath string
	// writePolicy replaces the policy file's bytes and has the listener's
	// policy read them before it returns: the policy's hold of the old
	// bytes learns of a change from a folder notice that can arrive after a
	// decision (rights decision_held.go), so a direct write alone races
	// the next Borrow.
	writePolicy func(data []byte)
	rightsHost  *authorization.Host
	decisions   *atomic.Int64
	set         func(model string, permit bool)
	stop        func() string
}

// startResidencyd starts residencyd serve over home with values as its
// environment beside the Rights listener's, and args after its fixed ones.
// stop ends it, checks that it exited cleanly and answers what it logged.
func startResidencyd(t *testing.T, home string, values map[string]string, args ...string) *residencydFixture {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf(`\\.\pipe\residencyd-test-%d-%d`, os.Getpid(), pipeNames.Add(1))
	ctx, cancel := context.WithCancel(context.Background())
	// This test is residencyd's starting runtime: providerhost.RuntimeServer
	// names its process.
	leafDone, err := listen.UseTestRuntimeLeaf(endpoint + "-leaf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(leafDone)
	owner, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	subject := rwire.Subject{Account: owner.Uid, Program: identity.CanonicalProgramPath(self)}
	f := &residencydFixture{endpoint: endpoint, policyPath: filepath.Join(t.TempDir(), "policy.json"), decisions: new(atomic.Int64)}
	policy, err := rights.LoadDecisionPolicy(f.policyPath, []string{storage.BorrowAction})
	if err != nil {
		t.Fatal(err)
	}
	f.writePolicy = func(data []byte) {
		t.Helper()
		if err := os.WriteFile(f.policyPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		//unchecked: an unreadable state is what an outage writes; the read is what matters
		policy.CheckState(context.Background())
	}
	f.set = func(model string, permit bool) {
		t.Helper()
		if err := policy.Set(subject, storage.BorrowAction, residency.ResourceModel(model), permit); err != nil {
			t.Fatal(err)
		}
	}
	rightsEndpoint := endpoint + "-rights"
	f.rightsHost, err = authorization.Listen(rightsEndpoint, policy, func(_ context.Context, peer *identity.Peer, action, resource string) bool {
		actual, err := enforce.SubjectFromPeer(peer)
		if err != nil || actual != subject || action != storage.BorrowAction {
			return false
		}
		f.decisions.Add(1)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	rightsDone := make(chan error, 1)
	go func() { rightsDone <- f.rightsHost.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-rightsDone; err != nil {
			t.Error(err)
		}
	})
	env := map[string]string{rightsclient.EndpointVariable: rightsEndpoint, rightsclient.ServerProgramVariable: self}
	for k, v := range values {
		env[k] = v
	}
	done := make(chan int, 1)
	var stderr bytes.Buffer
	go func() {
		done <- run(ctx, append([]string{"serve", "--endpoint", endpoint, "--state", t.TempDir(), "--borrower-program", self, "--home", home}, args...),
			io.Discard, &stderr, func(key string) string { return env[key] })
	}()
	var once sync.Once
	f.stop = func() string {
		once.Do(func() {
			cancel()
			if code := <-done; code != 0 {
				t.Errorf("residencyd exited %d: %s", code, stderr.String())
			}
		})
		return stderr.String()
	}
	t.Cleanup(func() { f.stop() })
	f.client = loan.NewBorrowingClient(listen.FrameClient{Endpoint: endpoint}.WithDefaults(time.Minute, residency.MaxFrameBytes))
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := f.client.Loans("", 1); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("residencyd did not answer: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return f
}

// residencyd serves loan@1 from the production resolver: a manifest id an
// Ollama store publishes is lent as read-only sections whose bytes are the
// store's, in the borrowing process (this test), with no path in the loan.
// Its roles are the lent ones (weights, weights.config, template); a
// license is never lent. A manifest id no store publishes is unknown_model.
func TestResidencydLendsAStoreModelByManifestID(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil {
		t.Skip("Program proof unavailable")
	}
	home := t.TempDir()
	model, want := ollamaStore(t, home, modelBytes(t))
	f := startResidencyd(t, home, nil, "--config", "")
	client, set, decisions, policyPath, rightsHost, endpoint := f.client, f.set, f.decisions, f.policyPath, f.rightsHost, f.endpoint
	set(model, true)
	var checkedMissingListener bool
	defer func() {
		if out := f.stop(); checkedMissingListener && !strings.Contains(out, "Rights listener absent") {
			t.Error("an absent Rights listener was not logged")
		}
	}()

	got, err := client.Borrow(model, "test engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome != loan.BorrowOutcomeLent || got.Loan == nil {
		t.Fatalf("Borrow = %+v, %v", got, err)
	}
	defer windows.CloseHandle(windows.Handle(got.Loan.Lease))
	roles := map[string]bool{}
	for _, p := range got.Loan.Parts {
		defer windows.CloseHandle(windows.Handle(p.Handle))
		roles[p.Role] = true
		body, ok := want[p.Role]
		if !ok || p.Length != int64(len(body)) || p.Writable || *p.Backing != loan.BackingSection {
			t.Fatalf("part %+v", p)
		}
		addr, err := windows.MapViewOfFile(windows.Handle(p.Handle), windows.FILE_MAP_READ, 0, 0, uintptr(p.Length))
		if err != nil {
			t.Fatalf("map %s: %v", p.Role, err)
		}
		view := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
		same := bytes.Equal(unsafe.Slice((*byte)(view), p.Length), body)
		windows.UnmapViewOfFile(addr)
		if !same {
			t.Fatalf("the %s section's bytes differ from the store's", p.Role)
		}
	}
	if len(roles) != 3 || roles["license"] {
		t.Fatalf("lent roles %v, want weights, weights.config and template", roles)
	}
	set(model, false)
	before := decisions.Load()
	got, err = client.Borrow(model, "blocked engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome != loan.BorrowOutcomeNotPermitted || got.Loan != nil || got.Refusal == nil ||
		got.Refusal.Source != rwire.RefusalSourceRights || got.Refusal.Decision != rwire.RefusalDecisionDenied ||
		got.Refusal.Ask != rwire.RefusalAskNone || got.Refusal.Action != storage.BorrowAction || decisions.Load() != before+1 {
		t.Fatalf("blocked Borrow = %+v, %v, decisions %d", got, err, decisions.Load()-before)
	}

	other := sha256.Sum256([]byte("no such manifest"))
	otherModel := "sha256:" + hex.EncodeToString(other[:])
	set(otherModel, true)
	got, err = client.Borrow(otherModel, "test engine", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome != loan.BorrowOutcomeUnknownModel {
		t.Fatalf("Borrow of an unpublished manifest = %+v, %v", got, err)
	}
	set(model, true)
	goodPolicy, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	f.writePolicy([]byte("unavailable"))
	before = decisions.Load()
	got, err = client.Borrow(model, "outage", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome != loan.BorrowOutcomeUnavailable || got.Loan != nil || decisions.Load() != before+2 {
		t.Fatalf("outage Borrow = %+v, %v, decisions %d", got, err, decisions.Load()-before)
	}
	f.writePolicy(goodPolicy)
	newModel, _ := ollamaStore(t, home, append(modelBytes(t), 1))
	if newModel == model {
		t.Fatal("replaced store manifest kept the old id")
	}
	got, err = client.Borrow(model, "old model", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || got.Outcome != loan.BorrowOutcomeUnknownModel || got.Loan != nil {
		t.Fatalf("cached Borrow after store replacement = %+v, %v", got, err)
	}
	if err := rightsHost.Close(); err != nil {
		t.Fatal(err)
	}
	deadlineCtx := t.Context()
	if deadline, ok := t.Deadline(); ok {
		var abort context.CancelFunc
		deadlineCtx, abort = context.WithDeadline(deadlineCtx, deadline.Add(-time.Until(deadline)/2))
		defer abort()
	}
	short := loan.NewBorrowingClient(listen.FrameClient{Endpoint: endpoint}.WithContext(deadlineCtx))
	got, err = short.Borrow(model, "offline Rights", []loan.Delivery{loan.DeliveryMapping}, nil, "")
	if err != nil || deadlineCtx.Err() != nil || got.Outcome != loan.BorrowOutcomeUnavailable || got.Loan != nil || got.Refusal != nil {
		t.Fatalf("offline Rights must return unavailable without waiting for its deadline: %+v, %v", got, err)
	}
	checkedMissingListener = true
}

// serve refuses to start without its state directory, and with no engine
// provider to grant the borrow to.
func TestServeRefusesAMissingStateOrBorrower(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"serve", "--endpoint", `\\.\pipe\unused`}, io.Discard, &stderr, func(string) string { return "" }); code != 2 {
		t.Fatalf("serve without --state exited %d: %s", code, stderr.String())
	}
	if code := run(context.Background(), []string{"serve", "--endpoint", `\\.\pipe\unused`, "--state", t.TempDir(), "--borrower-program", "modelhostd"}, io.Discard, &stderr, func(string) string { return "" }); code != 2 {
		t.Fatalf("serve with a relative borrower exited %d", code)
	}
}
