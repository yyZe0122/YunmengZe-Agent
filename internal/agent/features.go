package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/skillcatalog"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
)

// Optional capabilities are assembled explicitly; the file/shell registry remains the core.
func (e *Engine) registry(s session.Session, options RunOptions, catalog *skillcatalog.Catalog, budget *runBudget) *tools.Registry {
	r := tools.NewWithFileVersions(&e.fileVersions)
	e.registerWeb(r)
	e.registerSkills(r, catalog)
	if options.Ask != nil {
		r.Register(tools.Tool{Name: "ask_user", ReadOnly: true, Description: "Ask the user a focused question, optionally with choices or multiple selections.", Schema: tools.Schema(`{"question":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},"multiple":{"type":"boolean"}}`, "question"), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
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
			if err := budget.pause(ctx); err != nil {
				return nil, err
			}
			defer budget.resume()
			answer, err := options.Ask(ctx, q)
			return tools.Result{Text: answer}, err
		}})
	}
	e.registerTask(r, s, options, budget)
	e.registerMCP(r)
	return r
}
