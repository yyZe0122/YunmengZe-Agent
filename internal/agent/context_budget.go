package agent

import (
	"math/bits"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type requestKind string

const (
	requestMain        requestKind = "main"
	requestChild       requestKind = "child"
	requestCompactText requestKind = "compact_text"
)

type calibrationKey struct {
	providerID, modelID string
	kind                requestKind
}

type promptRatio struct {
	estimate, actual int64
}

func (e *Engine) messageBudget(window contextpack.Budget, key calibrationKey, toolTokens int64) contextpack.Budget {
	if window.Known {
		ratio := e.promptRatio(key)
		high, low := bits.Mul64(uint64(window.Tokens), uint64(ratio.estimate))
		// The clamped ratio keeps the quotient within window.Tokens.
		tokens, _ := bits.Div64(high, low, uint64(ratio.actual))
		window.Tokens = max(0, int64(tokens)-toolTokens)
	}
	return window
}

func (e *Engine) promptRatio(key calibrationKey) promptRatio {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ratio, ok := e.promptRatios[key]; ok {
		return ratio
	}
	return promptRatio{estimate: 1, actual: 1}
}

func (e *Engine) recordPromptUsage(key calibrationKey, estimate int64, usage providerapi.Usage) {
	actual := int64(usage.PromptTokens())
	if estimate <= 0 || actual <= 0 {
		return
	}
	ratio := promptRatio{estimate: estimate, actual: actual}
	switch {
	case actual <= estimate:
		ratio = promptRatio{estimate: 1, actual: 1}
	case actual-estimate >= estimate:
		ratio = promptRatio{estimate: 1, actual: 2}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.promptRatios == nil {
		e.promptRatios = make(map[calibrationKey]promptRatio)
	}
	e.promptRatios[key] = ratio
}
