package agentenv

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

func TestPrepareRejectsAuthenticationLinksAndWidePermissions(t *testing.T) {
	for _, test := range []string{"instance link", "credential symlink", "credential hardlink", "dotenv symlink", "dotenv hardlink", "private child link", "wide permissions", "identity conflict", "dangling shared component"} {
		t.Run(test, func(t *testing.T) {
			f := newFixture(t)
			useStartupPATH(t, f.install)
			snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"},"beta":{"driver":"codex","executable":"codex"}`)
			a, b := instance(t, snapshot, "codex", "alpha"), instance(t, snapshot, "codex", "beta")
			if test == "dangling shared component" {
				linkTestDirectory(t, filepath.Join(f.base, "missing"), filepath.Join(f.config, "platform"))
				requireRejectedLaunch(t, a, f.config, f.workspace, false, "platform")
				requireAbsent(t, filepath.Join(f.base, "missing"))
				return
			}
			if _, err := Prepare(b, f.config, f.workspace, false); err != nil {
				t.Fatal(err)
			}
			beta := f.auth("codex", "beta")
			markerName := "auth.json"
			if strings.HasPrefix(test, "dotenv ") {
				markerName = ".env"
			}
			marker := filepath.Join(beta, markerName)
			writeFixture(t, marker, "marker-beta")
			alpha := f.auth("codex", "alpha")
			detail := "authentication"
			if test == "instance link" {
				linkTestDirectory(t, beta, alpha)
			} else if test == "identity conflict" {
				writeFixture(t, alpha, "existing-alpha-entry")
			} else {
				if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
					t.Fatal(err)
				}
				switch test {
				case "credential symlink", "dotenv symlink":
					linkTestFile(t, marker, filepath.Join(alpha, markerName))
					detail = "authentication entry " + markerName
				case "credential hardlink", "dotenv hardlink":
					if err := os.Link(marker, filepath.Join(alpha, markerName)); err != nil {
						t.Fatal(err)
					}
					detail = "authentication entry " + markerName
				case "private child link":
					if err := os.Remove(filepath.Join(alpha, "tmp")); err != nil {
						t.Fatal(err)
					}
					linkTestDirectory(t, filepath.Join(beta, "tmp"), filepath.Join(alpha, "tmp"))
				case "wide permissions":
					openDirectoryPermissions(t, alpha)
				}
			}
			before := entrySecurity(t, alpha)
			markerBefore := entrySecurity(t, marker)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, detail)
			if entrySecurity(t, alpha) != before || entrySecurity(t, marker) != markerBefore {
				t.Fatal("rejection changed directory or credential permissions")
			}
			if raw, err := os.ReadFile(marker); err != nil || string(raw) != "marker-beta" {
				t.Fatalf("rejection changed the sibling login marker: %v", err)
			}
			checkPrivateDirectory(t, beta)
		})
	}
}

func TestPrepareRejectsWideCredentialPermissions(t *testing.T) {
	f := newFixture(t)
	useStartupPATH(t, f.install)
	snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"}`)
	a := instance(t, snapshot, "codex", "alpha")
	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.auth("codex", "alpha"), "auth.json")
	writeFixture(t, marker, "login-marker")
	openCredentialPermissions(t, marker)
	before := entrySecurity(t, marker)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "authentication entry auth.json")
	if entrySecurity(t, marker) != before {
		t.Fatal("rejection changed the credential permissions")
	}
	if raw, err := os.ReadFile(marker); err != nil || string(raw) != "login-marker" {
		t.Fatalf("rejection changed the credential contents: %v", err)
	}
}

func TestContainsUsesExistingDirectoryIdentity(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "caf\u00e9")
	mkdirFixture(t, root)
	alias := filepath.Join(base, "alias")
	linkTestDirectory(t, root, alias)
	if !contains(root, filepath.Join(alias, "new", "child")) {
		t.Fatal("expected the existing ancestor's identity to match through the alias")
	}
	sibling := filepath.Join(base, "sibling")
	mkdirFixture(t, sibling)
	if contains(root, filepath.Join(sibling, "new", "child")) {
		t.Fatal("an unrelated directory matched the root")
	}
	t.Run("Unicode equivalent spelling", func(t *testing.T) {
		decomposed := filepath.Join(base, "cafe\u0301")
		if _, err := os.Stat(decomposed); errors.Is(err, os.ErrNotExist) {
			t.Skip("test volume distinguishes NFC and NFD names")
		} else if err != nil {
			t.Fatal(err)
		}
		if !contains(root, filepath.Join(decomposed, "new", "child")) {
			t.Fatal("a Unicode-equivalent ancestor did not match the root")
		}
	})
}

func TestPrepareRejectsAuthenticationInsideWorkspaceGitDesktopAndTemp(t *testing.T) {
	f := newFixture(t)
	useStartupPATH(t, f.install)
	snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"}`)
	a := instance(t, snapshot, "codex", "alpha")
	plain := filepath.Join(f.workspace, "cfg")
	mkdirFixture(t, plain)
	mapped := filepath.Join(f.base, "linked-config")
	linkTestDirectory(t, plain, mapped)
	requireRejectedLaunch(t, a, mapped, f.workspace, false, "overlaps the workspace")
	requireAbsent(t, filepath.Join(plain, "platform"))

	repo, linked, bare := filepath.Join(f.base, "git-repo"), filepath.Join(f.base, "git-linked"), filepath.Join(f.base, "git-bare")
	mkdirFixture(t, repo)
	mkdirFixture(t, bare)
	fixtureGit(t, repo, "init", "-q", "--template=")
	base := fixtureGit(t, repo, "write-tree")
	oid := fixtureGit(t, repo, "commit-tree", base, "-m", "offline fixture")
	fixtureGit(t, repo, "update-ref", "HEAD", oid)
	fixtureGit(t, repo, "worktree", "add", "-q", "--detach", linked, "HEAD")
	fixtureGit(t, bare, "init", "-q", "--bare", "--template=")
	for _, root := range []string{repo, linked, bare, filepath.Join(repo, ".git"), filepath.Join(repo, ".git", "worktrees", filepath.Base(linked))} {
		cfg := filepath.Join(root, "fixture-config")
		mkdirFixture(t, cfg)
		requireRejectedLaunch(t, a, cfg, f.workspace, false, "Git")
		requireAbsent(t, filepath.Join(cfg, "platform"))
	}

	// Use a private fixture for the desktop policy, so the test writes only
	// to its own files even when the operating system syncs the real desktop.
	home := filepath.Join(f.base, "profile")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, root := range []string{filepath.Join(home, "Desktop"), t.TempDir()} {
		cfg := filepath.Join(root, "fixture-config")
		mkdirFixture(t, cfg)
		requireRejectedLaunch(t, a, cfg, f.workspace, false, "desktop or temporary")
		requireAbsent(t, filepath.Join(cfg, "platform"))
	}

	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatal(err)
	}
	root := f.auth("codex", "alpha")
	requireRejectedLaunch(t, a, f.config, filepath.Join(root, "tmp"), false, "overlaps the workspace")
}

func TestPrepareSearchesOnlyVerifiedExecutableLocations(t *testing.T) {
	f := newFixture(t)
	name := executableName("codex")
	relative := filepath.Join(f.workspace, "relative")
	mkdirFixture(t, relative)
	decoyReceipt := filepath.Join(f.base, "decoy-starts")
	for _, dir := range []string{f.workspace, relative} {
		copyProbe(t, filepath.Join(dir, name))
		writeFixture(t, filepath.Join(dir, name+".decoy"), decoyReceipt)
	}
	snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"}`)
	a := instance(t, snapshot, "codex", "alpha")
	t.Chdir(f.workspace)
	linkDir := filepath.Join(f.base, "linked-bin")
	linkTestDirectory(t, f.workspace, linkDir)
	useStartupPATH(t, "", ".", "relative", f.workspace, linkDir, f.install)
	plan, err := Prepare(a, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	if !sameFixturePath(t, plan.Path, filepath.Join(f.install, name)) {
		t.Fatal("program lookup did not select the legitimate installation")
	}
	root := f.auth("codex", "alpha")
	writeFixture(t, filepath.Join(root, "auth.json"), "safe-install")
	checkProbe(t, runProbe(t, plan, root, "codex"), mapEnvironment(t, expectedEnv(t, f.install, root, "CODEX_HOME")), f.workspace, "safe-install", []string{"-c", `cli_auth_credentials_store="file"`})
	requireAbsent(t, decoyReceipt)

	t.Run("symlinked executable", func(t *testing.T) {
		linkedFiles := filepath.Join(f.base, "file-links")
		mkdirFixture(t, linkedFiles)
		linkTestFile(t, filepath.Join(f.workspace, name), filepath.Join(linkedFiles, name))
		useStartupPATH(t, linkedFiles, f.install)
		plan, err := Prepare(a, f.config, f.workspace, false)
		if err != nil || !sameFixturePath(t, plan.Path, filepath.Join(f.install, name)) {
			t.Fatalf("program lookup used a symlink escaping to the workspace: %v", err)
		}
		if path := mapEnvironment(t, plan.Env)[envName("PATH")]; path != f.install {
			t.Fatal("the child PATH contains a rejected executable's parent directory")
		}
		useStartupPATH(t, linkedFiles)
		requireRejectedLaunch(t, a, f.config, f.workspace, false, "executable")
		requireAbsent(t, decoyReceipt)
	})

	useStartupPATH(t, "", ".", "relative", f.workspace, linkDir)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "executable")
	explicit := filepath.Join(f.install, name)
	snapshot = f.snapshot(t, fmt.Sprintf(`"alpha":{"driver":"codex","executable":%q}`, explicit))
	plan, err = Prepare(instance(t, snapshot, "codex", "alpha"), f.config, f.workspace, false)
	if err != nil || !sameFixturePath(t, plan.Path, explicit) || mapEnvironment(t, plan.Env)[envName("PATH")] != f.install {
		t.Fatalf("explicit installation with unusable startup PATH failed: %v", err)
	}
	useStartupPATH(t, f.base)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "no executable installation")

	invalid := filepath.Join(f.base, executableName("not-executable"))
	writeFixture(t, invalid, "not an executable image")
	snapshot = f.snapshot(t, fmt.Sprintf(`"alpha":{"driver":"codex","executable":%q}`, invalid))
	requireRejectedLaunch(t, instance(t, snapshot, "codex", "alpha"), f.config, f.workspace, false, "executable")
	shell := writeShellWrapper(t, f.base, decoyReceipt)
	snapshot = f.snapshot(t, fmt.Sprintf(`"alpha":{"driver":"codex","executable":%q}`, shell))
	requireRejectedLaunch(t, instance(t, snapshot, "codex", "alpha"), f.config, f.workspace, false, "executable")
	requireAbsent(t, decoyReceipt)
}

func TestPrepareEphemeralAndUnmappedACPHaveNoSideEffects(t *testing.T) {
	f := newFixture(t)
	useStartupPATH(t, f.install)
	program := filepath.Join(f.install, executableName("codex"))
	receipt := filepath.Join(f.base, "unwanted-starts")
	writeFixture(t, program+".decoy", receipt)
	snapshot := f.snapshot(t, fmt.Sprintf(`"alpha":{"driver":"codex","executable":"codex"},"protocol":{"driver":"acp","executable":%q},"claude":{"driver":"claude","executable":"claude"}`, program))
	a, acp, claude := instance(t, snapshot, "codex", "alpha"), instance(t, snapshot, "acp", "protocol"), instance(t, snapshot, "claude", "claude")
	before := snapshotEntries(t, f.config)
	for _, configured := range []providerconfig.OfficialInstance{a, acp, claude} {
		requireRejectedLaunch(t, configured, f.config, f.workspace, true, "ephemeral")
	}
	requireRejectedLaunch(t, a, filepath.Join(f.base, "missing-config"), "invalid-workspace", true, "ephemeral")
	if !maps.Equal(before, snapshotEntries(t, f.config)) {
		t.Fatal("ephemeral preparation created or changed entries")
	}
	requireRejectedLaunch(t, acp, f.config, f.workspace, false, "no verified authentication directory mapping")
	requireAbsent(t, filepath.Join(f.config, "platform"))

	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.auth("codex", "alpha"), "auth.json")
	writeFixture(t, marker, "marker-preserved")
	before = snapshotEntries(t, f.config)
	permissions := entrySecurity(t, marker)
	requireRejectedLaunch(t, a, f.config, f.workspace, true, "ephemeral")
	after := snapshotEntries(t, f.config)
	if !maps.Equal(before, after) {
		for path, entry := range before {
			if other, ok := after[path]; !ok || other != entry {
				t.Errorf("ephemeral preparation changed metadata for %q from %+v to %+v", filepath.Base(path), entry, other)
			}
		}
		if len(before) != len(after) {
			t.Errorf("ephemeral preparation changed the number of entries from %d to %d", len(before), len(after))
		}
	}
	if entrySecurity(t, marker) != permissions {
		t.Error("ephemeral preparation changed the credential permissions")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "marker-preserved" {
		t.Fatalf("ephemeral preparation modified the login marker: %v", err)
	}
	requireAbsent(t, receipt)
}

func requireRejectedLaunch(t *testing.T, configured providerconfig.OfficialInstance, config, workspace string, ephemeral bool, detail string) {
	t.Helper()
	launch, err := Prepare(configured, config, workspace, ephemeral)
	if launch.Path != "" || launch.Dir != "" || launch.AuthDir != "" || launch.Env != nil || launch.ArgsPrefix != nil ||
		!errors.Is(err, providerconfig.ConfigError) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("expected an empty launch and config_error for %s, got %v", detail, err)
	}
	if strings.Contains(err.Error(), configured.Executable()) && filepath.IsAbs(configured.Executable()) {
		t.Fatal("error disclosed the configured executable value")
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected fixture side effect at %q: %v", path, err)
	}
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{
		"-c", "user.name=Offline Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath=" + os.DevNull,
		"-c", "commit.gpgSign=false", "-c", "core.fsmonitor=false", "-c", "protocol.allow=never",
	}, args...)...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("offline Git fixture failed: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

type entrySnapshot struct {
	mode  fs.FileMode
	size  int64
	mtime time.Time
}

func snapshotEntries(t *testing.T, dir string) map[string]entrySnapshot {
	t.Helper()
	result := map[string]entrySnapshot{}
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// NTFS directory listings may cache metadata from before the last
		// child was created. Query the actual file or directory by handle.
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err == nil {
			result[path] = entrySnapshot{info.Mode(), info.Size(), info.ModTime()}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func writeShellWrapper(t *testing.T, dir, receipt string) string {
	t.Helper()
	path := filepath.Join(dir, "wrapper")
	data := fmt.Sprintf("#!/bin/sh\nprintf started > '%s'\n", receipt)
	if runtime.GOOS == "windows" {
		path += ".cmd"
		data = "@echo started>\"" + receipt + "\"\r\n"
	}
	if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
