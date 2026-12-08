// Package agentenv assembles a launch for one official Agent instance.
package agentenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

type Launch struct {
	Path       string
	ArgsPrefix []string
	Dir        string
	Env        []string
	AuthDir    string
}

var startupPATH = os.Getenv("PATH")
var startupLocale = func() map[string]string {
	values := make(map[string]string, 2)
	for _, name := range []string{"LANG", "LC_ALL"} {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
	}
	return values
}()

// Prepare takes a host declaration and a verified workspace. It creates private
// directories only after the launch inputs and reusable entries pass checks.
func Prepare(instance providerconfig.OfficialInstance, configDir, workspace string, ephemeral bool) (Launch, error) {
	if ephemeral {
		return Launch{}, launchError(instance, "ephemeral", errors.New("official instances require persistent authentication"))
	}
	var args, credentialFiles []string
	var authVariable string
	kimiCode := instance.ACPProfile() == providerconfig.KimiCodeACPProfile
	switch instance.Driver() {
	case providerconfig.CodexDriver:
		authVariable = "CODEX_HOME"
		credentialFiles = []string{"auth.json", ".credentials.json", "config.toml", ".env"}
		args = []string{"-c", `cli_auth_credentials_store="file"`}
	case providerconfig.ClaudeDriver:
		authVariable = "CLAUDE_CONFIG_DIR"
		credentialFiles = []string{".credentials.json", ".claude.json", "settings.json"}
	case providerconfig.ACPDriver:
		if !kimiCode {
			return Launch{}, launchError(instance, "acp_profile", errors.New("ACP has no verified authentication directory mapping"))
		}
		authVariable = "KIMI_CODE_HOME"
		args = []string{"acp"}
	default:
		return Launch{}, launchError(instance, "driver", errors.New("official instance declaration is required"))
	}

	config, err := realDirectory(configDir)
	if err != nil {
		return Launch{}, launchError(instance, "config directory", err)
	}
	dir, err := realDirectory(workspace)
	if err != nil {
		return Launch{}, launchError(instance, "workspace", err)
	}
	platform := filepath.Join(config, "platform")
	version := filepath.Join(platform, "v2")
	auth := filepath.Join(version, "auth")
	if contains(dir, auth) || contains(auth, dir) {
		return Launch{}, launchError(instance, "authentication directory", errors.New("overlaps the workspace"))
	}
	system, err := resolvedSystemDirectories()
	if err != nil {
		return Launch{}, launchError(instance, "system directories", err)
	}
	blocked := append(system, dir, auth)
	var path, executable string
	if kimiCode {
		path, executable, err = locateExecutable(instance.Executable(), blocked, checkKimiCodeExecutable)
		if err != nil {
			return Launch{}, launchError(instance, "executable", err)
		}
	}
	driverDir := filepath.Join(auth, instance.Driver())
	root := filepath.Join(driverDir, instance.ID())
	// The identity check can follow an existing root redirect. Verify the
	// pinned Kimi executable before inspecting that root.
	if insideAny(system, root) {
		return Launch{}, launchError(instance, "authentication directory", errors.New("inside a system desktop or temporary directory"))
	}
	policy, err := currentUserDirectories()
	if err != nil {
		return Launch{}, launchError(instance, "authentication directory permissions", err)
	}
	if kimiCode {
		if err := policy.checkKimiExternalConfig(dir); err != nil {
			return Launch{}, launchError(instance, "acp_profile", err)
		}
	}
	// The shared platform ancestors can predate official instances. The auth
	// subtree starts below them and is private from that component onward.
	dirs := []launchDirectory{{platform, false}, {version, false}, {auth, true}, {driverDir, true}, {root, true}}
	env := []string{"HOME=" + root, "USERPROFILE=" + root, authVariable + "=" + root}
	if kimiCode {
		env = append(env, "KIMI_CODE_NO_AUTO_UPDATE=1")
	}
	for _, location := range []struct{ key, name string }{
		{"XDG_CONFIG_HOME", "xdg-config"}, {"XDG_DATA_HOME", "xdg-data"}, {"XDG_CACHE_HOME", "xdg-cache"},
		{"XDG_STATE_HOME", "xdg-state"}, {"XDG_RUNTIME_DIR", "xdg-runtime"},
		{"APPDATA", "appdata"}, {"LOCALAPPDATA", "localappdata"}, {"TMPDIR", "tmp"},
	} {
		path := filepath.Join(root, location.name)
		dirs = append(dirs, launchDirectory{path, true})
		env = append(env, location.key+"="+path)
	}
	tmp := filepath.Join(root, "tmp")
	env = append(env, "TEMP="+tmp, "TMP="+tmp)
	for _, name := range []string{"LANG", "LC_ALL"} {
		if value, ok := instance.Locale(name); ok {
			if value == "{env:"+name+"}" {
				value, ok = startupLocale[name]
				if !ok {
					return Launch{}, launchError(instance, "env."+name, errors.New("startup environment variable is unavailable"))
				}
			}
			env = append(env, name+"="+value)
		}
	}
	env, err = appendSystemEnv(env)
	if err != nil {
		return Launch{}, launchError(instance, "system environment", err)
	}
	var missing []launchDirectory
	for _, entry := range dirs {
		err := policy.checkDirectory(entry.path, entry.private)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, entry)
		} else if err != nil {
			return Launch{}, launchError(instance, "authentication directory "+filepath.Base(entry.path), err)
		}
	}
	if err := pathsecurity.CheckOutsideGit(root); err != nil {
		return Launch{}, launchError(instance, "authentication directory", err)
	}
	for _, name := range credentialFiles {
		if err := policy.checkCredential(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Launch{}, launchError(instance, "authentication entry "+name, err)
		}
	}
	if kimiCode {
		productDirs, err := policy.checkKimiAuthEntries(root)
		if err != nil {
			return Launch{}, launchError(instance, "authentication entry", err)
		}
		missing = append(missing, productDirs...)
	} else {
		path, executable, err = locateExecutable(instance.Executable(), blocked, nil)
		if err != nil {
			return Launch{}, launchError(instance, "executable", err)
		}
	}
	for _, entry := range missing {
		if err := policy.ensureDirectory(entry); err != nil {
			return Launch{}, launchError(instance, "authentication directory "+filepath.Base(entry.path), err)
		}
	}
	return Launch{Path: executable, ArgsPrefix: args, Dir: dir, Env: append(env, "PATH="+path), AuthDir: root}, nil
}

type launchDirectory struct {
	path    string
	private bool
}

func (p directoryPolicy) ensureDirectory(entry launchDirectory) error {
	var err error
	if entry.private {
		err = p.createPrivateDirectory(entry.path)
	} else {
		err = os.Mkdir(entry.path, 0o700)
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return p.checkDirectory(entry.path, entry.private)
}

func resolvedSystemDirectories() ([]string, error) {
	dirs, err := pathsecurity.SystemDirectories()
	if err != nil {
		return nil, err
	}
	for i, dir := range dirs {
		dirs[i], err = pathsecurity.ResolveExisting(dir)
		if err != nil {
			return nil, err
		}
	}
	return dirs, nil
}

func launchError(instance providerconfig.OfficialInstance, field string, err error) error {
	// Path operations and OS APIs can include the configured value in an
	// error. Keep their system cause without putting a path in diagnostics.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("%w: provider[%q].%s: %s", providerconfig.ConfigError, instance.ID(), field, err)
}

func realDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("expected an absolute directory path")
	}
	real, err := pathsecurity.RealPath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	original, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !os.SameFile(info, original) {
		return "", errors.New("directory identity does not match the resolved path")
	}
	return real, nil
}

func insideAny(roots []string, path string) bool {
	for _, root := range roots {
		if contains(root, path) {
			return true
		}
	}
	return false
}
