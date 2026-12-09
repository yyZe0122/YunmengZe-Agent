package core

import (
	"context"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

// ListRoots queries the activity of committed roots in a workspace.
func (c *Core) ListRoots(ctx context.Context, params localipc.ListRootsParams) (localipc.ListRootsResult, error) {
	var list session.TreeList
	err := c.scanWorkspaceRoots(ctx, params.Workspace, func(ctx context.Context, match func(session.TreeEvent) (bool, error)) error {
		var err error
		list, err = c.log.ListTrees(ctx, match)
		return err
	})
	if err != nil {
		return localipc.ListRootsResult{}, err
	}
	roots := make([]localipc.RootSummary, len(list.Trees))
	for i, tree := range list.Trees {
		roots[i] = localipc.RootSummary{RootID: tree.TreeID, UpdatedAt: tree.UpdatedAt.Format(time.RFC3339Nano)}
	}
	return localipc.ListRootsResult{Roots: roots, Truncated: list.Truncated, Partial: list.Partial}, nil
}
