// Package service serves abstraction.storage/lend@1 on the shared
// identity-bound native transport, for the designated runtime program. The
// runtime decides the right for each application and forwards its call.
package service

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"path/filepath"
	"sync"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	wire "github.com/openabstractions/abstraction-storage/go/abstraction/storage/lend"
)

// MaxFrameBytes bounds one request or reply frame. A page of 256 ledger
// entries fits well inside it.
const MaxFrameBytes = 1 << 20

// LendCallBudget bounds a call whose frame carries no timeout_ms
// (abstraction-ipc IPC-A1) and caps one that does. A lend walks every store by
// stat and may copy a file when the caller asked for one.
const LendCallBudget = 5 * time.Minute

// Host serves one Bridge. Every call rechecks the bound peer: an identity the
// transport could not obtain is the error code caller_unavailable, one below
// the Program proof is identity_required, and a bound peer of another account
// reads not_permitted.
type Host struct {
	bridge   *bridge.Bridge
	listener listen.Listener
	owner    string
	programs []string
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	workers  sync.WaitGroup
	slots    listen.CallAdmission

	lifecycle sync.Mutex
	serving   bool
	// OnError, assigned before Serve, hears failed calls.
	OnError func(error)
}

// Listen serves b on the runtime leaf the starting runtime handed this
// provider (listen.ListenRuntimeLeaf) and admits only the named runtime
// programs. A missing designation fails closed before the leaf is taken; a
// provider started without a runtime leaf serves no lend@1.
func Listen(b *bridge.Bridge, programs ...string) (*Host, error) {
	if b == nil {
		return nil, errors.New("modelbridged: bridge required")
	}
	if len(programs) == 0 {
		return nil, errors.New("modelbridged: runtime program required")
	}
	allowed := make([]string, 0, len(programs))
	for _, program := range programs {
		if !identity.ValidSubjectProgram(program) || !filepath.IsAbs(program) {
			return nil, errors.New("modelbridged: runtime program must be an absolute executable path")
		}
		allowed = append(allowed, identity.CanonicalProgramPath(program))
	}
	owner, err := user.Current()
	if err != nil {
		return nil, err
	}
	if owner.Uid == "" {
		return nil, errors.New("modelbridged: service principal unavailable")
	}
	var h *Host
	l, err := listen.ListenRuntimeLeaf(func(err error) {
		if h != nil && h.OnError != nil {
			h.OnError(fmt.Errorf("modelbridged: runtime leaf: %w", err))
		}
	})
	if err != nil {
		return nil, fmt.Errorf("modelbridged: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h = &Host{bridge: b, listener: listen.Sessions(l, listen.SessionOptions{MaxSessions: 8, Capabilities: listen.CapabilityTimeout}), owner: owner.Uid, programs: allowed, ctx: ctx, cancel: cancel, slots: listen.NewCallAdmission(8)}
	return h, nil
}

// Close stops accepting and ends calls in progress.
func (h *Host) Close() error {
	var err error
	h.once.Do(func() { h.cancel(); err = h.listener.Close() })
	return err
}

// Serve answers calls until ctx ends or Close.
func (h *Host) Serve(ctx context.Context) error {
	h.lifecycle.Lock()
	if h.serving {
		h.lifecycle.Unlock()
		return errors.New("modelbridged: host already served")
	}
	h.serving = true
	h.lifecycle.Unlock()
	//unchecked: Close is idempotent (sync.Once); this async cancellation callback has no caller to report the error to, and Serve's own deferred Close below is the same no-op afterward
	stop := context.AfterFunc(ctx, func() { h.Close() })
	defer stop()
	defer h.workers.Wait()
	defer h.Close()
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || h.ctx.Err() != nil {
				return nil
			}
			return err
		}
		release, admitted := h.slots.Take(conn)
		if !admitted {
			continue
		}
		h.workers.Add(1)
		go func() {
			defer h.workers.Done()
			defer release()
			defer conn.Close()
			callCtx, cancel := context.WithCancel(h.ctx)
			defer cancel()
			call, err := listen.ReceiveFramed(callCtx, conn, listen.Program, MaxFrameBytes)
			if call != nil {
				defer call.Close()
			}
			if err == nil {
				// The handler runs until the caller's timeout_ms or its close,
				// and a caller past either reads no reply.
				ctx, done := wire.CallContext(call.WaitContext(), call.Frame)
				dispatcher := wire.LendingDispatcher{HandlerFor: func(ctx context.Context) wire.Lending { return &receiver{host: h, call: call, ctx: ctx} }}
				var reply []byte
				reply, err = dispatcher.ExchangeFrameContext(listen.DispatchContext(ctx, call), call.Frame)
				if err == nil {
					if err = ctx.Err(); err == nil {
						err = call.Reply(reply)
					}
				}
				done()
			}
			if err != nil && h.OnError != nil && h.ctx.Err() == nil {
				h.OnError(err)
			}
		}()
	}
}

type receiver struct {
	host *Host
	call *listen.FramedCall
	ctx  context.Context
}

// admit returns nil for the service's own account, forbidden for another
// bound account, and a ServiceError when no identity is established.
func (r *receiver) admit() (forbidden bool, err error) {
	peer, err := r.call.Peer()
	if err != nil {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerUnavailable}
	}
	if r.call.Recheck() != nil {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerUnavailable}
	}
	return r.host.admits(peer)
}

func (h *Host) admits(peer *identity.Peer) (forbidden bool, err error) {
	_, verdict := identity.AdmitOwner(peer, identity.Need{User: listen.Program.User}, h.owner)
	if verdict == identity.OwnerIdentityRequired || verdict == identity.OwnerUnavailable {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeIdentityRequired}
	}
	if verdict == identity.OwnerOtherAccount {
		return true, nil
	}
	if verdict != identity.OwnerAdmitted {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerUnavailable}
	}
	program, err := identity.SubjectProgram(peer, listen.Program.Path)
	if err != nil {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeIdentityRequired}
	}
	for _, allowed := range h.programs {
		// The runtime leaf admits only the starting runtime's process.
		if identity.SameSubjectProgram(program, allowed) {
			return false, nil
		}
	}
	return true, nil
}

func (r *receiver) Lend(store, object, engine string, copy_ bool) (wire.LendResult, error) {
	if forbidden, err := r.admit(); err != nil || forbidden {
		return wire.LendResult{Outcome: wire.LendOutcomeNotPermitted, Detail: "runtime program required"}, err
	}
	return r.host.bridge.Lend(r.ctx, store, object, engine, copy_), nil
}

func (r *receiver) Unlend(entry string) (wire.UnlendResult, error) {
	if forbidden, err := r.admit(); err != nil || forbidden {
		return wire.UnlendResult{Outcome: wire.UnlendOutcomeNotPermitted, Detail: "runtime program required"}, err
	}
	return r.host.bridge.Unlend(entry), nil
}

func (r *receiver) Lends(continuation string, limit int64) (wire.LendPage, error) {
	if forbidden, err := r.admit(); err != nil || forbidden {
		return wire.LendPage{Outcome: wire.LendsOutcomeNotPermitted, Lends: []wire.Lend{}}, err
	}
	return r.host.bridge.Lends(continuation, limit), nil
}
