package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFileMutationProofs(t *testing.T) {
	for _, tool := range []string{"write", "edit"} {
		for _, tc := range []struct {
			name, cached, expected, wantErr string
		}{
			{name: "no proof", wantErr: "already exists"},
			{name: "cached only", cached: "before"},
			{name: "explicit only", expected: "before"},
			{name: "both current", cached: "before", expected: "before"},
			{name: "stale cached only", cached: "older", wantErr: "changed since read"},
			{name: "stale explicit only", expected: "older", wantErr: "changed since read"},
			{name: "stale cached and current explicit", cached: "older", expected: "before", wantErr: "changed since read"},
			{name: "current cached and stale explicit", cached: "before", expected: "older", wantErr: "changed since read"},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				r := New()
				env := Env{Workspace: t.TempDir(), SessionID: "one"}
				path := filepath.Join(env.Workspace, "file.txt")
				if tc.cached != "" {
					writeFileFixture(t, path, tc.cached)
					callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
				}
				writeFileFixture(t, path, "before")
				var expected []string
				if tc.expected != "" {
					expected = []string{strings.ToUpper(fileFixtureHash(tc.expected))}
				}
				args := fileMutationArgs(tool, "file.txt", "before", "after", expected...)
				got := callFileTool(t, r, env, tool, args, tc.wantErr)
				if tc.wantErr != "" {
					callFileTool(t, r, env, tool, args, tc.wantErr)
					checkFileFixture(t, path, "before")
					return
				}
				checkFileFixture(t, path, "after")
				if got.SHA256 != fileFixtureHash("after") || !strings.Contains(got.Diff, "-before\n+after\n") {
					t.Fatalf("%s result = %+v", tool, got)
				}
				callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "after", "again"), "")
				callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "again", "last"), "")
				checkFileFixture(t, path, "last")
			})
		}
	}
}

func TestFileMutationRejectsMalformedHashes(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "file.txt")
	writeFileFixture(t, path, "before")
	callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
	for _, tool := range []string{"write", "edit"} {
		for _, hash := range []string{
			"", strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("g", 64),
			" " + strings.Repeat("a", 63), strings.Repeat("a", 63) + "\n", " ",
		} {
			callFileTool(t, r, env, tool, fileMutationArgs(tool, "file.txt", "before", "after", hash), "exactly 64 hexadecimal digits")
		}
		callFileTool(t, r, env, tool, fileMutationArgs(tool, "new/file.txt", "before", "after", ""), "exactly 64 hexadecimal digits")
		callFileTool(t, r, env, tool, strings.TrimSuffix(fileMutationArgs(tool, "file.txt", "before", "after"), "}")+`,"expected_sha256":null}`, "expected_sha256 cannot be null")
	}
	if _, err := os.Lstat(filepath.Join(env.Workspace, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid hash should not create parent directories: %v", err)
	}
	checkFileFixture(t, path, "before")
}

func TestFileDeletionConflicts(t *testing.T) {
	for _, tool := range []string{"write", "edit"} {
		for _, proof := range []string{"cached", "explicit"} {
			t.Run(tool+"/"+proof, func(t *testing.T) {
				r := New()
				env := Env{Workspace: t.TempDir(), SessionID: "one"}
				path := filepath.Join(env.Workspace, "file.txt")
				writeFileFixture(t, path, "before")
				var expected []string
				if proof == "cached" {
					callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
				} else {
					expected = []string{fileFixtureHash("before")}
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					callFileTool(t, r, env, tool, fileMutationArgs(tool, "file.txt", "before", "after", expected...), "deletion conflict")
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("deleted path should stay absent: %v", err)
					}
				}
			})
		}
	}
}

func TestFileDeletionConflictsWhenParentIsGone(t *testing.T) {
	for _, parent := range []string{"direct", "alias"} {
		for _, proof := range []string{"cached", "explicit"} {
			t.Run(parent+"/"+proof, func(t *testing.T) {
				r := New()
				env := Env{Workspace: t.TempDir(), SessionID: "one"}
				dir := filepath.Join(env.Workspace, "direct")
				if err := os.MkdirAll(filepath.Join(dir, "child"), 0o755); err != nil {
					t.Fatal(err)
				}
				if parent == "alias" {
					makeFileDirectoryAlias(t, dir, filepath.Join(env.Workspace, parent))
				}
				path := filepath.Join(dir, "child", "file.txt")
				name := parent + "/child/file.txt"
				writeFileFixture(t, path, "before")
				var expected []string
				if proof == "cached" {
					callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":%q}`, name), "")
				} else {
					expected = []string{fileFixtureHash("before")}
				}
				for _, entry := range []string{path, filepath.Dir(path), dir} {
					if err := os.Remove(entry); err != nil {
						t.Fatal(err)
					}
				}
				for _, tool := range []string{"write", "edit"} {
					args := fileMutationArgs(tool, name, "before", "after", expected...)
					_, err := r.Execute(t.Context(), env, tool, json.RawMessage(args))
					if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "deletion conflict") {
						t.Fatalf("%s through missing parent = %v", tool, err)
					}
				}
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing parent should stay absent: %v", err)
				}
			})
		}
	}
}

func TestDanglingLinkIsNotAnAvailableFilePath(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path, missing := filepath.Join(env.Workspace, "link"), filepath.Join(env.Workspace, "missing")
	if err := os.Symlink(missing, path); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := os.Mkdir(missing, 0o755); err != nil {
			t.Fatal(err)
		}
		makeFileDirectoryAlias(t, missing, path)
		if err := os.Remove(missing); err != nil {
			t.Fatal(err)
		}
	}
	linkTarget, err := os.Readlink(path)
	if err != nil {
		t.Fatal(err)
	}
	callFileTool(t, r, env, "write", `{"path":"link","content":"after"}`, "already exists")
	for _, tool := range []string{"write", "edit"} {
		args := fileMutationArgs(tool, "link", "before", "after", fileFixtureHash("before"))
		_, err := r.Execute(t.Context(), env, tool, json.RawMessage(args))
		if !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "deletion conflict") {
			t.Fatalf("%s dangling link = %v", tool, err)
		}
	}
	if got, err := os.Readlink(path); err != nil || got != linkTarget {
		t.Fatalf("link after conflict = %q, %v", got, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling link target should stay absent: %v", err)
	}
}

func TestFileCreateAndEdit(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	name := "nested/new.txt"
	path := filepath.Join(env.Workspace, filepath.FromSlash(name))
	args := fileMutationArgs("edit", name, "first", "second")
	if _, err := r.Execute(t.Context(), env, "edit", json.RawMessage(args)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("edit missing file = %v", err)
	}
	got := callFileTool(t, r, env, "write", fileMutationArgs("write", name, "", "first"), "")
	if got.Path != path || got.SHA256 != fileFixtureHash("first") || !strings.Contains(got.Diff, "+first\n") {
		t.Fatalf("create result = %+v", got)
	}
	mode := os.FileMode(0o644)
	if runtime.GOOS != "windows" {
		checkFilePermission(t, path, mode)
		mode = 0o640
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	callFileTool(t, r, env, "edit", args, "")
	checkFileFixture(t, path, "second")
	if runtime.GOOS != "windows" {
		checkFilePermission(t, path, mode)
	}
}

func TestFileExclusiveCreationKeepsCompetingFile(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "file.txt")
	const winner = "the competing writer's complete file\n"
	var competed bool
	ctx := fileCheckContext{Context: t.Context(), check: func() {
		if !competed && stagedFileExists(t, env.Workspace) {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := f.WriteString(winner)
			if err := errors.Join(writeErr, f.Close()); err != nil {
				t.Fatal(err)
			}
			competed = true
		}
	}}
	args := json.RawMessage(`{"path":"file.txt","content":"the later writer"}`)
	_, err := r.tools["write"].Handler(ctx, env, args)
	if !competed || !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "creation conflict") {
		t.Fatalf("competing writer ran = %t, write = %v", competed, err)
	}
	checkFileFixture(t, path, winner)
	if stagedFileExists(t, env.Workspace) {
		t.Fatal("write left its staged file")
	}
	callFileTool(t, r, env, "write", string(args), "already exists")
}

func TestExclusivePublishFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rename", nil},
		{"exists", syscall.EEXIST},
		{"unavailable", syscall.ENOSYS},
		{"invalid flag", syscall.EINVAL},
		{"unsupported", syscall.EOPNOTSUPP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
			writeFileFixture(t, source, "complete contents")
			consumed, err := renameOrLinkNewFile(source, target, func(source, target string) error {
				if tc.err != nil {
					return tc.err
				}
				return os.Rename(source, target)
			})
			switch tc.err {
			case nil:
				if err != nil || !consumed {
					t.Fatalf("rename = %t, %v", consumed, err)
				}
				if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rename should consume source: %v", err)
				}
				checkFileFixture(t, target, "complete contents")
			case syscall.EEXIST:
				if !errors.Is(err, os.ErrExist) || consumed {
					t.Fatalf("existing destination = %t, %v", consumed, err)
				}
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("EEXIST must not fall back to link: %v", err)
				}
				checkFileFixture(t, source, "complete contents")
			default:
				if err != nil || consumed {
					t.Fatalf("fallback link = %t, %v", consumed, err)
				}
				checkFileFixture(t, source, "complete contents")
				checkFileFixture(t, target, "complete contents")
			}
		})
	}
}

func TestFileVersionAliases(t *testing.T) {
	t.Run("clean and absolute path", func(t *testing.T) {
		r := New()
		env := Env{Workspace: t.TempDir()}
		path := filepath.Join(env.Workspace, "a.txt")
		writeFileFixture(t, path, "one")
		callFileTool(t, r, env, "read", `{"path":"./a.txt"}`, "")
		callFileTool(t, r, env, "write", fileMutationArgs("write", "sub/../a.txt", "", "two"), "")
		callFileTool(t, r, env, "edit", fileMutationArgs("edit", path, "two", "three"), "")
		checkFileFixture(t, path, "three")
	})
	t.Run("parent link to an external directory", func(t *testing.T) {
		r := New()
		env := Env{Workspace: t.TempDir()}
		outside := t.TempDir()
		makeFileDirectoryAlias(t, outside, filepath.Join(env.Workspace, "alias"))
		path := filepath.Join(outside, "a.txt")
		writeFileFixture(t, path, "one")
		callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":%q}`, path), "")
		callFileTool(t, r, env, "write", fileMutationArgs("write", "alias/a.txt", "", "two"), "")
		callFileTool(t, r, env, "edit", fileMutationArgs("edit", path, "two", "three"), "")
		checkFileFixture(t, path, "three")
	})
	t.Run("filesystem case semantics", func(t *testing.T) {
		r := New()
		env := Env{Workspace: t.TempDir()}
		parent := filepath.Join(env.Workspace, "Parent")
		if err := os.Mkdir(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(parent, "File.txt")
		writeFileFixture(t, path, "one")
		callFileTool(t, r, env, "read", `{"path":"Parent/File.txt"}`, "")
		if _, err := os.Stat(filepath.Join(env.Workspace, "parent", "FILE.TXT")); err == nil {
			callFileTool(t, r, env, "edit", fileMutationArgs("edit", "parent/FILE.TXT", "one", "two"), "")
			checkFileFixture(t, path, "two")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			callFileTool(t, r, env, "write", fileMutationArgs("write", "parent/FILE.TXT", "", "three"), "deletion conflict")
		} else if errors.Is(err, os.ErrNotExist) {
			distinct := filepath.Join(parent, "file.txt")
			writeFileFixture(t, distinct, "one")
			callFileTool(t, r, env, "write", fileMutationArgs("write", "Parent/file.txt", "", "two"), "already exists")
			checkFileFixture(t, distinct, "one")
		} else {
			t.Fatal(err)
		}
	})
}

func TestFileVersionResolvesParentLinkBeforeDotDot(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	for _, dir := range []string{"ext/deep", "ext/pkg", "pkg"} {
		if err := os.MkdirAll(filepath.Join(env.Workspace, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	makeFileDirectoryAlias(t, filepath.Join(env.Workspace, "ext", "deep"), filepath.Join(env.Workspace, "hop"))
	// Preserve '..' in the stored link target so the OS traverses hop first.
	if err := os.Symlink(filepath.FromSlash("hop/../pkg"), filepath.Join(env.Workspace, "alias")); err != nil {
		t.Skipf("relative directory symlink unavailable: %v", err)
	}
	actual := filepath.Join(env.Workspace, "ext", "pkg", "file.txt")
	lexical := filepath.Join(env.Workspace, "pkg", "file.txt")
	writeFileFixture(t, actual, "actual")
	writeFileFixture(t, lexical, "lexical")
	osContent, err := os.ReadFile(filepath.Join(env.Workspace, "alias", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" && string(osContent) == "lexical" {
		// Windows can normalize the substitute path inside a reparse point.
		actual, lexical = lexical, actual
	}
	read := callFileTool(t, r, env, "read", `{"path":"alias/file.txt"}`, "")
	if read.Content != string(osContent) || read.SHA256 != fileFixtureHash(string(osContent)) {
		t.Fatalf("read signed %q, OS opened %q", read.Content, osContent)
	}
	callFileTool(t, r, env, "write", fileMutationArgs("write", "alias/file.txt", "", "written"), "")
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", actual, "written", "edited"), "")
	checkFileFixture(t, actual, "edited")
	if string(osContent) == "actual" {
		checkFileFixture(t, lexical, "lexical")
	} else {
		checkFileFixture(t, lexical, "actual")
	}
}

func TestExistingFileProofUsesUnixEntryIdentity(t *testing.T) {
	root := t.TempDir()
	for _, pair := range [][2]string{{"i.txt", "ı.txt"}, {"ß.txt", "ss.txt"}} {
		if foldDarwinFileName(pair[0]) == foldDarwinFileName(pair[1]) ||
			foldSimpleFileName(pair[0]) == foldSimpleFileName(pair[1]) {
			t.Fatalf("simple fold merged %q and %q", pair[0], pair[1])
		}
	}
	for _, tc := range []struct {
		name, first, second  string
		parentIno, leafIno   uint64
		caseSensitive, alias bool
	}{
		{name: "dotless i", first: "i.txt", second: "ı.txt", parentIno: 1, leafIno: 3},
		{name: "sharp s", first: "ß.txt", second: "ss.txt", parentIno: 1, leafIno: 3},
		{name: "different inode with same fold", first: "I.txt", second: "i.txt", parentIno: 1, leafIno: 3},
		{name: "different parent", first: "dir/file.txt", second: "DIR/file.txt", parentIno: 3, leafIno: 2},
		{name: "hard link", first: "a.txt", second: "b.txt", parentIno: 1, leafIno: 2},
		{name: "case alias", first: "dir/File.txt", second: "DIR/file.txt", parentIno: 1, leafIno: 2, alias: true},
		{name: "normalization alias", first: "café.txt", second: "cafe\u0301.txt", parentIno: 1, leafIno: 2, alias: true},
		{name: "case sensitive hard links", first: "File.txt", second: "file.txt", parentIno: 1, leafIno: 2, caseSensitive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var versions FileVersions
			id := fileEntryID{parentDev: 1, parentIno: 1, leafDev: 1, leafIno: 2}
			first := modeledFileTarget(filepath.Join(root, tc.first), id, tc.caseSensitive, foldDarwinFileName)
			id.parentIno, id.leafIno = tc.parentIno, tc.leafIno
			second := modeledFileTarget(filepath.Join(root, tc.second), id, tc.caseSensitive, foldDarwinFileName)
			hash := fileFixtureHash("identical contents")
			recordFileRead(t, &versions, "one", first, hash)
			want := ""
			if tc.alias {
				want = hash
			}
			if got := versions.lookupExisting("one", second); got != want {
				t.Fatalf("second entry's proof = %q, want %q", got, want)
			}
			recordFileRead(t, &versions, "one", second, hash)
			wantCount := 2
			if tc.alias {
				wantCount = 1
			}
			if got := len(versions.proofs); got != wantCount {
				t.Fatalf("proof count = %d, want %d", got, wantCount)
			}
			for _, target := range []fileTarget{first, second} {
				if got := versions.lookupExisting("one", target); got != hash {
					t.Fatalf("entry %q lost its own proof: %q", target.exactPath, got)
				}
			}
		})
	}
}

func TestLinuxFileVersionUsesNFDICF(t *testing.T) {
	for _, pair := range [][2]string{
		{"a.txt", "a\uFE0F.txt"},
		{"a.txt", "a\u200B.txt"},
		{"café.txt", "CAFE\u0301.txt"},
		{"Straße.txt", "STRASSE.TXT"},
	} {
		if foldLinuxFileName(pair[0]) != foldLinuxFileName(pair[1]) {
			t.Fatalf("NFDICF did not match %q and %q", pair[0], pair[1])
		}
	}
	for _, name := range []string{"A\xff.txt", "a .txt", "a\u0600.txt", "a\uFFF9.txt", "a\U00013430.txt"} {
		if got := foldLinuxFileName(name); got != name {
			t.Fatalf("NFDICF changed %q to %q", name, got)
		}
	}
	var versions FileVersions
	root := t.TempDir()
	id := fileEntryID{parentIno: 1, leafIno: 2}
	file := modeledFileTarget(filepath.Join(root, "a.txt"), id, false, foldLinuxFileName)
	recordFileRead(t, &versions, "one", file, "a hash")
	for _, name := range []string{"a\uFE0F.txt", "a\u200B.txt"} {
		alias := modeledFileTarget(filepath.Join(root, name), id, false, foldLinuxFileName)
		if got := versions.lookupExisting("one", alias); got != "a hash" {
			t.Fatalf("casefold alias %q did not match the existing file: %q", name, got)
		}
	}
}

func TestFileWriteRefreshesAliasProofInPlace(t *testing.T) {
	var versions FileVersions
	root := t.TempDir()
	id := fileEntryID{parentIno: 1, leafIno: 2}
	original := modeledFileTarget(filepath.Join(root, "File.txt"), id, false, foldDarwinFileName)
	alias := modeledFileTarget(filepath.Join(root, "file.txt"), id, false, foldDarwinFileName)
	recordFileRead(t, &versions, "one", original, "before")
	ticket := versions.beginRead("one", original)
	published := alias
	published.entryID.leafIno = 3
	versions.recordWrite("one", alias, published, "after")
	if err := versions.finishRead(t.Context(), ticket, "before"); err != nil {
		t.Fatal(err)
	}
	if len(versions.proofs) != 1 || versions.next != 1 || len(versions.inFlight) != 0 {
		t.Fatal("alias update left a second proof, advanced the FIFO, or kept a read ticket")
	}
	if got := versions.lookupExisting("one", original); got != "" {
		t.Fatalf("old inode alias kept a proof: %q", got)
	}
	original.entryID = published.entryID
	if got := versions.lookupExisting("one", original); got != "after" {
		t.Fatalf("new inode alias proof = %q, want after", got)
	}
}

func TestFileDeletionConflictUsesRecordedDirectoryPolicy(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir(), SessionID: "one"}
	dir := filepath.Join(env.Workspace, "FoldDir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file.txt")
	writeFileFixture(t, file, "before")
	exact, err := resolveFileTarget(file)
	if err != nil {
		t.Fatal(err)
	}
	target := modeledFileTarget(exact, fileEntryID{parentIno: 1, leafIno: 2}, false, foldLinuxFileName)
	recordFileRead(t, &versions, env.SessionID, target, fileFixtureHash("before"))
	for _, path := range []string{file, dir} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, alias := range []string{"FoldDir/File.txt", "FoldDir/file\uFE0F.txt"} {
		callFileTool(t, r, env, "write", fileMutationArgs("write", alias, "", "after"), "deletion conflict")
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deleted directory should stay absent: %v", err)
		}
	}
	callFileTool(t, r, env, "write", fileMutationArgs("write", "folddir/File.txt", "", "after"), "")
	checkFileFixture(t, filepath.Join(env.Workspace, "folddir", "File.txt"), "after")
}

func modeledFileTarget(path string, id fileEntryID, leafCaseSensitive bool, foldName func(string) string) fileTarget {
	_, names := filePathParts(path)
	segments := make([]pathSegment, 0, len(names))
	for i, name := range names {
		segments = append(segments, pathSegment{name: name, caseSensitive: i < len(names)-1 || leafCaseSensitive})
	}
	return fileTarget{exactPath: path, entryID: id, segments: segments, foldName: foldName}
}

func recordFileRead(t *testing.T, versions *FileVersions, sessionID string, target fileTarget, hash string) {
	t.Helper()
	if err := versions.finishRead(t.Context(), versions.beginRead(sessionID, target), hash); err != nil {
		t.Fatal(err)
	}
}

func TestFileLeafAliasesHaveDistinctProofs(t *testing.T) {
	for _, link := range []struct {
		name string
		make func(string, string) error
	}{{"symlink", os.Symlink}, {"hardlink", os.Link}} {
		t.Run(link.name, func(t *testing.T) {
			r := New()
			env := Env{Workspace: t.TempDir()}
			path, alias := filepath.Join(env.Workspace, "file.txt"), filepath.Join(env.Workspace, "alias.txt")
			writeFileFixture(t, path, "before")
			if err := link.make(path, alias); err != nil {
				t.Skipf("cannot create %s: %v", link.name, err)
			}
			callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
			args := fileMutationArgs("edit", "alias.txt", "before", "after")
			callFileTool(t, r, env, "edit", args, "already exists")
			callFileTool(t, r, env, "read", `{"path":"alias.txt"}`, "")
			callFileTool(t, r, env, "edit", args, "")
			checkFileFixture(t, alias, "after")
			checkFileFixture(t, path, "before")
		})
	}
}

func TestIsolatedWorktreeLeafSymlinkUsesItsOwnReadProof(t *testing.T) {
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file, alias := filepath.Join(workspace, "file.txt"), filepath.Join(workspace, "alias.txt")
	writeFileFixture(t, file, "before")
	if err := os.Symlink(file, alias); err != nil {
		t.Skipf("file symlink unavailable: %v", err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	env, r := Env{Workspace: workspace, Worktree: root}, New()
	callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
	args := fileMutationArgs("edit", "alias.txt", "before", "after")
	callFileTool(t, r, env, "edit", args, "already exists")
	read := callFileTool(t, r, env, "read", `{"path":"alias.txt"}`, "")
	if read.Path != "alias.txt" || read.SHA256 != fileFixtureHash("before") {
		t.Fatalf("isolated link read = %+v", read)
	}
	callFileTool(t, r, env, "edit", args, "")
	if info, err := os.Lstat(alias); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("publication did not replace the leaf entry: %v, %v", info, err)
	}
	checkFileFixture(t, alias, "after")
	checkFileFixture(t, file, "before")
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "before", "target changed"), "")
	checkFileFixture(t, alias, "after")

	missing, dangling := filepath.Join(workspace, "missing.txt"), filepath.Join(workspace, "dangling.txt")
	if err := os.Symlink(missing, dangling); err != nil {
		t.Fatal(err)
	}
	callFileTool(t, r, env, "write", `{"path":"dangling.txt","content":"after"}`, "already exists")
	args = fileMutationArgs("write", "dangling.txt", "", "after", fileFixtureHash("before"))
	if _, err := r.Execute(t.Context(), env, "write", json.RawMessage(args)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write with proof for a dangling leaf = %v", err)
	}
	if _, err := os.Readlink(dangling); err != nil {
		t.Fatalf("dangling leaf was replaced: %v", err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling target was created: %v", err)
	}
}

func TestOlderReadCannotReplaceNewFileProof(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir(), SessionID: "one"}
	path := filepath.Join(env.Workspace, "file.txt")
	writeFileFixture(t, path, "before")
	readAcrossFileWrite(t, r, env, "file.txt", func() {
		callFileTool(t, r, env, "write", fileMutationArgs("write", "file.txt", "", "after", fileFixtureHash("before")), "")
	})
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "after", "last"), "")
	checkFileFixture(t, path, "last")
}

func TestFileReadProofSurvivesUnrelatedWrites(t *testing.T) {
	for _, outcome := range []string{"edit", "deletion conflict"} {
		t.Run(outcome, func(t *testing.T) {
			r := New()
			reader := Env{Workspace: t.TempDir(), SessionID: "reader"}
			writer := Env{Workspace: reader.Workspace, SessionID: "sibling"}
			file := filepath.Join(reader.Workspace, "a.txt")
			writeFileFixture(t, file, "before")
			readAcrossFileWrite(t, r, reader, "a.txt", func() {
				callFileTool(t, r, writer, "write", fileMutationArgs("write", "b.txt", "", "other"), "")
				callFileTool(t, r, reader, "write", fileMutationArgs("write", "c.txt", "", "other"), "")
			})
			if outcome == "edit" {
				callFileTool(t, r, reader, "edit", fileMutationArgs("edit", "a.txt", "before", "after"), "")
				checkFileFixture(t, file, "after")
				return
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			callFileTool(t, r, reader, "write", fileMutationArgs("write", "a.txt", "", "after"), "deletion conflict")
		})
	}
}

func TestFileReadProofSurvivesSiblingWriteBurst(t *testing.T) {
	r := New()
	reader := Env{Workspace: t.TempDir(), SessionID: "reader"}
	writer := Env{Workspace: reader.Workspace, SessionID: "sibling"}
	path := filepath.Join(reader.Workspace, "a.txt")
	writeFileFixture(t, path, "before")
	readAcrossFileWrite(t, r, reader, "a.txt", func() {
		for i := range 1101 {
			name := fmt.Sprintf("sibling-%d.txt", i)
			callFileTool(t, r, writer, "write", fileMutationArgs("write", name, "", "other"), "")
		}
		callFileTool(t, r, reader, "write", fileMutationArgs("write", "own.txt", "", "other"), "")
	})
	callFileTool(t, r, reader, "write", fileMutationArgs("write", "a.txt", "", "after"), "")
	checkFileFixture(t, path, "after")
}

func readAcrossFileWrite(t *testing.T, r *Registry, env Env, name string, write func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	observed, resume := make(chan struct{}), make(chan struct{}, 1)
	defer close(resume)
	var paused bool
	readContext := fileCheckContext{Context: ctx, check: func() {
		if !paused {
			paused = true
			close(observed)
			<-resume
		}
	}}
	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := r.tools["read"].Handler(readContext, env, json.RawMessage(fmt.Sprintf(`{"path":%q}`, name)))
		done <- outcome{value, err}
	}()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("read did not observe the original contents")
	}
	write()
	resume <- struct{}{}
	select {
	case got := <-done:
		if got.err != nil || got.value.(readPage).SHA256 != fileFixtureHash("before") {
			t.Fatalf("earlier read = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("earlier read did not finish")
	}
}

func TestOldFileReadStaysInvalidAfterEviction(t *testing.T) {
	var versions FileVersions
	root := t.TempDir()
	target := fileTarget{exactPath: filepath.Join(root, "file")}
	ticket := versions.beginRead("one", target)
	versions.recordWrite("one", target, target, "after")
	for i := range 300 {
		other := fileTarget{exactPath: filepath.Join(root, fmt.Sprintf("file-%d", i))}
		versions.recordWrite("one", other, other, "other")
	}
	if hash := versions.lookupExisting("one", target); hash != "" {
		t.Fatalf("replacement proof was not evicted: %q", hash)
	}
	if err := versions.finishRead(t.Context(), ticket, "before"); err != nil {
		t.Fatal(err)
	}
	if hash := versions.lookupExisting("one", target); hash != "" {
		t.Fatalf("older read was restored after eviction: %q", hash)
	}
	recordFileRead(t, &versions, "one", target, "after")
	if hash := versions.lookupExisting("one", target); hash != "after" {
		t.Fatalf("fresh read proof = %q, want after", hash)
	}
}

func TestConcurrentFileWritesCheckProofUnderTheMutationLock(t *testing.T) {
	versions := &FileVersions{}
	r := NewWithFileVersions(versions)
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "file.txt")
	writeFileFixture(t, path, "before")
	start := make(chan struct{})
	type outcome struct {
		content string
		err     error
	}
	results := make(chan outcome, 2)
	for _, content := range []string{"first complete write", "second complete write"} {
		env := env
		env.SessionID = content
		callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
		go func() {
			<-start
			args := fileMutationArgs("write", "file.txt", "", content)
			_, err := NewWithFileVersions(versions).Execute(t.Context(), env, "write", json.RawMessage(args))
			results <- outcome{content, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || second.err == nil || !strings.Contains(second.err.Error(), "changed since read") {
		t.Fatalf("concurrent writes = %+v and %+v", first, second)
	}
	checkFileFixture(t, path, first.content)
}

func TestFileProofFIFOIsBoundedAcrossSessions(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	first := Env{Workspace: t.TempDir(), SessionID: "first"}
	second := Env{Workspace: first.Workspace, SessionID: "second"}
	for i := range 256 {
		name := fmt.Sprintf("file-%d.txt", i)
		writeFileFixture(t, filepath.Join(first.Workspace, name), "same contents")
		env := second
		if i == 0 {
			env = first
		}
		callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":%q}`, name), "")
	}
	callFileTool(t, r, first, "read", `{"path":"file-0.txt"}`, "")
	writeFileFixture(t, filepath.Join(first.Workspace, "new.txt"), "same contents")
	callFileTool(t, r, second, "read", `{"path":"new.txt"}`, "")
	if got := len(versions.proofs); got != 256 {
		t.Fatalf("cached proofs = %d, want 256", got)
	}
	r = NewWithFileVersions(&versions)
	callFileTool(t, r, first, "write", `{"path":"file-0.txt","content":"changed"}`, "already exists")
	callFileTool(t, r, first, "write", `{"path":"file-1.txt","content":"changed"}`, "already exists")
	callFileTool(t, r, second, "write", `{"path":"file-1.txt","content":"changed"}`, "")
}

func TestFileEditBOMAndMixedNewlines(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "file.txt")
	const before = "\ufeffstart\nold A\nold B\nnext\r\nold A\r\nold B\r\nend\nneedle\r\n"
	writeFileFixture(t, path, before)
	read := callFileTool(t, r, env, "read", `{"path":"file.txt","offset":2,"limit":2}`, "")
	if read.SHA256 != fileFixtureHash(before) || read.Content != "old A\nold B" || read.Offset != 2 || read.TotalLines != 9 {
		t.Fatalf("line range = %+v", read)
	}
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "missing", "unused"), "matched 0 times")
	args := fileMutationArgs("edit", "file.txt", "\ufeffold A\r\nold B", "new A\nnew B")
	callFileTool(t, r, env, "edit", args, "matched 2 times")
	checkFileFixture(t, path, before)
	const changed = "\ufeffstart\nnew A\nnew B\nnext\r\nnew A\r\nnew B\r\nend\nneedle\r\n"
	got := callFileTool(t, r, env, "edit", strings.TrimSuffix(args, "}")+`,"all":true}`, "")
	checkFileFixture(t, path, changed)
	if got.SHA256 != fileFixtureHash(changed) || !strings.Contains(got.Diff, "+new A\n+new B\n") {
		t.Fatalf("mixed-newline edit = %+v", got)
	}
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", "file.txt", "needle", "first\nsecond"), "")
	checkFileFixture(t, path, strings.Replace(changed, "needle", "first\r\nsecond", 1))
}

func TestFileSizeLimits(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "large.txt")
	oversized := strings.Repeat("x", fileSizeLimit+1)
	writeFileFixture(t, path, oversized)
	for _, tool := range []string{"write", "edit"} {
		callFileTool(t, r, env, tool, fileMutationArgs(tool, "large.txt", "x", "small", fileFixtureHash(oversized)), "file exceeds 8388608 bytes")
	}
	checkFileFixture(t, path, oversized)
	callFileTool(t, r, env, "write", fileMutationArgs("write", "new/file.txt", "", oversized), "write exceeds 8 MiB")
	if _, err := os.Lstat(filepath.Join(env.Workspace, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized write created a parent directory: %v", err)
	}
	const before = "\ufeffold\r\ntext"
	writeFileFixture(t, path, before)
	callFileTool(t, r, env, "read", `{"path":"large.txt"}`, "")
	line := strings.Repeat("x", fileSizeLimit-len("\ufeff\r\nZ"))
	callFileTool(t, r, env, "edit", fileMutationArgs("edit", "large.txt", "old\ntext", line+"x\nZ"), "write exceeds 8 MiB")
	checkFileFixture(t, path, before)
	got := callFileTool(t, r, env, "edit", fileMutationArgs("edit", "large.txt", "old\ntext", line+"\nZ"), "")
	want := "\ufeff" + line + "\r\nZ"
	checkFileFixture(t, path, want)
	if got.SHA256 != fileFixtureHash(want) || len(got.Diff) > 12000 {
		t.Fatalf("file at the size limit returned hash %q and %d diff bytes", got.SHA256, len(got.Diff))
	}
}

func TestFileProofRequiresSuccessfulReadAndWrite(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "file.txt")
	writeFileFixture(t, path, "\xff")
	callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "not UTF-8 text")
	callFileTool(t, r, env, "write", `{"path":"file.txt","content":"after"}`, "already exists")
	callFileTool(t, r, env, "read", `{"path":"."}`, "not a regular file")
	for _, tool := range []string{"write", "edit"} {
		callFileTool(t, r, env, tool, fileMutationArgs(tool, ".", "before", "after", fileFixtureHash("before")), "not a regular file")
	}
	writeFileFixture(t, path, "before")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readContext := fileCheckContext{Context: ctx, check: cancel}
	if _, err := r.tools["read"].Handler(readContext, env, json.RawMessage(`{"path":"file.txt"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read = %v", err)
	}
	if len(versions.inFlight) != 0 {
		t.Fatal("failed or canceled reads left tickets in flight")
	}
	callFileTool(t, r, env, "write", `{"path":"file.txt","content":"after"}`, "already exists")
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	writeContext := fileCheckContext{Context: ctx, check: func() {
		if stagedFileExists(t, env.Workspace) {
			cancel()
		}
	}}
	args := fileMutationArgs("write", "file.txt", "", "after", fileFixtureHash("before"))
	if _, err := r.tools["write"].Handler(writeContext, env, json.RawMessage(args)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write = %v", err)
	}
	checkFileFixture(t, path, "before")
	if stagedFileExists(t, env.Workspace) {
		t.Fatal("canceled write left its staged file")
	}
	callFileTool(t, r, env, "write", `{"path":"file.txt","content":"after"}`, "already exists")
}

func TestFileProofDoesNotAllowPlanMutations(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir(), ReadOnly: true}
	path := filepath.Join(env.Workspace, "file.txt")
	writeFileFixture(t, path, "before")
	read := callFileTool(t, r, env, "read", `{"path":"file.txt"}`, "")
	for _, def := range r.Definitions(env) {
		if def.Name == "write" || def.Name == "edit" {
			t.Fatalf("plan advertises %s", def.Name)
		}
	}
	for _, tool := range []string{"write", "edit"} {
		callFileTool(t, r, env, tool, fileMutationArgs(tool, "file.txt", "before", "after", read.SHA256), "unavailable in plan mode")
	}
	checkFileFixture(t, path, "before")
}

type fileCheckContext struct {
	context.Context
	check func()
}

func (c fileCheckContext) Err() error {
	c.check()
	return c.Context.Err()
}

type fileToolOutput struct {
	Path, Content, Diff, SHA256 string
	Offset                      int
	TotalLines                  int `json:"total_lines"`
}

func callFileTool(t *testing.T, r *Registry, env Env, tool, args, wantErr string) fileToolOutput {
	t.Helper()
	result, err := r.Execute(t.Context(), env, tool, json.RawMessage(args))
	if wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%s = %v, want error containing %q", tool, err, wantErr)
		}
		return fileToolOutput{}
	}
	if err != nil || result.Failed {
		t.Fatalf("%s failed: %v %s", tool, err, result.Text)
	}
	var output fileToolOutput
	if err := json.Unmarshal([]byte(result.Text), &output); err != nil {
		t.Fatal(err)
	}
	return output
}

func fileMutationArgs(tool, path, old, content string, expected ...string) string {
	proof := ""
	if len(expected) != 0 {
		proof = fmt.Sprintf(`,"expected_sha256":%q`, expected[0])
	}
	if tool == "edit" {
		return fmt.Sprintf(`{"path":%q,"old_text":%q,"new_text":%q%s}`, path, old, content, proof)
	}
	return fmt.Sprintf(`{"path":%q,"content":%q%s}`, path, content, proof)
}

func fileFixtureHash(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

func writeFileFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkFileFixture(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("file %q = %q (%d bytes), %v, want %q (%d bytes)", path, got[:min(120, len(got))], len(got), err, want[:min(120, len(want))], len(want))
	}
}

func checkFilePermission(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != mode {
		t.Fatalf("%s permissions = %o, want %o", path, got, mode)
	}
}

func makeFileDirectoryAlias(t *testing.T, target, alias string) {
	t.Helper()
	if err := os.Symlink(target, alias); err == nil {
		return
	} else if runtime.GOOS != "windows" {
		t.Skipf("symlink unavailable: %v", err)
	}
	if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, target).CombinedOutput(); err != nil {
		t.Skipf("directory link unavailable: %v: %s", err, output)
	}
}

func stagedFileExists(t *testing.T, dir string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".starscode-write-") {
			return true
		}
	}
	return false
}
