package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestRootHistoryProjectsToolsDespiteDistantAndOverlappingCalls(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%t", disk), func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 0))
			log := &historyLogProbe{treeLog: session.NewMemoryTreeLog()}
			if disk {
				log.treeLog = historyDiskLog(t, config)
			}
			synctest.Test(t, func(t *testing.T) {
				c, listener, d := startInteractionFixture(t, config, log)
				client := versionedPeer(t, listener, 7, localipc.RootHistory)
				run, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
				root.opts.Emit(driver.Event{Type: "thinking", Text: "思考"})
				root.opts.Emit(driver.Event{Type: "delta", TaskID: run.TreeID, Text: "根正文"})
				root.opts.Emit(driver.Event{Type: "assistant_end"})
				root.opts.Emit(driver.Event{Type: "tool_start", Tool: "grep", Text: "root-first"})
				root.opts.Emit(driver.Event{Type: "tool_start", Tool: "grep", Text: "root-second"})

				branch, stopBranch := startHostedCall(t, root.ctx, root.opts.Tasks, taskSpec("ledger", driver.Agent))
				leaf, stopLeaf := startHostedCall(t, branch.ctx, branch.opts.Tasks, taskSpec("ledger", driver.Agent))
				leaf.opts.Emit(driver.Event{Type: "tool_start", Tool: "grep", Text: "grandchild-open"})
				for range 200 {
					leaf.opts.Emit(driver.Event{Type: "delta", Text: "grandchild-text"})
				}
				leaf.opts.Emit(driver.Event{Type: "tool_end", Tool: "grep", Text: "grandchild-result"})
				stopLeaf()
				branch.opts.Emit(driver.Event{Type: "thinking", Text: "child-thought"})
				stopBranch()

				root.opts.Emit(driver.Event{Type: "tool_progress", Tool: "grep", Text: "root-progress"})
				root.opts.Emit(driver.Event{Type: "tool_end", Tool: "grep", Text: "root-second-result"})
				root.opts.Emit(driver.Event{Type: "tool_end", Tool: "grep", Text: "root-first-result"})
				root.opts.Emit(driver.Event{Type: "tool_end", Text: "orphan-result"})
				root.opts.Emit(driver.Event{Type: "tool_start", Tool: "ask_user", Text: "private-question-fixture"})
				root.opts.Emit(driver.Event{Type: "tool_progress", Tool: "ask_user", Text: "private-progress-fixture"})
				root.opts.Emit(driver.Event{Type: "tool_end", Tool: "ask_user", Text: "private-answer-fixture"})
				root.finish <- struct{}{}
				synctest.Wait()

				view := taskTreeView(t, c, run.TreeID)
				if view.Seq <= 200 {
					t.Fatalf("fixture did not create a distant tool result: %+v", view)
				}
				p := localipc.RootHistoryParams{Workspace: dir, TreeID: run.TreeID, HeadSeq: view.Seq, AfterSeq: new(int64(0))}
				confirms, replays, firstReads := log.confirmations.Load(), log.replays.Load(), log.firstReads.Load()
				var records []localipc.RootHistoryRecord
				var emptyPages, queries int
				for {
					page := historyPage(t, client, p)
					queries++
					if page.NextBeforeSeq != *p.AfterSeq+1 || page.NextAfterSeq < page.NextBeforeSeq ||
						page.NextAfterSeq-page.NextBeforeSeq >= 64 {
						t.Fatalf("page %d did not cover the next physical rows: %+v", queries, page)
					}
					if len(page.Records) == 0 {
						if !page.HasMore || page.NextAfterSeq-page.NextBeforeSeq != 63 {
							t.Fatalf("child-only page lost its physical range: %+v", page)
						}
						emptyPages++
					}
					records = append(records, page.Records...)
					if !page.HasMore {
						break
					}
					p.AfterSeq = &page.NextAfterSeq
				}
				if emptyPages < 2 || queries < 4 || log.pages.Load() != int32(queries) ||
					log.confirmations.Load() != confirms || log.replays.Load() != replays || log.firstReads.Load() != firstReads {
					t.Fatalf("child-only pages=%d, queries=%d, page reads=%d; repeated cold work=%v", emptyPages, queries, log.pages.Load(),
						log.confirmations.Load() != confirms || log.replays.Load() != replays || log.firstReads.Load() != firstReads)
				}

				type display struct{ typ, tool, text string }
				var got []display
				for _, record := range records {
					got = append(got, display{record.Type, record.Tool, record.Text})
				}
				want := []display{
					{runStarted, "", ""}, {"thinking", "", "思考"}, {"delta", "", "根正文"}, {"assistant_end", "", ""},
					{"tool_start", "grep", "root-first"}, {"tool_start", "grep", "root-second"}, {"tool_progress", "grep", "root-progress"},
					{"tool_end", "grep", "root-second-result"}, {"tool_end", "grep", "root-first-result"}, {"tool_end", "", "orphan-result"},
					{"tool_start", "ask_user", ""}, {"tool_progress", "ask_user", ""}, {"tool_end", "ask_user", ""}, {runFinished, "", ""},
				}
				if !slices.Equal(got, want) || records[7].Seq-records[4].Seq <= 3*64 {
					t.Fatalf("unexpected tool projection or insufficient page distance: %+v", got)
				}
				wire, err := json.Marshal(records)
				if err != nil || strings.Contains(string(wire), "private-") || strings.Contains(string(wire), "grandchild") {
					t.Fatal("root history exposed private or descendant content")
				}

				// The reverse walk must advance through the empty pages as well.
				p.AfterSeq = nil
				var reverse []localipc.RootHistoryRecord
				for i := 0; i < queries; i++ {
					page := historyPage(t, client, p)
					reverse = append(slices.Clone(page.Records), reverse...)
					if page.HasMore != (i < queries-1) {
						t.Fatalf("backward page %d has_more=%t", i+1, page.HasMore)
					}
					p.BeforeSeq = &page.NextBeforeSeq
				}
				if !slices.Equal(reverse, records) || log.pages.Load() != int32(queries*2) {
					t.Fatal("backward child-only pages lost history or required extra reads")
				}
			})
		})
	}
}

func TestRootHistoryCapabilityLeavesExistingCoreClientsUsable(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	log := session.NewMemoryTreeLog()
	treeID := session.NewID()
	start := rootViewRecordedStart(t, dir, treeID)
	appendRootViewRun(t, log, treeID, 0, start, "legacy client excerpt")
	listener := newTestListener()
	startTestCore(t, config, listener, log, nil)

	cliCaps := []string{localipc.HumanInteractions, localipc.LatestRoot, "tree", localipc.TurnRules, localipc.TurnSelection}
	cli := versionedPeer(t, listener, 6, append(slices.Clone(cliCaps), localipc.RootHistory)...)
	if ack := cli.Negotiated(); ack.Minor != 6 || !slices.Equal(ack.Capabilities, cliCaps) {
		t.Fatalf("1.6 capability set = %+v", ack)
	}
	latest := resultWire[localipc.LatestRootResult](t, callWire(t, cli, "latest", localipc.LatestRoot, localipc.LatestRootParams{Workspace: dir}), "latest")
	if latest.RootID != treeID {
		t.Fatalf("1.6 latest_root = %+v", latest)
	}

	tuiCaps := []string{localipc.HumanInteractions, localipc.LatestRoot, localipc.ListRoots, localipc.RootView, "tree", localipc.TurnHandoff, localipc.TurnSelection}
	tui := versionedPeer(t, listener, 7, tuiCaps...)
	if ack := tui.Negotiated(); ack.Minor != 7 || !slices.Equal(ack.Capabilities, tuiCaps) {
		t.Fatalf("previous 1.7 TUI capability set = %+v", ack)
	}
	view := rootViewWire(t, tui, localipc.RootViewParams{Workspace: dir, TreeID: treeID})
	if view.RunID != start.RunID || view.HeadSeq != 3 || view.RootReply.Text != "legacy client excerpt" {
		t.Fatalf("previous 1.7 TUI root_view = %+v", view)
	}
}
