//go:build !windows && !darwin

package agentenv

// The effective POSIX ACL mask is reflected in the group mode bits.
func checkPrivateACL(string) error { return nil }
