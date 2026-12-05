package providerconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func matchRuleIndex(text string, keys [3]string) ([3]string, error) {
	var aliases [3]string
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if err := decodeRuleIndex(d, keys, &aliases); err != nil {
		offset := d.InputOffset()
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) && syntax.Offset > 0 {
			offset = min(syntax.Offset-1, int64(len(text)))
		}
		return [3]string{}, fmt.Errorf("line %d: %w", 1+strings.Count(text[:offset], "\n"), err)
	}
	// Locate the first trailing byte before Token advances or reports a scanner-relative offset.
	end := d.InputOffset()
	if _, err := d.Token(); err != io.EOF {
		tail := strings.TrimLeft(text[end:], " \t\r\n")
		line := 1 + strings.Count(text[:len(text)-len(tail)], "\n")
		if err != nil {
			return [3]string{}, fmt.Errorf("line %d: unexpected data after rules index: %w", line, err)
		}
		return [3]string{}, fmt.Errorf("line %d: unexpected data after rules index", line)
	}
	return aliases, nil
}

func decodeRuleIndex(d *json.Decoder, keys [3]string, aliases *[3]string) error {
	if err := expectIndexObject(d); err != nil {
		return err
	}
	var seen [3]bool
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		name := token.(string)
		i := slices.Index([]string{"provider", "model", "role"}, name)
		if i < 0 || seen[i] {
			return errors.New("unknown or repeated index field")
		}
		seen[i] = true
		alias, err := matchRuleAliases(d, keys[i])
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		aliases[i] = alias
	}
	_, err := d.Token()
	return err
}

func matchRuleAliases(d *json.Decoder, selected string) (string, error) {
	if err := expectIndexObject(d); err != nil {
		return "", err
	}
	seen := make(map[string]bool)
	var matched string
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return "", err
		}
		key := token.(string)
		if seen[key] {
			return "", errors.New("repeated selection key")
		}
		seen[key] = true
		value, err := d.Token()
		if err != nil {
			return "", err
		}
		alias, ok := value.(string)
		if !ok || !driver.ValidRuleAlias(alias) {
			return "", errors.New("invalid rule directory alias")
		}
		if key == selected {
			matched = alias
		}
	}
	_, err := d.Token()
	return matched, err
}

func expectIndexObject(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("expected an object")
	}
	return nil
}
