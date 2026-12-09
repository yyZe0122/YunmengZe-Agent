package core

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

// LatestRootID queries committed v2 roots without opening a backend or
// bringing a tree into Core's live state.
func (c *Core) LatestRootID(ctx context.Context, params localipc.LatestRootParams) (localipc.LatestRootResult, error) {
	var result localipc.LatestRootResult
	if !c.beginActivity() {
		return result, errClosing
	}
	defer c.endActivity()

	_, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return result, commandError(errInvalidWorkspace, err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(c.life, func() { cancel(errClosing) })
	defer stop()

	rootID, partial, err := c.log.LatestTreeID(ctx, func(event session.TreeEvent) (bool, error) {
		if event.Type != runStarted {
			return false, nil
		}
		value, err := decodeTreeRecord(event)
		if err != nil {
			return false, err
		}
		record := value.(startRecord)
		if !record.validIdentity() || !filepath.IsAbs(record.Workspace) {
			return false, errors.New("invalid root start identity")
		}
		return record.WorkspaceID == id && workspaceMatches(record.Workspace, info, id), nil
	})
	if c.life.Err() != nil {
		return result, errClosing
	}
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	if err != nil {
		return result, commandError(errStorage, err)
	}
	return localipc.LatestRootResult{RootID: rootID, Partial: partial}, nil
}
