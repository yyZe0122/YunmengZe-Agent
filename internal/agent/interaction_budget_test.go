package agent

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

func TestHostedInteractionClockIsBoundToFullAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, b := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxDuration: 20 * time.Second})
		defer b.finish(ctx, nil)
		root := driver.ParentRef{TreeID: "A", RunID: "run", TaskID: "A", Seq: 1}
		parent := driver.ParentRef{TreeID: "A", RunID: "run", TaskID: "parent", Seq: 2}
		ask := driver.ParentRef{TreeID: "A", RunID: "run", TaskID: "B", Seq: 3}
		sibling := driver.ParentRef{TreeID: "A", RunID: "run", TaskID: "C", Seq: 4}
		p, cancelP := b.taskContext(ctx, ctx, parent, driver.TaskBudget{Duration: 12 * time.Second})
		defer cancelP()
		waiting, cancelB := b.taskContext(ctx, p, ask, driver.TaskBudget{Duration: 2 * time.Second})
		defer cancelB()
		other, cancelC := b.taskContext(ctx, p, sibling, driver.TaskBudget{Duration: 4 * time.Second})
		defer cancelC()
		clock := b.interactionClock(ask, false)
		for _, wrong := range []driver.ParentRef{
			{TreeID: "other", RunID: "run", TaskID: "B", Seq: 3}, {TreeID: "A", RunID: "new", TaskID: "B", Seq: 3},
			{TreeID: "A", RunID: "run", TaskID: "other", Seq: 3}, {TreeID: "A", RunID: "run", TaskID: "B", Seq: 5},
		} {
			if err := clock(wrong, time.Now(), true); !errors.Is(err, driver.TaskParentMismatch) {
				t.Fatalf("clock accepted stale reference %+v: %v", wrong, err)
			}
		}
		time.Sleep(500 * time.Millisecond)
		if err := clock(ask, time.Now(), true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		if cause := context.Cause(other); !errors.Is(cause, errMaxDuration) || waiting.Err() != nil {
			t.Fatalf("C cause = %v, B cause = %v", cause, context.Cause(waiting))
		}
		for ref, want := range map[driver.ParentRef]time.Duration{root: 14500 * time.Millisecond, parent: 6500 * time.Millisecond, ask: 1500 * time.Millisecond} {
			if got, ok := b.sample(root, ref); !ok || got.Remaining.Duration != want {
				t.Fatalf("sample for %v = %+v, want %v", ref, got, want)
			}
		}
		grant := time.Now()
		time.Sleep(250 * time.Millisecond)
		if err := clock(ask, grant, false); err != nil {
			t.Fatal(err)
		}
		if got, _ := b.sample(root, ask); got.Remaining.Duration != 1250*time.Millisecond {
			t.Fatalf("clock did not resume at slot grant: %+v", got)
		}
		rootClock := b.interactionClock(root, true)
		if err := rootClock(root, time.Now(), true); err != nil {
			t.Fatal(err)
		}
		rootBefore := b.remaining()
		time.Sleep(2 * time.Second)
		if got := b.remaining(); got.Remaining.Duration != rootBefore.Remaining.Duration || !errors.Is(context.Cause(waiting), errMaxDuration) {
			t.Fatalf("root pause affected the child clock: root=%+v child=%v", got, context.Cause(waiting))
		}
	})
}
