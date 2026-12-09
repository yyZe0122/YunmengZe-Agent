package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const turnStatusInterval = 5 * time.Second

var errIncompleteTurnStream = errors.New("JSON event stream incomplete: Core evicted the turn history")

type turnStream struct {
	target      localipc.RunParams
	out         io.Writer
	diagnostics *turnOutput
	json        *json.Encoder
	wroteText   bool
	finished    bool
	observed    map[localipc.InteractionParams]struct{}
}

type turnEnd struct {
	state     string
	detail    string
	streamErr error
}

type turnStatus struct {
	state   string
	receipt coreclient.Receipt
	err     error
}

func (s *turnStream) follow(ctx context.Context, c *coreclient.Client, attach, ephemeral bool, statusInterval time.Duration) (err error) {
	var rejectedTarget bool
	if !ephemeral {
		defer func() {
			if err != nil && !s.finished && !rejectedTarget {
				_ = c.Close()
				s.diagnostics.report(fmt.Sprintf("To follow: starscode attach %s %s\nTo request cancellation: starscode cancel %s %s\n",
					s.target.TreeID, s.target.RunID, s.target.TreeID, s.target.RunID))
			}
		}()
	}
	state := "running"
	if attach {
		status := s.status(ctx, c)
		state = status.state
		err = status.err
		if err != nil {
			var reply localipc.Error
			if errors.As(err, &reply) {
				switch reply.Code {
				case "not_found", "tree_not_found", "invalid_request":
					rejectedTarget = true
				}
			}
			return err
		}
	} else {
		if _, err := fmt.Fprintf(s.diagnostics, "tree_id=%s run_id=%s\n", s.target.TreeID, s.target.RunID); err != nil {
			return err
		}
	}
	if s.json != nil {
		if err := s.json.Encode(map[string]string{"type": "session", "id": s.target.TreeID}); err != nil {
			return err
		}
	}
	if state != "running" {
		return s.finish(turnEnd{state: state}, true)
	}

	rules, err := c.TurnRules(ctx, localipc.TurnRulesParams{
		TreeID: s.target.TreeID, RunID: s.target.RunID, AfterSeq: 0,
	})
	if err != nil {
		return err
	}
	if len(rules) != 1 || rules[0].TaskID != s.target.TreeID {
		return fmt.Errorf("turn_rules did not identify the root start for tree %s run %s", s.target.TreeID, s.target.RunID)
	}
	sub, err := c.Subscribe(ctx, localipc.SubscribeParams{TreeID: s.target.TreeID, AfterSeq: rules[0].StartSeq})
	if err != nil {
		return err
	}
	idle := time.NewTimer(statusInterval)
	defer idle.Stop()
	var fallback *turnStatus
	var end *turnEnd
	var snapshotSkipped bool
	var streamErr error
	apply := func(frame localipc.Frame) error {
		switch f := frame.(type) {
		case localipc.Event:
			var err error
			end, err = s.event(ctx, c, f.Event, fallback == nil)
			return err
		case localipc.Snapshot:
			// A snapshot has no run ID. A post-snapshot running status
			// verifies that its projection belongs to the accepted turn.
			if fallback == nil {
				status := s.status(ctx, c)
				if status.err == nil && status.state == "running" {
					return s.snapshot(ctx, c, f.View)
				}
				fallback = &status
			}
			snapshotSkipped = true
			if s.json != nil {
				streamErr = errIncompleteTurnStream
			}
		}
		return nil
	}
	for {
		if fallback != nil {
			// The status receipt can follow already committed output.
			applied, err := sub.ApplyBefore(ctx, fallback.receipt, apply)
			if err != nil {
				return err
			}
			if !applied {
				if fallback.err != nil {
					return fallback.err
				}
				return s.finish(turnEnd{state: fallback.state, streamErr: streamErr}, true)
			}
		} else {
			idle.Reset(statusInterval)
			applied, err := sub.Next(ctx, idle.C, apply)
			if err != nil {
				return err
			}
			if !applied {
				status := s.status(ctx, c)
				if status.err != nil || status.state != "running" {
					fallback = &status
				}
			}
		}
		if end != nil {
			end.streamErr = streamErr
			return s.finish(*end, attach || snapshotSkipped)
		}
	}
}

func (s *turnStream) status(ctx context.Context, c *coreclient.Client) turnStatus {
	status, receipt, err := c.Status(ctx, s.target)
	if err != nil {
		return turnStatus{receipt: receipt, err: err}
	}
	switch status.State {
	case "running", "completed", "failed", "cancelled":
		return turnStatus{state: status.State, receipt: receipt}
	default:
		return turnStatus{receipt: receipt, err: fmt.Errorf("unexpected Core turn state %q", status.State)}
	}
}

func (s *turnStream) snapshot(ctx context.Context, c *coreclient.Client, view localipc.TreeView) error {
	if s.json == nil {
		if _, err := fmt.Fprintln(s.diagnostics, "Truncated: Core evicted event history; showing the retained turn text"); err != nil {
			return err
		}
		for _, text := range view.PartialText {
			if text.TaskID == s.target.TreeID {
				if err := s.text(text.Text); err != nil {
					return err
				}
				break
			}
		}
	}
	for _, pending := range view.Pending {
		if err := s.observe(ctx, c, pending); err != nil {
			return err
		}
	}
	if s.json != nil {
		return errIncompleteTurnStream
	}
	return nil
}

func (s *turnStream) event(ctx context.Context, c *coreclient.Client, event localipc.TreeEvent, observePending bool) (*turnEnd, error) {
	switch event.Type {
	case "driver.event", "run.finished", "interaction.requested":
	default:
		return nil, nil
	}
	var payload struct {
		RunID  string       `json:"run_id"`
		Event  driver.Event `json:"event"`
		State  string       `json:"state"`
		Error  string       `json:"error"`
		TaskID string       `json:"task_id"`
		Kind   string       `json:"kind"`
		ID     string       `json:"id"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return nil, err
	}
	if payload.RunID != s.target.RunID {
		return nil, nil
	}
	switch event.Type {
	case "driver.event":
		return nil, s.driverEvent(payload.Event)
	case "interaction.requested":
		// A status receipt ends live observation. Applying its prefix needs
		// only the received frames, even if Core has disconnected.
		if !observePending {
			return nil, nil
		}
		return nil, s.observe(ctx, c, localipc.Pending{TaskID: payload.TaskID, Kind: payload.Kind, ID: payload.ID})
	default:
		return &turnEnd{state: payload.State, detail: payload.Error}, nil
	}
}

func (s *turnStream) driverEvent(event driver.Event) error {
	if s.json != nil {
		return s.json.Encode(event)
	}
	switch event.Type {
	case "delta":
		if event.TaskID == "" || event.TaskID == s.target.TreeID {
			return s.text(event.Text)
		}
	case "tool_start":
		_, err := fmt.Fprintf(s.diagnostics, "[%s]\n", event.Tool)
		return err
	case "info":
		_, err := fmt.Fprintln(s.diagnostics, event.Text)
		return err
	}
	return nil
}

func (s *turnStream) text(text string) error {
	if text == "" {
		return nil
	}
	_, err := io.WriteString(s.out, text)
	s.wroteText = true
	return err
}

func (s *turnStream) observe(ctx context.Context, c *coreclient.Client, pending localipc.Pending) error {
	params := localipc.InteractionParams{TreeID: s.target.TreeID, TaskID: pending.TaskID, Kind: pending.Kind, ID: pending.ID}
	if _, warned := s.observed[params]; warned {
		return nil
	}
	result, err := c.GetInteraction(ctx, params)
	if err != nil {
		var reply localipc.Error
		if errors.As(err, &reply) && reply.Code == "interaction_not_pending" {
			return nil
		}
		return err
	}
	detail := result.Interaction
	if detail.RunID != s.target.RunID || detail.InteractionParams != params {
		return nil
	}
	message := detail.Summary
	if detail.Kind == localipc.QuestionKind {
		message = detail.Question
	}
	if _, err := fmt.Fprintf(s.diagnostics, "Pending %s %s: %s\n", detail.Kind, detail.ID, message); err != nil {
		return err
	}
	if s.observed == nil {
		s.observed = make(map[localipc.InteractionParams]struct{})
	}
	s.observed[params] = struct{}{}
	return nil
}

func (s *turnStream) finish(end turnEnd, reportState bool) error {
	var turnErr error
	switch end.state {
	case "completed":
	case "failed":
		if end.detail == "" {
			end.detail = "turn failed (Core supplied no error details)"
		}
		turnErr = errors.New(end.detail)
	case "cancelled":
		if end.detail == "" {
			end.detail = "turn cancelled"
		}
		turnErr = errors.New(end.detail)
	default:
		return fmt.Errorf("unexpected Core terminal state %q", end.state)
	}
	err := errors.Join(end.streamErr, turnErr)
	if s.json != nil {
		final := map[string]string{"type": "done", "session_id": s.target.TreeID}
		if err != nil {
			final["error"] = err.Error()
		}
		if writeErr := s.json.Encode(final); writeErr != nil {
			return writeErr
		}
	} else {
		if s.wroteText {
			if _, writeErr := fmt.Fprintln(s.out); writeErr != nil {
				return writeErr
			}
		}
		if reportState {
			if _, writeErr := fmt.Fprintf(s.diagnostics, "tree_id=%s run_id=%s state=%s\n", s.target.TreeID, s.target.RunID, end.state); writeErr != nil {
				return writeErr
			}
		}
	}
	s.finished = true
	return err
}
