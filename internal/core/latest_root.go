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
	err := c.scanWorkspaceRoots(ctx, params.Workspace, func(ctx context.Context, match func(session.TreeEvent) (bool, error)) error {
		rootID, partial, err := c.log.LatestTreeID(ctx, match)
		result = localipc.LatestRootResult{RootID: rootID, Partial: partial}
		return err
	})
	if err != nil {
		return localipc.LatestRootResult{}, err
	}
	return result, nil
}

func (c *Core) scanWorkspaceRoots(ctx context.Context, workspace string, scan func(context.Context, func(session.TreeEvent) (bool, error)) error) error {
	if !c.beginActivity() {
		return errClosing
	}
	defer c.endActivity()

	_, info, id, err := resolveWorkspace(workspace)
	if err != nil {
		return commandError(errInvalidWorkspace, err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(c.life, func() { cancel(errClosing) })
	defer stop()

	err = scan(ctx, func(event session.TreeEvent) (bool, error) {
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
		return errClosing
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return commandError(errStorage, err)
	}
	return nil
}
