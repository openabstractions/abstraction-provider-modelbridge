//go:build !windows

package bridge

import (
	"errors"
	"syscall"
)

// errSymlinkPrivilege is the kernel refusing this process a symbolic link
// here, as a file system without symbolic links answers.
var errSymlinkPrivilege error = syscall.EPERM

// symlinkRefused reports whether err is the kernel declining a symbolic link
// here: a file system without symbolic links.
func symlinkRefused(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}

// hardlinkRefused reports whether err is the kernel declining a hard link
// between these paths: different devices, a file system without hard links or
// a protected-hardlinks policy, or a file at its link limit.
func hardlinkRefused(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EMLINK)
}
