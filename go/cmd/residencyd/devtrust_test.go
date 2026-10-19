package main

import (
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-storage/go/layout"
)

// TestResidencydReadsMachineDevTrust proves the residency host, which
// judges its own signature before it lends to modelhostd, reads the
// machine's development trust list without a call of its own.
func TestResidencydReadsMachineDevTrust(t *testing.T) {
	machine, err := layout.ResolveMachine(layout.Current())
	if err != nil || machine.DevTrust == "" {
		t.Skipf("no machine location: %v", err)
	}
	if got := identity.DevTrustFolder(); got != machine.DevTrust {
		t.Fatalf("residencyd dev trust folder = %q, want %q", got, machine.DevTrust)
	}
}
