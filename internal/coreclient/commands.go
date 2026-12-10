package coreclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

// Status returns the status and the position of its reply in the stream.
// The position is also available for command errors.
func (c *Client) Status(ctx context.Context, params localipc.RunParams) (localipc.StatusResult, Receipt, error) {
	return query[localipc.StatusResult](ctx, c, "status", params)
}

func (c *Client) LatestRoot(ctx context.Context, params localipc.LatestRootParams) (localipc.LatestRootResult, error) {
	value, _, err := query[localipc.LatestRootResult](ctx, c, localipc.LatestRoot, params)
	return value, err
}

func (c *Client) RootView(ctx context.Context, params localipc.RootViewParams) (localipc.RootViewResult, error) {
	value, _, err := query[localipc.RootViewResult](ctx, c, localipc.RootView, params)
	return value, err
}

func (c *Client) ListRoots(ctx context.Context, params localipc.ListRootsParams) (localipc.ListRootsResult, error) {
	value, _, err := query[localipc.ListRootsResult](ctx, c, localipc.ListRoots, params)
	return value, err
}

func (c *Client) RootHistory(ctx context.Context, params localipc.RootHistoryParams) (localipc.RootHistoryResult, error) {
	value, _, err := query[localipc.RootHistoryResult](ctx, c, localipc.RootHistory, params)
	return value, err
}

func (c *Client) TurnRules(ctx context.Context, params localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
	value, _, err := query[localipc.TurnRulesResult](ctx, c, localipc.TurnRules, params)
	return value, err
}

func (c *Client) GetInteraction(ctx context.Context, params localipc.InteractionParams) (localipc.InteractionResult, error) {
	value, _, err := query[localipc.InteractionResult](ctx, c, localipc.GetInteraction, params)
	return value, err
}

func (c *Client) PrepareHandoff(ctx context.Context, params localipc.PrepareHandoffParams) (localipc.PrepareHandoffResult, error) {
	value, _, err := query[localipc.PrepareHandoffResult](ctx, c, localipc.PrepareHandoff, params)
	return value, err
}

func (c *Client) GetTurnHandoff(ctx context.Context, params localipc.RunParams) (localipc.TurnHandoffResult, error) {
	value, _, err := query[localipc.TurnHandoffResult](ctx, c, localipc.GetTurnHandoff, params)
	return value, err
}

func query[T any](ctx context.Context, c *Client, method string, params any) (T, Receipt, error) {
	reply := c.exchange(ctx, newID(), method, params)
	value, err := commandResult[T](method, reply)
	return value, reply.at, err
}

func commandResult[T any](method string, reply commandReply) (T, error) {
	var zero T
	if reply.err != nil {
		return zero, reply.err
	}
	switch frame := reply.frame.(type) {
	case localipc.Error:
		return zero, frame
	case localipc.Result:
		if value, ok := frame.Value.(T); ok {
			return value, nil
		}
		return zero, localipc.Error{RequestID: frame.RequestID, Code: "protocol_error", Detail: fmt.Sprintf("%s receipt has result type %T", method, frame.Value)}
	default:
		panic("coreclient: command completed without a reply or error")
	}
}

// StartTurn returns the client carrying the receipt. After recovery the
// returned client owns the new connection and can follow the run immediately.
func (c *Client) StartTurn(ctx context.Context, params localipc.StartTurnParams) (localipc.StartTurnResult, *Client, error) {
	params.SessionID = copyOptional(params.SessionID)
	params.Driver = copyOptional(params.Driver)
	params.Provider = copyOptional(params.Provider)
	params.Model = copyOptional(params.Model)
	params.Mode = copyOptional(params.Mode)
	params.Role = copyOptional(params.Role)
	params.TimeoutMS = copyOptional(params.TimeoutMS)
	params.Handoff = copyOptional(params.Handoff)
	return write[localipc.StartTurnResult](ctx, c, "start_turn", params)
}

// CancelRun returns the client carrying the successful receipt.
func (c *Client) CancelRun(ctx context.Context, params localipc.RunParams) (*Client, error) {
	_, next, err := write[localipc.Empty](ctx, c, "cancel_run", params)
	return next, err
}

// AnswerApproval returns the client carrying the successful receipt.
func (c *Client) AnswerApproval(ctx context.Context, params localipc.ApprovalParams) (*Client, error) {
	_, next, err := write[localipc.Empty](ctx, c, "answer_approval", params)
	return next, err
}

// AnswerQuestion returns the client carrying the successful receipt.
func (c *Client) AnswerQuestion(ctx context.Context, params localipc.QuestionParams) (*Client, error) {
	_, next, err := write[localipc.Empty](ctx, c, "answer_question", params)
	return next, err
}

func copyOptional[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

func write[T any](ctx context.Context, c *Client, method string, params any) (T, *Client, error) {
	var zero T
	id := newID()
	reply := c.exchange(ctx, id, method, params)
	if !reply.unknown {
		value, err := commandResult[T](method, reply)
		if err != nil {
			return zero, nil, err
		}
		return value, c, nil
	}
	unresolved := func(reason string) (T, *Client, error) {
		return zero, nil, localipc.Error{RequestID: id, Code: "run_unresolved", Detail: method + " result is unknown: " + reason}
	}
	if c.redial == nil || !transportError(reply.err) || ctx.Err() != nil || c.ctx.Err() != nil || c.discarded.Err() != nil {
		return unresolved(reply.err.Error())
	}
	_ = c.shutdown(reply.err, false)
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLifetime := context.AfterFunc(c.ctx, cancel)
	defer stopLifetime()
	stopDiscard := context.AfterFunc(c.discarded, cancel)
	defer stopDiscard()
	if dialCtx.Err() != nil || c.ctx.Err() != nil || c.discarded.Err() != nil {
		return unresolved(reply.err.Error())
	}
	next, err := c.Reconnect(dialCtx, c.redial)
	if err != nil {
		return unresolved(err.Error())
	}
	if next.Negotiated().InstanceID != c.Negotiated().InstanceID {
		_ = next.Close()
		return unresolved("the Core instance changed")
	}
	// Check the old connection before replay even if its cancellation callback
	// has not run yet.
	if c.discarded.Err() != nil {
		cancel()
	}
	reply = next.exchange(dialCtx, id, method, params)
	value, err := commandResult[T](method, reply)
	if err == nil {
		return value, next, nil
	}
	_ = next.Close()
	if reply.frame == nil {
		return unresolved(err.Error())
	}
	return zero, nil, err
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
