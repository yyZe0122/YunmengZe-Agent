package localipc

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	RootHistoryPageEvents = 64
	RootHistoryFrameBytes = MaxPayloadBytes // including the four-byte header
)

type RootHistoryParams struct {
	Workspace string `json:"workspace"`
	TreeID    string `json:"tree_id"`
	HeadSeq   int64  `json:"head_seq,string"`
	RunID     string `json:"run_id,omitempty"`
	BeforeSeq *int64 `json:"before_seq,string,omitempty"`
	AfterSeq  *int64 `json:"after_seq,string,omitempty"`
}

type RootHistoryResult struct {
	RootHistory RootHistoryPage `json:"root_history"`
}

type RootHistoryPage struct {
	TreeID        string              `json:"tree_id"`
	HeadSeq       int64               `json:"head_seq,string"`
	RunID         string              `json:"run_id,omitempty"`
	Records       []RootHistoryRecord `json:"records"`
	HasMore       bool                `json:"has_more"`
	NextBeforeSeq int64               `json:"next_before_seq,string,omitempty"`
	NextAfterSeq  int64               `json:"next_after_seq,string,omitempty"`
}

type RootHistoryRecord struct {
	Seq   int64  `json:"seq,string"`
	At    string `json:"at"`
	RunID string `json:"run_id"`
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	Tool  string `json:"tool,omitempty"`
	State string `json:"state,omitempty"`
}

type rootHistoryHost interface {
	RootHistory(context.Context, RootHistoryParams) (RootHistoryResult, error)
}

func decodeRootHistoryParams(o object) (RootHistoryParams, error) {
	var p RootHistoryParams
	var run *string
	var before, after *wireSequence
	if err := o.decode(map[string]any{
		"workspace": (*unicodeText)(&p.Workspace), "tree_id": &p.TreeID,
		"head_seq": (*wireSequence)(&p.HeadSeq),
	}, map[string]any{"run_id": &run, "before_seq": &before, "after_seq": &after}); err != nil {
		return p, err
	}
	if run != nil {
		if !hexIDPattern.MatchString(*run) {
			return p, errors.New("localipc: invalid run_id")
		}
		p.RunID = *run
	}
	if before != nil && after != nil {
		return p, errors.New("localipc: before_seq and after_seq are mutually exclusive")
	}
	p.BeforeSeq, p.AfterSeq = (*int64)(before), (*int64)(after)
	return p, checkTreeID(p.TreeID)
}

func (p RootHistoryPage) MarshalJSON() ([]byte, error) {
	if p.Records == nil {
		p.Records = []RootHistoryRecord{}
	}
	type page RootHistoryPage
	return json.Marshal(page(p))
}

func (p *RootHistoryPage) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	_, hasRun := o["run_id"]
	_, hasBefore := o["next_before_seq"]
	_, hasAfter := o["next_after_seq"]
	if err := o.decode(map[string]any{
		"tree_id": &p.TreeID, "head_seq": (*wireSequence)(&p.HeadSeq),
		"records": &p.Records, "has_more": &p.HasMore,
	}, map[string]any{
		"run_id": &p.RunID, "next_before_seq": (*wireSequence)(&p.NextBeforeSeq),
		"next_after_seq": (*wireSequence)(&p.NextAfterSeq),
	}); err != nil {
		return err
	}
	if hasRun && p.RunID == "" || hasBefore && p.NextBeforeSeq == 0 || hasAfter && p.NextAfterSeq == 0 {
		return errors.New("localipc: empty optional root history field")
	}
	return p.validate()
}

func (r *RootHistoryRecord) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	if err := o.take("type", &r.Type); err != nil {
		return err
	}
	required := map[string]any{"seq": (*wireSequence)(&r.Seq), "at": &r.At, "run_id": &r.RunID}
	var optional map[string]any
	switch r.Type {
	case "delta", "thinking", "assistant_end":
		optional = map[string]any{"text": (*unicodeText)(&r.Text)}
	case "tool_start", "tool_progress", "tool_end":
		optional = map[string]any{"text": (*unicodeText)(&r.Text), "tool": (*unicodeText)(&r.Tool)}
	case "run.finished":
		required["state"] = &r.State
	}
	return o.decode(required, optional)
}

func (p RootHistoryPage) validate() error {
	if !hexIDPattern.MatchString(p.TreeID) || p.HeadSeq < 1 ||
		p.RunID != "" && !hexIDPattern.MatchString(p.RunID) {
		return errors.New("localipc: invalid root history identity or head")
	}
	if p.NextBeforeSeq == 0 && p.NextAfterSeq == 0 {
		if p.HasMore || len(p.Records) != 0 {
			return errors.New("localipc: root history without a covered range")
		}
		return nil
	}
	if p.NextBeforeSeq < 1 || p.NextAfterSeq < p.NextBeforeSeq || p.NextAfterSeq > p.HeadSeq ||
		p.NextAfterSeq-p.NextBeforeSeq >= RootHistoryPageEvents || len(p.Records) > RootHistoryPageEvents {
		return errors.New("localipc: invalid root history covered range")
	}
	previous := p.NextBeforeSeq - 1
	for _, record := range p.Records {
		if record.Seq <= previous || record.Seq > p.NextAfterSeq || !validTimestamp(record.At) ||
			!hexIDPattern.MatchString(record.RunID) || p.RunID != "" && p.RunID != record.RunID {
			return errors.New("localipc: invalid root history record position or identity")
		}
		if err := record.validateContent(); err != nil {
			return err
		}
		previous = record.Seq
	}
	return nil
}

func (r RootHistoryRecord) validateContent() error {
	switch r.Type {
	case "run.started":
		if r.Text == "" && r.Tool == "" && r.State == "" {
			return nil
		}
	case "run.finished":
		if r.Text == "" && r.Tool == "" && driver.TaskTerminal(r.State).Valid() {
			return nil
		}
	case "delta", "thinking", "assistant_end":
		if r.Tool == "" && r.State == "" {
			return checkFrameStrings(r.Text)
		}
	case "tool_start", "tool_progress", "tool_end":
		if r.State == "" && (r.Tool != "ask_user" || r.Text == "") {
			return checkFrameStrings(r.Text, r.Tool)
		}
	}
	return errors.New("localipc: invalid root history record content")
}
