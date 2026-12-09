package acp

import (
	"fmt"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
)

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type systemPrompt struct {
	Mode    string       `json:"mode"`
	Content [1]textBlock `json:"content"`
}

// These are properties of a verified launch path. ACP capability advertising
// alone cannot establish how the next inference uses a saved prompt.
type ruleDelivery struct {
	appendNew, replaceOnResume, clearOnResume bool
}

type ruleOrigin struct {
	profile, executable, workspace, ref string
}

func (d Driver) origin(launch agentenv.Launch, ref string) ruleOrigin {
	return ruleOrigin{d.instance.ACPProfile(), launch.Path, launch.Dir, ref}
}

func (d Driver) rememberRules(launch agentenv.Launch, ref string, ruleFree bool) {
	key := d.origin(launch, ref)
	if ruleFree {
		d.ruleOrigins.LoadOrStore(key, true)
	} else {
		d.ruleOrigins.Store(key, false)
	}
}

func (d Driver) ruleDelivery() ruleDelivery {
	name := d.instance.ACPProfile()
	if name == "" {
		// An unconfigured instance can launch only through an injected fixture.
		return d.fixtureRules
	}
	profile, _ := agentenv.DescribeACPProfile(name)
	return ruleDelivery{appendNew: profile.Capabilities.SystemPromptAppend}
}

func (d Driver) planRules(launch agentenv.Launch, ref string, runtime bool, bundle driver.RuleBundle) (*systemPrompt, error) {
	path := d.ruleDelivery()
	text := bundle.Text
	key := d.origin(launch, ref)
	if text == "" {
		if ref == "" {
			return nil, nil
		}
		ruleFree, known := d.ruleOrigins.Load(key)
		switch {
		case known && ruleFree == true:
			return nil, nil
		case !known && ref == d.verifiedRuleFreeRef:
			return nil, nil
		case !known:
			return nil, fmt.Errorf("%w: ACP session rule provenance is unknown", driver.RulesError)
		case !runtime || !path.clearOnResume:
			return nil, fmt.Errorf("%w: ACP session has no verified rule clearing path", driver.RulesError)
		}
	} else {
		if !runtime || (ref == "" && !path.appendNew) || (ref != "" && !path.replaceOnResume) {
			return nil, fmt.Errorf("%w: ACP session has no verified system prompt delivery path", driver.RulesError)
		}
		if !utf8.ValidString(text) {
			return nil, fmt.Errorf("%w: ACP rules are not valid UTF-8", driver.RulesError)
		}
		if ref != "" {
			// From the moment we may send nonempty rules, this reference is
			// no longer proven rule-free, even if the response is lost.
			d.ruleOrigins.Store(key, false)
		}
	}
	return &systemPrompt{Mode: "append", Content: [1]textBlock{{Type: "text", Text: text}}}, nil
}
