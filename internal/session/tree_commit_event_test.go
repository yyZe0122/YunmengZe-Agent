package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAppendEventReturnsOwnedCommittedRow(t *testing.T) {
	for _, backend := range []string{"memory", "disk"} {
		t.Run(backend, func(t *testing.T) {
			log := NewMemoryTreeLog()
			if backend == "disk" {
				log = openTestTreeLog(t, t.TempDir())
			}
			payload := json.RawMessage(`{ "text": "<你好>" }`)
			got, err := log.AppendEvent(t.Context(), testTreeID, 0, "example", payload)
			if err != nil || got.Seq != 1 || got.Type != "example" || !validTime(got.At) ||
				!bytes.Equal(got.Payload, []byte(`{"text":"\u003c你好\u003e"}`)) {
				t.Fatalf("committed row = %+v (%s), %v", got, got.Payload, err)
			}
			same, err := log.ConfirmEvent(t.Context(), testTreeID, got)
			if err != nil || same.Seq != got.Seq || same.At != got.At || same.Type != got.Type ||
				!bytes.Equal(same.Payload, got.Payload) {
				t.Fatalf("replayed row = %+v, %v vs %+v", same, err, got)
			}
			payload[0], got.Payload[0] = '!', '!'
			if _, err := log.ConfirmEvent(t.Context(), testTreeID, same); err != nil {
				t.Fatalf("caller mutation reached the committed row: %v", err)
			}
			if got, err := log.AppendEvent(t.Context(), testTreeID, 0, "example", []byte("null")); got.Seq != 0 || !errors.Is(err, ErrTreeSeqConflict) {
				t.Fatalf("event CAS conflict = %+v, %v", got, err)
			}
			if got, err := log.Append(t.Context(), testTreeID, 0, "example", []byte("null")); got != 0 || !errors.Is(err, ErrTreeSeqConflict) {
				t.Fatalf("sequence CAS conflict = %d, %v", got, err)
			}
			if got, err := log.Append(t.Context(), testTreeID, 1, "example", []byte("null")); got != 2 || err != nil {
				t.Fatalf("sequence append = %d, %v", got, err)
			}
		})
	}
}

func TestAppendEventUnknownRechecksExactRowAndDirectory(t *testing.T) {
	for _, expected := range []int64{0, 1} {
		name := "publish_tree"
		if expected == 1 {
			name = "publish_marker"
		}
		t.Run(name, func(t *testing.T) {
			log := openTestTreeLog(t, t.TempDir())
			treeDir := filepath.Join(log.dir, testTreeID)
			syncPath := log.dir
			typ, payload := "example", json.RawMessage(`"attempt"`)
			if expected == 1 {
				appendTestTree(t, log, testTreeID, 0, `"earlier"`)
				syncPath = treeDir
				typ, payload = "run.finished", json.RawMessage(`{"run_id":"00000000000000000000000000000001","state":"completed"}`)
			}
			failSync := errors.New("directory sync failed")
			deny := true
			var attempts int
			log.syncDirectory = func(path string) error {
				if _, err := os.Stat(treeDir); err == nil && path == syncPath {
					attempts++
					if deny {
						return failSync
					}
				}
				return syncDir(path)
			}
			candidate, err := log.AppendEvent(t.Context(), testTreeID, expected, typ, payload)
			if candidate.Seq != expected+1 || !errors.Is(err, ErrTreeCommitUnknown) || !errors.Is(err, failSync) || attempts != 1 {
				t.Fatalf("unknown candidate = %+v, %v, sync attempts %d", candidate, err, attempts)
			}
			replay, err := log.OpenReplay(t.Context(), testTreeID, expected)
			if err != nil {
				t.Fatal(err)
			}
			page, err := replay.Next(t.Context(), 1)
			if closeErr := replay.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil || len(page) != 1 || page[0].Seq != candidate.Seq || page[0].Type != typ ||
				!bytes.Equal(page[0].Payload, payload) || attempts != 1 {
				t.Fatalf("unconfirmed marker visibility = %+v, %v, sync attempts %d", page, err, attempts)
			}
			for _, other := range []TreeEvent{
				{Seq: candidate.Seq + 1, At: candidate.At, Type: candidate.Type, Payload: candidate.Payload},
				{Seq: candidate.Seq, At: candidate.At, Type: candidate.Type, Payload: []byte(`"other"`)},
				{Seq: candidate.Seq, At: "2026-01-01T00:00:00Z", Type: candidate.Type, Payload: candidate.Payload},
			} {
				if row, err := log.ConfirmEvent(t.Context(), testTreeID, other); row.Seq != 0 || !errors.Is(err, ErrTreeCommitUnknown) || attempts != 1 {
					t.Fatalf("confirmed wrong candidate %+v: %+v, %v, sync attempts %d", other, row, err, attempts)
				}
			}
			if row, err := log.ConfirmEvent(t.Context(), testTreeID, candidate); row.Seq != 0 ||
				!errors.Is(err, ErrTreeCommitUnknown) || !errors.Is(err, failSync) || attempts != 2 {
				t.Fatalf("confirmed failed sync: %+v, %v, sync attempts %d", row, err, attempts)
			}
			deny = false
			row, err := log.ConfirmEvent(t.Context(), testTreeID, candidate)
			if err != nil || row.Seq != candidate.Seq || row.At != candidate.At || row.Type != candidate.Type ||
				!bytes.Equal(row.Payload, candidate.Payload) || attempts != 3 {
				t.Fatalf("confirmed row = %+v, %v, sync attempts %d", row, err, attempts)
			}
			log.syncDirectory = func(path string) error {
				if path == treeDir {
					return failSync
				}
				return syncDir(path)
			}
			if seq, err := log.Append(t.Context(), testTreeID, row.Seq, "example", []byte("null")); seq != 0 ||
				!errors.Is(err, ErrTreeCommitUnknown) {
				t.Fatalf("legacy Append commit unknown = %d, %v", seq, err)
			}
		})
	}
}
