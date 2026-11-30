package agent

import (
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type repeatWindow struct {
	limit   int
	batches [][sha256.Size]byte
}

func (w *repeatWindow) add(batch [sha256.Size]byte) {
	if len(w.batches) == 2*w.limit {
		copy(w.batches, w.batches[1:])
		w.batches = w.batches[:len(w.batches)-1]
	}
	w.batches = append(w.batches, batch)
}

func (w *repeatWindow) repeated(period int) bool {
	length := w.limit * period
	if len(w.batches) < length {
		return false
	}
	tail := w.batches[len(w.batches)-length:]
	if period == 2 && tail[0] == tail[1] {
		return false
	}
	for i := period; i < length; i++ {
		if tail[i] != tail[i-period] {
			return false
		}
	}
	return true
}

func toolBatchSignature(calls []providerapi.ToolCall, results []tools.Result) [sha256.Size]byte {
	type entry struct {
		Name      string
		Arguments [sha256.Size]byte
		Failed    bool
		Result    [sha256.Size]byte
	}
	batch := make([]entry, len(calls))
	for i, call := range calls {
		batch[i] = entry{call.Name, argumentDigest(call.Arguments), results[i].Failed, results[i].Digest}
	}
	encoded, _ := json.Marshal(batch)
	return sha256.Sum256(encoded)
}

func argumentDigest(arguments string) [sha256.Size]byte {
	if json.Valid([]byte(arguments)) {
		decoder := json.NewDecoder(strings.NewReader(arguments))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err == nil {
			canonical, _ := json.Marshal(value)
			return sha256.Sum256(canonical)
		}
	}
	return sha256.Sum256([]byte(strings.TrimSpace(arguments)))
}
