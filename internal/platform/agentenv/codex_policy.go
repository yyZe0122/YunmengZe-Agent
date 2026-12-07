package agentenv

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxPolicyDepth = 64

type policyKind uint8

const (
	policyImplicitTable policyKind = iota
	policyDottedTable
	policyHeaderTable
	policyTableArray
	policyValue
)

type policyNode struct {
	kind   policyKind
	fields map[string]*policyNode
	text   string
}

// define records which names have already been defined in each table. A new
// array-table element gets a fresh set of names, even when its path repeats.
func (n *policyNode) define(path []string, kind policyKind, text string) *policyNode {
	for _, name := range path[:len(path)-1] {
		child := n.fields[name]
		if child == nil {
			child = &policyNode{fields: make(map[string]*policyNode)}
			n.fields[name] = child
		}
		if child.kind == policyValue || kind == policyValue &&
			(child.kind == policyHeaderTable || child.kind == policyTableArray) {
			return nil
		}
		if kind == policyValue {
			child.kind = policyDottedTable
		}
		n = child
	}
	name := path[len(path)-1]
	old := n.fields[name]
	switch {
	case old == nil, kind == policyTableArray && old.kind == policyTableArray:
		next := &policyNode{kind: kind, text: text}
		if kind != policyValue {
			next.fields = make(map[string]*policyNode)
		}
		n.fields[name] = next
		return next
	case kind == policyHeaderTable && old.kind == policyImplicitTable:
		old.kind = kind
		return old
	default:
		return nil
	}
}

// Decode only the two root credential settings. The rest of the document
// must still have unambiguous TOML syntax and table declarations.
func verifyPolicy(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("policy is not valid UTF-8")
	}
	source := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.IndexFunc(source, func(r rune) bool {
		return r < ' ' && r != '\n' && r != '\t' || r == 0x7f
	}) >= 0 {
		return errors.New("invalid control character in managed TOML policy")
	}
	p := policyTOML{rest: source}
	root := &policyNode{fields: make(map[string]*policyNode)}
	if !p.document(root) {
		return errors.New("cannot parse managed TOML policy")
	}
	for _, name := range []string{"cli_auth_credentials_store", "mcp_oauth_credentials_store"} {
		if value := root.fields[name]; value != nil && (value.kind != policyValue || value.text != "file") {
			return fmt.Errorf("%s must be file", name)
		}
	}
	return nil
}

type policyTOML struct{ rest string }

func (p *policyTOML) take(token string) bool {
	tail, ok := strings.CutPrefix(p.rest, token)
	if ok {
		p.rest = tail
	}
	return ok
}

func (p *policyTOML) spaces() { p.rest = strings.TrimLeft(p.rest, " \t") }

func (p *policyTOML) comment() {
	if strings.HasPrefix(p.rest, "#") {
		if end := strings.IndexByte(p.rest, '\n'); end >= 0 {
			p.rest = p.rest[end:]
		} else {
			p.rest = ""
		}
	}
}

func (p *policyTOML) lines() {
	for {
		p.spaces()
		p.comment()
		if !p.take("\n") {
			return
		}
	}
}

func (p *policyTOML) document(root *policyNode) bool {
	table := root
	for {
		p.lines()
		if p.rest == "" {
			return true
		}
		if p.take("[") {
			kind, closing := policyHeaderTable, "]"
			if p.take("[") {
				kind, closing = policyTableArray, "]]"
			}
			path, ok := p.key()
			if !ok || !p.take(closing) {
				return false
			}
			table = root.define(path, kind, "")
			if table == nil {
				return false
			}
		} else if !p.assignment(table, 0) {
			return false
		}
		p.spaces()
		p.comment()
		if p.rest != "" && !p.take("\n") {
			return false
		}
	}
}

var policyBareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+`)

func (p *policyTOML) key() ([]string, bool) {
	var path []string
	for len(path) < maxPolicyDepth {
		p.spaces()
		var name string
		if strings.HasPrefix(p.rest, "\"") || strings.HasPrefix(p.rest, "'") {
			var ok bool
			name, ok = p.quoted(false)
			if !ok {
				return nil, false
			}
		} else {
			name = policyBareKey.FindString(p.rest)
			if name == "" {
				return nil, false
			}
			p.rest = p.rest[len(name):]
		}
		path = append(path, name)
		p.spaces()
		if !p.take(".") {
			return path, true
		}
	}
	return nil, false
}

func (p *policyTOML) assignment(table *policyNode, depth int) bool {
	path, ok := p.key()
	if !ok || !p.take("=") {
		return false
	}
	text, ok := p.value(depth)
	return ok && table.define(path, policyValue, text) != nil
}

func (p *policyTOML) value(depth int) (string, bool) {
	p.spaces()
	if p.rest == "" || depth == maxPolicyDepth {
		return "", false
	}
	switch p.rest[0] {
	case '"', '\'':
		return p.quoted(true)
	case '[':
		p.rest = p.rest[1:]
		return "", p.array(depth + 1)
	case '{':
		p.rest = p.rest[1:]
		return "", p.inlineTable(depth + 1)
	default:
		end := strings.IndexAny(p.rest, ",]}#\n")
		if end < 0 {
			end = len(p.rest)
		}
		token := strings.TrimRight(p.rest[:end], " \t")
		p.rest = p.rest[end:]
		return "", validPolicyScalar(token)
	}
}

func (p *policyTOML) array(depth int) bool {
	for {
		p.lines()
		if p.take("]") {
			return true
		}
		if _, ok := p.value(depth); !ok {
			return false
		}
		p.lines()
		if p.take("]") {
			return true
		}
		if !p.take(",") {
			return false
		}
	}
}

func (p *policyTOML) inlineTable(depth int) bool {
	table := &policyNode{fields: make(map[string]*policyNode)}
	for {
		p.lines()
		if p.take("}") {
			return true
		}
		if !p.assignment(table, depth) {
			return false
		}
		p.lines()
		if p.take("}") {
			return true
		}
		if !p.take(",") {
			return false
		}
	}
}

func (p *policyTOML) quoted(allowMultiline bool) (string, bool) {
	quote := p.rest[0]
	triple := strings.Repeat(string(quote), 3)
	multiline := allowMultiline && p.take(triple)
	if multiline {
		p.take("\n")
	} else {
		p.rest = p.rest[1:]
	}
	var text strings.Builder
	for p.rest != "" {
		c := p.rest[0]
		if multiline && p.take(triple) {
			for i := 0; i < 2 && p.take(string(quote)); i++ {
				text.WriteByte(quote)
			}
			return text.String(), true
		}
		p.rest = p.rest[1:]
		switch {
		case !multiline && c == quote:
			return text.String(), true
		case !multiline && c == '\n':
			return "", false
		case quote == '"' && c == '\\':
			if multiline {
				tail := strings.TrimLeft(p.rest, " \t")
				if strings.HasPrefix(tail, "\n") {
					p.rest = strings.TrimLeft(tail, " \t\n")
					continue
				}
			}
			r, ok := p.escape()
			if !ok {
				return "", false
			}
			text.WriteRune(r)
		default:
			text.WriteByte(c)
		}
	}
	return "", false
}

func (p *policyTOML) escape() (rune, bool) {
	if p.rest == "" {
		return 0, false
	}
	c := p.rest[0]
	p.rest = p.rest[1:]
	if index := strings.IndexByte(`btnfre"\`, c); index >= 0 {
		return rune("\b\t\n\f\r\x1b\"\\"[index]), true
	}
	width := 0
	switch c {
	case 'x':
		width = 2
	case 'u':
		width = 4
	case 'U':
		width = 8
	default:
		return 0, false
	}
	if len(p.rest) < width {
		return 0, false
	}
	value, err := strconv.ParseUint(p.rest[:width], 16, 32)
	p.rest = p.rest[width:]
	return rune(value), err == nil && utf8.ValidRune(rune(value))
}

const (
	policyDigits  = `[0-9](?:_?[0-9])*`
	policyDecimal = `(?:0|[1-9](?:_?[0-9])*)`
	policyDate    = `[0-9]{4}-[0-9]{2}-[0-9]{2}`
	policyClock   = `[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?`
)

var (
	policyInteger = regexp.MustCompile(`^(?:[+-]?` + policyDecimal + `|0x[0-9A-Fa-f](?:_?[0-9A-Fa-f])*|0o[0-7](?:_?[0-7])*|0b[01](?:_?[01])*)$`)
	policyFloat   = regexp.MustCompile(`^[+-]?` + policyDecimal + `(?:\.` + policyDigits + `(?:[eE][+-]?` + policyDigits + `)?|[eE][+-]?` + policyDigits + `)$`)
	policyTime    = regexp.MustCompile(`^(?:` + policyDate + `(?:[Tt ]` + policyClock + `(?:[Zz]|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])?)?|` + policyClock + `)$`)
)

func validPolicyScalar(token string) bool {
	switch token {
	case "true", "false", "inf", "+inf", "-inf", "nan", "+nan", "-nan":
		return true
	}
	switch {
	case policyInteger.MatchString(token):
		_, err := strconv.ParseInt(token, 0, 64)
		return err == nil
	case policyFloat.MatchString(token):
		_, err := strconv.ParseFloat(strings.ReplaceAll(token, "_", ""), 64)
		return err == nil
	case policyTime.MatchString(token):
		normalized := strings.ToUpper(strings.ReplaceAll(token, " ", "T"))
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02", "15:04:05"} {
			if _, err := time.Parse(layout, normalized); err == nil {
				return true
			}
		}
	}
	return false
}
