package bridge

// SymlinkPrivilegeNotHeld is the error this platform's operating system
// answers when it declines this process a symbolic link.
var SymlinkPrivilegeNotHeld = errSymlinkPrivilege

// SetHashing calls started as each lend's hash of a file starts and ended
// after a hash alongside a lend ended, and answers trusted for the
// trusted-in-place check, until the test ends.
func SetHashing(t interface{ Cleanup(func()) }, started, ended func(path string), trusted bool) {
	hashing, hashEnded = started, ended
	trustedFolder = func(string) bool { return trusted }
	t.Cleanup(func() { hashing, hashEnded, trustedFolder = nil, nil, nil })
}

// HeldSealed reports whether the file at path, held as a lend holds it, is
// sealed: a recorded binding of it is trusted without another hash.
func HeldSealed(path string) (bool, error) {
	f, err := openHeld(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	_, sealed, err := heldBinding(f)
	return sealed, err
}
