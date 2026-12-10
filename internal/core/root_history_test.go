package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const historyTestRequest = "history"

type historyLogProbe struct {
	treeLog
	firstReads, replays, confirmations, pages atomic.Int32
	confirmErr                                error
}

func (l *historyLogProbe) FirstEvent(ctx context.Context, id string) (session.TreeEvent, error) {
	l.firstReads.Add(1)
	return l.treeLog.FirstEvent(ctx, id)
}

func (l *historyLogProbe) OpenReplay(ctx context.Context, id string, after int64) (*session.TreeReplay, error) {
	l.replays.Add(1)
	return l.treeLog.OpenReplay(ctx, id, after)
}

func (l *historyLogProbe) ConfirmEvent(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
	l.confirmations.Add(1)
	if l.confirmErr != nil {
		return session.TreeEvent{}, l.confirmErr
	}
	return l.treeLog.ConfirmEvent(ctx, id, candidate)
}

func (l *historyLogProbe) ReadPage(ctx context.Context, id string, head, first int64, limit int) ([]session.TreeEvent, error) {
	l.pages.Add(1)
	return l.treeLog.ReadPage(ctx, id, head, first, limit)
}

func requireHistoryError(t *testing.T, client *localipc.Client, p localipc.RootHistoryParams, code string) {
	t.Helper()
	got := callWire(t, client, historyTestRequest, localipc.RootHistory, p)
	if got != (localipc.Error{RequestID: historyTestRequest, Code: code}) {
		t.Fatalf("root_history error = %#v, want %q without detail", got, code)
	}
}

func historyPage(t *testing.T, client *localipc.Client, p localipc.RootHistoryParams) localipc.RootHistoryPage {
	t.Helper()
	frame := callWire(t, client, historyTestRequest, localipc.RootHistory, p)
	page := resultWire[localipc.RootHistoryResult](t, frame, historyTestRequest).RootHistory
	if page.TreeID != p.TreeID || page.HeadSeq != p.HeadSeq || page.RunID != p.RunID || page.Records == nil {
		t.Fatalf("root_history has mismatched identity or a missing array: %+v", page)
	}
	return page
}

func requireEmptyHistory(t *testing.T, page localipc.RootHistoryPage) {
	t.Helper()
	if len(page.Records) != 0 || page.HasMore || page.NextBeforeSeq != 0 || page.NextAfterSeq != 0 {
		t.Fatalf("exhausted page = %+v", page)
	}
}

func historyDiskLog(t *testing.T, config string) *session.TreeLog {
	t.Helper()
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func TestRootHistoryChecksWorkspaceIdentityBeforeHistory(t *testing.T) {
	config, parent, other := t.TempDir(), t.TempDir(), t.TempDir()
	dir, alias := filepath.Join(parent, "work"), filepath.Join(parent, "alias")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, dir, alias)
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	writer := historyDiskLog(t, config)
	id, nonRoot := session.NewID(), session.NewID()
	start := rootViewRecordedStart(t, dir, id)
	appendRootViewRun(t, writer, id, 0, start, "committed root")
	appendSelectionTestRow(t, writer, nonRoot, 0, "example", nil)
	log := &historyLogProbe{treeLog: historyDiskLog(t, config)}
	listener := newTestListener()
	startTestCore(t, config, listener, log, nil)
	client := versionedPeer(t, listener, 7, localipc.RootHistory, localipc.TurnRules)
	foreign := localipc.RootHistoryParams{Workspace: other, TreeID: id, HeadSeq: 999, BeforeSeq: new(int64(1000))}
	requireHistoryError(t, client, foreign, "not_found")
	if log.replays.Load() != 0 || log.confirmations.Load() != 0 || log.pages.Load() != 0 {
		t.Fatal("cold foreign query reached the committed history")
	}
	for _, missing := range []string{session.NewID(), nonRoot} {
		requireHistoryError(t, client, localipc.RootHistoryParams{Workspace: dir, TreeID: missing, HeadSeq: 1}, "not_found")
	}
	for _, invalid := range []string{"", "relative", file, filepath.Join(parent, "missing")} {
		requireHistoryError(t, client, localipc.RootHistoryParams{Workspace: invalid, TreeID: id, HeadSeq: 3}, "invalid_workspace")
	}
	p := localipc.RootHistoryParams{Workspace: alias, TreeID: id, HeadSeq: 3, RunID: start.RunID}
	got := historyPage(t, client, p)
	if len(got.Records) != 3 || got.Records[1].Text != "committed root" || got.Records[2].State != completed {
		t.Fatalf("directory alias = %+v", got)
	}
	requireHistoryError(t, client, foreign, "not_found")
	p.BeforeSeq = new(int64(4))
	requireHistoryError(t, client, p, "invalid_cursor")
	p.RunID = session.NewID()
	requireHistoryError(t, client, p, "not_found")
	p.RunID, p.BeforeSeq = start.RunID, nil
	p.HeadSeq = 0
	requireHistoryError(t, client, p, "invalid_cursor")

	// Cold trees with an unresolved prior-instance run or missing binding match root_view errors.
	unresolvedID, transitionID := session.NewID(), session.NewID()
	appendSelectionTestRow(t, writer, unresolvedID, 0, runStarted, rootViewRecordedStart(t, dir, unresolvedID))
	appendRootViewRun(t, writer, transitionID, 0, latestRootStart(t, dir), "no recorded binding")
	requireHistoryError(t, client, localipc.RootHistoryParams{Workspace: dir, TreeID: unresolvedID, HeadSeq: 1}, "run_unresolved")
	requireHistoryError(t, client, localipc.RootHistoryParams{Workspace: dir, TreeID: transitionID, HeadSeq: 3}, "unsupported_session")

	moved := filepath.Join(parent, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	p.Workspace, p.HeadSeq = moved, 3
	requireHistoryError(t, client, p, "not_found")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p.Workspace = dir
	requireHistoryError(t, client, p, "not_found")
}

func TestRootHistoryRejectsUnconfirmedAndDamagedPrefixes(t *testing.T) {
	for _, fault := range []string{"marker", "middle row", "confirmation", "warm middle row"} {
		t.Run(fault, func(t *testing.T) {
			config, dir, other := t.TempDir(), t.TempDir(), t.TempDir()
			id := session.NewID()
			writer := historyDiskLog(t, config)
			const good = "visible-reply"
			appendRootViewRun(t, writer, id, 0, rootViewRecordedStart(t, dir, id), good)
			log := &historyLogProbe{treeLog: historyDiskLog(t, config)}
			if fault == "confirmation" {
				log.confirmErr = errors.New("fixture directory confirmation failed")
			}
			listener := newTestListener()
			startTestCore(t, config, listener, log, nil)
			client := versionedPeer(t, listener, 7, localipc.RootHistory, localipc.TurnRules)
			p := localipc.RootHistoryParams{Workspace: dir, TreeID: id, HeadSeq: 3}
			if fault == "warm middle row" {
				_ = historyPage(t, client, p)
			}
			treeDir := filepath.Join(config, "platform", "v2", "trees", id)
			switch fault {
			case "marker":
				if err := os.WriteFile(filepath.Join(treeDir, "commit.json"), []byte(`{"head":null}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "middle row", "warm middle row":
				path := filepath.Join(treeDir, "events.jsonl")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				damaged := bytes.Replace(raw, []byte(good), []byte("broken--reply"), 1)
				if bytes.Equal(raw, damaged) || len(damaged) != len(raw) {
					t.Fatal("fixture did not corrupt exactly one committed row")
				}
				if err := os.WriteFile(path, damaged, 0o600); err != nil {
					t.Fatal(err)
				}
				foreign := p
				foreign.Workspace, foreign.AfterSeq = other, new(int64(99))
				requireHistoryError(t, client, foreign, "not_found")
			}
			requireHistoryError(t, client, p, "storage_error")
			if fault == "warm middle row" {
				if log.confirmations.Load() != 1 || log.replays.Load() != 1 {
					t.Fatal("a rejected warm page retried confirmation or replay")
				}
				return
			}
			handoffWireError(t, callWire(t, client, "unseeded", "subscribe", localipc.SubscribeParams{TreeID: id}), "unseeded", "tree_not_found")
			if log.pages.Load() != 0 || (fault == "confirmation") != (log.confirmations.Load() == 1) {
				t.Fatalf("invalid prefix reached page read or the wrong confirmation count: %d pages, %d confirmations", log.pages.Load(), log.confirmations.Load())
			}
		})
	}
}

func TestRootHistoryPaginatesAStableHeadOnBothBackends(t *testing.T) {
	for _, disk := range []bool{false, true} {
		for _, count := range []int64{1, 64, 65, 250} {
			t.Run(fmt.Sprintf("disk=%t/events=%d", disk, count), func(t *testing.T) {
				config, dir := t.TempDir(), t.TempDir()
				writer := session.NewMemoryTreeLog()
				reader := writer
				if disk {
					writer, reader = historyDiskLog(t, config), historyDiskLog(t, config)
				}
				id := session.NewID()
				start := rootViewRecordedStart(t, dir, id)
				appendSelectionTestRow(t, writer, id, 0, runStarted, start)
				for seq := int64(2); seq < count; seq++ {
					ev := driver.Event{Type: "delta", Text: fmt.Sprintf("段 %d", seq)}
					appendSelectionTestRow(t, writer, id, seq-1, driverOutput, outputRecord{RunID: start.RunID, Event: ev})
				}
				if count > 1 {
					appendSelectionTestRow(t, writer, id, count-1, runFinished, finishRecord{RunID: start.RunID, State: completed})
				} else {
					// Finish the cold tree at seq 2 so a new Core can paginate fixed H=1 cleanly.
					appendSelectionTestRow(t, writer, id, 1, runFinished, finishRecord{RunID: start.RunID, State: completed})
				}
				source := readTree(t, writer, id)[:count]
				want := make([]localipc.RootHistoryRecord, len(source))
				for i, row := range source {
					want[i] = localipc.RootHistoryRecord{Seq: row.Seq, At: row.At, RunID: start.RunID, Type: row.Type}
					switch row.Type {
					case driverOutput:
						want[i].Type, want[i].Text = "delta", fmt.Sprintf("段 %d", row.Seq)
					case runFinished:
						want[i].State = completed
					}
				}

				log := &historyLogProbe{treeLog: reader}
				listener := newTestListener()
				startTestCore(t, config, listener, log, nil)
				client := versionedPeer(t, listener, 7, localipc.RootHistory)
				p := localipc.RootHistoryParams{Workspace: dir, TreeID: id, HeadSeq: count}
				first := historyPage(t, client, p)
				nextRun := rootViewRecordedStart(t, dir, id)
				if count == 250 {
					appendRootViewRun(t, writer, id, count, nextRun, "late turn")
				}
				var backwardPages []localipc.RootHistoryPage
				for _, backward := range []bool{true, false} {
					p := p
					position := count
					page := first
					if !backward {
						p.AfterSeq = new(int64(0))
						position = 1
						page = historyPage(t, client, p)
					}
					for round := 0; ; round++ {
						low, high := position, min(count, position+63)
						if backward {
							low, high = max(1, position-63), position
						}
						hasMore := backward && low > 1 || !backward && high < count
						if page.NextBeforeSeq != low || page.NextAfterSeq != high || page.HasMore != hasMore ||
							!slices.Equal(page.Records, want[low-1:high]) {
							t.Fatalf("backward=%v page %d range/records = %d–%d, %d records, more=%v; want %d–%d", backward,
								round+1, page.NextBeforeSeq, page.NextAfterSeq, len(page.Records), page.HasMore, low, high)
						}
						if backward {
							backwardPages = append(backwardPages, page)
							p.BeforeSeq, position = &low, low-1
						} else {
							p.AfterSeq, position = &high, high+1
						}
						page = historyPage(t, client, p)
						if !hasMore {
							requireEmptyHistory(t, page)
							if round+1 != int((count+63)/64) {
								t.Fatalf("got %d pages for %d rows", round+1, count)
							}
							break
						}
					}
				}
				// Turn around from the oldest page and use each actual after cursor.
				after := backwardPages[len(backwardPages)-1].NextAfterSeq
				for _, earlier := range slices.Backward(backwardPages[:len(backwardPages)-1]) {
					p.AfterSeq = &after
					forward := historyPage(t, client, p)
					if forward.NextBeforeSeq != earlier.NextBeforeSeq || forward.NextAfterSeq != earlier.NextAfterSeq ||
						!slices.Equal(forward.Records, earlier.Records) {
						t.Fatalf("switching direction after %d did not recover the previous page", after)
					}
					after = forward.NextAfterSeq
				}
				p.AfterSeq = nil
				watcher := connectTest(t, listener)
				wantSubHead := max(count, 2)
				if sub := subscribeWire(t, watcher, "fixed", id, wantSubHead); sub.HeadSeq != wantSubHead {
					t.Fatalf("fixed queries advanced the subscription to %d, want %d", sub.HeadSeq, wantSubHead)
				}
				if log.confirmations.Load() != 1 || log.replays.Load() != 1 || log.firstReads.Load() != 1 {
					t.Fatalf("fixed pages repeated cold work: %d identity reads, %d replays, %d confirms", log.firstReads.Load(), log.replays.Load(), log.confirmations.Load())
				}
				if count == 250 {
					p.HeadSeq, p.RunID = count+3, start.RunID
					old := historyPage(t, client, p)
					if old.NextAfterSeq != count || !slices.Equal(old.Records, want[count-64:]) {
						t.Fatal("old run reached the newly appended run")
					}
					p.AfterSeq = new(count)
					requireEmptyHistory(t, historyPage(t, client, p))
					p.RunID, p.AfterSeq = nextRun.RunID, new(int64(0))
					newest := historyPage(t, client, p)
					if newest.NextBeforeSeq != count+1 || newest.NextAfterSeq != count+3 ||
						len(newest.Records) != 3 || newest.Records[1].Text != "late turn" || newest.HasMore {
						t.Fatalf("forward cursor entered an earlier run: %+v", newest)
					}
					p.AfterSeq, p.RunID, p.HeadSeq = nil, nextRun.RunID, count
					requireHistoryError(t, client, p, "not_found")
					if log.confirmations.Load() != 2 || log.replays.Load() != 2 {
						t.Fatal("newly requested head did not refresh exactly once")
					}
					evt := readWire(t, watcher).(localipc.Event)
					if evt.Event.Seq != count+1 || evt.Event.Type != runStarted {
						t.Fatalf("subscription first event after fixed history = %+v", evt)
					}
				}
			})
		}
	}
}

func TestRootHistoryOnEphemeralConnectionUsesNoDisk(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	c, conn, err := StartEphemeral(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	id := session.NewID()
	appendRootViewRun(t, c.log.(*session.TreeLog), id, 0, rootViewRecordedStart(t, dir, id), "memory only")
	client, err := localipc.NewClient(conn, localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{localipc.RootHistory}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	page := historyPage(t, client, localipc.RootHistoryParams{Workspace: dir, TreeID: id, HeadSeq: 3})
	if len(page.Records) != 3 || page.Records[1].Text != "memory only" {
		t.Fatalf("ephemeral history = %+v", page)
	}
	entries, err := os.ReadDir(config)
	if err != nil || len(entries) != 0 || c.log.Persistent() || c.snapshot != nil || len(c.workspaces) != 0 {
		t.Fatalf("ephemeral history accessed disk or engine: entries=%v, err=%v", entries, err)
	}
}
