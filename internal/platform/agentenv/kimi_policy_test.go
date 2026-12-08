package agentenv

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareKimiCodeRejectsProjectConfig(t *testing.T) {
	for _, test := range []struct {
		name, relative, detail string
		atRoot, directory      bool
	}{
		{"standalone MCP", ".mcp.json", ".mcp.json", false, false},
		{"workspace MCP", ".kimi-code/mcp.json", "mcp.json", false, false},
		{"Git root MCP", ".mcp.json", ".mcp.json", true, false},
		{"project config", ".kimi-code/local.toml", "local.toml", true, false},
		{"project agents", ".kimi-code/agents", "agents", true, true},
		{"project skills", ".agents/skills", "skills", true, true},
		{"workspace instructions", ".kimi-code/AGENTS.md", "AGENTS.md", false, false},
		{"Git root instructions", "AGENTS.md", "AGENTS.md", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, program := newKimiFixture(t)
			a, _ := kimiInstances(t, f, program)
			receipt := filepath.Join(f.base, "unexpected-start")
			writeFixture(t, program+".decoy", receipt)
			workspace := f.workspace
			if test.atRoot {
				mkdirFixture(t, filepath.Join(f.workspace, ".git"))
				workspace = filepath.Join(f.workspace, "nested")
				mkdirFixture(t, workspace)
			}
			entry := filepath.Join(f.workspace, filepath.FromSlash(test.relative))
			if test.directory {
				mkdirFixture(t, entry)
			} else {
				mkdirFixture(t, filepath.Dir(entry))
				writeFixture(t, entry, "external-content-sentinel")
			}
			requireRejectedLaunch(t, a, f.config, workspace, false, "project configuration")
			requireRejectedLaunch(t, a, f.config, workspace, false, test.detail)
			requireAbsent(t, filepath.Join(f.config, "platform"))
			requireAbsent(t, receipt)
		})
	}
}

func TestPrepareKimiCodeRejectsUnverifiableProjectConfig(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	dot := filepath.Join(f.workspace, ".kimi-code")
	linkTestDirectory(t, filepath.Join(f.base, "absent-target"), dot)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, ".kimi-code: cannot verify configuration directory")
	requireAbsent(t, filepath.Join(f.config, "platform"))
}

func TestPrepareKimiCodeRejectsMalformedGitPointer(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	worktree := filepath.Join(f.workspace, "nested")
	workdir := filepath.Join(worktree, "src")
	mkdirFixture(t, workdir)
	mkdirFixture(t, filepath.Join(f.workspace, ".git"))
	writeFixture(t, filepath.Join(worktree, ".git"), "malformed pointer")
	writeFixture(t, filepath.Join(f.workspace, ".mcp.json"), "outer-config-sentinel")
	requireRejectedLaunch(t, a, f.config, workdir, false, "cannot verify the Git root from its .git entry")
	requireAbsent(t, filepath.Join(f.config, "platform"))
}

func TestPrepareKimiCodeChecksLinkedMainCheckout(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	initKimiGitFixture(t, f.workspace)
	worktree := filepath.Join(f.base, "linked")
	fixtureGit(t, f.workspace, "worktree", "add", "--detach", worktree)
	workdir := filepath.Join(worktree, "src")
	mkdirFixture(t, workdir)

	for _, relative := range []string{".kimi-code/local.toml", ".kimi-code/mcp.json", ".mcp.json"} {
		t.Run(relative, func(t *testing.T) {
			entry := filepath.Join(f.workspace, filepath.FromSlash(relative))
			mkdirFixture(t, filepath.Dir(entry))
			writeFixture(t, entry, "main-checkout-sentinel")
			requireRejectedLaunch(t, a, f.config, workdir, false, "main checkout:")
			requireRejectedLaunch(t, a, f.config, workdir, false, filepath.Base(entry))
			requireAbsent(t, filepath.Join(f.config, "platform"))
			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
		})
	}

	admin := filepath.FromSlash(fixtureGit(t, worktree, "rev-parse", "--absolute-git-dir"))
	redirect := filepath.Join(filepath.Dir(admin), "redirect")
	linkTestDirectory(t, admin, redirect)
	marker := filepath.Join(worktree, ".git")
	for _, test := range []struct{ name, file, contents string }{
		{"redirected registration", marker, "gitdir: " + filepath.ToSlash(redirect) + "\n"},
		{"outside common directory", filepath.Join(admin, "commondir"), filepath.ToSlash(f.base) + "\n"},
		{"missing common directory", filepath.Join(admin, "commondir"), "missing\n"},
		{"mismatched backlink", filepath.Join(admin, "gitdir"), filepath.ToSlash(filepath.Join(f.workspace, ".git")) + "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			original, err := os.ReadFile(test.file)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { writeFixture(t, test.file, string(original)) })
			writeFixture(t, test.file, test.contents)
			requireRejectedLaunch(t, a, f.config, workdir, false, "cannot verify the Git root from its .git entry")
			requireAbsent(t, filepath.Join(f.config, "platform"))
		})
	}
	if _, err := Prepare(a, f.config, workdir, false); err != nil {
		t.Fatalf("a clean linked checkout with a clean main checkout was rejected: %v", err)
	}
}

func TestPrepareKimiCodeKeepsSubmoduleGitRoot(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	source := filepath.Join(f.base, "module-source")
	mkdirFixture(t, source)
	initKimiGitFixture(t, source)
	fixtureGit(t, f.workspace, "init", "--template=")
	fixtureGit(t, f.workspace, "-c", "protocol.file.allow=always", "submodule", "add", "--", filepath.ToSlash(source), "modules/example")
	writeFixture(t, filepath.Join(f.workspace, ".mcp.json"), "outer-config-sentinel")
	writeFixture(t, filepath.Join(f.workspace, "AGENTS.md"), "outer-instructions-sentinel")
	module := filepath.Join(f.workspace, "modules", "example")
	workdir := filepath.Join(module, "src")
	mkdirFixture(t, workdir)
	if _, err := Prepare(a, f.config, workdir, false); err != nil {
		t.Fatalf("a clean submodule was rejected because of its superproject: %v", err)
	}
	writeFixture(t, filepath.Join(module, ".mcp.json"), "submodule-config-sentinel")
	requireRejectedLaunch(t, a, f.config, workdir, false, "external entry .mcp.json")
}

func TestPrepareKimiCodeKeepsLinkedWorktreeSubmoduleGitRoot(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	source := filepath.Join(f.base, "module-source")
	mkdirFixture(t, source)
	initKimiGitFixture(t, source)
	fixtureGit(t, f.workspace, "init", "--template=")
	const modulePath = "modules/example"
	fixtureGit(t, f.workspace, "-c", "protocol.file.allow=always", "submodule", "add", "--", filepath.ToSlash(source), modulePath)
	tree := fixtureGit(t, f.workspace, "write-tree")
	commit := fixtureGit(t, f.workspace, "commit-tree", tree, "-m", "offline superproject fixture")
	fixtureGit(t, f.workspace, "update-ref", "HEAD", commit)
	worktree := filepath.Join(f.base, "linked")
	fixtureGit(t, f.workspace, "worktree", "add", "--detach", worktree)
	fixtureGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--", modulePath)
	for _, outer := range []string{f.workspace, worktree} {
		writeFixture(t, filepath.Join(outer, ".mcp.json"), "outer-config-sentinel")
	}
	module := filepath.Join(worktree, filepath.FromSlash(modulePath))
	workdir := filepath.Join(module, "src")
	mkdirFixture(t, workdir)
	checkConfig := func(t *testing.T) {
		t.Helper()
		if _, err := Prepare(a, f.config, workdir, false); err != nil {
			t.Fatalf("a clean linked-worktree submodule was rejected: %v", err)
		}
		entry := filepath.Join(module, ".mcp.json")
		writeFixture(t, entry, "submodule-config-sentinel")
		t.Cleanup(func() {
			if err := os.Remove(entry); err != nil {
				t.Error(err)
			}
		})
		requireRejectedLaunch(t, a, f.config, workdir, false, "external entry .mcp.json")
	}
	t.Run("initialized submodule", checkConfig)
	t.Run("shared objects", func(t *testing.T) {
		admin := filepath.FromSlash(fixtureGit(t, module, "rev-parse", "--absolute-git-dir"))
		mainModule := filepath.Join(f.workspace, filepath.FromSlash(modulePath))
		common := filepath.FromSlash(fixtureGit(t, mainModule, "rev-parse", "--absolute-git-dir"))
		relative, err := filepath.Rel(admin, common)
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(admin, "commondir"), filepath.ToSlash(relative)+"\n")
		writeFixture(t, filepath.Join(admin, "gitdir"), filepath.ToSlash(filepath.Join(module, ".git"))+"\n")
		checkConfig(t)
	})
}

func initKimiGitFixture(t *testing.T, dir string) {
	t.Helper()
	fixtureGit(t, dir, "init", "--template=")
	tree := fixtureGit(t, dir, "write-tree")
	commit := fixtureGit(t, dir, "commit-tree", tree, "-m", "offline Git fixture")
	fixtureGit(t, dir, "update-ref", "HEAD", commit)
}

func TestPrepareKimiCodeUsesSeparateProjectConfigRoots(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	initKimiGitFixture(t, f.workspace)
	workdir := filepath.Join(f.workspace, "src")
	mkdirFixture(t, filepath.Join(workdir, ".agents", "skills"))
	mkdirFixture(t, filepath.Join(workdir, ".kimi-code"))
	writeFixture(t, filepath.Join(workdir, ".mcp.json"), "inactive-nested-mcp")
	writeFixture(t, filepath.Join(workdir, ".kimi-code", "mcp.json"), "inactive-nested-kimi-mcp")
	if _, err := Prepare(a, f.config, workdir, false); err != nil {
		t.Fatalf("configuration at an inactive root was rejected: %v", err)
	}
	mkdirFixture(t, filepath.Join(f.workspace, ".kimi-code"))
	writeFixture(t, filepath.Join(f.workspace, ".kimi-code", "mcp.json"), "active-git-root-mcp")
	requireRejectedLaunch(t, a, f.config, workdir, false, "external entry mcp.json")
}

func TestPrepareKimiCodeChecksWorkspaceSubtree(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	for _, relative := range []string{"src/AGENTS.md", "src/agents.md", "src/.kimi-code/AGENTS.md"} {
		t.Run(relative, func(t *testing.T) {
			entry := filepath.Join(f.workspace, filepath.FromSlash(relative))
			mkdirFixture(t, filepath.Dir(entry))
			writeFixture(t, entry, "external-instructions")
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "external entry")
			requireAbsent(t, filepath.Join(f.config, "platform"))
			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
		})
	}
	writeFixture(t, filepath.Join(f.install, "AGENTS.md"), "outside-instructions")
	for _, test := range []struct{ relative, detail string }{
		{"src/AGENTS.md", "external entry AGENTS.md"},
		{"src/nested/.kimi-code", ".kimi-code: cannot verify configuration directory"},
		{"src/linked", "cannot verify redirected workspace directory"},
	} {
		t.Run(test.relative+" redirect", func(t *testing.T) {
			entry := filepath.Join(f.workspace, filepath.FromSlash(test.relative))
			mkdirFixture(t, filepath.Dir(entry))
			linkTestDirectory(t, f.install, entry)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, test.detail)
			requireAbsent(t, filepath.Join(f.config, "platform"))
			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
		})
	}
	writeFixture(t, filepath.Join(f.workspace, "src", ".env"), "KIMI_API_KEY=ordinary-workspace-file")
	git := filepath.Join(f.workspace, ".git")
	mkdirFixture(t, git)
	writeFixture(t, filepath.Join(git, "AGENTS.md"), "Git-metadata-sentinel")
	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatalf("a workspace with an ordinary .env and Git metadata was rejected: %v", err)
	}
}

func TestPrepareKimiCodeRejectsMachinePolicyAndPreservesLogin(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	policy := kimiCodeManagedRoot()
	mkdirFixture(t, policy)
	launch, err := Prepare(a, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(launch.AuthDir, "credentials", "kimi-code.json")
	writeFixture(t, marker, "retained-login-sentinel")
	before, security := snapshotEntries(t, launch.AuthDir), entrySecurity(t, marker)
	entry := filepath.Join(policy, "policy.toml")
	writeFixture(t, entry, "managed-policy-sentinel")
	receipt := filepath.Join(f.base, "unexpected-start")
	writeFixture(t, program+".decoy", receipt)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "machine policy: external entry policy.toml")
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(policy); err != nil {
		t.Fatal(err)
	}
	linkTestDirectory(t, filepath.Join(f.base, "absent-machine-root"), policy)
	kimiCodeManagedRoot = func() string { return filepath.Join(policy, "Code") }
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "cannot verify the Kimi Code machine policy directory")
	if !maps.Equal(before, snapshotEntries(t, launch.AuthDir)) || entrySecurity(t, marker) != security {
		t.Fatal("external policy rejection changed existing credentials")
	}
	if raw, err := os.ReadFile(marker); err != nil || string(raw) != "retained-login-sentinel" {
		t.Fatalf("external policy rejection changed the login marker: %v", err)
	}
	requireAbsent(t, receipt)
}

func TestPrepareKimiCodeFiltersManagedPolicyDirectories(t *testing.T) {
	for _, test := range []struct{ name, suffix string }{{"config.d", ".toml"}, {"rules", ".md"}} {
		t.Run(test.name, func(t *testing.T) {
			f, program := newKimiFixture(t)
			a, _ := kimiInstances(t, f, program)
			dir := filepath.Join(kimiCodeManagedRoot(), test.name)
			mkdirFixture(t, dir)
			if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
				t.Fatalf("an empty policy directory was rejected: %v", err)
			}
			readme := filepath.Join(dir, "README.txt")
			writeFixture(t, readme, "unrelated policy-directory file")
			if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
				t.Fatalf("an unrelated file was treated as a policy: %v", err)
			}
			policy := filepath.Join(dir, "active"+test.suffix)
			writeFixture(t, policy, "external-policy-sentinel")
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "machine policy: "+test.name+": external "+test.suffix+" policy file is present")
			for _, path := range []string{policy, readme} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			redirect := filepath.Join(dir, "redirect.txt")
			linkTestDirectory(t, f.install, redirect)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "machine policy: "+test.name+": cannot verify policy directory entry")
			for _, path := range []string{redirect, dir} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			linkTestDirectory(t, f.install, dir)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "machine policy: "+test.name+": cannot verify policy directory")
		})
	}
}
