package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type metadata struct {
	Version int `json:"v"`
	sessionHeader
	UpdatedAt            string `json:"updated_at"`
	SummaryThrough       int64  `json:"summary_through"`
	HasSummary           bool   `json:"has_summary"`
	LastMessageID        int64  `json:"last_message_id"`
	CoveredOffset        int64  `json:"covered_offset"`
	BoundaryCRC          string `json:"boundary_crc"`
	SummaryOffset        int64  `json:"summary_offset"`
	SummaryThroughOffset int64  `json:"summary_through_offset"`
}

type publishedMeta struct {
	metadata
	CRC string `json:"meta_crc"`
}

func (m metadata) checksum() string {
	raw, _ := json.Marshal(m) // metadata contains only strings, integers and a bool
	return checksum(raw)
}

func readMeta(dir string) (metadata, error) {
	file, err := openRead(filepath.Join(dir, metaName))
	if err != nil {
		return metadata{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return metadata{}, err
	}
	var saved publishedMeta
	if err := json.Unmarshal(raw, &saved); err != nil {
		return metadata{}, err
	}
	if saved.CRC != saved.metadata.checksum() {
		return metadata{}, errors.New("meta.json CRC32C mismatch")
	}
	return saved.metadata, nil
}

func writeMeta(dir string, meta metadata) error {
	raw, err := json.Marshal(publishedMeta{metadata: meta, CRC: meta.checksum()})
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".meta-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := errors.Join(writeSync(temp, append(raw, '\n'), 0, temp.Sync), temp.Close()); err != nil {
		return err
	}
	return replaceMeta(temp.Name(), filepath.Join(dir, metaName))
}

func (l *sessionLog) load(ctx context.Context, cached metadata) (metadata, error) {
	var state metadata
	if l.validBoundary(cached) {
		state = cached
		l.id = state.ID
	}
	err := l.scan(ctx, state.CoveredOffset, func(event logEvent, offset, next int64, crc string) error {
		return l.apply(ctx, &state, event, offset, next, crc)
	})
	if err == nil && state.ID == "" {
		err = l.corrupt(0, errors.New("missing create event"))
	}
	return state, err
}

func (l *sessionLog) validBoundary(m metadata) bool {
	if m.Version != formatVersion || m.ID == "" || (l.id != "" && l.id != m.ID) ||
		sessionKey(m.ID) != filepath.Base(l.dir) || m.CoveredOffset <= 0 || m.CoveredOffset > l.end {
		return false
	}
	if m.LastMessageID < 0 || validateThrough(m.SummaryThrough, m.LastMessageID) != nil ||
		m.SummaryOffset < 0 || m.SummaryOffset >= m.CoveredOffset || (m.HasSummary && m.SummaryOffset == 0) ||
		m.SummaryThroughOffset < 0 || (m.SummaryThrough > 0 && (m.SummaryThroughOffset == 0 || m.SummaryThroughOffset >= m.SummaryOffset)) ||
		(m.SummaryThrough == 0 && m.SummaryThroughOffset != 0) {
		return false
	}
	reader := reverseReader{file: l.File}
	line, _, err := reader.lineBefore(m.CoveredOffset)
	if err != nil {
		return false
	}
	_, crc, err := decodeEvent(line)
	return err == nil && crc == m.BoundaryCRC
}

func (l *sessionLog) apply(ctx context.Context, state *metadata, event logEvent, offset, next int64, crc string) error {
	switch {
	case event.Create != nil:
		item := *event.Create
		if offset != 0 || (l.id != "" && item.ID != l.id) || sessionKey(item.ID) != filepath.Base(l.dir) {
			return l.corrupt(offset, errors.New("unexpected create event or session ID"))
		}
		l.id = item.ID
		*state = metadata{Version: formatVersion, sessionHeader: item, UpdatedAt: item.CreatedAt}
	case offset == 0:
		return l.corrupt(offset, errors.New("first event must create the session"))
	case event.Configure != nil:
		item := event.Configure
		state.Mode, state.Model, state.UpdatedAt = item.Mode, item.Model, item.UpdatedAt
	case event.Message != nil:
		item := event.Message
		if item.ID != state.LastMessageID+1 {
			return l.corrupt(offset, fmt.Errorf("message_id %d, want %d", item.ID, state.LastMessageID+1))
		}
		state.LastMessageID, state.UpdatedAt = item.ID, item.CreatedAt
		state.Title = titleFromMessage(state.Title, item.Message)
	case event.Summary != nil:
		item := event.Summary
		if err := validateThrough(item.Through, state.LastMessageID); err != nil {
			return l.corrupt(offset, err)
		}
		if item.Through != state.SummaryThrough {
			state.SummaryThroughOffset = 0
			if item.Through > 0 {
				anchor, _, err := l.findMessage(ctx, offset, state.LastMessageID, item.Through)
				if err != nil {
					return err
				}
				state.SummaryThroughOffset = anchor
			}
		}
		state.SummaryThrough, state.SummaryOffset = item.Through, offset
		state.HasSummary = item.Text != "" || item.Replay != nil
	}
	state.CoveredOffset, state.BoundaryCRC = next, crc
	return nil
}

func validateThrough(through, last int64) error {
	if through < 0 || through > last {
		return fmt.Errorf("summary_through %d is outside the message sequence 0–%d", through, last)
	}
	return nil
}

func (m metadata) session() Session {
	return Session{
		ID: m.ID, ParentID: m.ParentID, Kind: m.Kind, Title: m.Title,
		Workspace: m.Workspace, Mode: m.Mode, Model: m.Model,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, SummaryThrough: m.SummaryThrough,
	}
}

func (l *sessionLog) session(meta metadata) (Session, error) {
	item := meta.session()
	if meta.SummaryOffset == 0 {
		return item, nil
	}
	event, _, err := l.eventAt(meta.SummaryOffset, meta.CoveredOffset)
	if err != nil {
		return Session{}, err
	}
	if event.Summary == nil || event.Summary.Through != meta.SummaryThrough {
		return Session{}, l.corrupt(meta.SummaryOffset, errors.New("summary cache offset does not match the event"))
	}
	item.Summary, item.SummaryReplay = event.Summary.Text, event.Summary.Replay
	return item, nil
}
