package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	rpcVersion     = "2.0"
	authRequired   = -32000
	unknownSession = -32002
	methodNotFound = -32601
)

var errSessionUpdateID = errors.New("session update has an unexpected session ID")

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcNotification struct {
	Version string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

type rpcRejection struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   rpcError        `json:"error"`
}

type rpcMessage struct {
	method    string
	id        json.RawMessage
	numberID  int64
	params    json.RawMessage
	result    json.RawMessage
	code      *int64
	window    int64
	badParams bool
}

func decodeMessage(line []byte) (rpcMessage, bool) {
	var m rpcMessage
	if !utf8.Valid(line) {
		return m, false
	}
	fields, ok := decodeObject(line)
	version, _ := readString(fields["jsonrpc"])
	if !ok || version != rpcVersion {
		return m, false
	}
	m.method, _ = readString(fields["method"])
	// decodeObject checked the envelope. Check object keys throughout its values.
	for key, value := range fields {
		if hasToken(value, '{') || hasToken(value, '[') {
			dec := json.NewDecoder(bytes.NewReader(value))
			dec.UseNumber()
			if !uniqueJSONKeys(dec) {
				if key == "params" && m.method == permissionMethod {
					m.badParams = true
					continue
				}
				return m, false
			}
		}
	}
	m.id = fields["id"]
	if m.id != nil && m.id[0] != '"' && string(m.id) != "null" {
		var err error
		m.numberID, err = strconv.ParseInt(string(m.id), 10, 64)
		if err != nil {
			return m, false
		}
	}
	m.params, m.result = fields["params"], fields["result"]
	failure := fields["error"]
	if method := fields["method"]; method != nil {
		return m, m.method != "" && m.result == nil && failure == nil
	}
	if m.id == nil || m.params != nil || (m.result == nil) == (failure == nil) {
		return m, false
	}
	if failure != nil {
		fields, ok := decodeObject(failure)
		code, err := strconv.ParseInt(string(fields["code"]), 10, 64)
		if !ok || err != nil || !hasToken(fields["message"], '"') {
			return m, false
		}
		m.code = &code
	}
	return m, true
}

// decodeObject keeps field names case-sensitive and rejects ambiguous duplicates.
func decodeObject(raw []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key := token.(string)
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

func uniqueJSONKeys(dec *json.Decoder) bool {
	token, err := dec.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]struct{})
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				return false
			}
			key := name.(string)
			if _, duplicate := seen[key]; duplicate {
				return false
			}
			seen[key] = struct{}{}
			if !uniqueJSONKeys(dec) {
				return false
			}
		}
	case json.Delim('['):
		for dec.More() {
			if !uniqueJSONKeys(dec) {
				return false
			}
		}
	default:
		return true
	}
	_, err = dec.Token()
	return err == nil
}

func hasToken(raw json.RawMessage, token byte) bool {
	return len(raw) != 0 && raw[0] == token
}

func readString(raw json.RawMessage) (string, bool) {
	var value string
	ok := hasToken(raw, '"') && json.Unmarshal(raw, &value) == nil
	// encoding/json replaces unpaired UTF-16 escapes, which could make
	// distinct wire IDs compare equal.
	return value, ok && (!strings.ContainsRune(value, utf8.RuneError) || pairedSurrogates(raw))
}

func readSessionID(raw json.RawMessage) (string, bool) {
	id, ok := readString(raw)
	return id, ok && ValidSessionID(id)
}

func pairedSurrogates(raw []byte) bool {
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		value, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case value >= 0xdc00 && value <= 0xdfff:
			return false
		case value >= 0xd800 && value < 0xdc00:
			if i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

type sessionCapabilities struct {
	resumeMethod string
	systemPrompt bool
}

func initializeResult(raw json.RawMessage) (sessionCapabilities, error) {
	fields, ok := decodeObject(raw)
	var protocol uint16
	if !ok || json.Unmarshal(fields["protocolVersion"], &protocol) != nil || string(fields["protocolVersion"]) == "null" {
		return sessionCapabilities{}, errors.New("invalid initialize result")
	}
	if protocol != 1 {
		return sessionCapabilities{}, errors.New("unsupported protocol version")
	}
	return resumeCapability(fields["agentCapabilities"])
}

func resumeCapability(raw json.RawMessage) (sessionCapabilities, error) {
	var result sessionCapabilities
	// An omitted agentCapabilities has the v1 default of no optional support.
	if raw == nil {
		return result, driver.ResumeUnsupported
	}
	invalid := errors.New("invalid agent capabilities")
	caps, ok := capabilityObject(raw)
	if !ok || !booleanCapabilities(caps, "loadSession") {
		return result, invalid
	}
	for _, group := range []struct {
		name  string
		flags []string
	}{
		{"promptCapabilities", []string{"image", "audio", "embeddedContext"}},
		{"mcpCapabilities", []string{"http", "sse"}},
		{"auth", nil},
	} {
		if value := caps[group.name]; value != nil {
			fields, ok := capabilityObject(value)
			if !ok || !booleanCapabilities(fields, group.flags...) ||
				(group.name == "auth" && !capabilityMarkers(fields, "logout")) {
				return result, invalid
			}
		}
	}
	if string(caps["loadSession"]) == "true" {
		result.resumeMethod = "session/load"
	}
	if raw := caps["sessionCapabilities"]; raw != nil {
		session, ok := capabilityObject(raw)
		if !ok || !validSessionCapabilities(session) {
			return result, invalid
		}
		result.systemPrompt = hasToken(session["systemPrompt"], '{')
		if hasToken(session["resume"], '{') {
			result.resumeMethod = "session/resume"
		}
	}
	if result.resumeMethod == "" {
		return result, driver.ResumeUnsupported
	}
	return result, nil
}

func booleanCapabilities(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		switch string(fields[name]) {
		case "", "true", "false":
		default:
			return false
		}
	}
	return true
}

func validSessionCapabilities(fields map[string]json.RawMessage) bool {
	if !capabilityMarkers(fields, "resume", "list", "close", "delete", "additionalDirectories") {
		return false
	}
	prompt, ok := optionalCapabilityObject(fields["systemPrompt"])
	if !ok {
		return false
	}
	mode, ok := optionalCapabilityObject(prompt["mode"])
	return ok && capabilityMarkers(mode, "override")
}

func capabilityMarkers(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if _, ok := optionalCapabilityObject(fields[name]); !ok {
			return false
		}
	}
	return true
}

func optionalCapabilityObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if raw == nil || string(raw) == "null" {
		return nil, true
	}
	return capabilityObject(raw)
}

func capabilityObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	fields, ok := decodeObject(raw)
	meta := fields["_meta"]
	return fields, ok && (meta == nil || string(meta) == "null" || hasToken(meta, '{'))
}

var errInvalidUpdate = errors.New("invalid ACP session update")

func readUpdate(m rpcMessage) (string, map[string]json.RawMessage, error) {
	fields, ok := decodeObject(m.params)
	update, valid := decodeObject(fields["update"])
	if !ok || !valid {
		return "", nil, errInvalidUpdate
	}
	id, ok := readSessionID(fields["sessionId"])
	if !ok {
		return "", nil, errSessionUpdateID
	}
	return id, update, nil
}

func checkUpdateSession(m rpcMessage, ref string) (map[string]json.RawMessage, error) {
	if m.method != "session/update" {
		return nil, nil
	}
	id, update, err := readUpdate(m)
	if err == nil && id != ref {
		err = errSessionUpdateID
	}
	return update, err
}
