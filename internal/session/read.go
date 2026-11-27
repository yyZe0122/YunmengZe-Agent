package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

func (l *sessionLog) findMessage(ctx context.Context, end, last, id int64) (int64, int64, error) {
	var offset, next int64
	err := l.reverseMessages(ctx, end, last, id-1, func(record Record, start, after int64) bool {
		if record.ID != id {
			return true
		}
		offset, next = start, after
		return false
	})
	return offset, next, err
}

func (l *sessionLog) records(ctx context.Context, meta metadata, after int64) ([]Record, error) {
	after = max(0, after)
	if after > 0 && after >= meta.LastMessageID {
		return nil, nil
	}
	var start int64
	if after > 0 {
		if after == meta.SummaryThrough {
			event, next, err := l.eventAt(meta.SummaryThroughOffset, l.end)
			if err != nil {
				return nil, err
			}
			if event.Message == nil || event.Message.ID != after {
				return nil, l.corrupt(meta.SummaryThroughOffset, errors.New("summary anchor does not match the message"))
			}
			start = next
		} else {
			_, next, err := l.findMessage(ctx, l.end, meta.LastMessageID, after)
			if err != nil {
				return nil, err
			}
			start = next
		}
	}
	var records []Record
	last := after
	err := l.scan(ctx, start, func(event logEvent, offset, _ int64, _ string) error {
		switch {
		case (offset == 0) != (event.Create != nil):
			return l.corrupt(offset, errors.New("unexpected create event"))
		case event.Message != nil:
			if event.Message.ID != last+1 {
				return l.corrupt(offset, fmt.Errorf("message_id %d, want %d", event.Message.ID, last+1))
			}
			last = event.Message.ID
			records = append(records, Record(*event.Message))
		case event.Summary != nil:
			if err := validateThrough(event.Summary.Through, last); err != nil {
				return l.corrupt(offset, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if last != meta.LastMessageID {
		return nil, l.corrupt(l.end, fmt.Errorf("last message_id %d, want %d", last, meta.LastMessageID))
	}
	return records, nil
}

func (l *sessionLog) pageBefore(ctx context.Context, last, before int64, limit int) ([]Record, int64, bool, error) {
	end := l.end
	expected := last
	switch {
	case before > end:
		return nil, 0, false, fmt.Errorf("invalid page offset %d for session %q", before, l.id)
	case before > 0 && before < end:
		event, _, err := l.eventAt(before, end)
		if err != nil {
			return nil, 0, false, err
		}
		end, expected = before, -1
		if event.Message != nil {
			expected = event.Message.ID - 1
		}
	}
	var records []Record
	var next int64
	err := l.reverseMessages(ctx, end, expected, 0, func(record Record, offset, _ int64) bool {
		records = append(records, record)
		next = offset
		return len(records) < limit
	})
	if err != nil {
		return nil, 0, false, err
	}
	slices.Reverse(records)
	hasMore := len(records) > 0 && records[0].ID > 1
	if !hasMore {
		next = 0
	}
	return records, next, hasMore, nil
}
