package agentenv

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

func newKimiFixture(t *testing.T) (fixture, string) {
	t.Helper()
	f := newFixture(t)
	program := filepath.Join(f.install, executableName("codex")) // the existing native Go probe copy
	useStartupPATH(t, f.install)
	setKimiFixtureDigest(t, program)
	previous := kimiCodeManagedRoot
	t.Cleanup(func() { kimiCodeManagedRoot = previous })
	kimiCodeManagedRoot = func() string { return filepath.Join(f.base, "machine-policy") }
	return f, program
}

func setKimiFixtureDigest(t *testing.T, program string) {
	t.Helper()
	raw, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	previous := expectedKimiCodeSHA256
	t.Cleanup(func() { expectedKimiCodeSHA256 = previous })
	expectedKimiCodeSHA256 = func(goos, goarch string) string {
		if goos != runtime.GOOS || goarch != runtime.GOARCH {
			t.Errorf("digest requested for unexpected platform %s/%s", goos, goarch)
		}
		return digest
	}
}

func kimiInstances(t *testing.T, f fixture, program string) (providerconfig.OfficialInstance, providerconfig.OfficialInstance) {
	t.Helper()
	declaration := fmt.Sprintf(`{"driver":"acp","executable":%q,"acp_profile":"kimi-code","env":{"LANG":"C","LC_ALL":"C"}}`, program)
	snapshot := f.snapshot(t, `"alpha":`+declaration+`,"beta":`+declaration)
	return instance(t, snapshot, "acp", "alpha"), instance(t, snapshot, "acp", "beta")
}

func TestPrepareACPGatesBeforeProbeOrDirectoryLookup(t *testing.T) {
	f, _ := newKimiFixture(t)
	missing := filepath.Join(f.base, "missing")
	program := filepath.Join(missing, executableName("kimi-code"))
	s := f.snapshot(t, fmt.Sprintf(`"alpha":{"driver":"acp","executable":%q,"acp_profile":"kimi-code"},"beta":{"driver":"acp","executable":%q}`, program, program))
	a, b := instance(t, s, "acp", "alpha"), instance(t, s, "acp", "beta")
	expectedKimiCodeSHA256 = func(_, _ string) string {
		t.Error("early rejection reached the digest lookup")
		return ""
	}
	kimiCodeManagedRoot = func() string {
		t.Error("early rejection reached the machine policy lookup")
		return ""
	}
	before := snapshotEntries(t, f.config)
	for _, dirs := range [][2]string{{f.config, f.workspace}, {missing, missing}} {
		for _, configured := range []providerconfig.OfficialInstance{a, b} {
			requireRejectedLaunch(t, configured, dirs[0], dirs[1], true, ".ephemeral")
		}
		requireRejectedLaunch(t, b, dirs[0], dirs[1], false, ".acp_profile: ACP has no verified authentication directory mapping")
	}
	requireAbsent(t, missing)
	if !maps.Equal(before, snapshotEntries(t, f.config)) {
		t.Fatal("an early rejection changed configuration entries")
	}
}

func TestPrepareKimiCodeRunsWithIsolatedEnvironment(t *testing.T) {
	f, program := newKimiFixture(t)
	for _, key := range []string{
		"KIMI_CODE_HOME", "KIMI_CODE_NO_AUTO_UPDATE", "KIMI_API_KEY", "NODE_OPTIONS", "OPENAI_API_KEY",
		"ANTHROPIC_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "AWS_SESSION_TOKEN", "AZURE_CLIENT_SECRET", "HTTP_PROXY",
	} {
		t.Setenv(key, "host-sentinel-"+key)
	}
	writeFixture(t, filepath.Join(f.config, providerconfig.EnvFilename), "KIMI_API_KEY=global-sentinel\nNODE_OPTIONS=global-node-sentinel")
	writeFixture(t, filepath.Join(f.workspace, ".env"), "KIMI_API_KEY=project-sentinel\nNODE_OPTIONS=project-node-sentinel")
	a, b := kimiInstances(t, f, program)
	type preparation struct {
		id     string
		launch Launch
		err    error
	}
	results := make(chan preparation, 3)
	for _, configured := range []providerconfig.OfficialInstance{a, b, a} {
		go func() {
			launch, err := Prepare(configured, f.config, f.workspace, false)
			results <- preparation{configured.ID(), launch, err}
		}()
	}
	launches := map[string]Launch{}
	for range 3 {
		result := <-results
		if result.err != nil {
			t.Error(result.err)
			continue
		}
		if prior, exists := launches[result.id]; exists {
			prior.ArgsPrefix[0], prior.Env[0] = "changed", "CHANGED=1"
			if result.launch.ArgsPrefix[0] != "acp" || result.launch.Env[0] == prior.Env[0] {
				t.Error("concurrent preparations share mutable launch data")
			}
		}
		launches[result.id] = result.launch
	}
	if t.Failed() {
		t.FailNow()
	}
	for _, id := range []string{a.ID(), b.ID()} {
		root := f.auth("acp", id)
		checkPrivateDirectory(t, root)
		checkPrivateDirectory(t, filepath.Join(root, "tmp"))
		path := filepath.Join(root, "credentials", "kimi-code.json")
		writeFixture(t, path, id+"-login-sentinel")
		checkCredentialInheritance(t, path)
		for _, name := range []string{"device_id", "AGENTS.md"} {
			entry := filepath.Join(root, name)
			writeFixture(t, entry, id+"-"+name+"-sentinel")
			checkCredentialInheritance(t, entry)
		}
		// Let the product inherit a private DACL for a new credential subtree.
		mcp := filepath.Join(root, "credentials", "mcp")
		if err := os.Remove(mcp); err != nil {
			t.Fatal(err)
		}
		mkdirFixture(t, mcp)
		writeFixture(t, filepath.Join(mcp, "server.json"), id+"-mcp-sentinel")
		checkCredentialInheritance(t, filepath.Join(mcp, "server.json"))
		// Non-Windows Kimi uses ordinary modes for transient OAuth locks.
		if err := os.WriteFile(filepath.Join(root, "oauth", "kimi-code"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "oauth", "kimi-code.lock"), 0o755); err != nil {
			t.Fatal(err)
		}
		checkKimiProbe(t, f, launches[id], id)
	}
	alpha := launches[a.ID()]
	alpha.ArgsPrefix[0], alpha.Env[0] = "different", "DIFFERENT=1"
	checkKimiProbe(t, f, launches[b.ID()], b.ID())
	for _, configured := range []providerconfig.OfficialInstance{a, b} {
		root := f.auth("acp", configured.ID())
		before := snapshotEntries(t, root)
		cred := filepath.Join(root, "credentials", "kimi-code.json")
		security := entrySecurity(t, cred)
		launch, err := Prepare(configured, f.config, f.workspace, false)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(before, snapshotEntries(t, root)) || security != entrySecurity(t, cred) {
			t.Fatal("reusing the instance changed the saved login state")
		}
		checkKimiProbe(t, f, launch, configured.ID())
	}
}

func checkKimiProbe(t *testing.T, f fixture, launch Launch, id string) {
	t.Helper()
	root := f.auth("acp", id)
	if launch.AuthDir != root || launch.Dir != f.workspace || !filepath.IsAbs(launch.Path) {
		t.Fatal("launch did not retain the verified paths")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.Command(launch.Path, launch.ArgsPrefix...)
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	data, err := runLocalProbe(ctx, cmd, "offline Kimi fixture", 32<<10)
	if err != nil {
		t.Fatal(err)
	}
	var report probeReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Argv0 != launch.Path {
		t.Fatal("managed process argv[0] differs from the prepared executable")
	}
	expected := append(expectedEnv(t, f.install, root, "KIMI_CODE_HOME"), "KIMI_CODE_NO_AUTO_UPDATE=1", "LANG=C", "LC_ALL=C")
	checkProbe(t, report, mapEnvironment(t, expected), f.workspace, id+"-login-sentinel", []string{"acp"})
}

func TestPrepareKimiCodeRejectsWrongExecutableBeforeAuth(t *testing.T) {
	f, program := newKimiFixture(t)
	wrong := filepath.Join(f.install, executableName("invalid"))
	if err := os.WriteFile(wrong, []byte("not a native image"), 0o700); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(f.workspace, executableName("decoy"))
	copyProbe(t, decoy)
	starts := filepath.Join(f.base, "unexpected-start")
	writeFixture(t, decoy+".decoy", starts)
	writeFixture(t, program+".decoy", starts)
	wrapper := writeShellWrapper(t, f.install, starts)
	for _, test := range []struct{ name, executable, detail string }{
		{"workspace", decoy, "program location is in the workspace"},
		{"invalid native image", wrong, "executable"},
		{"shell wrapper", wrapper, "executable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, _ := kimiInstances(t, f, test.executable)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, test.detail)
			requireAbsent(t, filepath.Join(f.config, "platform"))
			requireAbsent(t, starts)
		})
	}
	a, _ := kimiInstances(t, f, program)
	expectedKimiCodeSHA256 = officialKimiCodeSHA256
	kimiCodeManagedRoot = func() string {
		t.Error("digest rejection reached the machine policy lookup")
		return ""
	}
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "SHA-256 does not match")
	requireAbsent(t, filepath.Join(f.config, "platform"))
	writeFixture(t, filepath.Join(f.config, "platform"), "unchanged sentinel")
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "SHA-256 does not match")
	requireAbsent(t, starts)
	if raw, err := os.ReadFile(filepath.Join(f.config, "platform")); err != nil || string(raw) != "unchanged sentinel" {
		t.Fatalf("failed digest check altered the pre-existing entry: %v", err)
	}
}

func TestPrepareKimiCodeChecksDigestBeforeInspectingExistingAuthRoot(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	tmp := filepath.Join(f.base, "system-temp")
	mkdirFixture(t, tmp)
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, tmp)
	}
	writeFixture(t, filepath.Join(tmp, "untouched"), "temporary-directory-sentinel")
	root := f.auth("acp", a.ID())
	mkdirFixture(t, filepath.Dir(root))
	linkTestDirectory(t, tmp, root)
	useStartupPATH(t, root, f.install)
	before, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	targetBefore := snapshotEntries(t, tmp)
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "authentication directory: inside a system desktop or temporary directory")
	expectedKimiCodeSHA256 = officialKimiCodeSHA256
	requireRejectedLaunch(t, a, f.config, f.workspace, false, "executable: SHA-256 does not match")
	after, err := os.Lstat(root)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !maps.Equal(targetBefore, snapshotEntries(t, tmp)) {
		t.Fatalf("executable rejection changed the existing authentication root or its target: %v", err)
	}
}

func TestPrepareKimiCodeSanitizesStartupPATHAfterDigest(t *testing.T) {
	f, program := newKimiFixture(t)
	a, _ := kimiInstances(t, f, program)
	wantPATH := filepath.Join(f.base, "other-install")
	mkdirFixture(t, wantPATH)
	fixtureDigest := expectedKimiCodeSHA256
	expectedKimiCodeSHA256 = func(goos, goarch string) string {
		startupPATH = wantPATH
		return fixtureDigest(goos, goarch)
	}
	launch, err := Prepare(a, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := mapEnvironment(t, launch.Env)["PATH"]; got != wantPATH {
		t.Fatalf("PATH was read before the digest check: got %q, want %q", got, wantPATH)
	}
}

func TestKimiCodeProfileAndLoginDiagnostic(t *testing.T) {
	f, _ := newKimiFixture(t)
	a, _ := kimiInstances(t, f, filepath.Join(f.install, "path-redaction-sentinel.exe"))
	profile, ok := DescribeACPProfile(a.ACPProfile())
	if !ok || profile != (ACPProfile{
		Name: "kimi-code", Version: "2.9.1", LoginGuide: "kimi-code-acp-login",
		Capabilities: ACPCapabilityLimits{NativeResume: true, NeedsApprovalBridge: true},
	}) {
		t.Fatalf("unexpected pinned profile: %+v", profile)
	}
	profile.Capabilities.NativeResume = false
	profile.Capabilities.SystemPromptAppend = true
	profile.LoginGuide = "fixture-mutation"
	again, ok := DescribeACPProfile(a.ACPProfile())
	if !ok || !again.Capabilities.NativeResume || again.Capabilities.SystemPromptAppend || again.LoginGuide != "kimi-code-acp-login" {
		t.Fatal("mutating the returned description changed the profile")
	}
	if _, ok := DescribeACPProfile("unknown"); ok {
		t.Fatal("an unknown profile acquired capabilities")
	}
	diagnostic, ok := ACPLoginDiagnostic(a)
	if !ok {
		t.Fatal("configured profile did not have a login diagnostic")
	}
	encoded, err := json.Marshal(diagnostic)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"code":"auth_required","instance_id":"alpha","acp_profile":"kimi-code","version":"2.9.1","guide":"kimi-code-acp-login"}`
	if string(encoded) != want || strings.Contains(diagnostic.Error(), "sentinel") ||
		strings.Contains(diagnostic.Error(), f.base) || strings.Contains(diagnostic.Error(), "://") {
		t.Fatalf("unexpected login diagnostic: %s / %v", encoded, diagnostic)
	}
	if _, ok := ACPLoginDiagnostic(providerconfig.OfficialInstance{}); ok {
		t.Fatal("missing profile unexpectedly acquired a login instruction")
	}
}
