package agentenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (p directoryPolicy) checkKimiAuthEntries(root string) ([]launchDirectory, error) {
	if err := p.rejectKimiEntries(root, "mcp.json"); err != nil {
		return nil, err
	}
	for _, name := range []string{"config.toml", "device_id", "AGENTS.md"} {
		if err := p.checkCredential(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	var missing []launchDirectory
	for _, name := range []string{"credentials", "credentials/mcp", "oauth", "sessions"} {
		dir := filepath.Join(root, filepath.FromSlash(name))
		err := p.checkProductDirectory(dir)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, launchDirectory{dir, true})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if name == "sessions" {
			continue
		}
		if err := p.checkKimiAuthFiles(dir, name); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	return missing, nil
}

func (p directoryPolicy) checkKimiAuthFiles(dir, name string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		switch {
		case name == "oauth":
			err = p.checkOAuthLock(path)
		case name == "credentials" && !strings.EqualFold(filepath.Ext(entry.Name()), ".json"):
			continue
		default:
			err = p.checkCredential(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
