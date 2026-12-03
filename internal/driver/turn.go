package driver

import (
	"context"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type Event struct {
	TaskID  string             `json:"task_id,omitempty"`
	Purpose string             `json:"purpose,omitempty"`
	Type    string             `json:"type"`
	Text    string             `json:"text,omitempty"`
	Tool    string             `json:"tool,omitempty"`
	Usage   *providerapi.Usage `json:"usage,omitempty"`
}

type TurnRequest struct {
	SessionID string
	Input     string
}

type TurnOptions struct {
	Emit func(Event)
}

type TurnRunner interface {
	RunTurn(ctx context.Context, req TurnRequest, opts TurnOptions) (string, error)
}
