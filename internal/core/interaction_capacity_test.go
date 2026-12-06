package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestInteractionValidatesByteLimitsBeforeYieldAndConsumption(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		c, l, d := startInteractionFixture(t, config, session.NewMemoryTreeLog())
		start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		question := strings.Repeat("题<", 1024)
		option := strings.Repeat("选<", 128)
		for _, req := range []driver.Question{
			{Question: question + "x"}, {Question: " \t"}, {Question: "invalid\xff"},
			{Question: "valid", Options: []string{option + "x"}}, {Question: "valid", Options: make([]string, 13)},
			{Question: "valid", Options: []string{"\xff"}},
		} {
			_, err := root.opts.Ask(root.ctx, req)
			requireCode(t, err, "invalid_question")
		}
		for _, summary := range []string{"", question + "x", "\xff"} {
			_, err := root.opts.Approve(root.ctx, driver.ApprovalRequest{Summary: summary})
			requireCode(t, err, "invalid_approval")
		}
		if v := taskTreeView(t, c, start.TreeID); v.TreeState[0].State != running || len(v.Pending) != 0 || v.Seq != 2 {
			t.Fatalf("invalid request yielded a slot or wrote a row: %+v", v)
		}
		second, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "second", Driver: new("ledger")})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(d.calls) != 0 {
			t.Fatal("another tree entered the unyielded slot")
		}
		options := make([]string, 12)
		for i := range options {
			options[i] = option
		}
		done := make(chan interactionOutcome, 1)
		go func() {
			out, err := root.opts.Ask(root.ctx, driver.Question{Question: question, Options: options})
			done <- interactionOutcome{out, err}
		}()
		other := <-d.calls
		p := wantPending(t, c, root.opts.Tasks.Parent, localipc.QuestionKind)
		peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
		detail := resultWire[localipc.InteractionResult](t, callWire(t, peer, "query", localipc.GetInteraction, p), "query").Interaction
		if detail.Question != question || len(detail.Options) != 12 || detail.Options[0] != option || *detail.Multiple {
			t.Fatalf("exact byte limit was not preserved: %d bytes, %d options", len(detail.Question), len(detail.Options))
		}
		answer := strings.Repeat("答<", 2048)
		for _, invalid := range []string{"", answer + "x", "invalid\xff"} {
			requireCode(t, answerFixture(c, p, invalid), "invalid_answer")
		}
		if got := wantPending(t, c, root.opts.Tasks.Parent, localipc.QuestionKind); got != p {
			t.Fatal("invalid answer consumed pending item")
		}
		method, params := answerParams(p, answer)
		resultWire[localipc.Empty](t, callWire(t, peer, "exact", method, params), "exact")
		other.finish <- struct{}{}
		if value := <-done; value.err != nil || value.value != answer {
			t.Fatalf("exact answer is %d bytes, err=%v", len(value.value), value.err)
		}
		go func() {
			decision, err := root.opts.Approve(root.ctx, driver.ApprovalRequest{Summary: question})
			done <- interactionOutcome{string(decision), err}
		}()
		synctest.Wait()
		approval := wantPending(t, c, root.opts.Tasks.Parent, localipc.ApprovalKind)
		if got, err := c.GetInteraction(approval); err != nil || got.Interaction.Summary != question {
			t.Fatalf("exact approval summary = %d bytes, %v", len(got.Interaction.Summary), err)
		}
		if err := answerFixture(c, approval, "deny"); err != nil {
			t.Fatal(err)
		}
		if out := <-done; out.value != "deny" || out.err != nil {
			t.Fatalf("denied approval = %+v", out)
		}
		root.finish <- struct{}{}
		synctest.Wait()
		requireStatus(t, c, localipc.RunParams(second), completed)
	})
}

func TestInteractionSnapshotAndTreeLineCapacity(t *testing.T) {
	const nodes = providerconfig.MaxTaskTreeNodes
	id := session.NewID()
	s := emptyTree(id)
	s.limits.MaxTreeNodes = nodes
	view := s.view
	view.Seq = 99
	for i := range nodes {
		task, parent := id, ""
		if i != 0 {
			task, parent = session.NewID(), id
		}
		view.TreeState = append(view.TreeState, localipc.TreeNode{TaskID: task, ParentTaskID: parent, State: waiting})
		view = s.projectOutput(view, driver.Event{Type: "delta", TaskID: task, Text: strings.Repeat("<", partialTextLimit+1)})
		view.Pending = append(view.Pending, localipc.Pending{Kind: localipc.ApprovalKind, ID: strconv.FormatInt(9223372036854775807-int64(i), 10), TaskID: task})
	}
	if len(view.TreeState) != nodes || len(view.PartialText) != nodes || len(view.Pending) != nodes {
		t.Fatalf("snapshot omitted task, text or pending rows")
	}
	for i, p := range view.PartialText {
		if !p.Truncated || p.Text != strings.Repeat("<", len(p.Text)) || p.TaskID != view.TreeState[i].TaskID {
			t.Fatalf("partial text %d = %+v", i, p)
		}
	}
	if err := checkFrames(view, taskCancel, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("full tree with terminal headroom: %v", err)
	}
	frame, err := localipc.EncodeFrame(localipc.Snapshot{SubscriptionID: longestSubscription, View: view})
	if err != nil || int(binary.BigEndian.Uint32(frame)) > localipc.MaxPayloadBytes {
		t.Fatalf("IPC snapshot capacity: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		time.Sleep(123456789 * time.Nanosecond)
		const maxLine = 256 << 10
		const typ = interactionRequested
		base, err := json.Marshal(session.TreeEvent{Seq: 1, At: time.Now().UTC().Format(time.RFC3339Nano), Type: typ, Payload: json.RawMessage(`""`)})
		if err != nil {
			t.Fatal(err)
		}
		const envelope = "{\"v\":2,\"crc\":\"00000000\",\"event\":}\n"
		exact := strings.Repeat("x", maxLine-len(envelope)-len(base))
		log := session.NewMemoryTreeLog()
		if row, err := log.AppendEvent(t.Context(), id, 0, typ, json.RawMessage(`"`+exact+`"`)); err != nil || row.Seq != 1 {
			t.Fatalf("exact v2 line boundary rejected: %+v %v", row.Seq, err)
		}
		for _, body := range []string{exact + "x", strings.Repeat("x", maxLine-1)} {
			if _, err := log.AppendEvent(t.Context(), session.NewID(), 0, typ, json.RawMessage(`"`+body+`"`)); !errors.Is(err, session.ErrInvalidTreeInput) {
				t.Fatalf("accepted v2 line or raw payload outside limit, %d content bytes, err=%v", len(body), err)
			}
		}
	})
}
