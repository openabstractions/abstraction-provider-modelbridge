package bridge_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
)

// Only the operating system declining a symbolic link moves on to a hard
// link. Any other failure is the answer, with its cause.
func TestASymbolicLinkFailureOtherThanARefusalIsTheAnswer(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "weights.gguf")
	if err := os.WriteFile(source, []byte("w"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("fixture: the target folder vanished")
	hard := 0
	linker := bridge.Linker{
		Symlink:  func(string, string) error { return broken },
		Hardlink: func(string, string) error { hard++; return nil },
	}
	if _, err := linker.Place(source, filepath.Join(dir, "link.gguf"), false); !errors.Is(err, broken) || errors.Is(err, bridge.ErrLinkRefused) {
		t.Fatalf("place: %v", err)
	}
	if hard != 0 {
		t.Fatal("a failure other than a refusal fell through to a hard link")
	}
}

// A link neither kind allows is ErrLinkRefused carrying both refusals.
func TestALinkRefusalCarriesBothCauses(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "weights.gguf")
	if err := os.WriteFile(source, []byte("w"), 0o600); err != nil {
		t.Fatal(err)
	}
	linker := bridge.Linker{
		Symlink:  func(string, string) error { return bridge.SymlinkPrivilegeNotHeld },
		Hardlink: func(string, string) error { return bridge.ErrLinkRefused },
	}
	_, err := linker.Place(source, filepath.Join(dir, "link.gguf"), false)
	var refused *bridge.LinkRefusedError
	if !errors.Is(err, bridge.ErrLinkRefused) || !errors.As(err, &refused) {
		t.Fatalf("place: %v", err)
	}
	if !errors.Is(refused.Symbolic, bridge.SymlinkPrivilegeNotHeld) || refused.Hard == nil {
		t.Fatalf("causes lost: %+v", refused)
	}
}
