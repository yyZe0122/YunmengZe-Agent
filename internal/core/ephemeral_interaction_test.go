package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestEphemeralNativeInteractionsOptIn(t *testing.T) {
	for _, tc := range []struct {
		name string
		ask  bool
	}{
		{"default CLI assembly", false},
		{"explicit TUI assembly", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			configDir, workspace := t.TempDir(), t.TempDir()
			questions := map[string]string{"root": "private-question-root", "grandchild": "private-question-grandchild"}
			answers := map[string]string{"root": "private-answer-root", "grandchild": "private-answer-grandchild"}
			results := make(chan string, 8)
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, req selectionWireRequest, user string, last providerapi.Message) {
				askTools := 0
				for _, tool := range req.Tools {
					if tool.Function.Name == "ask_user" {
						askTools++
					}
				}
				if tc.ask && askTools != 1 || !tc.ask && askTools != 0 {
					t.Errorf("%s: registered %d ask_user tools (opt-in %v)", user, askTools, tc.ask)
				}
				question, asks := questions[user]
				if tc.ask && asks && last.Role != providerapi.RoleTool {
					writeSelectionReply(w, "", worktreeTool("ask_user", "ask-"+user, questionJSON(question, nil, false)))
					return
				}
				if last.ToolCallID == "ask-"+user {
					count := 0
					for _, msg := range req.Messages {
						if msg.Role == providerapi.RoleTool && msg.ToolCallID == last.ToolCallID {
							count++
						}
					}
					if last.Content != answers[user] || count != 1 {
						t.Errorf("%s received %d copies of the answer, last %q", user, count, last.Content)
					}
					results <- user
				}
				switch {
				case user == "root" && last.ToolCallID != "branch-task":
					writeSelectionReply(w, "", worktreeTask("branch-task", `{"prompt":"branch"}`))
				case user == "branch" && last.Role != providerapi.RoleTool:
					writeSelectionReply(w, "", worktreeTask("grandchild-task", `{"prompt":"grandchild"}`))
				default:
					writeSelectionReply(w, user+" done")
				}
			})
			writeTaskTreeConfig(t, configDir, provider.URL, schedulerChat(2, 3, 16, 24))
			configPath := filepath.Join(configDir, providerconfig.Filename)
			configBefore := worktreeFile(t, configPath)
			var c *Core
			var pipe net.Conn
			var err error
			if tc.ask {
				c, pipe, err = StartEphemeralWithOptions(ctx, configDir, EphemeralOptions{EnableNativeAskUser: true})
			} else {
				c, pipe, err = StartEphemeral(ctx, configDir)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			peer, err := coreclient.Open(ctx, pipe, coreclient.Handshake{
				MinMinor: 7, MaxMinor: 7, Capabilities: []string{"tree", localipc.TurnSelection, localipc.RootView, localipc.HumanInteractions},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			if c.log.Persistent() || c.listener != nil || c.Endpoint().Address() != "" {
				t.Fatal("ephemeral assembly acquired a persistent log or endpoint")
			}
			for _, driverID := range []string{providerconfig.CodexDriver, providerconfig.ClaudeDriver, providerconfig.ACPDriver} {
				params := localipc.StartTurnParams{Workspace: workspace, Input: "official", Driver: &driverID}
				_, _, err := peer.StartTurn(ctx, params)
				var ipcErr localipc.Error
				if !errors.As(err, &ipcErr) || ipcErr.Code != "config_error" {
					t.Fatalf("ephemeral %s IPC receipt = %v, want config_error", driverID, err)
				}
				if _, err := c.StartTurn(params); err == nil || !strings.Contains(err.Error(), "requires a persistent Core") {
					t.Fatalf("ephemeral %s: got %v, want the persistent Core restriction", driverID, err)
				}
			}
			started, _, err := peer.StartTurn(ctx, localipc.StartTurnParams{Workspace: workspace, Input: "root"})
			if err != nil {
				t.Fatal(err)
			}
			sub, err := peer.Subscribe(ctx, localipc.SubscribeParams{TreeID: started.TreeID})
			if err != nil {
				t.Fatal(err)
			}
			var requests, answered int
			finished := false
			for !finished {
				_, err := sub.Next(ctx, nil, func(frame localipc.Frame) error {
					event := frame.(localipc.Event).Event
					switch event.Type {
					case runFinished:
						var row finishRecord
						if err := json.Unmarshal(event.Payload, &row); err != nil || row.State != completed {
							t.Fatalf("run.finish payload = %s (%v)", event.Payload, err)
						}
						finished = true
					case interactionAnswered:
						answered++
					case interactionRequested:
						requests++
						var row interactionRequestRecord
						if err := json.Unmarshal(event.Payload, &row); err != nil {
							t.Fatal(err)
						}
						params := localipc.InteractionParams{TreeID: started.TreeID, TaskID: row.TaskID, Kind: row.Kind, ID: row.ID}
						out, err := peer.GetInteraction(ctx, params)
						if err != nil {
							return err
						}
						user, depth := "root", 1
						if requests == 2 {
							user, depth = "grandchild", 3
						}
						detail := out.Interaction
						if detail.RunID != started.RunID || detail.InteractionParams != params || detail.Question != questions[user] ||
							!slices.Equal(detail.Lineage, row.Lineage) || len(detail.Lineage) != depth ||
							(detail.TaskID == started.TreeID) != (depth == 1) {
							t.Fatalf("%s interaction detail = %+v, row %+v", user, detail, row)
						}
						_, err = peer.AnswerQuestion(ctx, localipc.QuestionParams{
							TreeID: params.TreeID, TaskID: params.TaskID, QuestionID: params.ID, Answer: answers[user],
						})
						return err
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			want := 0
			if tc.ask {
				want = len(questions)
			}
			if requests != want || answered != want || len(results) != want {
				t.Fatalf("asked %d, answered %d, provider received %d, want %d each", requests, answered, len(results), want)
			}
			toolStarts, toolEnds := 0, 0
			for _, event := range readTree(t, c.log.(*session.TreeLog), started.TreeID) {
				if strings.Contains(string(event.Payload), "private-question-") || strings.Contains(string(event.Payload), "private-answer-") {
					t.Fatalf("private interaction text in tree event %s at %d", event.Type, event.Seq)
				}
				if event.Type == driverOutput {
					row, err := decodeTreeRecord(event)
					if err != nil {
						t.Fatal(err)
					}
					emitted := row.(outputRecord).Event
					if emitted.Tool == "ask_user" {
						switch emitted.Type {
						case "tool_start":
							toolStarts++
						case "tool_end":
							toolEnds++
						}
					}
				}
			}
			if toolStarts != want || toolEnds != want {
				t.Fatalf("ask_user generic events: %d starts, %d ends, want %d of each", toolStarts, toolEnds, want)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			for path, count := range map[string]int{configDir: 1, workspace: 0} {
				entries, err := os.ReadDir(path)
				if err != nil || len(entries) != count {
					t.Fatalf("ephemeral assembly wrote under %s: %v (%v)", path, entries, err)
				}
			}
			if got := worktreeFile(t, configPath); got != configBefore {
				t.Fatal("ephemeral assembly modified the supplied configuration")
			}
		})
	}
}
