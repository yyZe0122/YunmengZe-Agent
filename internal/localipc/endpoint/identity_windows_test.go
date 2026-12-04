package endpoint

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func mustResolve(t *testing.T, dir string) Endpoint {
	t.Helper()
	ep, err := Resolve(dir)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", dir, err)
	}
	return ep
}

func makeJunction(t *testing.T, junction, target string) {
	t.Helper()
	if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v: %s", err, output)
	}
	t.Cleanup(func() { _ = os.Remove(junction) })
}

func TestWindowsExistingDirectoryAliases(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	real := filepath.Join(root, "Application")
	config := filepath.Join(real, "Profile", "Config")
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "Alias")
	makeJunction(t, alias, real)
	want := mustResolve(t, config)
	for _, path := range []string{
		`Application/Profile/Config`,
		`./Application/Profile/../Profile/Config. `,
		strings.ToUpper(config[:1]) + config[1:],
		strings.ToLower(config[:1]) + config[1:],
		config + `\`,
		extendedPrefix + config,
		`\\.\` + config,
		`//?/` + filepath.ToSlash(config),
		filepath.Join(alias, "profile", "config"),
		want.ConfigDir(),
	} {
		if got := mustResolve(t, path); got.Key() != want.Key() || got.ConfigDir() != want.ConfigDir() || got.Address() != want.Address() {
			t.Errorf("Resolve(%q) = %q at %q, want %q at %q", path, got.ConfigDir(), got.Address(), want.ConfigDir(), want.Address())
		}
	}
	if !strings.HasPrefix(want.ConfigDir(), volumeGUIDPrefix) || !strings.HasSuffix(want.ConfigDir(), `\APPLICATION\PROFILE\CONFIG`) || want.Address() != pipePrefix+want.Key() {
		t.Fatalf("unexpected canonical endpoint %q at %q", want.ConfigDir(), want.Address())
	}

	if _, err := Dial(context.Background(), want); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Dial before Listen = %v", err)
	}
	l := mustListen(t, want)
	client, server := connectPair(t, l, want)
	_ = client.Close()
	_ = server.Close()
	if entries, err := os.ReadDir(config); err != nil || len(entries) != 0 {
		t.Fatalf("transport changed configuration contents: %v, %v", entries, err)
	}
}

func TestWindowsExistingLongDirectoryAliases(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("Ab", 80), strings.Repeat("Cd", 80), "Config")
	if len(dir) <= windows.MAX_PATH {
		t.Fatalf("long path fixture is only %d characters", len(dir))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	want := mustResolve(t, dir)
	for _, path := range []string{extendedPrefix + dir + `\`, want.ConfigDir()} {
		if got := mustResolve(t, path); got.Key() != want.Key() || got.ConfigDir() != want.ConfigDir() {
			t.Errorf("Resolve(%q) = %q (%s), want %q (%s)", path, got.ConfigDir(), got.Key(), want.ConfigDir(), want.Key())
		}
	}
}

func createWindowsDirectory(t *testing.T, path string) {
	t.Helper()
	if err := windows.CreateDirectory(windows.StringToUTF16Ptr(path), nil); err != nil {
		t.Fatalf("CreateDirectory(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := windows.RemoveDirectory(windows.StringToUTF16Ptr(path)); err != nil {
			t.Errorf("RemoveDirectory(%q): %v", path, err)
		}
	})
}

func TestWindowsExtendedDirectoryPreservesLiteralSuffix(t *testing.T) {
	root := t.TempDir()
	plainPath := filepath.Join(root, "Config")
	if err := os.Mkdir(plainPath, 0700); err != nil {
		t.Fatal(err)
	}
	plain := mustResolve(t, plainPath)
	for _, name := range []string{"Profile ", "Config.", "Config "} {
		dir := filepath.Join(root, name)
		extended := extendedPrefix + dir
		createWindowsDirectory(t, extended)
		want := mustResolve(t, extended)
		if want.Key() == plain.Key() || !strings.HasSuffix(want.ConfigDir(), `\`+strings.ToUpper(name)) {
			t.Fatalf("Resolve(%q) = %q, plain directory = %q", extended, want.ConfigDir(), plain.ConfigDir())
		}
		if got := mustResolve(t, want.ConfigDir()); got.Key() != want.Key() {
			t.Errorf("Resolve(%q) = %q (%s), want key %s", want.ConfigDir(), got.ConfigDir(), got.Key(), want.Key())
		}
		if name == "Profile " {
			if got := mustResolve(t, dir+`\`); got.Key() != want.Key() {
				t.Errorf("Resolve(%q) = %q, want %q", dir+`\`, got.ConfigDir(), want.ConfigDir())
			}
		}
	}
}

func TestWindowsMissingDirectoryLeavesTreeUntouched(t *testing.T) {
	root := t.TempDir()
	volumePath := mustResolve(t, root).ConfigDir()
	longParent := filepath.Join(t.TempDir(), strings.Repeat("Ab", 80), strings.Repeat("Cd", 80))
	if err := os.MkdirAll(longParent, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path string }{
		{"single", filepath.Join(root, "Missing")},
		{"nested", filepath.Join(root, "MissingParent", "MissingChild")},
		{"volume GUID", volumePath + `\MissingOnVolume`},
		{"long", filepath.Join(longParent, "Missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ep, err := Resolve(tc.path); ep != (Endpoint{}) || !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Resolve(%q) = %v, %v, want a zero endpoint and os.ErrNotExist", tc.path, ep, err)
			}
		})
	}
	for _, parent := range []string{root, longParent} {
		if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
			t.Errorf("Resolve changed %q: %v, %v", parent, entries, err)
		}
	}
}

func TestWindowsRejectsDevicePathsAndNamedStreams(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "Existing")
	if err := os.Mkdir(existing, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		existing + `:meta:$DATA`,
		existing + `::$INDEX_ALLOCATION`,
		extendedPrefix + existing + `:meta:$DATA`,
		extendedPrefix + existing + `::$INDEX_ALLOCATION`,
		`\\.\pipe\x`, `\\?\pipe\x`,
		`\\server\pipe\x`, `\\?\UNC\server\pipe\x`,
		`\\server\PIPE\x`, `\\?\UNC\server\PIPE\x`,
		`\\.\mailslot\x`, `\\?\mailslot\x`,
		`\\server\mailslot\x`, `\\?\UNC\server\mailslot\x`,
		`\\server\MAILSLOT\x`, `\\?\unc\server\MAILSLOT\x`,
		`\\server\IPC$`, `\\?\UNC\server\IPC$`,
		`\\server\ipc$\sub`, `\\?\UNC\server\Ipc$\sub`,
		`\\.\NUL`, `\\?\NUL`, `\\?\PhysicalDrive0`, `\\?\GLOBALROOT\Device\Null`,
		`\\?\C:`, `\\?\C:foo`, `\\?\1:\`,
		`\\?\Volume{11111111-2222-3333-4444-555555555555}`,
		`\\?\Volume{11111111-2222-3333-4444-55555555555z}\`,
		`\\?\UNC\server`, `\\?\UNC\server\\`, `\\?\UNC\\share`, `\\?\UNC\.\share`, `\\?\UNC\?\share`,
		`\\?\UNC\server:stream\share`, `\\?\UNC\server\share*`, "\\\\?\\UNC\\server\\share\x01",
		`\\?\UNC\server\share\Existing::$INDEX_ALLOCATION`,
	} {
		ep, err := Resolve(path)
		var pathErr *os.PathError
		if ep != (Endpoint{}) || !errors.Is(err, windows.ERROR_INVALID_NAME) || !errors.As(err, &pathErr) {
			t.Errorf("Resolve(%q) = %v, %v, want a zero endpoint and ERROR_INVALID_NAME in a PathError", path, ep, err)
		}
	}
	if entries, err := os.ReadDir(existing); err != nil || len(entries) != 0 {
		t.Errorf("Resolve changed the existing directory: %v, %v", entries, err)
	}
}

func TestWindowsFinalDirectoryNameValidatesUTF16(t *testing.T) {
	for _, tc := range []struct {
		name   string
		units  []uint16
		valid  bool
		result string
	}{
		{"paired and replacement character", []uint16{'a', 0xd83d, 0xde00, 0xfffd}, true, "a😀�"},
		{"unpaired high at end", []uint16{'a', 0xd800}, false, ""},
		{"unpaired low at start", []uint16{0xdc00, 'a'}, false, ""},
		{"high before BMP", []uint16{0xdbff, 'a'}, false, ""},
		{"two high surrogates", []uint16{0xd800, 0xdbff}, false, ""},
		{"pair followed by extra low", []uint16{0xd800, 0xdc00, 0xdfff}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := func(_ windows.Handle, path *uint16, length, _ uint32) (uint32, error) {
				return uint32(copy(unsafe.Slice(path, length), tc.units)), nil
			}
			got, err := finalDirectoryName(0, volumeNameGUID, query)
			if got != tc.result || (err == nil) != tc.valid {
				t.Errorf("finalDirectoryName(%04x) = %q, %v, want %q (valid = %t)", tc.units, got, err, tc.result, tc.valid)
			}
		})
	}
}

func TestWindowsValidatesExtendedRoots(t *testing.T) {
	for _, path := range []string{
		`\\?\c:\`, `\\?\vOlUmE{AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE}\`,
		`\\?\uNc\Server\Share\`, `\\?\UNC\server\share`,
	} {
		if err := validateExtendedDirectoryPath(path); err != nil {
			t.Errorf("validateExtendedDirectoryPath(%q): %v", path, err)
		}
	}
}

func finalPathWithoutDriveLetter(h windows.Handle, path *uint16, length, flags uint32) (uint32, error) {
	if flags == volumeNameDOS {
		return 0, windows.ERROR_PATH_NOT_FOUND
	}
	return windows.GetFinalPathNameByHandle(h, path, length, flags)
}

func TestWindowsVolumeGUIDWithoutDriveLetter(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "Existing")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	volumePath := mustResolve(t, root).ConfigDir() + `\Existing`
	if !hasPathPrefix(volumePath, volumeGUIDPrefix) {
		t.Fatalf("temporary directory has no volume GUID: %q", volumePath)
	}
	want := mustResolve(t, child)
	if got := mustResolve(t, volumePath); got.Key() != want.Key() || got.ConfigDir() != want.ConfigDir() {
		t.Errorf("Resolve(%q) = %q (%s), want %q (%s)", volumePath, got.ConfigDir(), got.Key(), want.ConfigDir(), want.Key())
	}
	if got, err := canonicalDirectory(volumePath, finalPathWithoutDriveLetter); err != nil || got != want.ConfigDir() {
		t.Errorf("canonicalDirectory(%q) without DOS mapping = %q, %v, want %q", volumePath, got, err, want.ConfigDir())
	}
}

func TestWindowsUNCRootAndParentCaseRules(t *testing.T) {
	for _, path := range []string{`\\server\Share`, `\\?\UNC\Server\share\`, `\\.\UNC\server\share\`} {
		root, names, err := splitFinalDirectory(path)
		if err != nil || len(names) != 0 {
			t.Fatalf("split(%q) = %q, %v, %v", path, root, names, err)
		}
		got, err := invariantUpper(root)
		if err != nil || got != `\\SERVER\SHARE\` {
			t.Fatalf("UNC root = %q, %v", got, err)
		}
		const uncKey = "d19c5a8bd4ffa7ddf72c1fc83dc997fa048de139f949f559b5363ecc6cfa4bfe"
		if key := endpointKey("S-1-5-21-1-2-3-1001", got); key != uncKey {
			t.Fatalf("UNC root key = %q, want %q", key, uncKey)
		}
	}
	root, children, err := splitFinalDirectory(`\\?\vOlUmE{AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE}\Mixed\`)
	if err != nil || root != `\\?\Volume{aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee}\` || !slices.Equal(children, []string{"Mixed"}) {
		t.Fatalf("GUID root = %q, %v, %v", root, children, err)
	}
	var queried []int
	names, err := canonicalNames([]string{"InsensitiveParent", "SensitiveChild", "école", "lower"}, func(depth int) (bool, error) {
		queried = append(queried, depth)
		return depth == 1 || depth == 3, nil
	})
	if err != nil || !slices.Equal(queried, []int{0, 1, 2, 3}) ||
		!slices.Equal(names, []string{"INSENSITIVEPARENT", "SensitiveChild", "ÉCOLE", "lower"}) {
		t.Fatalf("per-parent rules produced %q, queried %v, err %v", names, queried, err)
	}
	composed, err := invariantUpper("é")
	if err != nil {
		t.Fatal(err)
	}
	decomposed, err := invariantUpper("e\u0301")
	if err != nil || composed != "É" || decomposed != "E\u0301" {
		t.Fatalf("Windows casing normalized Unicode: %q, %q, %v", composed, decomposed, err)
	}
}

func TestWindowsCaseSensitiveDirectory(t *testing.T) {
	parent := t.TempDir()
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(parent), windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	flag := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
	if err := windows.SetFileInformationByHandle(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flag)), uint32(unsafe.Sizeof(flag))); err != nil {
		switch err {
		case windows.ERROR_ACCESS_DENIED, windows.ERROR_PRIVILEGE_NOT_HELD, windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER:
			t.Skipf("this Windows account or volume cannot set the per-directory case flag: %v", err)
		default:
			t.Fatal(err)
		}
	}
	upper, lower := filepath.Join(parent, "Config"), filepath.Join(parent, "config")
	for _, dir := range []string{upper, lower} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	a, b := mustResolve(t, upper), mustResolve(t, lower)
	if a.Key() == b.Key() || !strings.HasSuffix(a.ConfigDir(), `\Config`) || !strings.HasSuffix(b.ConfigDir(), `\config`) {
		t.Fatalf("sensitive parent folded %q and %q", a.ConfigDir(), b.ConfigDir())
	}
}

func TestWindowsRejectsFileAndDanglingJunction(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "dangling")
	makeJunction(t, link, target)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	volumeRoot := mustResolve(t, root).ConfigDir()
	for _, tc := range []struct {
		tail string
		want error
	}{
		{`file`, windows.ERROR_DIRECTORY},
		{`dangling`, os.ErrNotExist},
		{`dangling\child`, os.ErrNotExist},
	} {
		path := filepath.Join(root, tc.tail)
		if ep, err := Resolve(path); ep != (Endpoint{}) || !errors.Is(err, tc.want) {
			t.Errorf("Resolve(%q) = %v, %v, want %v", path, ep, err, tc.want)
		}
		volumePath := volumeRoot + `\` + tc.tail
		if got, err := canonicalDirectory(volumePath, finalPathWithoutDriveLetter); got != "" || !errors.Is(err, tc.want) {
			t.Errorf("canonicalDirectory(%q) without DOS mapping = %q, %v, want %v", volumePath, got, err, tc.want)
		}
	}
}

func TestWindowsRejectsDirectoryAccessDenied(t *testing.T) {
	dir := t.TempDir()
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(dir), windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	original, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	oldDACL, _, err := original.DACL()
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := original.Control()
	if err != nil {
		t.Fatal(err)
	}
	flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		flags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	ep := mustResolve(t, dir)
	user, err := sidText(ep.identity.user)
	if err != nil {
		t.Fatal(err)
	}
	denied, err := windows.SecurityDescriptorFromString("D:P(D;;FA;;;" + user + ")")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := denied.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, flags, nil, nil, oldDACL, nil); err != nil {
			t.Errorf("restore temporary directory ACL: %v", err)
		}
	}()
	if ep, err := Resolve(dir); ep != (Endpoint{}) || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("Resolve denied directory = %v, %v", ep, err)
	}
	if got, err := canonicalDirectory(ep.ConfigDir(), finalPathWithoutDriveLetter); got != "" || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("canonicalDirectory(%q) without DOS mapping = %q, %v, want access denied", ep.ConfigDir(), got, err)
	}
}
