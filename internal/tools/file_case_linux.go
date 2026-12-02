//go:build linux

package tools

import "golang.org/x/sys/unix"

func directoryCaseSensitive(dir string) bool {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return true
	}
	defer unix.Close(fd)
	const fsCasefold = 0x40000000 // FS_CASEFOLD_FL
	flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
	return err != nil || flags&fsCasefold == 0
}

func foldUnixFileName(name string) string { return foldLinuxFileName(name) }
