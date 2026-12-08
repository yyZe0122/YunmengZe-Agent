//go:build !windows

package claude

import "os"

func fixtureDirectoryLink(target, link string) error { return os.Symlink(target, link) }
