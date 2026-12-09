package core

import (
	"errors"
	"slices"
	"strconv"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	interactionVersion   = 1
	interactionRequested = "interaction.requested"
	interactionAnswered  = "interaction.answered"
	maxQuestionOptions   = 12
)

type interactionRecord struct {
	RunID   string                  `json:"run_id"`
	TaskID  string                  `json:"task_id"`
	Kind    string                  `json:"kind"`
	ID      string                  `json:"id"`
	Lineage []localipc.LineageEntry `json:"lineage"`
}

func (r *interactionRecord) fields() map[string]any {
	return map[string]any{
		"run_id": &r.RunID, "task_id": &r.TaskID, "kind": &r.Kind, "id": &r.ID, "lineage": &r.Lineage,
	}
}

func (r interactionRecord) pending() localipc.Pending {
	return localipc.Pending{TaskID: r.TaskID, Kind: r.Kind, ID: r.ID}
}

type interactionRequestRecord struct {
	interactionRecord
	Effects     *driver.Permission `json:"effects,omitempty"`
	OptionCount *int               `json:"option_count,omitempty"`
	Multiple    *bool              `json:"multiple,omitempty"`
}

type interactionAnswerRecord struct {
	interactionRecord
	Decision *driver.ApprovalDecision `json:"decision,omitempty"`
}

// interactionPath verifies the current invocation and the waiting batch that
// owns each edge, then derives the lineage and effect ceiling from admissions.
func (s *treeState) interactionPath(ref driver.ParentRef) ([]localipc.LineageEntry, driver.Permission, error) {
	if ref.TreeID != s.view.TreeID || ref.RunID != s.active || s.active == "" || ref.Seq <= 0 ||
		s.interactionVersion != interactionVersion || s.cancelledScope(ref.TaskID) || !s.handoffReady() {
		return nil, 0, driver.TaskParentMismatch
	}
	driverID := s.calls[ref.TaskID].selection.Driver
	if (driverID == claude.ID || driverID == acp.ID) && !s.rulesReady(ref.TaskID) {
		return nil, 0, driver.TaskParentMismatch
	}
	effects := driver.AllEffects
	var lineage []localipc.LineageEntry
	var childSeq int64
	for id, seq := ref.TaskID, ref.Seq; ; {
		node, exists := s.nodes[id]
		call := s.calls[id]
		if !exists || call.seq != seq || !liveTaskState(call.state) ||
			(childSeq != 0 && (call.state != waiting || !slices.Contains(call.children, childSeq))) {
			return nil, 0, driver.TaskParentMismatch
		}
		lineage = append(lineage, localipc.LineageEntry{TaskID: id, AdmissionSeq: seq})
		effects &= call.selection.Permission
		if node.worktreeOwner != "" {
			effects &^= driver.WorktreeForbiddenEffects
		}
		if id == ref.TreeID {
			break
		}
		childSeq, id, seq = seq, node.parent, call.parentSeq
	}
	slices.Reverse(lineage)
	return lineage, effects, nil
}

func (s *treeState) checkInteractionRecord(row interactionRecord) (driver.Permission, error) {
	ref := driver.ParentRef{TreeID: s.view.TreeID, RunID: row.RunID, TaskID: row.TaskID, Seq: s.calls[row.TaskID].seq}
	lineage, effects, err := s.interactionPath(ref)
	if err != nil || !slices.Equal(lineage, row.Lineage) {
		return 0, errors.New("interaction lineage does not match the active invocation")
	}
	return effects, nil
}

func (s *treeState) projectInteractionRequest(view localipc.TreeView, row interactionRequestRecord) (localipc.TreeView, error) {
	var bad localipc.TreeView
	effects, err := s.checkInteractionRecord(row.interactionRecord)
	if err != nil {
		return bad, err
	}
	call := s.calls[row.TaskID]
	if row.ID != strconv.FormatInt(view.Seq, 10) || call.state != running || call.interaction.ID != "" {
		return bad, errors.New("interaction request requires a running invocation and its commit sequence")
	}
	switch row.Kind {
	case localipc.ApprovalKind:
		if row.Effects == nil || *row.Effects&^effects != 0 || row.OptionCount != nil || row.Multiple != nil {
			return bad, errors.New("invalid committed approval request")
		}
	case localipc.QuestionKind:
		if call.selection.Driver == acp.ID || row.Effects != nil || row.OptionCount == nil || *row.OptionCount < 0 ||
			*row.OptionCount > maxQuestionOptions || row.Multiple == nil {
			return bad, errors.New("invalid committed question request")
		}
	default:
		return bad, errors.New("invalid committed interaction kind")
	}
	view.Pending = append(slices.Clone(view.Pending), row.pending())
	view.TreeState = setNode(view.TreeState, localipc.TreeNode{
		TaskID: row.TaskID, ParentTaskID: s.nodes[row.TaskID].parent, State: waiting,
	})
	return view, nil
}

func (s *treeState) projectInteractionAnswer(view localipc.TreeView, row interactionAnswerRecord) (localipc.TreeView, error) {
	var bad localipc.TreeView
	if _, err := s.checkInteractionRecord(row.interactionRecord); err != nil {
		return bad, err
	}
	call := s.calls[row.TaskID]
	if call.state != waiting || len(call.children) != 0 || call.interaction != row.pending() || row.ID == "" {
		return bad, errors.New("interaction answer does not identify a pending request")
	}
	switch row.Kind {
	case localipc.ApprovalKind:
		if row.Decision == nil || !validDecision(*row.Decision) {
			return bad, errors.New("invalid committed approval decision")
		}
	case localipc.QuestionKind:
		if row.Decision != nil {
			return bad, errors.New("unexpected approval decision for a question")
		}
	default:
		return bad, errors.New("invalid committed interaction kind")
	}
	view.Pending = removePending(view.Pending, func(p localipc.Pending) bool { return p == row.pending() })
	view.TreeState = setNode(view.TreeState, localipc.TreeNode{
		TaskID: row.TaskID, ParentTaskID: s.nodes[row.TaskID].parent, State: queued,
	})
	return view, nil
}

func (s *treeState) inTaskScope(task, ancestor string) bool {
	for ; task != ""; task = s.nodes[task].parent {
		if task == ancestor {
			return true
		}
	}
	return false
}

func removePending(items []localipc.Pending, match func(localipc.Pending) bool) []localipc.Pending {
	items = slices.DeleteFunc(slices.Clone(items), match)
	if len(items) == 0 {
		return nil
	}
	return items
}
