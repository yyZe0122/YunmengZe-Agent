package core

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	worktreeVersion = 1
	inheritWorktree = "inherit"
	isolateWorktree = "isolated"
)

var (
	objectIDPattern    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	directoryIDPattern = regexp.MustCompile(`^(?:win:[0-9a-f]{8}:[0-9a-f]{8}:[0-9a-f]{8}|unix:(?:0|[1-9a-f][0-9a-f]{0,15}):(?:0|[1-9a-f][0-9a-f]{0,15}))$`)
)

type worktreeBinding struct {
	Key        string `json:"key"`
	RepoRoot   string `json:"repo_root"`
	RepoID     string `json:"repo_id"`
	CommonDir  string `json:"common_dir"`
	CommonID   string `json:"common_id"`
	BaseCommit string `json:"base_commit"`
}

func (b *worktreeBinding) UnmarshalJSON(raw []byte) error {
	return decodeRecordFields(raw, map[string]any{
		"key": &b.Key, "repo_root": &b.RepoRoot, "repo_id": &b.RepoID, "common_dir": &b.CommonDir,
		"common_id": &b.CommonID, "base_commit": &b.BaseCommit,
	}, nil)
}

type worktreeAllocationRecord struct {
	RunID          string `json:"run_id"`
	TaskID         string `json:"task_id"`
	AdmissionSeq   int64  `json:"admission_seq"`
	Key            string `json:"key"`
	OID            string `json:"oid"`
	DirectoryID    string `json:"directory_id"`
	RegistrationID string `json:"registration_id"`
}

func worktreeKey(treeID, taskID string) string { return treeID + "-" + taskID }

func recordedWorktreePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && utf8.ValidString(path) &&
		!strings.ContainsAny(path, "\x00\r\n")
}

func (s *treeState) checkWorktreeAdmission(row taskAdmissionRecord, first taskNode, next driver.Selection) error {
	if s.worktreeVersion == 0 {
		if row.WorktreeMode != "" || row.Worktree != nil {
			return errors.New("worktree binding requires a versioned run")
		}
		return nil
	}
	parentOwner := s.nodes[row.ParentID].worktreeOwner
	if row.WorktreeMode != inheritWorktree && row.WorktreeMode != isolateWorktree {
		return errors.New("missing or invalid committed worktree mode")
	}
	isolated := row.WorktreeMode == isolateWorktree
	if isolated && parentOwner != "" || (isolated || parentOwner != "") &&
		(next.Driver != driver.NativeID || next.Permission&driver.WorktreeForbiddenEffects != 0) {
		return errors.New("invalid committed worktree ancestry or permissions")
	}
	if row.Op == "resume" {
		if row.Worktree != nil || isolated != (first.worktreeOwner == row.TaskID) ||
			(first.worktreeOwner != "" && !s.worktreeReady(row.TaskID)) {
			return errors.New("committed worktree binding changed on resume")
		}
		return nil
	}
	if !isolated {
		if row.Worktree != nil {
			return errors.New("inherited workspace cannot establish a worktree binding")
		}
		return nil
	}
	b := row.Worktree
	if b == nil || next.Permission&driver.FileWrite == 0 || b.Key != worktreeKey(s.view.TreeID, row.TaskID) ||
		!recordedWorktreePath(b.RepoRoot) || !recordedWorktreePath(b.CommonDir) ||
		!directoryIDPattern.MatchString(b.RepoID) || !directoryIDPattern.MatchString(b.CommonID) ||
		b.RepoRoot != s.workspace || b.RepoID != s.workspaceID || b.RepoID == b.CommonID || !objectIDPattern.MatchString(b.BaseCommit) {
		return errors.New("invalid fixed worktree binding")
	}
	return nil
}

func (s *treeState) worktreeReady(id string) bool {
	owner := s.nodes[id].worktreeOwner
	return owner == "" || s.nodes[owner].retained.AdmissionSeq != 0
}

func (s *treeState) checkWorktreeAllocation(row worktreeAllocationRecord) error {
	n, call := s.nodes[row.TaskID], s.calls[row.TaskID]
	b := n.worktree
	if s.worktreeVersion != worktreeVersion || s.active == "" || row.RunID != s.active ||
		row.AdmissionSeq <= 0 || row.AdmissionSeq != call.seq || call.state != queued || call.started ||
		s.cancelledScope(row.TaskID) || n.worktreeOwner != row.TaskID || n.retained.AdmissionSeq != 0 ||
		row.Key != b.Key || row.OID != b.BaseCommit ||
		!directoryIDPattern.MatchString(row.DirectoryID) || !directoryIDPattern.MatchString(row.RegistrationID) {
		return errors.New("allocation does not match a queued, unallocated worktree binding")
	}
	if b.RepoID == b.CommonID || row.DirectoryID == row.RegistrationID ||
		row.DirectoryID == b.RepoID || row.DirectoryID == b.CommonID ||
		row.RegistrationID == b.RepoID || row.RegistrationID == b.CommonID {
		return errors.New("worktree allocation directory roles must have distinct identities")
	}
	// The key derived from tree and task IDs also names the Git registration.
	// Filesystem identities are checked on disk when that key is used again.
	return nil
}
