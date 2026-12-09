package localipc

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const maxListedRoots = 50

type ListRootsParams struct {
	Workspace string `json:"workspace"`
}

type ListRootsResult struct {
	Roots     []RootSummary `json:"roots"`
	Truncated bool          `json:"truncated"`
	Partial   bool          `json:"partial"`
}

type RootSummary struct {
	RootID    string `json:"root_id"`
	UpdatedAt string `json:"updated_at"`
}

type listRootsHost interface {
	ListRoots(context.Context, ListRootsParams) (ListRootsResult, error)
}

func decodeListRootsParams(o object) (ListRootsParams, error) {
	var p ListRootsParams
	err := o.decode(map[string]any{"workspace": (*unicodeText)(&p.Workspace)}, nil)
	return p, err
}

func decodeListRootsResult(o object) (ListRootsResult, error) {
	var v ListRootsResult
	if err := o.decode(map[string]any{"roots": &v.Roots, "truncated": &v.Truncated, "partial": &v.Partial}, nil); err != nil {
		return v, err
	}
	return v, v.validate()
}

func (v ListRootsResult) MarshalJSON() ([]byte, error) {
	if v.Roots == nil {
		v.Roots = []RootSummary{}
	}
	type result ListRootsResult
	return json.Marshal(result(v))
}

func (r *RootSummary) UnmarshalJSON(raw []byte) error {
	o, err := parseObject(raw)
	if err != nil {
		return err
	}
	return o.decode(map[string]any{"root_id": &r.RootID, "updated_at": &r.UpdatedAt}, nil)
}

func (v ListRootsResult) validate() error {
	count := len(v.Roots)
	if count > maxListedRoots || v.Truncated && count != maxListedRoots || v.Partial && count == 0 {
		return errors.New("localipc: invalid list_roots count or flags")
	}
	seen := make(map[string]struct{}, count)
	var previous time.Time
	for i, root := range v.Roots {
		at, err := time.Parse(time.RFC3339Nano, root.UpdatedAt)
		if err != nil || !timePattern.MatchString(root.UpdatedAt) || !hexIDPattern.MatchString(root.RootID) {
			return errors.New("localipc: invalid list_roots identity or timestamp")
		}
		if _, exists := seen[root.RootID]; exists {
			return errors.New("localipc: duplicate list_roots root_id")
		}
		if i > 0 && (at.After(previous) || at.Equal(previous) && root.RootID < v.Roots[i-1].RootID) {
			return errors.New("localipc: unordered list_roots result")
		}
		seen[root.RootID] = struct{}{}
		previous = at
	}
	return nil
}
