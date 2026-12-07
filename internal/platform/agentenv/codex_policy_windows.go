package agentenv

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func codexPolicyFiles() ([]policyFile, error) {
	return windowsCodexPolicyFiles(func() (string, error) {
		return windowsRequirementsPath(registry.OpenKey)
	}, func() (string, error) {
		return windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DEFAULT)
	})
}

func windowsCodexPolicyFiles(override, programData func() (string, error)) ([]policyFile, error) {
	path, err := override()
	switch {
	case err == nil:
		if !filepath.IsAbs(path) {
			return nil, errors.New("RequirementsPath must name an absolute policy file")
		}
		return []policyFile{{name: "RequirementsPath policy", path: path, required: true}}, nil
	case !errors.Is(err, registry.ErrNotExist) && !errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return nil, errors.New("cannot read the RequirementsPath policy")
	}
	dir, err := programData()
	if err != nil || !filepath.IsAbs(dir) {
		return nil, errors.New("cannot resolve the ProgramData policy directory")
	}
	return []policyFile{{name: "system requirements", path: filepath.Join(dir, "OpenAI", "Codex", "requirements.toml")}}, nil
}

func windowsRequirementsPath(open func(registry.Key, string, uint32) (registry.Key, error)) (string, error) {
	key, err := open(registry.LOCAL_MACHINE, `SOFTWARE\Policies\OpenAI\Codex`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return "", err
	}
	defer key.Close()
	path, valtype, err := key.GetStringValue("RequirementsPath")
	if errors.Is(err, registry.ErrUnexpectedType) && valtype == registry.MULTI_SZ {
		values, _, multiErr := key.GetStringsValue("RequirementsPath")
		if multiErr == nil && len(values) == 1 && values[0] != "" {
			return values[0], nil
		}
		return "", registry.ErrUnexpectedType
	}
	return path, err
}
