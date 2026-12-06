package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	searchFileBytes  = 1 << 20
	searchLineBytes  = 1000
	searchFileLimit  = 10000
	unknownEntryMode = ^fs.FileMode(0)
)

type searchReport struct {
	Matches           []string `json:"matches"`
	Truncated         bool     `json:"truncated"`
	TruncationReasons []string `json:"truncation_reasons"`
	ScannedFiles      int      `json:"scanned_files"`
	SkippedIgnored    int      `json:"skipped_ignored"`
	SkippedNonRegular int      `json:"skipped_non_regular"`
	SkippedUnreadable int      `json:"skipped_unreadable"`
	SkippedOversized  int      `json:"skipped_oversized"`
	SkippedNonText    int      `json:"skipped_non_text"`
	IgnoreErrors      int      `json:"ignore_errors"`
}

func (p *searchReport) truncate(reason string) {
	p.Truncated = true
	p.TruncationReasons = append(p.TruncationReasons, reason)
}

func (p searchReport) result(maxBytes int) (JSONResult, error) {
	full, _ := json.Marshal(p)
	digest := sha256.Sum256(full)
	if len(full) > maxBytes {
		p.truncate("output_limit")
		matches := p.Matches
		p.Matches = nil
		empty, _ := json.Marshal(p)
		if len(empty) > maxBytes {
			return JSONResult{}, fmt.Errorf("search report metadata exceeds the %d-byte output limit", maxBytes)
		}
		// Measure the same JSON encoding that Registry.Execute will use.
		n := sort.Search(len(matches), func(i int) bool {
			p.Matches = matches[:i+1]
			encoded, _ := json.Marshal(p)
			return len(encoded) > maxBytes
		})
		p.Matches = nil
		if n > 0 {
			p.Matches = matches[:n]
		}
	}
	return JSONResult{Value: p, Failed: false, outputDigest: digest}, nil
}

func (r *Registry) search() {
	schema := Schema(`{"path":{"type":"string"},"pattern":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1,"maximum":1000,"default":100},"respect_gitignore":{"type":"boolean","default":true}}`, "pattern")
	for _, tool := range []struct{ name, description string }{
		{"glob", "Find workspace files by glob. ** matches nested directories. Respects .gitignore by default."},
		{"grep", "Search UTF-8 workspace files by Go regular expression. Respects .gitignore by default."},
	} {
		r.Register(Tool{Name: tool.name, Description: tool.description, ReadOnly: true, Schema: schema, Handler: func(ctx context.Context, env Env, raw json.RawMessage) (any, error) {
			return runSearch(ctx, env, raw, tool.name == "grep", r.MaxOutput)
		}})
	}
}

type workspaceSearch struct {
	root             *os.Root
	base             string
	pattern          *regexp.Regexp
	grep             bool
	isolated         bool
	respectGitignore bool
	limit            int
	report           searchReport
}

func runSearch(ctx context.Context, env Env, raw json.RawMessage, grep bool, maxOutput int) (JSONResult, error) {
	var args struct {
		Path             string          `json:"path"`
		Pattern          string          `json:"pattern"`
		Limit            json.RawMessage `json:"limit"`
		RespectGitignore bool            `json:"respect_gitignore"`
	}
	args.RespectGitignore = true
	if err := Decode(raw, &args); err != nil {
		return JSONResult{}, err
	}
	if args.Pattern == "" {
		return JSONResult{}, errors.New("pattern is required")
	}
	limit := 100
	if len(args.Limit) > 0 {
		value := string(args.Limit)
		if strings.Trim(strings.TrimPrefix(value, "-"), "0123456789") != "" {
			return JSONResult{}, errors.New("limit must be an integer")
		}
		if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= 1000 {
			limit = n
		}
	}
	pattern := args.Pattern
	if !grep {
		pattern = regexp.QuoteMeta(filepath.ToSlash(pattern))
		pattern = strings.NewReplacer(`\*\*/`, `(?s:.*/)?`, `\*\*`, `(?s:.*)`, `\*`, `[^/]*`, `\?`, `[^/]`).Replace(pattern)
		pattern = "^" + pattern + "$"
	}
	matcher, err := regexp.Compile(pattern)
	if err != nil {
		return JSONResult{}, err
	}
	if env.Workspace == "" {
		return JSONResult{}, errors.New("search workspace is required")
	}
	workspace, err := filepath.Abs(env.Workspace)
	if err != nil {
		return JSONResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return JSONResult{}, err
	}
	root := env.Worktree
	if root == nil {
		root, err = os.OpenRoot(workspace)
		if err != nil {
			return JSONResult{}, fmt.Errorf("open search workspace: %w", err)
		}
		defer root.Close()
	} else {
		if _, err := env.FilePath(orSearchRoot(args.Path)); err != nil {
			return JSONResult{}, err
		}
		workspace = root.Name()
	}
	workspaceInfo, err := root.Stat(".")
	if err != nil {
		return JSONResult{}, fmt.Errorf("stat search workspace: %w", err)
	}
	start, err := searchPathParts(workspace, workspaceInfo, args.Path)
	if err != nil {
		return JSONResult{}, err
	}

	scan := workspaceSearch{
		root: root, pattern: matcher, grep: grep, limit: limit,
		isolated:         env.Worktree != nil,
		respectGitignore: args.RespectGitignore,
		report:           searchReport{TruncationReasons: []string{}},
	}
	if err := scan.start(ctx, start, !scan.isolated && searchWorkspacePruned(workspace, workspaceInfo, os.ReadDir)); err != nil {
		return JSONResult{}, err
	}
	result, err := scan.report.result(maxOutput)
	if ctx.Err() != nil {
		return JSONResult{}, ctx.Err()
	}
	return result, err
}

func orSearchRoot(path string) string {
	if path == "" {
		return "."
	}
	return path
}

type searchPath struct {
	parts     []string
	route     []int
	mustBeDir bool
}

func searchPathParts(workspace string, workspaceInfo fs.FileInfo, input string) (searchPath, error) {
	outside := fmt.Errorf("search path %q is outside the workspace", input)
	volume := filepath.VolumeName(input)
	absolute := filepath.IsAbs(input)
	if !absolute && (volume != "" || (input != "" && os.IsPathSeparator(input[0]))) {
		return searchPath{}, outside
	}
	start := searchPath{parts: splitSearchPath(input[len(volume):])}
	if input != "" {
		last := filepath.Base(input)
		start.mustBeDir = os.IsPathSeparator(input[len(input)-1]) || last == "." || last == ".."
	}
	if absolute {
		workspaceVolume := filepath.VolumeName(workspace)
		workspaceParts := splitSearchPath(workspace[len(workspaceVolume):])
		n := len(workspaceParts)
		if len(start.parts) < n || !strings.EqualFold(filepath.ToSlash(volume), filepath.ToSlash(workspaceVolume)) ||
			!sameSearchWorkspacePrefix(workspaceInfo, workspaceVolume, volume, workspaceParts, start.parts[:n], os.Lstat) {
			return searchPath{}, outside
		}
		start.parts = start.parts[n:]
	}
	// Preserve raw components for link checks, and record which components
	// remain ancestors of the search start after processing "..".
	for i, part := range start.parts {
		if part == ".." {
			if len(start.route) == 0 {
				return searchPath{}, outside
			}
			start.route = start.route[:len(start.route)-1]
		} else {
			if !filepath.IsLocal(part) {
				return searchPath{}, fmt.Errorf("invalid search path component %q", part)
			}
			start.route = append(start.route, i)
		}
	}
	return start, nil
}

func sameSearchWorkspacePrefix(workspaceInfo fs.FileInfo, workspaceVolume, prefixVolume string, workspace, prefix []string, lstat func(string) (fs.FileInfo, error)) bool {
	if slices.Equal(prefix, workspace) {
		return true
	}
	// The shared prefix is already part of the configured workspace path.
	// After the spelling diverges, each component must name the same directory directly.
	workspacePath := workspaceVolume + string(filepath.Separator)
	path := prefixVolume + string(filepath.Separator)
	different := false
	for i, part := range prefix {
		different = different || part != workspace[i]
		if different && !filepath.IsLocal(part) {
			return false
		}
		path = filepath.Join(path, part)
		workspacePath = filepath.Join(workspacePath, workspace[i])
		if !different {
			continue
		}
		info, err := lstat(path)
		if err != nil || info.Mode().Type() != fs.ModeDir {
			return false
		}
		expected := workspaceInfo
		if i < len(workspace)-1 {
			expected, err = os.Stat(workspacePath)
			if err != nil {
				return false
			}
		}
		if !os.SameFile(expected, info) {
			return false
		}
	}
	return true
}

func splitSearchPath(path string) []string {
	parts := strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' })
	return slices.DeleteFunc(parts, func(part string) bool { return part == "." })
}

func searchWorkspacePruned(workspace string, info fs.FileInfo, readDir func(string) ([]os.DirEntry, error)) bool {
	name := filepath.Base(workspace)
	parent := filepath.Dir(workspace)
	if parent == workspace {
		return hardSkippedDirectory(name)
	}
	entries, err := readDir(parent)
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			candidate, err := entry.Info()
			if err == nil && candidate.Mode().Type() == fs.ModeDir && os.SameFile(info, candidate) {
				return hardSkippedDirectory(entry.Name())
			}
		}
	} else {
		for _, skipped := range hardSkippedDirectories {
			candidate, err := os.Lstat(filepath.Join(parent, skipped))
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) && strings.EqualFold(name, skipped) {
					return true
				}
				continue
			}
			if candidate.Mode().Type() == fs.ModeDir && os.SameFile(info, candidate) {
				return true
			}
		}
	}
	return hardSkippedDirectory(name)
}

func (s *workspaceSearch) start(ctx context.Context, start searchPath, pruned bool) error {
	path, mode := ".", fs.ModeDir
	route := start.route
	var rules []ignoreLayer
	for i, part := range start.parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if part == ".." {
			if err := s.checkTraversal(path); err != nil {
				if errors.Is(err, fs.ErrPermission) {
					s.report.SkippedUnreadable++
					return nil
				}
				return fmt.Errorf("search path %q: %w", path, err)
			}
			path = filepath.Dir(path)
			continue
		}
		child := filepath.Join(path, part)
		info, err := s.root.Lstat(child)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				s.report.SkippedUnreadable++
				return nil
			}
			return fmt.Errorf("search path %q: %w", child, err)
		}
		mode = info.Mode().Type()
		if mode != fs.ModeDir && !mode.IsRegular() {
			return fmt.Errorf("search path %q contains a link or special file", child)
		}
		if mode != fs.ModeDir && (i+1 < len(start.parts) || start.mustBeDir) {
			return fmt.Errorf("search path %q is not a directory", child)
		}
		if !pruned && len(route) > 0 && route[0] == i {
			entries, err := readSearchDirectory(s.root, path)
			if err != nil {
				s.report.SkippedUnreadable++
				return nil
			}
			name, err := s.explicitEntryName(ctx, path, part, info, entries)
			if err != nil {
				return fmt.Errorf("search path %q: %w", child, err)
			}
			child = filepath.Join(path, name)
			route = route[1:]
			rules = append(rules, s.readIgnore(path))
			pruned = searchIgnored(child, mode == fs.ModeDir, rules)
		}
		path = child
	}
	if pruned {
		s.report.SkippedIgnored++
		return nil
	}
	s.base = path
	s.walk(ctx, path, mode, rules)
	return ctx.Err()
}

func (s *workspaceSearch) checkTraversal(path string) error {
	_, err := s.root.Lstat(path + "/.")
	if runtime.GOOS == "windows" || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// Go's Unix Root opens intermediate directories for reading. A native
	// lookup of "/." can traverse an execute-only directory. Verify its identity
	// against the directory in the opened root before accepting that lookup.
	dir, err := s.root.Lstat(path)
	if err != nil {
		return err
	}
	if dir.Mode().Type() != fs.ModeDir {
		return errors.New("directory changed before traversal")
	}
	entered, err := os.Lstat(filepath.Join(s.root.Name(), path) + "/.")
	if err != nil {
		return err
	}
	if !os.SameFile(dir, entered) {
		return errors.New("directory changed before traversal")
	}
	return nil
}

type searchEntry struct {
	name string
	mode fs.FileMode
}

func (s *workspaceSearch) explicitEntryName(ctx context.Context, dir, name string, requested fs.FileInfo, entries []searchEntry) (string, error) {
	if _, found := slices.BinarySearchFunc(entries, name, func(e searchEntry, name string) int {
		return strings.Compare(e.name, name)
	}); found {
		return name, nil
	}
	// Filesystems can resolve case variants and other aliases, including NTFS
	// short names. Apply filters to the real directory entry name.
	mode := requested.Mode().Type()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if entry.mode != unknownEntryMode && entry.mode != mode {
			continue
		}
		info, err := s.root.Lstat(filepath.Join(dir, entry.name))
		if err == nil && os.SameFile(requested, info) {
			return entry.name, nil
		}
	}
	return "", fs.ErrNotExist
}

func (s *workspaceSearch) entryMode(path string, known fs.FileMode) (fs.FileMode, error) {
	if known != unknownEntryMode {
		return known, nil
	}
	info, err := s.root.Lstat(path)
	if err != nil {
		return 0, err
	}
	return info.Mode().Type(), nil
}

var hardSkippedDirectories = [...]string{".git", ".cache", "node_modules"}

func hardSkippedDirectory(name string) bool {
	return slices.Contains(hardSkippedDirectories[:], name)
}

func searchIgnored(path string, dir bool, rules []ignoreLayer) bool {
	return dir && hardSkippedDirectory(filepath.Base(path)) || ignoredByRules(rules, filepath.ToSlash(path), dir)
}

func (s *workspaceSearch) skip(path string, mode fs.FileMode, rules []ignoreLayer) bool {
	dir := mode == fs.ModeDir
	if !dir && !mode.IsRegular() {
		s.report.SkippedNonRegular++
		return true
	}
	if s.isolated && worktreeGitEntry(filepath.Base(path)) || searchIgnored(path, dir, rules) {
		s.report.SkippedIgnored++
		return true
	}
	return false
}

func (s *workspaceSearch) walk(ctx context.Context, path string, mode fs.FileMode, rules []ignoreLayer) {
	if ctx.Err() != nil {
		return
	}
	if mode.IsRegular() {
		s.scanFile(ctx, path)
		return
	}
	entries, err := readSearchDirectory(s.root, path)
	if err != nil {
		s.report.SkippedUnreadable++
		return
	}
	if ctx.Err() != nil {
		return
	}
	rules = append(rules, s.readIgnore(path))
	for _, entry := range entries {
		if s.report.Truncated || ctx.Err() != nil {
			return
		}
		child := filepath.Join(path, entry.name)
		mode, err := s.entryMode(child, entry.mode)
		if err != nil {
			s.report.SkippedUnreadable++
			continue
		}
		if !s.skip(child, mode, rules) {
			s.walk(ctx, child, mode, rules)
		}
	}
}

func (s *workspaceSearch) scanFile(ctx context.Context, path string) {
	if s.report.ScannedFiles == searchFileLimit {
		s.report.truncate("scan_limit")
		return
	}
	s.report.ScannedFiles++
	display := path
	if !s.isolated {
		display = filepath.Join(s.root.Name(), path)
	}
	if !s.grep {
		relative := "."
		if path != s.base {
			relative = strings.TrimPrefix(filepath.ToSlash(path), searchDirectoryPrefix(s.base))
		}
		if s.pattern.MatchString(relative) {
			s.match(display)
		}
		return
	}
	data, err := readSearchFile(s.root, path)
	switch {
	case err != nil:
		s.report.SkippedUnreadable++
	case len(data) > searchFileBytes:
		s.report.SkippedOversized++
	case !searchText(data):
		s.report.SkippedNonText++
	default:
		lineNumber := 0
		for line := range bytes.Lines(data) {
			if ctx.Err() != nil {
				return
			}
			lineNumber++
			line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			if s.pattern.Match(line) {
				end := min(len(line), searchLineBytes)
				for end < len(line) && !utf8.RuneStart(line[end]) {
					end--
				}
				s.match(fmt.Sprintf("%s:%d:%s", display, lineNumber, line[:end]))
				if s.report.Truncated {
					return
				}
			}
		}
	}
}

func (s *workspaceSearch) match(value string) {
	s.report.Matches = append(s.report.Matches, value)
	if len(s.report.Matches) == s.limit {
		s.report.truncate("match_limit")
	}
}

func searchDirectoryPrefix(dir string) string {
	if dir == "." {
		return ""
	}
	return filepath.ToSlash(dir) + "/"
}

func searchText(data []byte) bool {
	return bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
}

func readSearchDirectory(root *os.Root, path string) ([]searchEntry, error) {
	dir, err := openSearchEntry(root, path, fs.ModeDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var entries []searchEntry
	if runtime.GOOS == "windows" {
		// Windows gets types from the directory handle even for ACL-denied files.
		children, err := dir.ReadDir(-1)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			entries = append(entries, searchEntry{child.Name(), child.Type()})
		}
	} else {
		// ReadDir can fall back to path-based Lstat on Unix for unknown types.
		names, err := dir.Readdirnames(-1)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			entries = append(entries, searchEntry{name, unknownEntryMode})
		}
	}
	slices.SortFunc(entries, func(a, b searchEntry) int { return strings.Compare(a.name, b.name) })
	return entries, nil
}

func readSearchFile(root *os.Root, path string) ([]byte, error) {
	file, err := openSearchEntry(root, path, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, searchFileBytes+1))
}

func openSearchEntry(root *os.Root, path string, mode fs.FileMode) (*os.File, error) {
	before, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if before.Mode().Type() != mode {
		return nil, fmt.Errorf("unexpected type for search path %q", path)
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || after.Mode().Type() != mode || !os.SameFile(before, after) {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("search path %q changed before opening", path)
	}
	return file, nil
}
