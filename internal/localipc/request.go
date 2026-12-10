package localipc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

const (
	maxWriteIDs       = 4096
	maxReceiptBytes   = 1 << 10 // complete frame, including the length header
	methodPing        = "ping"
	methodStatus      = "status"
	methodStartTurn   = "start_turn"
	methodCancelRun   = "cancel_run"
	methodApproval    = "answer_approval"
	methodQuestion    = "answer_question"
	methodSubscribe   = "subscribe"
	methodUnsubscribe = "unsubscribe"
)

const errInvalidWorkspace = CommandError("invalid_workspace")

var tokenPattern = regexp.MustCompile("^[a-z][a-z0-9_.-]*$")

// When encoding a Request, implemented methods require their corresponding
// parameter struct or a non-nil pointer to it. Reserved and unknown methods
// require a JSON object as json.RawMessage or a non-nil *json.RawMessage.
// Decoding returns typed parameters, except for queries validated after
// capability negotiation and reserved or unknown methods (json.RawMessage).
type Request struct {
	InstanceID string `json:"instance_id"`
	RequestID  string `json:"request_id"`
	Method     string `json:"method"`
	Params     any    `json:"params"`
}

// For encoding, Result.Value accepts Empty, StatusResult, StartTurnResult,
// SubscribeResult, TurnRulesResult, InteractionResult, PrepareHandoffResult,
// TurnHandoffResult, LatestRootResult, RootViewResult, ListRootsResult,
// RootHistoryResult or non-nil pointers to these types.
type Result struct {
	RequestID string `json:"request_id"`
	Value     any    `json:"value"`
}

type Error struct {
	RequestID      string  `json:"request_id,omitempty"`
	Code           string  `json:"code"`
	SupportedMajor *uint32 `json:"supported_major,omitempty"`
	Detail         string  `json:"detail,omitempty"`
}

func (Request) frameKind() string { return "request" }
func (Result) frameKind() string  { return "result" }
func (Error) frameKind() string   { return "error" }
func (e Error) Error() string {
	if e.Detail != "" {
		return "localipc: " + e.Code + ": " + e.Detail
	}
	return "localipc: " + e.Code
}

// Empty is the parameter type for ping and the result of commands with no
// return fields.
type Empty struct{}

// RunParams identifies a run within its tree.
type RunParams struct {
	TreeID string `json:"tree_id"`
	RunID  string `json:"run_id"`
}

type LatestRootParams struct {
	Workspace string `json:"workspace"`
}

type LatestRootResult struct {
	RootID  string `json:"root_id"`
	Partial bool   `json:"partial,omitempty"`
}

type StartTurnParams struct {
	Workspace string               `json:"workspace"`
	Input     string               `json:"input"`
	SessionID *string              `json:"session_id,omitempty"`
	Driver    *string              `json:"driver,omitempty"`
	Provider  *string              `json:"provider,omitempty"`
	Model     *string              `json:"model,omitempty"`
	Mode      *string              `json:"mode,omitempty"`
	Role      *string              `json:"role,omitempty"`
	TimeoutMS *int                 `json:"timeout_ms,omitempty"`
	Handoff   *HandoffConfirmation `json:"handoff,omitempty"`
}

func (p StartTurnParams) hasSelection() bool {
	return p.Driver != nil || p.Provider != nil || p.Model != nil || p.Mode != nil || p.Role != nil
}

func (p StartTurnParams) ValidateTimeout() error {
	if p.TimeoutMS != nil && (*p.TimeoutMS < 1 || *p.TimeoutMS > 86400000) {
		return errors.New("localipc: timeout_ms must be an integer in 1..86400000")
	}
	return nil
}

type ApprovalParams struct {
	TreeID     string `json:"tree_id"`
	TaskID     string `json:"task_id"`
	ApprovalID string `json:"approval_id"`
	Decision   string `json:"decision"`
}

type QuestionParams struct {
	TreeID     string `json:"tree_id"`
	TaskID     string `json:"task_id"`
	QuestionID string `json:"question_id"`
	Answer     string `json:"answer"`
}

type SubscribeParams struct {
	TreeID   string `json:"tree_id"`
	AfterSeq int64  `json:"after_seq,string"`
}

type UnsubscribeParams struct {
	SubscriptionID string `json:"subscription_id"`
}

type StatusResult struct {
	State string `json:"state"`
}

type StartTurnResult struct {
	TreeID string `json:"tree_id"`
	RunID  string `json:"run_id"`
}

type SubscribeResult struct {
	Mode    string `json:"mode"`
	HeadSeq int64  `json:"head_seq,string"`
}

// Host executes Core commands. Calls may run concurrently across requests.
// The host owns their lifetime, including when clients disconnect.
type Host interface {
	Status(RunParams) (StatusResult, error)
	StartTurn(StartTurnParams) (StartTurnResult, error)
	CancelRun(RunParams) error
	AnswerApproval(ApprovalParams) error
	AnswerQuestion(QuestionParams) error
}

type latestRootHost interface {
	LatestRootID(context.Context, LatestRootParams) (LatestRootResult, error)
}

// CommandError lets the host expose a stable wire code instead of generic
// command_failed. It must consist of lowercase letters, digits, _, . or - and
// start with a letter.
type CommandError string

func (e CommandError) Error() string { return string(e) }

// DetailedError explicitly supplies a diagnostic safe to send to a peer.
type DetailedError interface {
	error
	CommandDetail() string
}

func decodeRequest(o object, deferGatedParams bool) (Frame, error) {
	var req Request
	var raw json.RawMessage
	if err := o.take("method", &req.Method); err != nil {
		return nil, err
	}
	envelope := map[string]any{"instance_id": &req.InstanceID, "request_id": &req.RequestID}
	deferRootQuery := deferGatedParams && (req.Method == RootView || req.Method == ListRoots || req.Method == RootHistory)
	if deferRootQuery {
		// The instance and capability gates run before interpreting the query.
		raw = o["params"]
		delete(o, "params")
	} else {
		envelope["params"] = &raw
	}
	if err := o.decode(envelope, nil); err != nil {
		return nil, err
	}
	if err := checkInstanceID(req.InstanceID); err != nil {
		return nil, err
	}
	if !validRequestID(req.RequestID) {
		return nil, errors.New("localipc: invalid request_id")
	}
	if deferRootQuery || deferGatedParams && req.Method == LatestRoot {
		req.Params = raw
		return req, nil
	}
	params, err := parseObject(raw)
	if err != nil {
		return nil, err
	}
	if deferGatedParams && (interactionMethod(req.Method) || handoffQuery(req.Method) ||
		req.Method == methodStartTurn && params["handoff"] != nil) {
		req.Params = params
		return req, nil
	}
	req.Params, err = decodeParams(req.Method, params, raw)
	if err != nil {
		return nil, err
	}
	return req, nil
}

func decodeParams(method string, o object, raw json.RawMessage) (any, error) {
	switch method {
	case methodPing:
		return Empty{}, o.decode(nil, nil)
	case LatestRoot:
		return decodeLatestRootParams(o)
	case RootView:
		return decodeRootViewParams(o)
	case ListRoots:
		return decodeListRootsParams(o)
	case RootHistory:
		return decodeRootHistoryParams(o)
	case methodStatus, methodCancelRun, GetTurnHandoff:
		var p RunParams
		err := o.decode(map[string]any{"tree_id": &p.TreeID, "run_id": &p.RunID}, nil)
		if err != nil {
			return nil, err
		}
		if method == GetTurnHandoff && !hexIDPattern.MatchString(p.RunID) {
			return nil, errors.New("localipc: invalid run_id")
		}
		return p, checkTreeID(p.TreeID)
	case TurnRules, GetInteraction:
		return o, nil
	case PrepareHandoff:
		return decodePrepareHandoff(o)
	case methodStartTurn:
		var p StartTurnParams
		err := o.decode(map[string]any{"workspace": &p.Workspace, "input": &p.Input},
			map[string]any{
				"session_id": &p.SessionID, "driver": &p.Driver, "provider": &p.Provider,
				"model": &p.Model, "mode": &p.Mode, "role": &p.Role, "timeout_ms": &p.TimeoutMS,
				"handoff": &p.Handoff,
			})
		if err != nil {
			return nil, err
		}
		return p, p.ValidateTimeout()
	case methodApproval:
		var p ApprovalParams
		err := o.decode(map[string]any{
			"tree_id": &p.TreeID, "task_id": &p.TaskID, "approval_id": &p.ApprovalID, "decision": &p.Decision,
		}, nil)
		if err != nil {
			return nil, err
		}
		return p, checkTreeID(p.TreeID)
	case methodQuestion:
		var p QuestionParams
		err := o.decode(map[string]any{
			"tree_id": &p.TreeID, "task_id": &p.TaskID, "question_id": &p.QuestionID, "answer": (*unicodeText)(&p.Answer),
		}, nil)
		if err != nil {
			return nil, err
		}
		return p, checkTreeID(p.TreeID)
	case methodSubscribe:
		var p SubscribeParams
		err := o.decode(map[string]any{"tree_id": &p.TreeID, "after_seq": (*wireSequence)(&p.AfterSeq)}, nil)
		if err != nil {
			return nil, err
		}
		return p, checkTreeID(p.TreeID)
	case methodUnsubscribe:
		var p UnsubscribeParams
		if err := o.decode(map[string]any{"subscription_id": &p.SubscriptionID}, nil); err != nil {
			return nil, err
		}
		if !validRequestID(p.SubscriptionID) {
			return nil, errors.New("localipc: invalid subscription_id")
		}
		return p, nil
	default:
		return raw, nil
	}
}

func decodeLatestRootParams(o object) (LatestRootParams, error) {
	var p LatestRootParams
	if err := o.decode(map[string]any{"workspace": (*unicodeText)(&p.Workspace)}, nil); err != nil {
		return p, err
	}
	if p.Workspace == "" {
		return p, errInvalidWorkspace
	}
	return p, nil
}

func decodeTurnRulesParams(o object) (TurnRulesParams, error) {
	var p TurnRulesParams
	if err := o.decode(map[string]any{
		"tree_id": &p.TreeID, "run_id": &p.RunID, "after_seq": (*wireSequence)(&p.AfterSeq),
	}, nil); err != nil {
		return TurnRulesParams{}, err
	}
	return p, checkTurnRulesParams(p)
}

func checkTurnRulesParams(p TurnRulesParams) error {
	if !hexIDPattern.MatchString(p.RunID) {
		return errors.New("localipc: invalid run_id")
	}
	if p.AfterSeq < 0 {
		return errors.New("localipc: expected unsigned decimal sequence")
	}
	return checkTreeID(p.TreeID)
}

func checkTreeID(id string) error {
	if !hexIDPattern.MatchString(id) {
		return errors.New("localipc: invalid tree_id")
	}
	return nil
}

func decodeResult(o object, frameBytes int) (Frame, error) {
	var result Result
	var raw json.RawMessage
	if err := o.decode(map[string]any{"request_id": &result.RequestID, "value": &raw}, nil); err != nil {
		return nil, err
	}
	if !validRequestID(result.RequestID) {
		return nil, errors.New("localipc: invalid request_id")
	}
	if raw[0] == '[' {
		var rules TurnRulesResult
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, err
		}
		if len(rules) > 1 {
			return nil, errors.New("localipc: expected at most one turn rules record")
		}
		result.Value = rules
		return result, nil
	}
	value, err := parseObject(raw)
	if err != nil {
		return nil, err
	}

	switch {
	case len(value) == 0:
		result.Value = Empty{}
	case value["roots"] != nil:
		result.Value, err = decodeListRootsResult(value)
	case value[RootView] != nil:
		var root RootViewResult
		err = value.decode(map[string]any{RootView: &root.RootView}, nil)
		result.Value = root
	case value[RootHistory] != nil:
		if frameBytes > RootHistoryFrameBytes {
			return nil, ErrFrameSize
		}
		var root RootHistoryResult
		err = value.decode(map[string]any{RootHistory: &root.RootHistory}, nil)
		result.Value = root
	case value["interaction"] != nil:
		var detail InteractionResult
		err = value.decode(map[string]any{"interaction": &detail.Interaction}, nil)
		result.Value = detail
	case value["source"] != nil:
		result.Value, err = decodePreparedHandoff(value)
	case value["handoff"] != nil:
		var handoff TurnHandoffResult
		if string(value["handoff"]) == "null" {
			delete(value, "handoff")
			err = value.decode(nil, nil)
		} else {
			err = value.decode(map[string]any{"handoff": &handoff.Handoff}, nil)
		}
		result.Value = handoff
	case value["state"] != nil:
		var status StatusResult
		err = value.decode(map[string]any{"state": &status.State}, nil)
		result.Value = status
	case value["root_id"] != nil:
		var latest LatestRootResult
		err = value.decode(map[string]any{"root_id": &latest.RootID}, map[string]any{"partial": &latest.Partial})
		if err == nil && (latest.RootID == "" && latest.Partial || latest.RootID != "" && !hexIDPattern.MatchString(latest.RootID)) {
			err = errors.New("localipc: invalid latest_root result")
		}
		result.Value = latest
	case value["tree_id"] != nil:
		var started StartTurnResult
		err = value.decode(map[string]any{"tree_id": &started.TreeID, "run_id": &started.RunID}, nil)
		if err == nil {
			err = checkTreeID(started.TreeID)
		}
		result.Value = started
	case value["mode"] != nil:
		var subscribed SubscribeResult
		err = value.decode(map[string]any{"mode": &subscribed.Mode, "head_seq": (*wireSequence)(&subscribed.HeadSeq)}, nil)
		if err == nil && subscribed.Mode != "replay" && subscribed.Mode != "snapshot" {
			err = errors.New("localipc: invalid subscribe mode")
		}
		result.Value = subscribed
	default:
		err = errors.New("localipc: unknown result value")
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func decodeError(o object) (Frame, error) {
	var frame Error
	_, hasRequestID := o["request_id"]
	_, hasDetail := o["detail"]
	err := o.decode(map[string]any{"code": &frame.Code}, map[string]any{
		"request_id": &frame.RequestID, "supported_major": &frame.SupportedMajor, "detail": &frame.Detail,
	})
	if err != nil {
		return nil, err
	}
	if !tokenPattern.MatchString(frame.Code) || (hasRequestID && !validRequestID(frame.RequestID)) {
		return nil, errors.New("localipc: invalid error code or request_id")
	}
	if hasDetail && (!hasRequestID || frame.Detail == "") {
		return nil, errors.New("localipc: nonempty detail is allowed only on command errors")
	}
	if frame.Code == "version_mismatch" {
		if hasRequestID || frame.SupportedMajor == nil {
			return nil, errors.New("localipc: version_mismatch requires supported_major only")
		}
	} else if frame.SupportedMajor != nil {
		return nil, errors.New("localipc: unexpected supported_major")
	} else if frame.Code != "protocol_error" && !hasRequestID {
		return nil, errors.New("localipc: command error requires request_id")
	}
	return frame, nil
}

type requestSignature struct {
	method string
	params [sha256.Size]byte
}

func signature(req Request) requestSignature {
	// All of the idempotent methods have already been decoded to concrete
	// structs, preserving the presence of optional turn fields.
	canonical, err := json.Marshal(req.Params)
	if err != nil {
		panic(err)
	}
	return requestSignature{method: req.Method, params: sha256.Sum256(canonical)}
}

type receipt struct {
	signature     requestSignature
	done          chan struct{}
	bytes         []byte // both encodings are immutable once done closes
	detailedBytes []byte
}

// WaitWrites waits for every write registered at the time of the call. A
// disconnected peer may have registered a write whose host call has yet to run.
func (s *Server) WaitWrites(ctx context.Context) error {
	s.writeMu.Lock()
	var pending []<-chan struct{}
	for _, r := range s.writes {
		select {
		case <-r.done:
		default:
			pending = append(pending, r.done)
		}
	}
	s.writeMu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *Server) registerWrite(req Request) (*receipt, string) {
	key := signature(req)
	s.writeMu.Lock()
	if existing, ok := s.writes[req.RequestID]; ok {
		s.writeMu.Unlock()
		if existing.signature != key {
			return nil, "request_id_conflict"
		}
		return existing, ""
	}
	if len(s.writes) == maxWriteIDs {
		s.writeMu.Unlock()
		return nil, "idempotency_full"
	}
	r := &receipt{signature: key, done: make(chan struct{})}
	s.writes[req.RequestID] = r
	s.writeMu.Unlock()

	go func() {
		value, err := executeWrite(s.host, req)
		r.bytes, r.detailedBytes = encodeReply(req.RequestID, value, err, maxReceiptBytes)
		close(r.done)
	}()
	return r, ""
}

func executeWrite(host Host, req Request) (any, error) {
	switch p := req.Params.(type) {
	case StartTurnParams:
		return host.StartTurn(p)
	case RunParams:
		return Empty{}, host.CancelRun(p)
	case ApprovalParams:
		return Empty{}, host.AnswerApproval(p)
	case QuestionParams:
		return Empty{}, host.AnswerQuestion(p)
	default:
		panic("localipc: write with unregistered parameter type")
	}
}

func encodeReply(id string, value any, err error, maxFrameBytes int) (legacy, detailed []byte) {
	var frame Frame = Result{RequestID: id, Value: value}
	var commandErr CommandError
	switch {
	case errors.As(err, &commandErr) && tokenPattern.MatchString(string(commandErr)):
		frame = Error{RequestID: id, Code: string(commandErr)}
	case err != nil:
		return errorReply(id, "command_failed"), nil
	}
	encoded, encodeErr := EncodeFrame(frame)
	if errors.Is(encodeErr, ErrFrameSize) || len(encoded) > maxFrameBytes {
		return errorReply(id, "receipt_too_large"), nil
	}
	if encodeErr != nil {
		return errorReply(id, "invalid_result"), nil
	}
	if commandFrame, ok := frame.(Error); ok {
		var diagnostic DetailedError
		if errors.As(err, &diagnostic) {
			detailed = encodeDetailedReply(commandFrame, diagnostic.CommandDetail(), maxFrameBytes)
		}
	}
	return encoded, detailed
}

func encodeDetailedReply(frame Error, detail string, maxFrameBytes int) []byte {
	if detail == "" || !utf8.ValidString(detail) {
		return nil
	}
	// Try the whole detail first, then use encoded sizes to account for JSON escaping.
	size := min(len(detail), maxFrameBytes)
	var best []byte
	for low, high := 1, size; low <= high; size = low + (high-low)/2 {
		end := size
		for end < len(detail) && !utf8.RuneStart(detail[end]) {
			end--
		}
		frame.Detail = detail[:end]
		raw, err := EncodeFrame(frame)
		if err != nil || len(raw) > maxFrameBytes {
			high = size - 1
			continue
		}
		if end != 0 {
			best = raw
		}
		low = size + 1
	}
	return best
}

func errorReply(id, code string) []byte {
	return fixedFrame(Error{RequestID: id, Code: code})
}

func fixedFrame(f Frame) []byte {
	b, err := EncodeFrame(f)
	if err != nil {
		panic(err)
	}
	return b
}
