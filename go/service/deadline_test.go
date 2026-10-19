package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/privatedir/privatetest"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
)

// oneObject is a store holding one model file.
type oneObject struct{ path string }

func (s oneObject) Stores() []string  { return []string{"store"} }
func (s oneObject) Root(string) string { return filepath.Dir(s.path) }
func (s oneObject) Resolve(name, id string, _ bridge.Accepts) (bridge.Object, error) {
	if name != "store" || id != "model" {
		return bridge.Object{}, bridge.ErrUnknownObject
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return bridge.Object{}, bridge.ErrUnknownObject
	}
	base := filepath.Base(s.path)
	return bridge.Object{Store: name, ID: id, Locator: base, Path: s.path,
		Binding: bridge.ObjectBinding{Kind: bridge.BindFile, Path: s.path, Length: info.Size()},
		Family:  bridge.Family(base), File: base, Size: info.Size()}, nil
}

// heldEngine is an engine that never finishes being told where its models
// are: Accept runs until its context ends, and reports when that was.
type heldEngine struct {
	root  string
	ended chan time.Time
}

func (e heldEngine) Name() string                       { return "held" }
func (e heldEngine) Root(bridge.Object) (string, error) { return e.root, nil }
func (e heldEngine) Accept(ctx context.Context, _ string) error {
	<-ctx.Done()
	e.ended <- time.Now()
	return ctx.Err()
}

// FRAME-CALLER-DEADLINE acceptance, IPC-A1, IPC-D2, IPC-S6: through the real
// listener a generated client carries its remaining time, the handler's
// context ends at the client's 3 s deadline rather than at the host's own
// five-minute budget, and the host writes no reply into the pipe the client
// has closed.
func TestLendHandlerEndsAtTheClientsDeadline(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil || runtime.GOOS == "darwin" {
		t.Skip("Program proof unavailable")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	self = identity.CanonicalProgramPath(filepath.Clean(self))
	dir := privatetest.Dir(t)
	model := filepath.Join(dir, "models", "model.gguf")
	if err := os.MkdirAll(filepath.Dir(model), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	ledger, err := bridge.OpenLedger(filepath.Join(dir, "lends.json"))
	if err != nil {
		t.Fatal(err)
	}
	engine := heldEngine{root: filepath.Join(dir, "engine"), ended: make(chan time.Time, 1)}
	endpoint := serviceEndpoint(t)
	leafDone, err := listen.UseTestRuntimeLeaf(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer leafDone()
	h, err := Listen(bridge.New(oneObject{path: model}, ledger, bridge.OSLinker(), engine), self)
	if err != nil {
		t.Fatal(err)
	}
	failures := make(chan error, 4)
	h.OnError = func(err error) { failures <- err }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	defer func() { cancel(); <-done }()

	// A generous transport limit: the call's own context is what ends it.
	client := listen.FrameClient{Endpoint: endpoint, Timeout: time.Minute, MaxFrame: MaxFrameBytes, Sessions: true}
	call, stop := context.WithTimeout(context.Background(), 3*time.Second) // product wait: the client's deadline under test
	defer stop()
	sent := time.Now()
	_, err = wire.NewLendingClient(client).WithContext(call).Lend("store", "model", "held", false)
	if err == nil {
		t.Fatal("a call past its deadline read a reply")
	}
	ended := <-engine.ended
	if took := ended.Sub(sent); took < 2*time.Second || took > 4*time.Second {
		t.Fatalf("the handler's context ended %s after the call, want at the client's 3 s deadline", took)
	}
	// The host reports the call it did not answer: its caller's deadline
	// had passed, so no reply went into the closed pipe.
	if err := <-failures; !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("the host reported %v, want the caller's ended context", err)
	}
}
