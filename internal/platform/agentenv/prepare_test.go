package agentenv

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const probeArgument = "--starscode-isolation-probe"

type probeReport struct {
	Env    []string
	Dir    string
	Marker string
	Prefix []string
	Argv0  string
}

func TestMain(m *testing.M) {
	// A copy used as the decoy records any execution, with or without probe args.
	exe, err := os.Executable()
	if err == nil {
		if receipt, err := os.ReadFile(exe + ".decoy"); err == nil {
			f, err := os.OpenFile(string(receipt), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				os.Exit(8)
			}
			_, _ = f.WriteString("decoy started\n")
			_ = f.Close()
			os.Exit(7)
		}
	}
	if len(os.Args) == 2 && os.Args[1] == "acp" {
		root := os.Getenv("KIMI_CODE_HOME")
		base := filepath.Dir(filepath.Dir(exe))
		if filepath.Dir(root) != filepath.Join(base, "cfg", "platform", "v2", "auth", "acp") {
			fmt.Fprintln(os.Stderr, "probe received an unexpected Kimi Code authentication directory")
			os.Exit(9)
		}
		if err := reportProbe(root, providerconfig.ACPDriver, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(9)
		}
		os.Exit(0)
	}
	if at := slices.Index(os.Args, probeArgument); at >= 0 {
		if err := reportProbe(os.Args[at+1], os.Args[at+2], os.Args[1:at]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(9)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func reportProbe(root, kind string, args []string) error {
	key, name := "CODEX_HOME", "auth.json"
	switch kind {
	case providerconfig.ClaudeDriver:
		key, name = "CLAUDE_CONFIG_DIR", ".credentials.json"
	case providerconfig.ACPDriver:
		key, name = "KIMI_CODE_HOME", filepath.Join("credentials", "kimi-code.json")
	}
	// Only read the fixture after checking the discovery root. A regression
	// must never cause the probe to open a real user's authentication file.
	discovery := os.Getenv(key)
	if discovery != root || os.Getenv("HOME") != root {
		return fmt.Errorf("probe received an unexpected authentication or home directory")
	}
	marker, err := os.ReadFile(filepath.Join(discovery, name))
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(probeReport{os.Environ(), dir, string(marker), args, os.Args[0]})
}

func TestPrepareKeepsConcurrentCodexInstancesIsolated(t *testing.T) {
	f := newFixture(t)
	useStartupPATH(t, f.install)
	snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"},"beta":{"driver":"codex","executable":"codex"}`)
	a, b := instance(t, snapshot, "codex", "alpha"), instance(t, snapshot, "codex", "beta")

	type result struct {
		id   string
		plan Launch
		err  error
	}
	results := make(chan result, 3)
	for _, configured := range []providerconfig.OfficialInstance{a, b, a} {
		go func() {
			plan, err := Prepare(configured, f.config, f.workspace, false)
			results <- result{configured.ID(), plan, err}
		}()
	}
	launches := map[string]Launch{}
	for range 3 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if old, ok := launches[result.id]; ok {
			old.Env[0], old.ArgsPrefix[0] = "ALTERED=fixture", "altered"
			if result.plan.Env[0] == old.Env[0] || result.plan.ArgsPrefix[0] == old.ArgsPrefix[0] {
				t.Fatal("preparations alias environment or argument slices")
			}
		}
		launches[result.id] = result.plan
	}
	for _, id := range []string{"alpha", "beta"} {
		root := f.auth("codex", id)
		marker := "marker-" + id
		checkPrivateDirectory(t, root)
		checkPrivateDirectory(t, filepath.Join(root, "tmp"))
		writeFixture(t, filepath.Join(root, "auth.json"), marker)
		checkCredentialInheritance(t, filepath.Join(root, "auth.json"))
		checkProbe(t, runProbe(t, launches[id], root, "codex"), mapEnvironment(t, expectedEnv(t, f.install, root, "CODEX_HOME")), f.workspace, marker, []string{"-c", `cli_auth_credentials_store="file"`})
	}
	again, err := Prepare(a, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	root := f.auth("codex", "alpha")
	checkProbe(t, runProbe(t, again, root, "codex"), mapEnvironment(t, expectedEnv(t, f.install, root, "CODEX_HOME")), f.workspace, "marker-alpha", []string{"-c", `cli_auth_credentials_store="file"`})
}

func TestOfficialProbeUsesOnlyItsWhitelistAndNativeKeepsPrivateEnv(t *testing.T) {
	const hostFixture = "STARSCODE_TEST_AGENTENV_HOST_FIXTURE"
	if base := os.Getenv(hostFixture); base != "" {
		checkIsolatedEnvironment(t, fixtureAt(base))
		return
	}
	f := newFixture(t)
	const groups = `"claude-work":{"driver":"claude","executable":"claude","env":{"LANG":"{env:LANG}","LC_ALL":"C"}},
		"http":{"type":"claude","options":{"baseURL":"https://native.example.invalid","apiKey":"{env:OPENAI_API_KEY}","headers":{"x-marker":"{env:STARSCODE_TEST_ONLY_IN_FILE}"}}}`
	writeFixture(t, filepath.Join(f.config, providerconfig.Filename), `{"model":"http/chat","provider":{`+groups+`},
		"chat":{"web":{"search":"tavily","tavily_key":"{env:STARSCODE_TEST_WEB_FALLBACK}"}},
		"mcp":{"servers":{"local":{"command":"unused-offline-fixture","env":{"from_file":"{env:STARSCODE_TEST_ONLY_IN_FILE}"}},
		"remote":{"url":"https://mcp.example.invalid","headers":{"x-key":"{env:OPENAI_API_KEY}"}}}}}`)
	writeFixture(t, filepath.Join(f.config, providerconfig.EnvFilename), `OPENAI_API_KEY=dotenv-OpenAI
ANTHROPIC_API_KEY=dotenv-Anthropic
GEMINI_API_KEY=dotenv-Gemini
GOOGLE_API_KEY=dotenv-Google
STARSCODE_TEST_ONLY_IN_FILE=dotenv-native
STARSCODE_TEST_WEB_FALLBACK=dotenv-web
LANG=dotenv-locale
LC_ALL=dotenv-lc
PATH=dotenv-path
CODEX_HOME=dotenv-codex
CLAUDE_CONFIG_DIR=dotenv-claude
`)
	copyProbe(t, filepath.Join(f.install, executableName("claude")))
	variables := map[string]string{
		"OPENAI_API_KEY": "ambient-OpenAI", "ANTHROPIC_API_KEY": "ambient-Anthropic", "GEMINI_API_KEY": "ambient-Gemini", "GOOGLE_API_KEY": "ambient-Google",
		"GIT_SSH_COMMAND": "ambient-git", "GIT_CONFIG_COUNT": "1", "SSH_AUTH_SOCK": "ambient-ssh", "SSH_ASKPASS": "ambient-askpass",
		"HTTP_PROXY": "http://fixture:ambient-proxy@proxy.example.invalid", "HTTPS_PROXY": "http://fixture:ambient-proxy@proxy.example.invalid",
		"ALL_PROXY": "socks5://fixture:ambient-proxy@proxy.example.invalid", "NO_PROXY": "ambient-no-proxy",
		"UNKNOWN_API_KEY": "ambient-unknown", "STARSCODE_HOME": "ambient-starscode", "CODEX_HOME": "ambient-codex", "CLAUDE_CONFIG_DIR": "ambient-claude",
		"CLAUDE_CODE_OAUTH_TOKEN": "ambient-claude-oauth", "LANG": "probe-locale", "LC_ALL": "ambient-lc", "STARSCODE_TEST_WEB_FALLBACK": "",
		"HOME": f.base, "USERPROFILE": f.base, "XDG_CONFIG_HOME": filepath.Join(f.base, "host-xdg"),
		"PATH":      strings.Join([]string{f.workspace, ".", "", f.install}, string(os.PathListSeparator)),
		hostFixture: f.base,
	}
	if runtime.GOOS == "windows" {
		variables["PaTh"] = variables["PATH"]
		variables["lAnG"] = variables["LANG"]
		variables["oPeNaI_ApI_KeY"] = variables["OPENAI_API_KEY"]
		variables["cLaUdE_cOnFiG_dIr"] = variables["CLAUDE_CONFIG_DIR"]
		for _, key := range []string{"PATH", "LANG", "OPENAI_API_KEY", "CLAUDE_CONFIG_DIR"} {
			delete(variables, key)
		}
		variables["sYsTeMrOoT"], variables["cOmSpEc"], variables["pAtHeXt"] = "ambient-system", "ambient-shell", "ambient-extensions"
	}
	cmd := exec.CommandContext(t.Context(), probeExecutable(t), "-test.run=^TestOfficialProbeUsesOnlyItsWhitelistAndNativeKeepsPrivateEnv$")
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if envName(key) != envName("STARSCODE_TEST_ONLY_IN_FILE") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	for key, value := range variables {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("load-and-launch fixture failed: %v\n%s", err, out)
	}
}

func checkIsolatedEnvironment(t *testing.T, f fixture) {
	t.Helper()
	before := mapEnvironment(t, os.Environ())
	for _, load := range []func(string) (*providerconfig.Snapshot, error){providerconfig.LoadSnapshot, providerconfig.PrepareSnapshot} {
		snapshot, err := load(f.config)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := snapshot.Resolve("http/chat")
		if err != nil || resolved.APIKey != "ambient-OpenAI" || resolved.Headers["x-marker"] != "dotenv-native" ||
			snapshot.Chat.Web.TavilyKey != "dotenv-web" || snapshot.MCP.Servers["local"].Env["from_file"] != "dotenv-native" ||
			snapshot.MCP.Servers["remote"].Headers["x-key"] != "ambient-OpenAI" {
			t.Fatalf("Native credential precedence was lost: %v", err)
		}
		if !maps.Equal(mapEnvironment(t, os.Environ()), before) {
			t.Fatal("snapshot loading modified the host environment")
		}
	}
	if _, _, err := providerconfig.ListModelRefs(f.config); err != nil || !maps.Equal(mapEnvironment(t, os.Environ()), before) {
		t.Fatalf("listing models modified the host environment or failed: %v", err)
	}
	// The official references and PATH use the startup capture.
	t.Setenv("LANG", "changed-after-start")
	t.Setenv("PATH", f.workspace)
	snapshot, err := providerconfig.LoadSnapshot(f.config)
	if err != nil {
		t.Fatal(err)
	}
	configured := instance(t, snapshot, "claude", "claude-work")
	plan, err := Prepare(configured, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	root := f.auth("claude", "claude-work")
	writeFixture(t, filepath.Join(root, ".credentials.json"), "marker-claude")
	expected := append(expectedEnv(t, f.install, root, "CLAUDE_CONFIG_DIR"), "LANG=probe-locale", "LC_ALL=C")
	probe := runProbe(t, plan, root, "claude")
	checkProbe(t, probe, mapEnvironment(t, expected), f.workspace, "marker-claude", nil)
	for _, entry := range probe.Env {
		if strings.Contains(entry, "ambient-") || strings.Contains(entry, "dotenv-") || strings.Contains(entry, "changed-after-start") {
			t.Fatal("the offline probe received a foreign marker")
		}
	}
}

type fixture struct{ base, config, workspace, install string }

func fixtureAt(base string) fixture {
	return fixture{base, filepath.Join(base, "cfg"), filepath.Join(base, "work"), filepath.Join(base, "bin")}
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	// A test installation and authentication root must pass the real policy.
	// A sibling of normal user configuration is outside the system temp area.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp(home, "starscode-agentenv-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	canonical, err := pathsecurity.RealPath(base)
	if err != nil {
		t.Fatal(err)
	}
	f := fixtureAt(canonical)
	for _, dir := range []string{f.config, f.workspace, f.install} {
		mkdirFixture(t, dir)
	}
	copyProbe(t, filepath.Join(f.install, executableName("codex")))
	return f
}

func (f fixture) auth(driver, id string) string {
	return filepath.Join(f.config, "platform", "v2", "auth", driver, id)
}

func (f fixture) snapshot(t *testing.T, declarations string) *providerconfig.Snapshot {
	t.Helper()
	writeFixture(t, filepath.Join(f.config, providerconfig.Filename), `{"model":"alpha/chat","provider":{`+declarations+`}}`)
	snapshot, err := providerconfig.LoadSnapshot(f.config)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func instance(t *testing.T, snapshot *providerconfig.Snapshot, driver, id string) providerconfig.OfficialInstance {
	t.Helper()
	configured, err := snapshot.OfficialInstance(driver, id)
	if err != nil {
		t.Fatal(err)
	}
	return configured
}

func useStartupPATH(t *testing.T, dirs ...string) {
	t.Helper()
	saved := startupPATH
	t.Cleanup(func() { startupPATH = saved })
	startupPATH = strings.Join(dirs, string(os.PathListSeparator))
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func probeExecutable(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func copyProbe(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(probeExecutable(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o700); err != nil {
		t.Fatal(err)
	}
}

func mkdirFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runProbe(t *testing.T, launch Launch, root, kind string) probeReport {
	t.Helper()
	if !filepath.IsAbs(launch.Path) || launch.Env == nil {
		t.Fatal("probe requires an absolute executable and a complete environment")
	}
	args := append(slices.Clone(launch.ArgsPrefix), probeArgument, root, kind)
	cmd := exec.CommandContext(t.Context(), launch.Path, args...)
	cmd.Env, cmd.Dir = launch.Env, launch.Dir
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("offline probe failed: %v\n%s", err, data)
	}
	var report probeReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func expectedEnv(t *testing.T, path, root, authKey string) []string {
	t.Helper()
	tmp := filepath.Join(root, "tmp")
	return append([]string{
		"PATH=" + path, "HOME=" + root, "USERPROFILE=" + root, authKey + "=" + root,
		"TMPDIR=" + tmp, "TEMP=" + tmp, "TMP=" + tmp,
		"APPDATA=" + filepath.Join(root, "appdata"), "LOCALAPPDATA=" + filepath.Join(root, "localappdata"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "xdg-config"), "XDG_DATA_HOME=" + filepath.Join(root, "xdg-data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "xdg-state"), "XDG_CACHE_HOME=" + filepath.Join(root, "xdg-cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(root, "xdg-runtime"),
	}, expectedSystemEnv(t)...)
}

func envName(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func mapEnvironment(t *testing.T, values []string) map[string]string {
	t.Helper()
	result := make(map[string]string, len(values))
	for _, entry := range values {
		key, value, ok := strings.Cut(entry, "=")
		if key == "" && runtime.GOOS == "windows" && strings.HasPrefix(entry, "=") {
			// Windows may include process-local per-drive cwd settings in the host.
			key, value, ok = strings.Cut(entry[1:], "=")
			key = "=" + key
		}
		key = envName(key)
		if _, duplicate := result[key]; !ok || duplicate {
			t.Fatalf("invalid or duplicate environment key %q", key)
		}
		result[key] = value
	}
	return result
}

func checkProbe(t *testing.T, report probeReport, wantEnv map[string]string, dir, marker string, prefix []string) {
	t.Helper()
	if !slices.Equal(report.Prefix, prefix) || !sameFixturePath(t, report.Dir, dir) || report.Marker != marker {
		t.Fatal("probe arguments, working directory or private login marker did not match")
	}
	got := mapEnvironment(t, report.Env)
	if !maps.Equal(got, wantEnv) {
		t.Fatalf("probe environment keys %v or their values differ from whitelist %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(wantEnv)))
	}
}

func sameFixturePath(t *testing.T, a, b string) bool {
	t.Helper()
	left, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	right, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(left, right)
}
