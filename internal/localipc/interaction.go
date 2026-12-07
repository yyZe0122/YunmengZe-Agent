package localipc

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

type unicodeText string

func (a *unicodeText) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	// The legacy JSON decoder substitutes U+FFFD for a lone surrogate.
	// Preserve literal U+FFFD, but reject malformed Unicode escapes.
	if strings.ContainsRune(text, utf8.RuneError) && !pairedSurrogates(raw) {
		return errors.New("localipc: invalid Unicode escape in text")
	}
	*a = unicodeText(text)
	return nil
}

func pairedSurrogates(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case 0xdc00 <= unit && unit <= 0xdfff:
			return false
		case 0xd800 <= unit && unit <= 0xdbff:
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

const (
	GetInteraction = "get_interaction"
	ApprovalKind   = "approval"
	QuestionKind   = "question"
)

type InteractionParams struct {
	TreeID string `json:"tree_id"`
	TaskID string `json:"task_id"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
}

type InteractionResult struct {
	Interaction InteractionDetail `json:"interaction"`
}

type InteractionDetail struct {
	InteractionParams
	RunID    string         `json:"run_id"`
	Lineage  []LineageEntry `json:"lineage"`
	Effects  *uint8         `json:"effects,omitempty"`
	Summary  string         `json:"summary,omitempty"`
	Question string         `json:"question,omitempty"`
	Options  []string       `json:"options,omitempty"`
	Multiple *bool          `json:"multiple,omitempty"`
}

type LineageEntry struct {
	TaskID       string `json:"task_id"`
	AdmissionSeq int64  `json:"admission_seq,string"`
}

type interactionHost interface {
	GetInteraction(InteractionParams) (InteractionResult, error)
}

func interactionMethod(method string) bool {
	return method == GetInteraction || method == methodApproval || method == methodQuestion
}

func decodeInteractionParams(o object) (InteractionParams, error) {
	var p InteractionParams
	if err := o.decode(map[string]any{
		"tree_id": &p.TreeID, "task_id": &p.TaskID, "kind": &p.Kind, "id": &p.ID,
	}, nil); err != nil {
		return p, err
	}
	return p, checkTreeID(p.TreeID)
}

func (l *LineageEntry) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	if err := o.decode(map[string]any{
		"task_id": &l.TaskID, "admission_seq": (*wireSequence)(&l.AdmissionSeq),
	}, nil); err != nil {
		return err
	}
	if !hexIDPattern.MatchString(l.TaskID) || l.AdmissionSeq <= 0 {
		return errors.New("localipc: invalid interaction lineage entry")
	}
	return nil
}

func (d *InteractionDetail) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	if err := o.take("kind", &d.Kind); err != nil {
		return err
	}
	required := map[string]any{
		"tree_id": &d.TreeID, "task_id": &d.TaskID, "id": &d.ID,
		"run_id": &d.RunID, "lineage": &d.Lineage,
	}
	var optional map[string]any
	switch d.Kind {
	case ApprovalKind:
		required["effects"], required["summary"] = &d.Effects, &d.Summary
	case QuestionKind:
		required["question"], required["multiple"] = &d.Question, &d.Multiple
		optional = map[string]any{"options": &d.Options}
	default:
		return errors.New("localipc: unknown interaction kind")
	}
	if err := o.decode(required, optional); err != nil {
		return err
	}
	if !hexIDPattern.MatchString(d.TreeID) || !hexIDPattern.MatchString(d.RunID) ||
		len(d.Lineage) == 0 || d.Lineage[0].TaskID != d.TreeID ||
		d.Lineage[len(d.Lineage)-1].TaskID != d.TaskID || !validLabel(d.ID) {
		return errors.New("localipc: invalid interaction identity")
	}
	return nil
}

func checkInteractionDetail(d InteractionDetail) error {
	for _, entry := range d.Lineage {
		if err := checkFrameStrings(entry.TaskID); err != nil {
			return err
		}
	}
	if err := checkFrameStrings(d.Options...); err != nil {
		return err
	}
	return checkFrameStrings(d.TreeID, d.RunID, d.TaskID, d.Kind, d.ID, d.Summary, d.Question)
}
