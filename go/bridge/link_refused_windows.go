//go:build windows

package bridge

import (
	"errors"

	"golang.org/x/sys/windows"
)

// errSymlinkPrivilege is the operating system refusing this process the
// symbolic-link privilege (SeCreateSymbolicLinkPrivilege, without Developer
// Mode).
var errSymlinkPrivilege error = windows.ERROR_PRIVILEGE_NOT_HELD

// symlinkRefused reports whether err is the operating system declining a
// symbolic link here: the missing privilege, or a file system without
// symbolic links.
func symlinkRefused(err error) bool {
	return errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

// hardlinkRefused reports whether err is the operating system declining a
// hard link between these paths: different volumes, a file system without
// hard links, or a file at its link limit.
func hardlinkRefused(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_TOO_MANY_LINKS)
}
