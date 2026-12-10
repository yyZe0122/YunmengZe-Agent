// Package localipc implements the local Core wire protocol over an already
// connected stream. The host provides command execution and committed views.
package localipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

const (
	MaxPayloadBytes = 1 << 20
	frameHeaderSize = 4
	maxRequestID    = 64
)

var (
	ErrFrameSize = errors.New("localipc: payload size outside 1..1048576 bytes")
	errFrameUTF8 = errors.New("localipc: outbound frame contains invalid UTF-8")

	hexIDPattern = regexp.MustCompile("^[0-9a-f]{32}$")
	timePattern  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
)

// Frame is one of Hello, HelloAck, Request, Result, Error, Snapshot or Event.
type Frame interface {
	frameKind() string
}

func ReadFrame(r io.Reader) (Frame, error) {
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	return readBody(r, header, decodeFrame)
}

func readBody(r io.Reader, header [frameHeaderSize]byte, decode func([]byte) (Frame, error)) (Frame, error) {
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > MaxPayloadBytes {
		return nil, ErrFrameSize
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, partialFrameError(err)
	}
	return decode(body)
}

func WriteFrame(w io.Writer, frame Frame) error {
	raw, err := EncodeFrame(frame)
	if err != nil {
		return err
	}
	return writeBytes(w, raw)
}

func writeBytes(w io.Writer, raw []byte) error {
	n, err := w.Write(raw)
	if err == nil && n != len(raw) {
		return io.ErrShortWrite
	}
	return err
}

// EncodeFrame validates and returns a complete frame, including its header.
func EncodeFrame(frame Frame) ([]byte, error) {
	switch m := frame.(type) {
	case Event:
		if err := checkFrameStrings(m.SubscriptionID, m.Event.TreeID, m.Event.At, m.Event.Type); err != nil {
			return nil, err
		}
		if !utf8.Valid(m.Event.Payload) {
			return nil, errFrameUTF8
		}
		prepared, err := prepareEvent(m.Event)
		if err != nil {
			return nil, err
		}
		return prepared.checkedBytes(m.SubscriptionID)
	case Snapshot:
		if err := checkSnapshotText(m); err != nil {
			return nil, err
		}
		prepared, err := prepareSnapshot(m.View)
		if err != nil {
			return nil, err
		}
		return prepared.checkedBytes(m.SubscriptionID)
	case Hello:
		if err := checkFrameStrings(m.Capabilities...); err != nil {
			return nil, err
		}
		m.Capabilities = sortedCapabilities(m.Capabilities)
		frame = m
	case HelloAck:
		if !utf8.ValidString(m.InstanceID) {
			return nil, errFrameUTF8
		}
		if err := checkFrameStrings(m.Capabilities...); err != nil {
			return nil, err
		}
		if err := checkInstanceID(m.InstanceID); err != nil {
			return nil, err
		}
		m.Capabilities = sortedCapabilities(m.Capabilities)
		frame = m
	case Request:
		if err := checkFrameStrings(m.InstanceID, m.RequestID, m.Method); err != nil {
			return nil, err
		}
		if err := checkInstanceID(m.InstanceID); err != nil {
			return nil, err
		}
		if err := checkRequestParams(m.Method, m.Params); err != nil {
			return nil, err
		}
	case Result:
		if !utf8.ValidString(m.RequestID) {
			return nil, errFrameUTF8
		}
		if err := checkResultValue(m.Value); err != nil {
			return nil, err
		}
	case Error:
		if err := checkFrameStrings(m.RequestID, m.Code, m.Detail); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("localipc: expected a frame value")
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf(`{"kind":%q,`, frame.frameKind())
	if len(prefix)+len(body)-1 > MaxPayloadBytes {
		return nil, ErrFrameSize
	}
	payload := append([]byte(prefix), body[1:]...)
	if _, err := decodeFrame(payload); err != nil {
		return nil, err
	}
	return framedPayload(payload), nil
}

// Check the original strings before json.Marshal can replace invalid bytes.
func checkFrameStrings(values ...string) error {
	for _, value := range values {
		if !utf8.ValidString(value) {
			return errFrameUTF8
		}
	}
	return nil
}

func checkSnapshotText(m Snapshot) error {
	if err := checkFrameStrings(m.SubscriptionID, m.View.TreeID); err != nil {
		return err
	}
	for _, node := range m.View.TreeState {
		if err := checkFrameStrings(node.TaskID, node.ParentTaskID, node.State); err != nil {
			return err
		}
	}
	for _, text := range m.View.PartialText {
		if err := checkFrameStrings(text.TaskID, text.Text); err != nil {
			return err
		}
	}
	for _, item := range m.View.Pending {
		if err := checkFrameStrings(item.Kind, item.ID, item.TaskID); err != nil {
			return err
		}
	}
	return nil
}

// Check outbound parameter types before JSON encoding can invoke a marshaler.
func checkRequestParams(method string, params any) error {
	switch method {
	case methodPing:
		return checkTypedRequestParams(params, func(Empty) error { return nil })
	case LatestRoot:
		return checkTypedRequestParams(params, func(p LatestRootParams) error { return checkFrameStrings(p.Workspace) })
	case RootView:
		return checkTypedRequestParams(params, func(p RootViewParams) error {
			return checkFrameStrings(p.Workspace, p.TreeID)
		})
	case ListRoots:
		return checkTypedRequestParams(params, func(p ListRootsParams) error { return checkFrameStrings(p.Workspace) })
	case RootHistory:
		return checkTypedRequestParams(params, func(p RootHistoryParams) error {
			return checkFrameStrings(p.Workspace, p.TreeID, p.RunID)
		})
	case methodStatus, methodCancelRun, GetTurnHandoff:
		return checkTypedRequestParams(params, func(p RunParams) error {
			return checkFrameStrings(p.TreeID, p.RunID)
		})
	case PrepareHandoff:
		return checkTypedRequestParams(params, func(p PrepareHandoffParams) error {
			for _, value := range []*string{p.Provider, p.Mode, p.Body} {
				if value != nil && !utf8.ValidString(*value) {
					return errFrameUTF8
				}
			}
			return checkFrameStrings(p.Workspace, p.TreeID, p.Driver, p.Model)
		})
	case TurnRules:
		return checkTypedRequestParams(params, func(p TurnRulesParams) error {
			if err := checkFrameStrings(p.TreeID, p.RunID); err != nil {
				return err
			}
			return checkTurnRulesParams(p)
		})
	case GetInteraction:
		return checkTypedRequestParams(params, func(p InteractionParams) error {
			if err := checkFrameStrings(p.TreeID, p.TaskID, p.Kind, p.ID); err != nil {
				return err
			}
			return checkTreeID(p.TreeID)
		})
	case methodStartTurn:
		return checkTypedRequestParams(params, func(p StartTurnParams) error {
			if err := p.ValidateTimeout(); err != nil {
				return err
			}
			for _, value := range []*string{p.SessionID, p.Driver, p.Provider, p.Model, p.Mode, p.Role} {
				if value != nil && !utf8.ValidString(*value) {
					return errFrameUTF8
				}
			}
			if p.Handoff != nil {
				if err := checkFrameStrings(p.Handoff.Body, p.Handoff.ConfirmationSHA256); err != nil {
					return err
				}
			}
			return checkFrameStrings(p.Workspace, p.Input)
		})
	case methodApproval:
		return checkTypedRequestParams(params, func(p ApprovalParams) error {
			return checkFrameStrings(p.TreeID, p.TaskID, p.ApprovalID, p.Decision)
		})
	case methodQuestion:
		return checkTypedRequestParams(params, func(p QuestionParams) error {
			return checkFrameStrings(p.TreeID, p.TaskID, p.QuestionID, p.Answer)
		})
	case methodSubscribe:
		return checkTypedRequestParams(params, func(p SubscribeParams) error {
			return checkFrameStrings(p.TreeID)
		})
	case methodUnsubscribe:
		return checkTypedRequestParams(params, func(p UnsubscribeParams) error {
			return checkFrameStrings(p.SubscriptionID)
		})
	default:
		return checkTypedRequestParams(params, func(p json.RawMessage) error {
			if !utf8.Valid(p) {
				return errFrameUTF8
			}
			return nil
		})
	}
}

func checkTypedRequestParams[T any](params any, check func(T) error) error {
	switch p := params.(type) {
	case T:
		return check(p)
	case *T:
		if p == nil {
			return fmt.Errorf("localipc: nil request params pointer of type %T", params)
		}
		return check(*p)
	default:
		return fmt.Errorf("localipc: unsupported request params type %T", params)
	}
}

func checkResultValue(value any) error {
	switch v := value.(type) {
	case Empty:
		return nil
	case *Empty:
		if v != nil {
			return nil
		}
	case StatusResult:
		return checkFrameStrings(v.State)
	case *StatusResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case StartTurnResult:
		return checkFrameStrings(v.TreeID, v.RunID)
	case *StartTurnResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case LatestRootResult:
		return checkFrameStrings(v.RootID)
	case *LatestRootResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case RootViewResult:
		return v.RootView.validate()
	case *RootViewResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case ListRootsResult:
		return v.validate()
	case *ListRootsResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case RootHistoryResult:
		return v.RootHistory.validate()
	case *RootHistoryResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case SubscribeResult:
		return checkFrameStrings(v.Mode)
	case *SubscribeResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case TurnRulesResult:
		for _, record := range v {
			if !utf8.Valid(record.Rules) {
				return errFrameUTF8
			}
			if err := checkFrameStrings(record.TaskID, record.State); err != nil {
				return err
			}
		}
		return nil
	case *TurnRulesResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case InteractionResult:
		return checkInteractionDetail(v.Interaction)
	case *InteractionResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case PrepareHandoffResult:
		if err := checkHandoffMetadata(v.HandoffMetadata); err != nil {
			return err
		}
		return checkFrameStrings(v.Body)
	case *PrepareHandoffResult:
		if v != nil {
			return checkResultValue(*v)
		}
	case TurnHandoffResult:
		if v.Handoff == nil {
			return nil
		}
		if err := checkHandoffMetadata(v.Handoff.HandoffMetadata); err != nil {
			return err
		}
		return checkHandoffSelection(v.Handoff.Effective.Selection)
	case *TurnHandoffResult:
		if v != nil {
			return checkResultValue(*v)
		}
	default:
		return fmt.Errorf("localipc: unsupported result value type %T", value)
	}
	return fmt.Errorf("localipc: nil result value pointer of type %T", value)
}

func framedPayload(payload []byte) []byte {
	frame := make([]byte, frameHeaderSize, frameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame, uint32(len(payload)))
	return append(frame, payload...)
}

func partialFrameError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func validatePayload(payload []byte) error {
	if len(payload) == 0 || len(payload) > MaxPayloadBytes {
		return ErrFrameSize
	}
	// Validate the entire JSON value at once, including the nesting of any
	// opaque payload within its enclosing event and frame.
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return errors.New("localipc: expected a single UTF-8 JSON value")
	}
	return nil
}

func decodeFrame(payload []byte) (Frame, error) {
	return decodeWireFrame(payload, false)
}

func decodeServerFrame(payload []byte) (Frame, error) {
	return decodeWireFrame(payload, true)
}

func decodeWireFrame(payload []byte, deferGatedParams bool) (Frame, error) {
	if err := validatePayload(payload); err != nil {
		return nil, err
	}
	fields, err := parseObject(payload)
	if err != nil {
		return nil, err
	}
	var kind string
	if err := fields.take("kind", &kind); err != nil {
		return nil, err
	}
	switch kind {
	case "hello":
		return decodeHello(fields)
	case "hello_ack":
		return decodeHelloAck(fields)
	case "request":
		return decodeRequest(fields, deferGatedParams)
	case "result":
		return decodeResult(fields, len(payload)+frameHeaderSize)
	case "error":
		return decodeError(fields)
	case "snapshot":
		return decodeSnapshot(fields)
	case "event":
		return decodeEvent(fields)
	default:
		return nil, fmt.Errorf("localipc: unknown frame kind %q", kind)
	}
}

type object map[string]json.RawMessage

func parseObject(raw []byte) (object, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if token != json.Delim('{') {
		return nil, errors.New("localipc: expected JSON object")
	}
	fields := make(object)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key := token.(string)
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("localipc: duplicate field %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("localipc: field %q: %w", key, err)
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("localipc: trailing data after JSON object")
	}
	return fields, nil
}

func (o object) take(key string, target any) error {
	raw, ok := o[key]
	if !ok {
		return fmt.Errorf("localipc: missing field %q", key)
	}
	delete(o, key)
	return decodeField(key, raw, target)
}

func (o object) decode(required, optional map[string]any) error {
	for key, target := range required {
		if err := o.take(key, target); err != nil {
			return err
		}
	}
	for key, raw := range o {
		target, ok := optional[key]
		if !ok {
			return fmt.Errorf("localipc: unknown field %q", key)
		}
		if err := decodeField(key, raw, target); err != nil {
			return err
		}
	}
	return nil
}

func decodeField(key string, raw json.RawMessage, target any) error {
	if bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("localipc: null field %q", key)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("localipc: field %q: %w", key, err)
	}
	return nil
}

// wireSequence uses int64 in Go and accepts only canonical unsigned decimal
// strings on the wire. Outbound fields use the json ",string" option.
type wireSequence int64

func (s *wireSequence) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if len(value) == 0 || (len(value) > 1 && value[0] == '0') {
		return errors.New("expected canonical decimal sequence")
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return errors.New("expected unsigned decimal sequence")
		}
	}
	seq, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return err
	}
	*s = wireSequence(seq)
	return nil
}

// IDs use 1–64 ASCII bytes from [A-Za-z0-9_.:-]. They fit unescaped on the wire.
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > maxRequestID {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

func validTimestamp(at string) bool {
	if !timePattern.MatchString(at) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, at)
	return err == nil
}
