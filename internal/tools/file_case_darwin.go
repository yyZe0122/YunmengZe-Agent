package tools

import "golang.org/x/sys/unix"

func directoryCaseSensitive(dir string) bool {
	const pcCaseSensitive = 11 // _PC_CASE_SENSITIVE in Darwin's sys/unistd.h
	sensitive, err := unix.Pathconf(dir, pcCaseSensitive)
	return err != nil || sensitive != 0
}

func foldUnixFileName(name string) string { return foldDarwinFileName(name) }
