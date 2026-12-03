package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func nativeCompactionBinding(p providerapi.Provider) binding {
	b := compactionBinding(p)
	b.config.Protocol, b.config.ProviderID, b.config.NativeCompaction = providerconfig.ProtocolOpenAIResponses, "test", true
	return b
}

func TestNativeCompactRequiresNewEffectiveInput(t *testing.T) {
	for _, test := range []struct {
		name                       string
		matchingReplay, newMessage bool
	}{
		{"old window only", true, false},
		{"old text and continuation only", false, false},
		{"old text with fresh assistant record", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sent []providerapi.Message
			calls := 0
			p := nativeCompactionProvider{
				Provider: runTestProvider{},
				compact: func(_ context.Context, request providerapi.CompletionRequest, _ string) (*providerapi.Replay, error) {
					calls++
					sent = request.Messages
					return oldCompactionReplay(), nil
				},
			}
			engine, s := newTestEngine(t, nativeCompactionBinding(p))
			old := oldCompactionReplay()
			if !test.matchingReplay {
				old.Model = "different"
			}
			s = seedCompactionSummary(t, engine, s, "old text summary", old)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Thinking: "no replayable content"})
			if test.newMessage {
				appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "fresh reply"})
			}
			last := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "stray", Content: "orphan"})
			if !test.newMessage {
				assertSkippedCompaction(t, engine, s, "focus")
				if calls != 0 {
					t.Fatalf("native compaction called with only prior or synthetic context: %+v", sent)
				}
				return
			}
			if err := engine.Compact(t.Context(), s.ID, "focus"); err != nil {
				t.Fatal(err)
			}
			saved := readCompactionSession(t, engine, s.ID)
			if calls != 1 || len(sent) != 3 || sent[0].Role != providerapi.RoleSystem ||
				sent[0].Content != "Earlier conversation summary:\n"+s.Summary || sent[1].Role != providerapi.RoleUser || sent[2].Content != "fresh reply" {
				t.Fatalf("native input = %+v, calls = %d", sent, calls)
			}
			if saved.SummaryThrough != last || strings.Count(saved.Summary, s.Summary) != 1 ||
				strings.Contains(saved.Summary, sent[1].Content) || !strings.Contains(saved.Summary, sent[2].Content) {
				t.Fatalf("unexpected native summary: %+v", saved)
			}
		})
	}
}

func TestNativeCompactEmptyReplayUsesVisibleContent(t *testing.T) {
	for _, test := range []struct {
		name, replay, content string
	}{
		{name: "array with text", replay: `[]`, content: "fresh reply"},
		{name: "null with text", replay: `null`, content: "fresh reply"},
		{name: "empty object with text", replay: `{}`, content: "fresh reply"},
		{name: "array without text", replay: `[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			b := httpTestBinding(t, providerconfig.ProtocolOpenAIResponses, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/v1/responses/compact" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				var body struct {
					Input []struct {
						Type, Role, Content string
						EncryptedContent    string `json:"encrypted_content"`
					} `json:"input"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode compact request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if got := body.Input; len(got) != 2 || got[0].Type != "compaction" || got[0].EncryptedContent != "old-ciphertext" ||
					got[1].Role != "assistant" || got[1].Content != test.content {
					t.Errorf("compact input lost the old window or new assistant text: %+v", got)
				}
				_, _ = io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"new-ciphertext"}]}`)
			})
			b.config.NativeCompaction = true
			engine, s := newTestEngine(t, b)
			s = seedCompactionSummary(t, engine, s, "old text summary", oldCompactionReplay())
			replay := &providerapi.Replay{Provider: s.SummaryReplay.Provider, Model: s.SummaryReplay.Model, Data: json.RawMessage(test.replay)}
			last := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: test.content, Replay: replay})

			if test.content == "" {
				assertSkippedCompaction(t, engine, s, "")
				if requests.Load() != 0 {
					t.Errorf("sent %d requests without new input", requests.Load())
				}
			} else {
				if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
					t.Fatal(err)
				}
				saved := readCompactionSession(t, engine, s.ID)
				if requests.Load() != 1 || saved.SummaryThrough != last {
					t.Errorf("native requests = %d, summary anchor = %d, want 1 request and anchor %d", requests.Load(), saved.SummaryThrough, last)
				}
			}
			if original := sessionRecords(t, engine, s.ID)[1].Message; original.Content != test.content || !reflect.DeepEqual(original.Replay, replay) {
				t.Errorf("stored assistant record changed: %+v", original)
			}
		})
	}
}

func TestNativeCompactBackupUsesSmallRemainingSpace(t *testing.T) {
	const update = "改用 B"
	for _, test := range []struct {
		name, content, wantExcerpt string
		oldBytes                   int
		role                       providerapi.Role
	}{
		{name: "199 bytes", oldBytes: 11800, role: providerapi.RoleUser, content: update, wantExcerpt: "user: " + update},
		{name: "26 bytes", oldBytes: 11973, role: providerapi.RoleUser, content: strings.Repeat(update, 8), wantExcerpt: "user: " + update},
		{name: "10 bytes with user label", oldBytes: 11989, role: providerapi.RoleUser, content: update, wantExcerpt: "user: 改"},
		{name: "10 bytes without assistant label", oldBytes: 11989, role: providerapi.RoleAssistant, content: update, wantExcerpt: update},
	} {
		t.Run(test.name, func(t *testing.T) {
			nativeCalls := 0
			b := nativeCompactionBinding(nativeCompactionProvider{
				Provider: runTestProvider{},
				compact: func(context.Context, providerapi.CompletionRequest, string) (*providerapi.Replay, error) {
					nativeCalls++
					return oldCompactionReplay(), nil
				},
			})
			engine, s := newTestEngine(t, b)
			previous := strings.Repeat("x", test.oldBytes)
			s = seedCompactionSummary(t, engine, s, previous, oldCompactionReplay())
			last := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: test.role, Content: test.content})
			if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
				t.Fatal(err)
			}
			saved := readCompactionSession(t, engine, s.ID)
			if nativeCalls != 1 || saved.SummaryThrough != last {
				t.Fatalf("native calls = %d, summary anchor = %d, want 1 call and anchor %d", nativeCalls, saved.SummaryThrough, last)
			}

			other := b.config
			other.ModelID = "another-model"
			messages, historyStart := appendHistory(nil, saved, nil, other)
			if historyStart != 1 || len(messages) != 1 || messages[0].Role != providerapi.RoleSystem || messages[0].Replay != nil {
				t.Fatal("the other model did not receive a text backup")
			}
			backup, hasLabel := strings.CutPrefix(messages[0].Content, "Earlier conversation summary:\n")
			excerpt, hasPrevious := strings.CutPrefix(backup, previous+"\n")
			if !hasLabel || !hasPrevious || !strings.Contains(excerpt, test.wantExcerpt) || len(backup) > nativeSummaryBytes || !utf8.ValidString(backup) {
				t.Errorf("backup: %d bytes, valid UTF-8 = %t, previous summary intact = %t, excerpt contains %q = %t",
					len(backup), utf8.ValidString(backup), hasPrevious, test.wantExcerpt, strings.Contains(excerpt, test.wantExcerpt))
			}
			if strings.Contains(excerpt, "... output truncated ...") {
				t.Errorf("truncation marker in small excerpt: %q", excerpt)
			}
		})
	}
}

func TestNativeCompactFallsBackForOversizedRequiredBackup(t *testing.T) {
	textErr := errors.New("summary service failed")
	for _, wantErr := range []error{nil, textErr} {
		t.Run(fmt.Sprint(wantErr), func(t *testing.T) {
			const focus = "完整重点\n\"引号\""
			old := strings.Repeat("旧", 4000)
			var request providerapi.CompletionRequest
			textCalls := 0
			engine, s := newTestEngine(t, nativeCompactionBinding(nativeCompactionProvider{
				Provider: runTestProvider{},
				compact: func(context.Context, providerapi.CompletionRequest, string) (*providerapi.Replay, error) {
					t.Fatal("native request sent without space for required backup")
					return nil, nil
				},
			}))
			setCompactModel(engine, textCompactionProvider{summarize: func(_ context.Context, r providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				textCalls++
				request = r
				return summaryResponse("text fallback"), wantErr
			}}, 32768, 2048)
			s = seedCompactionSummary(t, engine, s, old, oldCompactionReplay())
			addCompactionCandidates(t, engine, s.ID, "new input")
			before, token, records, release := lockCompactionHistory(t, engine, s.ID)
			defer release()
			actual := before
			ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: 1})
			defer budget.finish(ctx, nil)
			changed, err := engine.compact(ctx, &actual, token, records, focus, RunOptions{}, budget)
			if changed != (wantErr == nil) || !errors.Is(err, wantErr) || textCalls != 1 {
				t.Fatalf("compact = %t, %v, text calls = %d", changed, err, textCalls)
			}
			got := summaryPromptRecords(t, request, old, focus)
			if len(got) != 2 || got[0].Content != "new input" {
				t.Fatalf("text fallback prefix = %+v", got)
			}
			want := before
			if wantErr == nil {
				want.Summary, want.SummaryThrough, want.SummaryReplay = "text fallback", records[1].ID, nil
			}
			assertCompactionState(t, actual, want)
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
		})
	}
}

func TestNativeCompactFallbackAfterRejectedWindow(t *testing.T) {
	textErr := errors.New("text summary failed")
	for _, test := range []struct {
		name                 string
		short                bool
		steps, wantTextCalls int
		wantErr              error
	}{
		{name: "text succeeds", wantTextCalls: 1},
		{name: "text fails", wantTextCalls: 1, wantErr: textErr},
		{name: "no eligible text prefix", short: true},
		{name: "fallback budget denied", steps: 1, wantErr: errMaxIterations},
	} {
		t.Run(test.name, func(t *testing.T) {
			var nativeCalls atomic.Int32
			b := httpTestBinding(t, providerconfig.ProtocolOpenAIResponses, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses/compact" {
					http.NotFound(w, r)
					return
				}
				nativeCalls.Add(1)
				_, _ = io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"valid-first"},null]}`)
			})
			b.config.NativeCompaction, b.config.ContextWindow, b.config.MaxTokens = true, 8192, 1024
			engine, s := newTestEngine(t, b)
			s = seedCompactionSummary(t, engine, s, "prior full summary", oldCompactionReplay())
			textCalls := 0
			setCompactModel(engine, textCompactionProvider{summarize: func(_ context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				textCalls++
				got := summaryPromptRecords(t, req, s.Summary, "focus")
				if len(got) != 2 || got[0].Content != "candidate" {
					t.Fatalf("text fallback prefix = %+v", got)
				}
				return summaryResponse("fallback summary"), test.wantErr
			}}, 8192, 2048)
			if test.short {
				appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "only one"})
			} else {
				addCompactionCandidates(t, engine, s.ID, "candidate")
			}
			success := !test.short && test.wantErr == nil
			actual, token, records, release := lockCompactionHistory(t, engine, s.ID)
			defer release()
			ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: test.steps})
			defer budget.finish(ctx, nil)
			changed, err := engine.compact(ctx, &actual, token, records, "focus", RunOptions{}, budget)
			if changed != success {
				t.Errorf("compaction changed = %t, want %t", changed, success)
			}
			var protocolErr *providerapi.ProviderError
			switch {
			case success && err != nil:
				t.Fatalf("compact = %v", err)
			case !success && (!errors.As(err, &protocolErr) || protocolErr.Kind != providerapi.ErrorProtocol ||
				(test.wantErr != nil && !errors.Is(err, test.wantErr))):
				t.Fatalf("compact lost the native or text failure: %v", err)
			}
			if nativeCalls.Load() != 1 || textCalls != test.wantTextCalls {
				t.Fatalf("compaction calls = %d native, %d text", nativeCalls.Load(), textCalls)
			}
			want := s
			if success {
				want.Summary, want.SummaryThrough, want.SummaryReplay = "fallback summary", s.SummaryThrough+2, nil
			}
			assertCompactionState(t, actual, want)
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
		})
	}
}

func TestNativeCompactDoesNotFallbackAfterHTTPTimeout(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var nativeCalls atomic.Int32
			b := httpTestBinding(t, providerconfig.ProtocolOpenAIResponses, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses/compact" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				nativeCalls.Add(1)
				w.WriteHeader(status)
			})
			b.config.NativeCompaction, b.config.ContextWindow, b.config.MaxTokens = true, 8192, 1024
			engine, s := newTestEngine(t, b)
			textCalls := 0
			setCompactModel(engine, textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				textCalls++
				return summaryResponse("unexpected fallback"), nil
			}}, 8192, 2048)
			s = seedCompactionSummary(t, engine, s, "old full summary", oldCompactionReplay())
			addCompactionCandidates(t, engine, s.ID, "eligible")
			actual, token, records, release := lockCompactionHistory(t, engine, s.ID)
			defer release()
			changed, err := engine.compact(t.Context(), &actual, token, records, "", RunOptions{}, nil)
			var providerErr *providerapi.ProviderError
			if changed || !errors.As(err, &providerErr) || providerErr.StatusCode != status {
				t.Errorf("compact = %t, %v, want HTTP %d", changed, err, status)
			}
			if nativeCalls.Load() != 1 || textCalls != 0 {
				t.Errorf("compaction calls = %d native, %d text, want 1 native and 0 text", nativeCalls.Load(), textCalls)
			}
			assertCompactionState(t, actual, s)
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), s)
		})
	}
}

func TestNativeCompactDoesNotFallbackAfterTimeoutOrFailedWrite(t *testing.T) {
	timeout := &providerapi.ProviderError{Provider: "test", Kind: providerapi.ErrorTimeout}
	for _, wantErr := range []error{timeout, context.DeadlineExceeded, context.Canceled, os.ErrNotExist} {
		t.Run(wantErr.Error(), func(t *testing.T) {
			var engine *Engine
			calls, fallback := 0, 0
			restoreLog := func() {}
			p := nativeCompactionProvider{
				Provider: textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
					fallback++
					return summaryResponse("unexpected fallback"), nil
				}},
				compact: func(context.Context, providerapi.CompletionRequest, string) (*providerapi.Replay, error) {
					calls++
					if wantErr == os.ErrNotExist {
						restoreLog = moveCompactionLog(t, engine)
						replay := oldCompactionReplay()
						replay.Data = json.RawMessage(`[{"type":"compaction","encrypted_content":"unsaved"}]`)
						return replay, nil
					}
					return nil, wantErr
				},
			}
			engine, s := newTestEngine(t, nativeCompactionBinding(p))
			s = seedCompactionSummary(t, engine, s, "old full summary", oldCompactionReplay())
			addCompactionCandidates(t, engine, s.ID, "eligible")
			before, token, records, release := lockCompactionHistory(t, engine, s.ID)
			defer release()
			actual := before
			changed, err := engine.compact(t.Context(), &actual, token, records, "focus", RunOptions{}, nil)
			restoreLog()
			if changed || !errors.Is(err, wantErr) || calls != 1 || fallback != 0 {
				t.Fatalf("compact = %t, %v, %d native calls, %d text calls", changed, err, calls, fallback)
			}
			assertCompactionState(t, actual, before)
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), before)
		})
	}
}
