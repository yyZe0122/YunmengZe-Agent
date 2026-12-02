//go:build !windows && !darwin && !linux

package tools

func directoryCaseSensitive(string) bool { return true }

func foldUnixFileName(name string) string { return name }
