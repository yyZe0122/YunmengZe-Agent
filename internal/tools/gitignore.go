package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type ignoreLayer struct {
	dirPrefix string
	rules     []ignoreRule
}

type ignoreRule struct {
	pattern  *regexp.Regexp
	anchored bool
	dirOnly  bool
	negated  bool
}

func (s *workspaceSearch) readIgnore(dir string) ignoreLayer {
	layer := ignoreLayer{dirPrefix: searchDirectoryPrefix(dir)}
	if !s.respectGitignore {
		return layer
	}
	path := filepath.Join(dir, ".gitignore")
	info, err := s.root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return layer
	}
	if err != nil || !info.Mode().IsRegular() {
		s.report.IgnoreErrors++
		return layer
	}
	data, err := readSearchFile(s.root, path)
	if err != nil || len(data) > searchFileBytes || !searchText(data) {
		s.report.IgnoreErrors++
		return layer
	}
	var malformed bool
	layer.rules, malformed = parseIgnoreRules(string(data))
	if malformed {
		s.report.IgnoreErrors++
	}
	return layer
}

func ignoredByRules(layers []ignoreLayer, path string, dir bool) bool {
	name := path[strings.LastIndexByte(path, '/')+1:]
	for _, layer := range slices.Backward(layers) {
		relative := strings.TrimPrefix(path, layer.dirPrefix)
		for i := len(layer.rules) - 1; i >= 0; i-- {
			rule := layer.rules[i]
			if rule.dirOnly && !dir {
				continue
			}
			target := name
			if rule.anchored {
				target = relative
			}
			if rule.pattern.MatchString(target) {
				return !rule.negated
			}
		}
	}
	return false
}

func parseIgnoreRules(data string) (rules []ignoreRule, malformed bool) {
	data = strings.TrimPrefix(data, "\uFEFF")
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimRight(line, " ")
		if len(trimmed) < len(line) && trailingEscape(trimmed) {
			trimmed = line[:len(trimmed)+1]
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		pattern, negated := strings.CutPrefix(trimmed, "!")
		dirOnly := strings.HasSuffix(pattern, "/") && !trailingEscape(pattern[:len(pattern)-1])
		if dirOnly {
			pattern = pattern[:len(pattern)-1]
		}
		anchored := strings.Contains(pattern, "/")
		pattern = strings.TrimPrefix(pattern, "/")
		if pattern == "" {
			continue
		}
		matcher := compileIgnorePattern(pattern, anchored)
		if matcher == nil {
			malformed = true
			continue
		}
		rules = append(rules, ignoreRule{matcher, anchored, dirOnly, negated})
	}
	return rules, malformed
}

func trailingEscape(prefix string) bool {
	return (len(prefix)-len(strings.TrimRight(prefix, `\`)))%2 == 1
}

func compileIgnorePattern(pattern string, anchored bool) *regexp.Regexp {
	var expression strings.Builder
	expression.WriteByte('^')
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '\\':
			if i+1 == len(pattern) {
				return nil
			}
			_, size := utf8.DecodeRuneInString(pattern[i+1:])
			expression.WriteString(regexp.QuoteMeta(pattern[i+1 : i+1+size]))
			i += 1 + size
		case '[':
			size, ok := appendIgnoreClass(&expression, pattern[i+1:])
			if !ok {
				return nil
			}
			i += 1 + size
		case '?':
			expression.WriteString(`[^/]`)
			i++
		case '*':
			start := i
			for i < len(pattern) && pattern[i] == '*' {
				i++
			}
			if i-start == 2 && (start == 0 || pattern[start-1] == '/') {
				if i == len(pattern) && anchored {
					expression.WriteString(`(?s:.*)`)
					continue
				}
				if strings.HasPrefix(pattern[i:], "/") {
					expression.WriteString(`(?:[^/]+/)*`)
					i++
					continue
				}
				if strings.HasPrefix(pattern[i:], `\/`) {
					expression.WriteString(`(?:[^/]+/)*`)
					i += 2
					continue
				}
			}
			expression.WriteString(`[^/]*`)
		default:
			n := strings.IndexAny(pattern[i:], `\[*?`)
			if n < 0 {
				n = len(pattern) - i
			}
			expression.WriteString(regexp.QuoteMeta(pattern[i : i+n]))
			i += n
		}
	}
	expression.WriteByte('$')
	matcher, _ := regexp.Compile(expression.String())
	return matcher
}

// appendIgnoreClass translates a class into RE2 while keeping '/' out of
// both positive ranges and negated classes.
func appendIgnoreClass(expression *strings.Builder, class string) (int, bool) {
	rest := class
	negated := strings.HasPrefix(rest, "!") || strings.HasPrefix(rest, "^")
	var set strings.Builder
	if negated {
		set.WriteString("^/")
		rest = rest[1:]
	}
	for first := true; rest != ""; first = false {
		if rest[0] == ']' && !first {
			if set.Len() == 0 {
				expression.WriteString(`[^\s\S]`)
			} else {
				expression.WriteByte('[')
				expression.WriteString(set.String())
				expression.WriteByte(']')
			}
			return len(class) - len(rest) + 1, true
		}
		if strings.HasPrefix(rest, "[:") {
			return 0, false
		}
		lo, tail, ok := ignoreClassRune(rest)
		if !ok {
			return 0, false
		}
		hi := lo
		rest = tail
		if len(rest) > 1 && rest[0] == '-' && rest[1] != ']' {
			hi, rest, ok = ignoreClassRune(rest[1:])
			if !ok || hi < lo {
				return 0, false
			}
		}
		if !negated && lo <= '/' && '/' <= hi {
			if lo < '/' {
				appendIgnoreRange(&set, lo, '/'-1)
			}
			if hi > '/' {
				appendIgnoreRange(&set, '/'+1, hi)
			}
		} else {
			appendIgnoreRange(&set, lo, hi)
		}
	}
	return 0, false
}

func ignoreClassRune(value string) (rune, string, bool) {
	value = strings.TrimPrefix(value, `\`)
	if value == "" {
		return 0, "", false
	}
	r, n := utf8.DecodeRuneInString(value)
	return r, value[n:], true
}

func appendIgnoreRange(set *strings.Builder, lo, hi rune) {
	fmt.Fprintf(set, `\x{%x}`, lo)
	if hi != lo {
		fmt.Fprintf(set, `-\x{%x}`, hi)
	}
}
