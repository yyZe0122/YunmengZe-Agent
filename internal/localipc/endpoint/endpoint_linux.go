//go:build linux

package endpoint

import "golang.org/x/sys/unix"

const unixTempRoot = "/tmp"

func renameUnixNoReplace(dirFD int, oldName, newName string) error {
	return unix.Renameat2(dirFD, oldName, dirFD, newName, unix.RENAME_NOREPLACE)
}

func unixConfigSpelling(path string, _ int, _ unix.Stat_t) (string, error) {
	return path, nil
}

// The POSIX ACL mask is reflected in the group permission bits.
func checkUnixDirectoryACL(int) error { return nil }

func unixPeerUID(fd int) (uint32, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return cred.Uid, nil
}
