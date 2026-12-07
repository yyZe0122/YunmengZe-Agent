package agentenv

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
)

// Use the system Objective-C bridge so non-cgo builds query the same forced
// preference API as Codex. Ordinary defaults cannot supply managed policy.
const managedCodexPreferences = `
ObjC.import('CoreFoundation');
const domain = $('com.openai.codex');
const values = [];
for (const name of ['config_toml_base64', 'requirements_toml_base64']) {
	const key = $(name);
	if (!$.CFPreferencesAppValueIsForced(key, domain)) {
		values.push(null);
		continue;
	}
	const value = ObjC.unwrap($.CFPreferencesCopyAppValue(key, domain));
	if (typeof value !== 'string' || !$.CFPreferencesAppValueIsForced(key, domain)) {
		throw new Error('Cannot read forced preference');
	}
	values.push(value);
}
JSON.stringify(values);
`

func checkCodexManagedPreferences(ctx context.Context) error {
	cmd := exec.Command("/usr/bin/osascript", "-l", "JavaScript", "-e", managedCodexPreferences)
	raw, err := runLocalProbe(ctx, cmd, "Codex managed preferences probe", 3*maxPolicyBytes)
	if err != nil {
		return err
	}
	var values []*string
	if err := json.Unmarshal(raw, &values); err != nil || len(values) != 2 {
		return errors.New("cannot interpret forced preference values")
	}
	for _, value := range values {
		if value == nil {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(*value))
		if err != nil || len(data) > maxPolicyBytes {
			return errors.New("invalid forced preference encoding")
		}
		if err := verifyPolicy(data); err != nil {
			return err
		}
	}
	return nil
}
