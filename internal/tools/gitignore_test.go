package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitignorePatternSyntax(t *testing.T) {
	for _, test := range []struct {
		rule   string
		path   string
		dir    bool
		ignore bool
	}{
		{"*.tmp", "nested/write.tmp", false, true},
		{"*.tmp", "nested/write.TMP", false, false},
		{"/one.txt", "one.txt", false, true},
		{"/one.txt", "nested/one.txt", false, false},
		{"folder/one.txt", "folder/one.txt", false, true},
		{"folder/one.txt", "nested/folder/one.txt", false, false},
		{"name/", "nested/name", true, true},
		{"name/", "nested/name", false, false},
		{"**/x", "x", false, true},
		{"**/x", "a/b/x", false, true},
		{"a/**/b", "a/b", false, true},
		{"a/**/b", "a/x/y/b", false, true},
		{"a/**", "a", true, false},
		{"a/**", "a/x/y\nz", false, true},
		{"/**", "a/x/y", false, true},
		{"a/***/b", "a/b", false, false},
		{"a/***/b", "a/x/b", false, true},
		{"a/***/b", "a/x/y/b", false, false},
		{"a/b**/x", "a/b/c/x", false, false},
		{"a/*.txt", "a/b/c.txt", false, false},
		{"a/?.txt", "a/中.txt", false, true},
		{"a/[a-c][0-9]?.txt", "a/c8中.txt", false, true},
		{"a/[a-c][0-9]?.txt", "a/d8中.txt", false, false},
		{"a/[!x]/b", "a/y/b", false, true},
		{"a/[!x]/b", "a/x/b", false, false},
		{"a/[!x]/b", "a///b", false, false},
		{"a/[.-0]/b", "a/0/b", false, true},
		{"a/[.-0]/b", "a///b", false, false},
		{"a/[/]/b", "a///b", false, false},
		{"[]-]", "]", false, true},
		{"[]-]", "-", false, true},
		{`\#tag`, "#tag", false, true},
		{`\!tag`, "!tag", false, true},
		{`\*`, "*", false, true},
		{`\*`, "anything", false, false},
		{" #tag ", " #tag", false, true},
		{" #tag ", "#tag", false, false},
		{`trail\   `, "trail ", false, true},
		{`trail\   `, "trail", false, false},
		{`trail\\ `, `trail\`, false, true},
	} {
		t.Run(test.rule+" matches "+test.path, func(t *testing.T) {
			rules, bad := parseIgnoreRules("# comment\r\n\r\n" + test.rule + "\r\n")
			if bad || len(rules) != 1 {
				t.Fatalf("rules = %v, malformed = %v", rules, bad)
			}
			if got := ignoredByRules([]ignoreLayer{{rules: rules}}, test.path, test.dir); got != test.ignore {
				t.Fatalf("ignore = %v, want %v", got, test.ignore)
			}
		})
	}
}

func TestGitignorePrecedence(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	writeSearchFixture(t, parent, ".gitignore", "/workspace/\n*.txt\n")
	files := map[string]string{
		".gitignore":                "/data/*\n!/data/.gitkeep\n*.tmp\n/root-only.txt\n",
		"data/.gitkeep":             "",
		"data/nested/.gitignore":    "[unclosed\n",
		"data/nested/not-visible":   "needle\n",
		"data/private.txt":          "needle\n",
		"left/.gitignore":           "keep.tmp\n!keep.tmp\nleft-only.txt\n",
		"left/drop.tmp":             "",
		"left/keep.tmp":             "needle\n",
		"left/left-only.txt":        "",
		"left/nested/left-only.txt": "",
		"left/nested/visible.txt":   "needle\n",
		"nested-project/.git":       "gitdir: elsewhere\n",
		"nested-project/drop.tmp":   "",
		"nested-repo/.git/hooks/x":  "needle\n",
		"nested-repo/drop.tmp":      "",
		"outside-visible.txt":       "needle\n",
		"right/keep.tmp":            "",
		"right/left-only.txt":       "",
		"right/root-only.txt":       "",
		"root-only.txt":             "",
	}
	for name, content := range files {
		writeSearchFixture(t, workspace, name, content)
	}
	reg := New()
	result, got := executeSearch(t, reg, workspace, "glob", `{"pattern":"**"}`)
	want := completeSearchReport(searchReport{
		Matches: searchPaths(workspace, ".gitignore", "data/.gitkeep", "left/.gitignore", "left/keep.tmp",
			"left/nested/visible.txt", "nested-project/.git", "outside-visible.txt", "right/left-only.txt", "right/root-only.txt"),
		ScannedFiles: 9, SkippedIgnored: 10,
	})
	checkSearchReport(t, got, want)

	for _, path := range []string{"left/nested", filepath.Join(workspace, "left", "nested")} {
		args, err := json.Marshal(map[string]any{"pattern": "*.txt", "path": path})
		if err != nil {
			t.Fatal(err)
		}
		_, got := executeSearch(t, reg, workspace, "glob", string(args))
		checkSearchReport(t, got, completeSearchReport(searchReport{
			Matches: searchPaths(workspace, "left/nested/visible.txt"), ScannedFiles: 1, SkippedIgnored: 1,
		}))
	}
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":".","path":"left/keep.tmp"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{
		Matches: searchPaths(workspace, "left/keep.tmp"), ScannedFiles: 1,
	}))
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":"keep.tmp","path":"left/keep.tmp"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{ScannedFiles: 1}))
	_, got = executeSearch(t, reg, workspace, "grep", `{"pattern":"needle","path":"right/keep.tmp"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))

	writeSearchFixture(t, workspace, ".gitignore", strings.Replace(files[".gitignore"], "/data/*", "/data/", 1))
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":"**"}`)
	want.Matches = append(want.Matches[:1], want.Matches[2:]...)
	want.ScannedFiles--
	want.SkippedIgnored--
	checkSearchReport(t, got, want)
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":".","path":"data/.gitkeep"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))

	if !strings.Contains(result.Text, `"ignore_errors":0`) {
		t.Fatalf("complete result omitted a zero counter: %s", result.Text)
	}
}

func TestSearchBadGitignoreFiles(t *testing.T) {
	workspace := t.TempDir()
	writeSearchFixture(t, workspace, ".gitignore", "*.tmp\n")
	for _, test := range []struct{ dir, rules string }{
		{"oversized", "keep.txt\n" + strings.Repeat("x", searchFileBytes)},
		{"with-nul", "keep.txt\n\x00"},
		{"utf8", "keep.txt\n\xff"},
		{"malformed", "[unclosed\n[x-a]\n\\\nkeep.txt\n"},
		{"denied", "keep.txt\n"},
	} {
		writeSearchFixture(t, workspace, test.dir+"/.gitignore", test.rules)
		writeSearchFixture(t, workspace, test.dir+"/keep.txt", "needle\n")
		writeSearchFixture(t, workspace, test.dir+"/drop.tmp", "needle\n")
	}
	writeSearchFixture(t, workspace, "sibling/keep.txt", "needle\n")
	denied := denySearchRead(t, filepath.Join(workspace, "denied", ".gitignore"))

	reg := New()
	_, got := executeSearch(t, reg, workspace, "glob", `{"pattern":"**/*.txt"}`)
	want := completeSearchReport(searchReport{
		Matches:      searchPaths(workspace, "oversized/keep.txt", "sibling/keep.txt", "utf8/keep.txt", "with-nul/keep.txt"),
		ScannedFiles: 10, SkippedIgnored: 7, IgnoreErrors: 4,
	})
	if denied {
		want.Matches = append(searchPaths(workspace, "denied/keep.txt"), want.Matches...)
		want.ScannedFiles++
		want.SkippedIgnored--
		want.IgnoreErrors++
	}
	checkSearchReport(t, got, want)
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":"**/*.txt","respect_gitignore":false}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{
		Matches:      searchPaths(workspace, "denied/keep.txt", "malformed/keep.txt", "oversized/keep.txt", "sibling/keep.txt", "utf8/keep.txt", "with-nul/keep.txt"),
		ScannedFiles: 17,
	}))
}

func TestSearchGitignoreFilenameCase(t *testing.T) {
	workspace := t.TempDir()
	writeSearchFixture(t, workspace, ".GitIgnore", "*.tmp\n")
	writeSearchFixture(t, workspace, "drop.tmp", "needle\n")
	writeSearchFixture(t, workspace, "keep.TMP", "needle\n")
	if _, err := os.Lstat(filepath.Join(workspace, ".gitignore")); errors.Is(err, os.ErrNotExist) {
		t.Skip("requires a case-insensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	reg := New()
	_, got := executeSearch(t, reg, workspace, "glob", `{"pattern":"**"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{
		Matches: searchPaths(workspace, ".GitIgnore", "keep.TMP"), ScannedFiles: 2, SkippedIgnored: 1,
	}))
	_, got = executeSearch(t, reg, workspace, "glob", `{"pattern":".","path":"drop.tmp"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))
}

func TestSearchGitignoreBOM(t *testing.T) {
	const firstRule = "\uFEFFbuild/\n#"
	for _, test := range []struct {
		name, rules string
		ignored     bool
		ignoreErrs  int
	}{
		{"single BOM", "\uFEFFbuild/\n", true, 0},
		{"double BOM", "\uFEFF\uFEFFbuild/\n", false, 0},
		{"later BOM", "# comment\n\uFEFFbuild/\n", false, 0},
		{"at byte limit", firstRule + strings.Repeat("x", searchFileBytes-len(firstRule)), true, 0},
		{"over byte limit", firstRule + strings.Repeat("x", searchFileBytes-len(firstRule)+1), false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			writeSearchFixture(t, workspace, ".gitignore", test.rules)
			writeSearchFixture(t, workspace, "build/a.txt", "needle\n")
			writeSearchFixture(t, workspace, "kept.txt", "needle\n")
			_, got := executeSearch(t, New(), workspace, "glob", `{"pattern":"**/*.txt"}`)
			want := searchReport{Matches: searchPaths(workspace, "build/a.txt", "kept.txt"), ScannedFiles: 3, IgnoreErrors: test.ignoreErrs}
			if test.ignored {
				want = searchReport{Matches: searchPaths(workspace, "kept.txt"), ScannedFiles: 2, SkippedIgnored: 1}
			}
			checkSearchReport(t, got, completeSearchReport(want))
		})
	}

	rules, malformed := parseIgnoreRules("\uFEFF\uFEFFbuild/\n\uFEFFlater/\n")
	layers := []ignoreLayer{{rules: rules}}
	if malformed || !ignoredByRules(layers, "\uFEFFbuild", true) || !ignoredByRules(layers, "\uFEFFlater", true) {
		t.Fatal("a BOM after the first byte sequence was lost")
	}
}
