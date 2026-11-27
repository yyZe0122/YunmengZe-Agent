package session

import (
	"fmt"
	"os"
	"slices"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

// NewMemory opens an independent store that never accesses the filesystem.
func NewMemory() *Store {
	return &Store{turns: make(map[string]turn), memory: make(map[string]*memorySession)}
}

type memorySession struct {
	item    Session
	records []Record
}

func (s *Store) getMemory(id string) (*memorySession, error) {
	item, ok := s.memory[id]
	if !ok {
		return nil, fmt.Errorf("session %q: %w", id, os.ErrNotExist)
	}
	return item, nil
}

func (s *Store) listMemory(workspace string) []Session {
	items := make([]Session, 0)
	for _, entry := range s.memory {
		item := entry.item
		if item.ParentID == "" && (workspace == "" || workspace == item.Workspace) {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b Session) int {
		return sessionOrder(a.UpdatedAt, a.ID, b.UpdatedAt, b.ID)
	})
	items = items[:min(listLimit, len(items))]
	for i := range items {
		items[i] = cloneSession(items[i])
	}
	return items
}

func (m *memorySession) write(event logEvent) (int64, error) {
	if err := event.validatePayload(); err != nil {
		return 0, err
	}
	last := int64(len(m.records))
	switch {
	case event.Message != nil:
		message := event.Message
		record := Record{ID: last + 1, Message: cloneMessage(message.Message), Usage: message.Usage, CreatedAt: now()}
		m.records = append(m.records, record)
		m.item.UpdatedAt = record.CreatedAt
		m.item.Title = titleFromMessage(m.item.Title, record.Message)
		return record.ID, nil
	case event.Configure != nil:
		m.item.Mode, m.item.Model, m.item.UpdatedAt = event.Configure.Mode, event.Configure.Model, now()
	case event.Summary != nil:
		summary := event.Summary
		if err := validateThrough(summary.Through, last); err != nil {
			return 0, err
		}
		m.item.Summary, m.item.SummaryThrough, m.item.SummaryReplay = summary.Text, summary.Through, cloneReplay(summary.Replay)
	}
	return 0, nil
}

func (m *memorySession) pageBefore(before int64, limit int) ([]Record, int64, bool, error) {
	end := int64(len(m.records))
	if before > 0 {
		if before > end {
			return nil, 0, false, fmt.Errorf("invalid page offset %d", before)
		}
		end = before
	}
	start := max(0, end-int64(limit))
	return cloneRecords(m.records[start:end]), start, start > 0, nil
}

func cloneSession(item Session) Session {
	item.SummaryReplay = cloneReplay(item.SummaryReplay)
	return item
}

func cloneRecords(records []Record) []Record {
	out := slices.Clone(records)
	for i := range out {
		out[i].Message = cloneMessage(out[i].Message)
	}
	return out
}

func cloneMessage(message providerapi.Message) providerapi.Message {
	message.ToolCalls = slices.Clone(message.ToolCalls)
	message.Replay = cloneReplay(message.Replay)
	return message
}

func cloneReplay(replay *providerapi.Replay) *providerapi.Replay {
	if replay == nil {
		return nil
	}
	cloned := *replay
	cloned.Data = slices.Clone(replay.Data)
	return &cloned
}
