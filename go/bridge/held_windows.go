//go:build windows

package bridge

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// openHeld opens path for reading with read sharing only: while the handle
// is open, Windows refuses every write, rename and delete of the file, and
// an SMB server refuses them to its other clients.
func openHeld(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_SEQUENTIAL_SCAN, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// heldBinding reads the binding of the held file f from its handle. sealed
// is true when the binding carries the change journal's USN and ID, the file
// has a non-zero file ID, and it lies on a local volume. A volume that gives
// no file ID answers an error: such a file has no binding.
func heldBinding(f *os.File) (binding string, sealed bool, err error) {
	binding, journal, err := modelfiles.FileBindingJournal(f.Fd())
	if err != nil {
		return "", false, err
	}
	if zeroFileID(binding) {
		return "", false, errors.New("modelbridge: the volume gives the file no stable ID")
	}
	return binding, journal == nil && heldLocal(f), nil
}

// zeroFileID reports whether a Windows binding names the file ID zero.
func zeroFileID(binding string) bool {
	parts := strings.Split(binding, ":")
	return len(parts) < 3 || strings.Trim(parts[2], "0") == ""
}

// heldLocal reports whether f lies on a local volume, read from its handle:
// Windows answers FILE_REMOTE_PROTOCOL_INFO only for a file on a network
// file system and refuses the class with ERROR_INVALID_PARAMETER for a local
// one. Any other answer counts as a network volume.
func heldLocal(f *os.File) bool {
	var info [116]byte
	err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileRemoteProtocolInfo, &info[0], uint32(len(info)))
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}
