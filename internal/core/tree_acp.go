package core

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
)

// A present object with both fields empty identifies generic ACP. A named
// launch records its verified product and version for offline validation.
type acpProfileRecord struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (p *acpProfileRecord) UnmarshalJSON(raw []byte) error {
	return decodeRecordFields(raw, map[string]any{"name": &p.Name, "version": &p.Version}, nil)
}

func (s *treeState) checkACPProfile(row startRecord) error {
	if row.Selection.Driver != acp.ID {
		if row.ACPProfile != nil {
			return errors.New("unexpected ACP profile on a non-ACP start")
		}
		return nil
	}
	p := row.ACPProfile
	if p == nil {
		return errors.New("missing committed ACP profile")
	}
	if *p != (acpProfileRecord{}) {
		profile, ok := agentenv.DescribeACPProfile(p.Name)
		if !ok || p.Version != profile.Version {
			return errors.New("invalid committed ACP profile or version")
		}
	}
	if bound, known := s.rootBackends[identityOf(driver.Selection(row.Selection))]; known && bound.acpProfile != *p {
		return errors.New("committed ACP root changed its profile")
	}
	return nil
}

// encoding/json replaces malformed Unicode escapes, which could otherwise
// cause distinct session IDs to decode to the same reference.
func losslessACPRef(raw []byte, ref string) bool {
	if !utf8.Valid(raw) {
		return false
	}
	if !strings.ContainsRune(ref, utf8.RuneError) {
		return true
	}
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		if !utf16.IsSurrogate(rune(code)) {
			continue
		}
		if code >= 0xdc00 || i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
