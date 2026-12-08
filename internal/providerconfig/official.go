package providerconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	CodexDriver  = "codex"
	ClaudeDriver = "claude"
	ACPDriver    = "acp"

	KimiCodeACPProfile = "kimi-code"
)

var ConfigError = errors.New("config_error")

// OfficialInstance is a validated declaration from the host configuration.
type OfficialInstance struct {
	id, driver, executable, acpProfile string
	env                                map[string]string
}

func (i OfficialInstance) ID() string         { return i.id }
func (i OfficialInstance) Driver() string     { return i.driver }
func (i OfficialInstance) Executable() string { return i.executable }
func (i OfficialInstance) ACPProfile() string { return i.acpProfile }
func (i OfficialInstance) Locale(key string) (string, bool) {
	value, ok := i.env[key]
	return value, ok
}

// OfficialInstance returns only the requested declaration and its locale overrides.
func (s *Snapshot) OfficialInstance(driverID, id string) (OfficialInstance, error) {
	configured, ok := s.file.Provider[id]
	if !ok || configured.Driver == "" || configured.Driver != driverID {
		return OfficialInstance{}, providerFieldError(id, "driver", "official instance is not configured for the requested driver")
	}
	return OfficialInstance{id: id, driver: driverID, executable: configured.Executable, acpProfile: configured.ACPProfile, env: maps.Clone(configured.Env)}, nil
}

type configuredProviders map[string]Provider

func (p *configuredProviders) UnmarshalJSON(raw []byte) error {
	if *p != nil {
		return fmt.Errorf("%w: duplicate provider field", ConfigError)
	}
	fields, err := configObject(raw, "provider")
	if err != nil {
		return err
	}
	next := make(configuredProviders, len(fields))
	for id, entry := range fields {
		entryPath := fmt.Sprintf("provider[%q]", id)
		fields, err := configObject(entry, entryPath)
		if err != nil {
			return err
		}
		_, hasDriver := fields["driver"]
		_, hasExecutable := fields["executable"]
		_, hasEnv := fields["env"]
		_, hasACPProfile := fields["acp_profile"]
		var provider Provider
		if hasDriver || hasExecutable || hasEnv || hasACPProfile {
			provider, err = decodeOfficial(id, entryPath, fields)
		} else {
			hasOptions := false
			for key, value := range fields {
				switch strings.ToLower(key) {
				case "options":
					if !bytes.HasPrefix(value, []byte("{")) {
						return providerFieldError(id, "options", "must be an object")
					}
					hasOptions = true
				case "type", "protocol", "models":
				default:
					return providerFieldError(id, key, "unsupported field")
				}
			}
			if !hasOptions {
				return providerFieldError(id, "options", "required object is missing")
			}
			decoder := json.NewDecoder(bytes.NewReader(entry))
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&provider); err != nil {
				return fmt.Errorf("%w: %s: %w", ConfigError, entryPath, err)
			}
		}
		if err != nil {
			return err
		}
		next[id] = provider
	}
	*p = next
	return nil
}

func decodeOfficial(id, path string, fields map[string]json.RawMessage) (Provider, error) {
	invalid := func(field, reason string) error { return providerFieldError(id, field, reason) }
	driverID, _ := configString(fields["driver"])
	var profile string
	if raw, present := fields["acp_profile"]; present {
		if driverID != ACPDriver {
			return Provider{}, invalid("acp_profile", "requires driver acp")
		}
		var ok bool
		profile, ok = configString(raw)
		if !ok || profile != KimiCodeACPProfile {
			return Provider{}, invalid("acp_profile", "requires a supported ACP profile")
		}
	}
	if !driver.ValidRole(id) || reservedInstanceID(id) {
		return Provider{}, fmt.Errorf("%w: %s: invalid official instance ID", ConfigError, path)
	}
	for key := range fields {
		switch key {
		case "driver", "executable", "env", "acp_profile":
		default:
			return Provider{}, invalid(key, "unsupported field for an official instance")
		}
	}
	if driverID != CodexDriver && driverID != ClaudeDriver && driverID != ACPDriver {
		return Provider{}, invalid("driver", "required string must be codex, claude or acp")
	}
	program, ok := configString(fields["executable"])
	if !ok || !validOfficialExecutable(driverID, program) {
		return Provider{}, invalid("executable", "requires an absolute path without '..' or the driver's supported bare name")
	}
	provider := Provider{Driver: driverID, Executable: program, ACPProfile: profile}
	if raw, ok := fields["env"]; ok {
		locale, err := configObject(raw, path+".env")
		if err != nil {
			return Provider{}, err
		}
		provider.Env = make(map[string]string, len(locale))
		for name, raw := range locale {
			value, ok := configString(raw)
			if (name != "LANG" && name != "LC_ALL") || !ok || strings.ContainsRune(value, 0) ||
				(value != "{env:"+name+"}" && (strings.Contains(value, "{env:") || strings.Contains(value, "{file:"))) {
				return Provider{}, fmt.Errorf("%w: %s.env[%q]: requires a supported locale literal or same-name environment reference", ConfigError, path, name)
			}
			provider.Env[name] = value
		}
	}
	return provider, nil
}

func providerFieldError(id, field, reason string) error {
	if !driver.ValidRole(field) {
		field = fmt.Sprintf("%q", field)
	}
	return fmt.Errorf("%w: provider[%q].%s: %s", ConfigError, id, field, reason)
}

func configObject(raw json.RawMessage, path string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if opening, err := decoder.Token(); err != nil || opening != json.Delim('{') {
		return nil, fmt.Errorf("%w: %s must be an object", ConfigError, path)
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: %s: invalid field name", ConfigError, path)
		}
		name := key.(string)
		if _, exists := fields[name]; exists {
			return nil, fmt.Errorf("%w: %s: duplicate field %q", ConfigError, path, name)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("%w: %s: invalid field %q", ConfigError, path, name)
		}
		fields[name] = value
	}
	return fields, nil
}

func configString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var value string
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

func validOfficialExecutable(driverID, path string) bool {
	if !filepath.IsAbs(path) {
		return driverID != ACPDriver && path == driverID
	}
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		if component == ".." {
			return false
		}
	}
	return !strings.ContainsRune(path, 0)
}

func reservedInstanceID(id string) bool {
	switch id {
	case "con", "prn", "aux", "nul":
		return true
	}
	return len(id) == 4 && (strings.HasPrefix(id, "com") || strings.HasPrefix(id, "lpt")) && id[3] >= '1' && id[3] <= '9'
}
