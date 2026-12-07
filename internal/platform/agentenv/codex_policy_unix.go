//go:build !windows

package agentenv

func codexPolicyFiles() ([]policyFile, error) {
	return []policyFile{
		{name: "system requirements", path: "/etc/codex/requirements.toml"},
		{name: "legacy managed policy", path: "/etc/codex/managed_config.toml"},
	}, nil
}
