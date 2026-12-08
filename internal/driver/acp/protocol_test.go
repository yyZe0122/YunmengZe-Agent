package acp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func TestLoadDiscardsHistoryWithoutHostEffects(t *testing.T) {
	f := newFixture(t, scenario{InitializeResult: json.RawMessage(loadOnly), Bind: "history"})
	spec := f.spec(opaqueRef)
	spec.Rules = driver.NewRuleBundle(wireSecret, driver.RuleSummary{})
	spec.PriorUsage.TotalTokens = 123
	h, err := f.backend().Resume(t.Context(), opaqueRef, spec)
	if err != nil || h.Ref() != opaqueRef {
		t.Fatalf("load with history failed: %v", err)
	}
	f.waitEvent(t, "history-written", "")
	requireTurnRejected(t, h, driver.ModelUnavailable)
	requireTreeClose(t, h.(*Handle))
	requireTurnRejected(t, h, errTurnUsed)
	reqs := f.requests(t, "initialize", "session/load")
	requireParams(t, reqs[1].Params, map[string]any{"sessionId": opaqueRef, "cwd": f.workspace, "mcpServers": []string{}})
	f.checkExited(t)
}

func requireTurnRejected(t *testing.T, h driver.Handle, want error) {
	t.Helper()
	text, err := h.RunTurn(t.Context(), wireSecret, driver.TurnOptions{
		Emit: func(driver.Event) { t.Error("unexpected event or usage") },
		Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			t.Error("unexpected approval")
			return driver.Deny, nil
		},
		Ask: func(context.Context, driver.Question) (string, error) {
			t.Error("unexpected question")
			return "", nil
		},
		Tasks: driver.TaskHooks{Admit: func(context.Context, driver.NodeSpec) (driver.AdmittedNode, error) {
			t.Error("unexpected task")
			return driver.AdmittedNode{}, nil
		}},
		RulesApplied:   func(string) error { t.Error("unexpected rules receipt"); return nil },
		HandoffApplied: func(string) error { t.Error("unexpected handoff receipt"); return nil },
	})
	if text != "" || !errors.Is(err, want) {
		t.Fatalf("RunTurn = %q, %v, want %v", text, err, want)
	}
}

func TestLoadRejectsWrongSessionUpdate(t *testing.T) {
	f := newFixture(t, scenario{InitializeResult: json.RawMessage(loadOnly), Bind: "history-crossed"})
	h, err := f.backend().Resume(t.Context(), opaqueRef, f.spec(opaqueRef))
	requireFailure(t, h, err, nil, "unexpected session ID")
	f.requests(t, "initialize", "session/load")
	f.checkExited(t)
}

func TestLoadRejectsDuplicateHistoryKeys(t *testing.T) {
	f := newFixture(t, scenario{InitializeResult: json.RawMessage(loadOnly), Bind: "history-duplicate"})
	h, err := f.backend().Resume(t.Context(), opaqueRef, f.spec(opaqueRef))
	requireFailure(t, h, err, errInvalidFrame, "session/load")
	f.requests(t, "initialize", "session/load")
	f.checkExited(t)
}

func TestLoadRejectsClientOperationsDuringHistory(t *testing.T) {
	for _, method := range []string{"session/request_permission", "fs/read_text_file", "terminal/create", "_unknown"} {
		t.Run(method, func(t *testing.T) {
			f := newFixture(t, scenario{
				InitializeResult: json.RawMessage(loadOnly), Bind: "history-callback",
				Callback: method, CallbackID: json.RawMessage(`"1"`),
			})
			h, err := f.backend().Resume(t.Context(), opaqueRef, f.spec(opaqueRef))
			requireFailure(t, h, err, errClientRequest, "session/load")
			f.waitEvent(t, "history-written", "")
			_, replies := f.transcript(t, "initialize", "session/load")
			requireClientRejection(t, replies, `"1"`)
			f.checkExited(t)
		})
	}
}

func TestRPCClientRequestsKeepTheirOwnIDs(t *testing.T) {
	t.Run("same as pending host ID", func(t *testing.T) {
		f := newFixture(t, scenario{Init: "callback", Callback: "_before_initialize"})
		h, err := f.backend().Open(t.Context(), f.spec(""))
		requireFailure(t, h, err, errClientRequest, "initialize")
		reqs, replies := f.transcript(t, "initialize")
		requireClientRejection(t, replies, string(reqs[0].ID))
		f.checkExited(t)
	})
	for _, id := range []string{`1`, `"1"`, `"\u0031"`, `null`} {
		t.Run(id, func(t *testing.T) {
			f := newFixture(t, scenario{Init: "callback", Callback: "_before_initialize", CallbackID: json.RawMessage(id)})
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, errClientRequest, "initialize")
			_, replies := f.transcript(t, "initialize")
			requireClientRejection(t, replies, id)
			f.checkExited(t)
		})
	}
}

func requireClientRejection(t *testing.T, replies []wireMessage, id string) {
	t.Helper()
	if len(replies) != 1 {
		t.Fatalf("client sent %d replies, want exactly one request reply and zero for the preceding notification", len(replies))
	}
	reply := replies[0]
	var response rpcError
	if string(reply.ID) != id || reply.Result != nil || reply.Params != nil ||
		json.Unmarshal(reply.Error, &response) != nil || response.Code != -32601 || response.Message != "Method not found" {
		t.Fatalf("client rejection = %+v, want method-not-found reply with original ID %s", reply, id)
	}
}

func TestRPCUnmatchedResponsesCannotCompleteCalls(t *testing.T) {
	t.Run("future response after initialize", func(t *testing.T) {
		f := newFixture(t, scenario{Init: "wrong-ids"})
		h := f.open(t, t.Context())
		if h.Ref() != opaqueRef {
			t.Fatalf("unsolicited result supplied the session ID %q", h.Ref())
		}
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/new")
		f.checkExited(t)
	})
	t.Run("only unmatched responses", func(t *testing.T) {
		f := newFixture(t, scenario{Init: "only-wrong-id"})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		h, err := f.backend().Open(ctx, f.spec(""))
		requireFailure(t, h, err, context.DeadlineExceeded, "initialize")
		f.requests(t, "initialize")
		f.checkExited(t)
	})
}

func TestFramingAndStderrRedaction(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"oversize", "stdout line exceeds 1 MiB"},
		{"malformed", "invalid ACP JSON-RPC frame"},
		{"invalid-utf8", "invalid ACP JSON-RPC frame"},
		{"wrong-jsonrpc", "invalid ACP JSON-RPC frame"},
		{"truncated", "truncated ACP stdout frame"},
		{"stderr-exit", "unexpected ACP "},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newFixture(t, scenario{Init: tc.mode})
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, nil, tc.want)
			if tc.mode == "stderr-exit" {
				f.waitEvent(t, "stderr-written", "")
			}
			f.requests(t, "initialize")
			f.checkExited(t)
		})
	}
	t.Run("exactly 1 MiB including CRLF", func(t *testing.T) {
		f := newFixture(t, scenario{Init: "exact-line"})
		requireTreeClose(t, f.open(t, t.Context()))
		f.requests(t, "initialize", "session/new")
		f.checkExited(t)
	})
}

func TestDecodeRejectsAmbiguousRPCEnvelopes(t *testing.T) {
	for _, line := range []string{
		`[{"jsonrpc":"2.0","id":1,"result":{}}]`,
		`{"id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"id":"1","result":{}}`,
		`{"jsonrpc":"2.0","ID":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":true,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"_method","result":{}}`,
		`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-32000,"message":"sign in"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":null}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"sign in","data":{"key":0,"key":1}}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"_meta":{"items":[{"field":true,"\u0066ield":false}]}}}`,
		`{"jsonrpc":"2.0","id":1,"result":{}} {}`,
	} {
		if _, ok := decodeMessage([]byte(line)); ok {
			t.Errorf("accepted malformed frame %s", line)
		}
	}
}
