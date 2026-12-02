package contextpack

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestEstimateText(t *testing.T) {
	if EstimateText("") != 0 {
		t.Fatal("empty")
	}
	if got := EstimateText("abcd"); got != 1 {
		t.Fatalf("abcd=%d", got)
	}
	long := strings.Repeat("x", 40)
	if got := EstimateText(long); got != 10 {
		t.Fatalf("40 runes=%d want 10", got)
	}
	if got := EstimateText("你好世界"); got != 4 {
		t.Fatalf("cjk=%d want 4", got)
	}
	if got := EstimateText("ab你好"); got != 3 {
		t.Fatalf("mixed=%d want 3", got)
	}
}

func TestUsableWindow(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		window, output, reserve int64
		want                    Budget
	}{
		{"unknown", 0, 8_000, 0, Budget{}},
		{"negative window", -1, 8_000, 0, Budget{}},
		{"1024 context", 1024, 768, 0, Budget{Known: true, Tokens: 192}},
		{"768 context", 768, 256, 0, Budget{Known: true, Tokens: 384}},
		{"128000 context", 128_000, 8_000, 0, Budget{Known: true, Tokens: 112_000}},
		{"reserve ceiling", 128_000, 16_000, 0, Budget{Known: true, Tokens: 103_808}},
		{"explicit reserve", 1024, 768, 200, Budget{Known: true, Tokens: 56}},
		{"reserve exhausts context", 1024, 768, 300, Budget{Known: true}},
		{"output exhausts context", 768, 1024, 0, Budget{Known: true}},
		{"negative output and reserve", 768, -5, -7, Budget{Known: true, Tokens: 576}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UsableWindow(tc.window, tc.output, tc.reserve); got != tc.want {
				t.Fatalf("usable window = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPackBudgetBoundary(t *testing.T) {
	messages := []providerapi.Message{{Role: providerapi.RoleUser, Content: "input"}}
	estimate := EstimateMessages(messages)
	for _, tc := range []struct {
		name       string
		budget     Budget
		overBudget bool
	}{
		{"unknown", Budget{}, false},
		{"hard zero", Budget{Known: true}, true},
		{"exact", Budget{Known: true, Tokens: estimate}, false},
		{"one token short", Budget{Known: true, Tokens: estimate - 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := Pack(messages, PackOptions{Budget: tc.budget})
			if result.OverBudget != tc.overBudget || result.EstimateTokens != estimate {
				t.Fatalf("pack = %+v, want estimate %d and over-budget %t", result, estimate, tc.overBudget)
			}
		})
	}
	if got := Pack(nil, PackOptions{Budget: Budget{Known: true}}); got.OverBudget || got.EstimateTokens != 0 {
		t.Fatalf("empty pack at zero budget = %+v", got)
	}
}

func TestPackUnknownBudgetRepairsAndTrims(t *testing.T) {
	big := strings.Repeat("T", 200)
	messages := []providerapi.Message{
		{Role: providerapi.RoleTool, ToolCallID: "orphan", Content: big},
		{Role: providerapi.RoleUser, Content: "earlier"},
		{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{{ID: "old", Name: "read"}}},
		{Role: providerapi.RoleTool, ToolCallID: "old", Content: big},
		{Role: providerapi.RoleUser, Content: "current"},
		{Role: providerapi.RoleAssistant, Content: big},
	}
	result := Pack(messages, PackOptions{MaxToolResultRunes: 24})
	if result.OverBudget || result.DroppedTurns != 0 || result.ClearedTools != 0 || result.TrimmedBodies != 2 {
		t.Fatalf("pack with unknown budget = %+v", result)
	}
	if got := result.Messages; len(got) != 5 || got[2].ToolCallID != "old" || len(got[2].Content) != 24 || len(got[4].Content) != 24 {
		t.Fatalf("packed messages = %+v", got)
	}
}

func TestPackClearsOldToolsAndCountsDroppedTurns(t *testing.T) {
	big := strings.Repeat("T", 1200)
	msgs := []providerapi.Message{
		{Role: providerapi.RoleSystem, Content: "sys"},
		{Role: providerapi.RoleUser, Content: "first"},
		{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{{ID: "old", Name: "read"}}},
		{Role: providerapi.RoleTool, ToolCallID: "old", Content: big},
		{Role: providerapi.RoleAssistant, Content: "first reply"},
		{Role: providerapi.RoleUser, Content: "second"},
		{Role: providerapi.RoleAssistant, Content: "second reply"},
		{Role: providerapi.RoleUser, Content: "last"},
		{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{{ID: "new", Name: "read"}}},
		{Role: providerapi.RoleTool, ToolCallID: "new", Content: "new result"},
	}
	cleared := slices.Clone(msgs)
	cleared[3].Content = "[cleared tool result: id=old; full output retained in local history]"
	lastTurn := append(slices.Clone(msgs[:1]), msgs[7:]...)
	for _, tc := range []struct {
		name    string
		want    []providerapi.Message
		dropped int
	}{
		{"L2 only", cleared, 0},
		{"L3 drops two turns of different lengths", lastTurn, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := EstimateMessages(tc.want)
			result := Pack(msgs, PackOptions{
				Budget: Budget{Known: true, Tokens: budget}, ToolProtectTokens: 1, ToolReclaimMin: 1,
			})
			if result.OverBudget || result.EstimateTokens != budget || result.ClearedTools != 1 || result.DroppedTurns != tc.dropped || result.TrimmedBodies != 0 {
				t.Fatalf("pack = %+v, want 1 cleared tool and %d dropped turns", result, tc.dropped)
			}
			if !reflect.DeepEqual(result.Messages, tc.want) || msgs[3].Content != big {
				t.Fatal("packing changed the original history or packed the wrong messages")
			}
		})
	}
}

func TestPackPreservesLastUserTurn(t *testing.T) {
	msgs := []providerapi.Message{
		{Role: providerapi.RoleSystem, Content: "s"},
		{Role: providerapi.RoleUser, Content: "only"},
		{Role: providerapi.RoleAssistant, Content: "reply"},
	}
	res := Pack(msgs, PackOptions{Budget: Budget{Known: true, Tokens: 1}})
	// Cannot drop the only user turn.
	users := 0
	for _, m := range res.Messages {
		if m.Role == providerapi.RoleUser {
			users++
		}
	}
	if users != 1 || res.DroppedTurns != 0 || !res.OverBudget {
		t.Fatalf("users=%d pack=%+v", users, res)
	}
}

func TestSplitTokenTailKeepsNewestBatchWithZeroBudget(t *testing.T) {
	ordinary := []providerapi.Message{
		{Role: providerapi.RoleUser, Content: "start"},
		{Role: providerapi.RoleAssistant, Content: "old answer"},
		{Role: providerapi.RoleUser, Content: "latest question"},
	}
	withTools := append(slices.Clone(ordinary),
		providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{{ID: "one"}, {ID: "two"}}},
		providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "two", Content: "second result"},
		providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "one", Content: "first result"},
	)
	for _, tc := range []struct {
		name     string
		messages []providerapi.Message
		cut      int
	}{
		{"ordinary", ordinary, 2},
		{"tool batch", withTools, 3},
		{"two messages", ordinary[:2], 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, budget := range []int64{0, -1} {
				head, tail := SplitTokenTail(tc.messages, budget)
				if !reflect.DeepEqual(head, tc.messages[:tc.cut]) || !reflect.DeepEqual(tail, tc.messages[tc.cut:]) {
					t.Fatalf("tail budget %d split into %d + %d messages, want cut %d", budget, len(head), len(tail), tc.cut)
				}
			}
		})
	}
}
