//go:build !windows

package bridge

import (
	"os"

	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// openHeld opens path for reading. POSIX has no share modes: a write
// changes the file's change time, which the binding read afterwards shows.
func openHeld(path string) (*os.File, error) { return os.Open(path) }

// heldBinding reads the binding of the held file f from its descriptor.
// sealed is true on a local file system whose change time no program can
// set (fileid.ChangeTimeSealed).
func heldBinding(f *os.File) (binding string, sealed bool, err error) {
	binding, err = modelfiles.FileBinding(f.Fd())
	if err != nil {
		return "", false, err
	}
	return binding, fileid.ChangeTimeSealed(int(f.Fd())), nil
}
