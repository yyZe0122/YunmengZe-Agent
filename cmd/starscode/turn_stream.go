package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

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

func (s *turnStream) follow(c *turnIPC, attach, ephemeral bool, statusInterval time.Duration) (err error) {
	var rejectedTarget bool
	if !ephemeral {
		defer func() {
			if err != nil && !s.finished && !rejectedTarget {
				c.close()
				s.diagnostics.report(fmt.Sprintf("To follow: starscode attach %s %s\nTo request cancellation: starscode cancel %s %s\n",
					s.target.TreeID, s.target.RunID, s.target.TreeID, s.target.RunID))
			}
		}()
	}
	state := "running"
	if attach {
		state, err = s.status(c)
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

	rules, err := queryTurnIPC[localipc.TurnRulesResult](c, localipc.TurnRules, localipc.TurnRulesParams{
		TreeID: s.target.TreeID, RunID: s.target.RunID, AfterSeq: 0,
	})
	if err != nil {
		return err
	}
	if len(rules) != 1 || rules[0].TaskID != s.target.TreeID {
		return fmt.Errorf("turn_rules did not identify the root start for tree %s run %s", s.target.TreeID, s.target.RunID)
	}
	cursor, err := c.subscribe(s.target.TreeID, rules[0].StartSeq)
	if err != nil {
		return err
	}
	idle := time.NewTimer(statusInterval)
	defer idle.Stop()
	var statusErr error
	for {
		// A status receipt can follow already committed output on the wire.
		// Apply those queued frames before falling back to the receipt's state or error.
		if len(c.queue) == 0 {
			if statusErr != nil {
				return statusErr
			}
			if state != "running" {
				return s.finish(turnEnd{state: state}, true)
			}
		}
		idle.Reset(statusInterval)
		frame, err := c.nextStreamFrame(idle.C)
		if err != nil {
			return err
		}
		if frame == nil {
			state, statusErr = s.status(c)
			continue
		}
		var end *turnEnd
		err = cursor.Apply(frame, func(frame localipc.Frame) error {
			var err error
			switch f := frame.(type) {
			case localipc.Event:
				end, err = s.event(c, f.Event)
			case localipc.Snapshot:
				end, err = s.snapshot(c, f.View)
			}
			return err
		})
		if err != nil {
			return err
		}
		if end != nil {
			_, snapshot := frame.(localipc.Snapshot)
			return s.finish(*end, attach || snapshot)
		}
	}
}

func (s *turnStream) status(c *turnIPC) (string, error) {
	status, err := queryTurnIPC[localipc.StatusResult](c, "status", s.target)
	if err != nil {
		return "", err
	}
	switch status.State {
	case "running", "completed", "failed", "cancelled":
		return status.State, nil
	default:
		return "", fmt.Errorf("unexpected Core turn state %q", status.State)
	}
}

func (s *turnStream) snapshot(c *turnIPC, view localipc.TreeView) (*turnEnd, error) {
	// The view has no run ID. Only a post-snapshot status of running proves
	// this view is for the accepted turn, since its start precedes the view.
	state, err := s.status(c)
	if err != nil {
		return nil, err
	}
	if state != "running" {
		end := &turnEnd{state: state}
		if s.json != nil {
			end.streamErr = errIncompleteTurnStream
		}
		return end, nil
	}
	if s.json == nil {
		if _, err := fmt.Fprintln(s.diagnostics, "Truncated: Core evicted event history; showing the retained turn text"); err != nil {
			return nil, err
		}
		for _, text := range view.PartialText {
			if text.TaskID == s.target.TreeID {
				if err := s.text(text.Text); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	for _, pending := range view.Pending {
		if err := s.observe(c, pending); err != nil {
			return nil, err
		}
	}
	if s.json != nil {
		return nil, errIncompleteTurnStream
	}
	return nil, nil
}

func (s *turnStream) event(c *turnIPC, event localipc.TreeEvent) (*turnEnd, error) {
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
		return nil, s.observe(c, localipc.Pending{TaskID: payload.TaskID, Kind: payload.Kind, ID: payload.ID})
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

func (s *turnStream) observe(c *turnIPC, pending localipc.Pending) error {
	params := localipc.InteractionParams{TreeID: s.target.TreeID, TaskID: pending.TaskID, Kind: pending.Kind, ID: pending.ID}
	if _, warned := s.observed[params]; warned {
		return nil
	}
	result, err := queryTurnIPC[localipc.InteractionResult](c, localipc.GetInteraction, params)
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
