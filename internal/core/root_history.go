package core

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const errInvalidHistoryCursor = localipc.CommandError("invalid_cursor")

var longestHistoryRequestID = strings.Repeat("q", 64)

// RootHistory projects a page of committed v2 root output at the caller's head.
func (c *Core) RootHistory(ctx context.Context, p localipc.RootHistoryParams) (localipc.RootHistoryResult, error) {
	if !c.beginActivity() {
		return localipc.RootHistoryResult{}, errClosing
	}
	defer c.endActivity()

	_, info, workspaceID, err := resolveWorkspace(p.Workspace)
	if err != nil {
		return localipc.RootHistoryResult{}, commandError(errInvalidWorkspace, err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(c.life, func() { cancel(errClosing) })
	defer stop()

	result, err := c.readRootHistory(ctx, p, func(path, id string) bool {
		return workspaceID == id && workspaceMatches(path, info, id)
	})
	if c.life.Err() != nil {
		return localipc.RootHistoryResult{}, errClosing
	}
	if cause := context.Cause(ctx); cause != nil {
		return localipc.RootHistoryResult{}, cause
	}
	return result, err
}

func (c *Core) readRootHistory(ctx context.Context, p localipc.RootHistoryParams, matchWorkspace func(string, string) bool) (localipc.RootHistoryResult, error) {
	low, high, err := c.rootHistoryBounds(ctx, p, matchWorkspace)
	if err != nil {
		return localipc.RootHistoryResult{}, err
	}
	backward := p.AfterSeq == nil
	first, count := int64(1), 0
	if low <= high {
		count = int(min(high-low+1, localipc.RootHistoryPageEvents))
		first = low
		if backward {
			first = high - int64(count) + 1
		}
	}
	rows, err := c.log.ReadPage(ctx, p.TreeID, p.HeadSeq, first, count)
	if err != nil {
		return localipc.RootHistoryResult{}, commandError(errStorage, err)
	}
	result, err := packRootHistory(ctx, p, rows, low, high)
	if err != nil {
		return localipc.RootHistoryResult{}, commandError(errStorage, err)
	}
	return result, nil
}

// Resolve the permitted range under the Core tree lock. Page I/O and framing
// only need these sequence numbers, so they can run alongside live appends.
func (c *Core) rootHistoryBounds(ctx context.Context, p localipc.RootHistoryParams, matchWorkspace func(string, string) bool) (int64, int64, error) {
	if !idPattern.MatchString(p.TreeID) {
		return 0, 0, errNotFound
	}
	t := c.tree(p.TreeID)
	defer c.releaseTree(t)
	if !t.mu.lockUntil(ctx) {
		return 0, 0, context.Cause(ctx)
	}
	defer t.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return 0, 0, err
	}

	state := t.state
	if state != nil && state.view.Seq != 0 {
		// Every committed start after the first has the same workspace.
		if !matchWorkspace(state.workspace, state.workspaceID) {
			return 0, 0, errNotFound
		}
	} else if err := c.matchFirstHistoryEvent(ctx, t.id, matchWorkspace); err != nil {
		return 0, 0, err
	}
	if t.problem != nil {
		return 0, 0, t.problem
	}
	if state == nil || state.view.Seq == 0 || t.lease.Load() == nil && p.HeadSeq > state.view.Seq {
		var err error
		state, err = c.syncTree(ctx, t, nil)
		if errors.Is(err, errUnsupportedTree) {
			return 0, 0, errNotFound
		}
		if err != nil {
			return 0, 0, err
		}
	}

	if state.lastRun == "" {
		return 0, 0, errNotFound
	}
	if state.active != "" {
		lease := t.lease.Load()
		if state.instance != c.instance || lease == nil || lease.id != state.active {
			return 0, 0, errRunUnresolved
		}
	}
	if state.selection.Driver == "" {
		return 0, 0, errUnsupportedTree
	}

	low, high := int64(1), p.HeadSeq
	if p.RunID != "" {
		starts := state.ruleStarts[p.RunID]
		if len(starts) == 0 {
			return 0, 0, errNotFound
		}
		low = starts[0].seq
		if end := state.runEnds[p.RunID]; end != 0 {
			high = min(high, end)
		}
	}
	if p.HeadSeq < 1 || p.HeadSeq > state.view.Seq {
		return 0, 0, errInvalidHistoryCursor
	}
	if low > p.HeadSeq {
		return 0, 0, errNotFound
	}
	switch {
	case p.BeforeSeq != nil && p.AfterSeq != nil:
		return 0, 0, errInvalidHistoryCursor
	case p.BeforeSeq != nil:
		if *p.BeforeSeq < 0 || *p.BeforeSeq > p.HeadSeq {
			return 0, 0, errInvalidHistoryCursor
		}
		high = min(high, *p.BeforeSeq-1)
	case p.AfterSeq != nil:
		if *p.AfterSeq < 0 || *p.AfterSeq > p.HeadSeq {
			return 0, 0, errInvalidHistoryCursor
		}
		if *p.AfterSeq >= high {
			high = 0
		} else {
			low = max(low, *p.AfterSeq+1)
		}
	}
	return low, high, nil
}

func (c *Core) matchFirstHistoryEvent(ctx context.Context, treeID string, matchWorkspace func(string, string) bool) error {
	first, err := c.log.FirstEvent(ctx, treeID)
	if errors.Is(err, fs.ErrNotExist) {
		return errNotFound
	}
	if err != nil {
		return commandError(errStorage, err)
	}
	if first.Type != runStarted {
		return errNotFound
	}
	record, err := decodeTreeRecord(first)
	if err != nil {
		return commandError(errStorage, err)
	}
	start := record.(startRecord)
	if !start.validIdentity() || !filepath.IsAbs(start.Workspace) {
		return commandError(errStorage, errors.New("invalid root start identity"))
	}
	if !matchWorkspace(start.Workspace, start.WorkspaceID) {
		return errNotFound
	}
	return nil
}

func packRootHistory(ctx context.Context, p localipc.RootHistoryParams, rows []session.TreeEvent, low, high int64) (localipc.RootHistoryResult, error) {
	var result localipc.RootHistoryResult
	result.RootHistory = localipc.RootHistoryPage{TreeID: p.TreeID, HeadSeq: p.HeadSeq, RunID: p.RunID}
	records := make([]localipc.RootHistoryRecord, 0, len(rows))
	backward := p.AfterSeq == nil
	var recordsBytes int
	for i := range rows {
		if err := context.Cause(ctx); err != nil {
			return localipc.RootHistoryResult{}, err
		}
		row := rows[i]
		if backward {
			row = rows[len(rows)-1-i]
		}
		record, visible, err := projectRootHistory(p.TreeID, row)
		if err != nil {
			return localipc.RootHistoryResult{}, err
		}
		var addedBytes int
		if visible {
			raw, err := json.Marshal(record)
			if err != nil {
				return localipc.RootHistoryResult{}, err
			}
			addedBytes = len(raw)
			if len(records) != 0 {
				addedBytes++ // Separator between array elements.
			}
		}

		candidate := result
		page := &candidate.RootHistory
		if i == 0 {
			page.NextBeforeSeq, page.NextAfterSeq = row.Seq, row.Seq
		}
		if backward {
			page.NextBeforeSeq, page.HasMore = row.Seq, row.Seq > low
		} else {
			page.NextAfterSeq, page.HasMore = row.Seq, row.Seq < high
		}
		// The encoded envelope already contains the empty records array, its
		// actual cursors, and the longest possible request ID. Use the JSON
		// bytes of each record and separator to fill that array.
		frame, err := historyFrame(candidate)
		if err != nil {
			return localipc.RootHistoryResult{}, err
		}
		if len(frame)+recordsBytes+addedBytes > localipc.RootHistoryFrameBytes {
			if i == 0 {
				return localipc.RootHistoryResult{}, localipc.ErrFrameSize
			}
			break
		}
		result = candidate
		if visible {
			records = append(records, record)
			recordsBytes += addedBytes
		}
	}
	if backward {
		slices.Reverse(records)
	}
	result.RootHistory.Records = records
	if _, err := historyFrame(result); err != nil {
		return localipc.RootHistoryResult{}, err
	}
	return result, nil
}

func historyFrame(result localipc.RootHistoryResult) ([]byte, error) {
	return localipc.EncodeFrame(localipc.Result{RequestID: longestHistoryRequestID, Value: result})
}

func projectRootHistory(treeID string, row session.TreeEvent) (localipc.RootHistoryRecord, bool, error) {
	var display localipc.RootHistoryRecord
	switch row.Type {
	case runStarted, runFinished, driverOutput:
	default:
		return display, false, nil
	}
	record, err := decodeTreeRecord(row)
	if err != nil {
		return display, false, err
	}
	display.Seq, display.At = row.Seq, row.At
	switch value := record.(type) {
	case startRecord:
		display.Type, display.RunID = row.Type, value.RunID
	case finishRecord:
		display.Type, display.RunID, display.State = row.Type, value.RunID, value.State
	case outputRecord:
		e := value.Event
		if e.TaskID != "" && e.TaskID != treeID {
			return display, false, nil
		}
		display.Type, display.RunID = e.Type, value.RunID
		switch e.Type {
		case "delta", "thinking", "assistant_end":
			display.Text = e.Text
		case "tool_start", "tool_progress", "tool_end":
			display.Tool = e.Tool
			if e.Tool != "ask_user" {
				display.Text = e.Text
			}
		default:
			return display, false, nil
		}
	}
	return display, true, nil
}
