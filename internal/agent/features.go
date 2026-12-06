package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/skillcatalog"
	"github.com/yyZe0122/starscode/v2/internal/tools"
)

// Match escaped backslashes and complete pairs before lone surrogates, which
// encoding/json would otherwise replace with U+FFFD.
var questionEscapes = regexp.MustCompile(`\\\\|\\u(?:[dD][89aAbB][0-9a-fA-F]{2}\\u[dD][c-fC-F][0-9a-fA-F]{2}|[dD][89a-fA-F][0-9a-fA-F]{2})`)

func validHostedQuestionJSON(raw json.RawMessage) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for _, escaped := range questionEscapes.FindAll(raw, -1) {
		if len(escaped) == len(`\ud800`) {
			return false
		}
	}
	return true
}

// Optional capabilities are assembled explicitly; the file/shell registry remains the core.
func (e *Engine) registry(s session.Session, options RunOptions, catalog *skillcatalog.Catalog, budget *runBudget) *tools.Registry {
	r := tools.NewWithFileVersions(&e.fileVersions)
	e.registerWeb(r)
	e.registerSkills(r, catalog)
	if options.Ask != nil {
		r.Register(tools.Tool{Name: "ask_user", ReadOnly: true, Description: "Ask the user a focused question, optionally with choices or multiple selections.", Schema: tools.Schema(`{"question":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},"multiple":{"type":"boolean"}}`, "question"), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
			hosted := options.Tasks.BindInteractionClock != nil
			if hosted && !validHostedQuestionJSON(raw) {
				return nil, errors.New("question arguments must be UTF-8")
			}
			var args struct {
				Question string    `json:"question"`
				Options  []*string `json:"options"`
				Multiple bool      `json:"multiple"`
			}
			if err := tools.Decode(raw, &args); err != nil {
				return nil, err
			}
			if strings.TrimSpace(args.Question) == "" || len(args.Options) > 12 {
				return nil, errors.New("question is required; at most 12 options")
			}
			q := Question{Question: args.Question, Multiple: args.Multiple}
			if args.Options != nil {
				q.Options = make([]string, len(args.Options))
				for i, option := range args.Options {
					if option == nil {
						return nil, fmt.Errorf("options[%d] must be a string", i)
					}
					q.Options[i] = *option
				}
			}
			if !hosted {
				if err := budget.pause(ctx); err != nil {
					return nil, err
				}
				defer budget.resume()
			}
			answer, err := options.Ask(ctx, q)
			return tools.Result{Text: answer}, err
		}})
	}
	e.registerTask(r, s, options, budget)
	e.registerMCP(r)
	return r
}
