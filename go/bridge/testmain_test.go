package bridge_test

import (
	"os"
	"testing"

	"github.com/openabstractions/abstraction-provider-modelbridge/go/bridge"
	"github.com/openabstractions/abstraction-identity/testisolation/personfolders"
)

// TestMain runs this package's tests with the person's per-user folders
// inside a temporary folder (personfolders.Main), and with the fixture
// layout's store classifying its objects by kind.
func TestMain(m *testing.M) {
	bridge.ClassifyKindsIn("comfyui")
	os.Exit(personfolders.Main(m))
}
