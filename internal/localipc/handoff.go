package localipc

import "errors"

const (
	TurnHandoff    = "turn_handoff"
	PrepareHandoff = "prepare_handoff"
	GetTurnHandoff = "get_turn_handoff"

	HandoffPending     = "pending"
	HandoffApplied     = "applied"
	HandoffUnconfirmed = "unconfirmed"
)

type PrepareHandoffParams struct {
	Workspace string  `json:"workspace"`
	TreeID    string  `json:"tree_id"`
	Driver    string  `json:"driver"`
	Model     string  `json:"model"`
	Provider  *string `json:"provider,omitempty"`
	Mode      *string `json:"mode,omitempty"`
	Body      *string `json:"body,omitempty"`
}

type HandoffConfirmation struct {
	Confirmed          bool   `json:"confirmed"`
	BaseSeq            int64  `json:"base_seq,string"`
	Body               string `json:"body"`
	ConfirmationSHA256 string `json:"confirmation_sha256"`
}

type HandoffSelection struct {
	Driver        string `json:"driver"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Role          string `json:"role"`
	RequestedMode string `json:"requested_mode"`
	Mode          string `json:"effective_mode"`
	Permission    uint8  `json:"effective_permission"`
	BackendRef    string `json:"backend_ref,omitempty"`
}

type HandoffBinding struct {
	Seq       int64            `json:"seq,string"`
	Selection HandoffSelection `json:"selection"`
}

type HandoffMetadata struct {
	Source             HandoffBinding   `json:"source"`
	Target             HandoffSelection `json:"target"`
	BaseSeq            int64            `json:"base_seq,string"`
	Bytes              int              `json:"bytes"`
	SHA256             string           `json:"sha256"`
	ConfirmationSHA256 string           `json:"confirmation_sha256"`
}

type PrepareHandoffResult struct {
	HandoffMetadata
	Body string `json:"body"`
}

type TurnHandoffRecord struct {
	HandoffMetadata
	State     string         `json:"state"`
	Effective HandoffBinding `json:"effective_binding"`
}

type TurnHandoffResult struct {
	Handoff *TurnHandoffRecord `json:"handoff"`
}

type handoffHost interface {
	PrepareHandoff(PrepareHandoffParams) (PrepareHandoffResult, error)
	GetTurnHandoff(RunParams) (TurnHandoffResult, error)
}

func handoffQuery(method string) bool {
	return method == PrepareHandoff || method == GetTurnHandoff
}

func decodePrepareHandoff(o object) (PrepareHandoffParams, error) {
	var p PrepareHandoffParams
	var body *unicodeText
	if err := o.decode(map[string]any{"workspace": &p.Workspace, "tree_id": &p.TreeID, "driver": &p.Driver, "model": &p.Model},
		map[string]any{"provider": &p.Provider, "mode": &p.Mode, "body": &body}); err != nil {
		return p, err
	}
	if body != nil {
		p.Body = new(string(*body))
	}
	return p, checkTreeID(p.TreeID)
}

func (p *HandoffConfirmation) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	return o.decode(map[string]any{
		"base_seq": (*wireSequence)(&p.BaseSeq), "body": (*unicodeText)(&p.Body), "confirmation_sha256": &p.ConfirmationSHA256,
	}, map[string]any{"confirmed": &p.Confirmed})
}

func (s *HandoffSelection) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	return o.decode(map[string]any{
		"driver": &s.Driver, "provider": &s.Provider, "model": &s.Model, "role": &s.Role,
		"requested_mode": &s.RequestedMode, "effective_mode": &s.Mode, "effective_permission": &s.Permission,
	}, map[string]any{"backend_ref": &s.BackendRef})
}

func (b *HandoffBinding) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	return o.decode(map[string]any{"seq": (*wireSequence)(&b.Seq), "selection": &b.Selection}, nil)
}

func (m *HandoffMetadata) fields() map[string]any {
	return map[string]any{
		"source": &m.Source, "target": &m.Target, "base_seq": (*wireSequence)(&m.BaseSeq),
		"bytes": &m.Bytes, "sha256": &m.SHA256, "confirmation_sha256": &m.ConfirmationSHA256,
	}
}

func decodePreparedHandoff(o object) (PrepareHandoffResult, error) {
	var p PrepareHandoffResult
	fields := p.HandoffMetadata.fields()
	fields["body"] = (*unicodeText)(&p.Body)
	err := o.decode(fields, nil)
	return p, err
}

func (r *TurnHandoffRecord) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	fields := r.HandoffMetadata.fields()
	fields["state"], fields["effective_binding"] = &r.State, &r.Effective
	if err := o.decode(fields, nil); err != nil {
		return err
	}
	switch r.State {
	case HandoffPending, HandoffApplied, HandoffUnconfirmed:
		return nil
	default:
		return errors.New("localipc: invalid handoff delivery state")
	}
}

func checkHandoffSelection(s HandoffSelection) error {
	return checkFrameStrings(s.Driver, s.Provider, s.Model, s.Role, s.RequestedMode, s.Mode, s.BackendRef)
}

func checkHandoffMetadata(m HandoffMetadata) error {
	if err := checkHandoffSelection(m.Source.Selection); err != nil {
		return err
	}
	if err := checkHandoffSelection(m.Target); err != nil {
		return err
	}
	return checkFrameStrings(m.SHA256, m.ConfirmationSHA256)
}
