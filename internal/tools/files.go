package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

// Serialize built-in mutations and the registration of read snapshots.
var fileMutation sync.Mutex

const fileSizeLimit = 8 << 20

var fileSHA256 = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func Path(workspace, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("path is required")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(workspace, p)
	}
	return filepath.Abs(p)
}
func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func ReadFile(path string, maxBytes int64) ([]byte, error) {
	f, e := openReadFile(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}
	b, e := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if e == nil && int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return b, e
}
func atomicWrite(ctx context.Context, path string, b []byte, replace bool) (published bool, err error) {
	mode := os.FileMode(0644)
	if replace {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("file deletion conflict: %w", err)
		}
		if err != nil {
			return false, err
		}
		mode = info.Mode().Perm()
	} else if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return false, err
	}
	f, err := createStagedFile(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	var consumed bool
	defer func() {
		if cleanup := finishStagedFile(f, consumed); cleanup != nil {
			err = errors.Join(err, fmt.Errorf("clean up staged file: %w", cleanup))
		}
	}()
	if err = f.Chmod(mode); err != nil {
		return false, err
	}
	if _, err = f.Write(b); err != nil {
		return false, err
	}
	if err = f.Sync(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	consumed, err = publishStagedFile(f, path, replace)
	if err != nil {
		if !replace && errors.Is(err, os.ErrExist) {
			return false, fmt.Errorf("file creation conflict: %w", err)
		}
		return false, err
	}
	return true, nil
}

func renameOrLinkNewFile(source, target string, rename func(string, string) error) (consumed bool, err error) {
	err = rename(source, target)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ENOSYS), errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOTSUP):
		return false, os.Link(source, target)
	default:
		return false, &os.LinkError{Op: "rename", Old: source, New: target, Err: err}
	}
}

func beginFileRead(versions *FileVersions, sessionID, path string) (*fileReadTicket, error) {
	// A read snapshot and ticket are taken together relative to a publication.
	fileMutation.Lock()
	defer fileMutation.Unlock()
	path, err := resolveFileTarget(path)
	if err != nil {
		return nil, err
	}
	target, err := snapshotFileTarget(path)
	if err != nil {
		return nil, err
	}
	return versions.beginRead(sessionID, target), nil
}

func (r *Registry) files(versions *FileVersions) {
	r.Register(Tool{Name: "read", Description: "Read UTF-8 text with 1-based line offset. Returns the full file SHA-256 and records it for writes and edits in this session.", ReadOnly: true, Schema: Schema(`{"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}}`, "path"), Handler: func(ctx context.Context, e Env, raw json.RawMessage) (any, error) {
		var a struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if err := Decode(raw, &a); err != nil {
			return nil, err
		}
		p, err := Path(e.Workspace, a.Path)
		if err != nil {
			return nil, err
		}
		ticket, err := beginFileRead(versions, e.SessionID, p)
		if err != nil {
			return nil, err
		}
		defer versions.cancelRead(ticket)
		b, err := ReadFile(ticket.target.exactPath, fileSizeLimit)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(b) {
			return nil, errors.New("file is not UTF-8 text")
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(string(b), "\ufeff"), "\r\n", "\n"), "\n")
		if a.Offset <= 0 {
			a.Offset = 1
		}
		if a.Limit <= 0 || a.Limit > 2000 {
			a.Limit = 2000
		}
		start := min(a.Offset-1, len(lines))
		end := min(start+a.Limit, len(lines))
		hash, content := digest(b), strings.Join(lines[start:end], "\n")
		if err := versions.finishRead(ctx, ticket, hash); err != nil {
			return nil, err
		}
		return map[string]any{"path": p, "sha256": hash, "total_lines": len(lines), "offset": a.Offset, "content": content}, nil
	}})
	const expectedSHA256Schema = `{"type":"string","description":"64 hexadecimal digits from a full file SHA-256"}`
	for _, name := range []string{"write", "edit"} {
		properties := `{"path":{"type":"string"},"expected_sha256":` + expectedSHA256Schema + `,"content":{"type":"string"}}`
		required := []string{"path", "content"}
		description := "Create a UTF-8 file exclusively, or replace an existing file after reading it in this session or providing expected_sha256."
		if name == "edit" {
			properties = `{"path":{"type":"string"},"expected_sha256":` + expectedSHA256Schema + `,"old_text":{"type":"string"},"new_text":{"type":"string"},"all":{"type":"boolean"}}`
			required = []string{"path", "old_text", "new_text"}
			description = "Replace exact text after reading the file in this session or providing expected_sha256. Ambiguous matches fail unless all=true."
		}
		r.Register(Tool{Name: name, Description: description, Schema: Schema(properties, required...), Handler: func(ctx context.Context, e Env, raw json.RawMessage) (any, error) {
			var a struct {
				Path     string  `json:"path"`
				Expected *string `json:"expected_sha256"`
				Content  string  `json:"content"`
				Old      string  `json:"old_text"`
				New      string  `json:"new_text"`
				All      bool    `json:"all"`
			}
			if err := Decode(raw, &a); err != nil {
				return nil, err
			}
			var expected string
			if a.Expected != nil {
				if !fileSHA256.MatchString(*a.Expected) {
					return nil, errors.New("expected_sha256 must be exactly 64 hexadecimal digits")
				}
				expected = strings.ToLower(*a.Expected)
			}
			p, err := Path(e.Workspace, a.Path)
			if err != nil {
				return nil, err
			}
			fileMutation.Lock()
			defer fileMutation.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			targetPath, parentErr := resolveFileTarget(p)
			var target fileTarget
			err = parentErr
			if err == nil {
				target, err = snapshotFileTarget(targetPath)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			exists := err == nil
			var b []byte
			if exists {
				targetPath = target.exactPath
				cached := versions.lookupExisting(e.SessionID, target)
				if cached == "" && expected == "" {
					return nil, errors.New("file already exists. Read it fully or provide expected_sha256")
				}
				b, err = ReadFile(targetPath, fileSizeLimit)
				if err != nil {
					return nil, err
				}
				current := digest(b)
				if cached != "" && cached != current || expected != "" && expected != current {
					return nil, errors.New("file changed since read. Read it again and use the current SHA-256")
				}
			} else {
				if expected != "" || versions.hasMissingProof(e.SessionID, targetPath) {
					return nil, fmt.Errorf("file deletion conflict: %w", err)
				}
				if name == "edit" || parentErr != nil {
					return nil, err
				}
				target.exactPath = targetPath
			}
			if name == "edit" {
				if a.Old == "" {
					return nil, errors.New("old_text cannot be empty")
				}
				if !utf8.Valid(b) {
					return nil, errors.New("file is not UTF-8 text")
				}
				original := strings.TrimPrefix(string(b), "\ufeff")
				old := strings.ReplaceAll(strings.TrimPrefix(a.Old, "\ufeff"), "\r\n", "\n")
				if old == "" {
					return nil, errors.New("old_text cannot contain only a BOM")
				}
				pattern := strings.ReplaceAll(regexp.QuoteMeta(old), "\n", "(?:\r\n|\n)")
				matcher, err := regexp.Compile(pattern)
				if err != nil {
					return nil, err
				}
				matches := matcher.FindAllStringIndex(original, -1)
				if len(matches) == 0 || len(matches) > 1 && !a.All {
					return nil, fmt.Errorf("old_text matched %d times", len(matches))
				}
				replacement := strings.ReplaceAll(a.New, "\r\n", "\n")
				crlfReplacement := strings.ReplaceAll(replacement, "\n", "\r\n")
				hasCRLF := strings.Contains(original, "\r\n")
				replacementFor := func(match string) string {
					if strings.Contains(match, "\r\n") || (!strings.Contains(match, "\n") && hasCRLF) {
						return crlfReplacement
					}
					return replacement
				}
				size := len(b)
				for _, match := range matches {
					size += len(replacementFor(original[match[0]:match[1]])) - (match[1] - match[0])
				}
				if size > fileSizeLimit {
					return nil, errors.New("write exceeds 8 MiB")
				}
				var edited strings.Builder
				edited.Grow(size)
				if strings.HasPrefix(string(b), "\ufeff") {
					edited.WriteString("\ufeff")
				}
				offset := 0
				for _, match := range matches {
					edited.WriteString(original[offset:match[0]])
					edited.WriteString(replacementFor(original[match[0]:match[1]]))
					offset = match[1]
				}
				edited.WriteString(original[offset:])
				a.Content = edited.String()
			}
			if len(a.Content) > fileSizeLimit {
				return nil, errors.New("write exceeds 8 MiB")
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			content := []byte(a.Content)
			published, err := atomicWrite(ctx, targetPath, content, exists)
			var hash string
			if published {
				hash = digest(content)
				publishedTarget, _ := snapshotFileTarget(targetPath)
				versions.recordWrite(e.SessionID, target, publishedTarget, hash)
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"path": p, "sha256": hash, "diff": changePreview(string(b), a.Content)}, nil
		}})
	}
}

func changePreview(before, after string) string {
	old := strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n")
	new := strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n")
	start := 0
	for start < len(old) && start < len(new) && old[start] == new[start] {
		start++
	}
	if start == len(old) && start == len(new) {
		return "No content changes"
	}
	a, b := len(old), len(new)
	for a > start && b > start && old[a-1] == new[b-1] {
		a--
		b--
	}
	var out strings.Builder
	fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", start+1, a-start, start+1, b-start)
	for _, line := range old[start:min(a, start+40)] {
		out.WriteString("-" + line + "\n")
	}
	if a-start > 40 {
		out.WriteString("... removed lines omitted ...\n")
	}
	for _, line := range new[start:min(b, start+40)] {
		out.WriteString("+" + line + "\n")
	}
	if b-start > 40 {
		out.WriteString("... added lines omitted ...\n")
	}
	return BoundText(out.String(), 12000)
}
