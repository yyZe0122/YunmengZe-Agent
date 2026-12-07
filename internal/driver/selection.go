package driver

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	NativeID    = "native"
	RoleGeneral = "general"
	RoleExplore = "explore"
	RoleWeb     = "web"
)

var rolePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func ValidRole(role string) bool { return rolePattern.MatchString(role) }

func BuiltinRole(role string) bool {
	return role == RoleGeneral || role == RoleExplore || role == RoleWeb
}

func SplitModelRef(ref string) (provider, model string, ok bool) {
	provider, model, ok = strings.Cut(ref, "/")
	ok = ok && SelectionValue(provider) && SelectionValue(model)
	return
}

func SelectionValue(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && utf8.ValidString(value)
}

type Mode string

const (
	Agent Mode = "agent"
	Plan  Mode = "plan"
)

func (m Mode) Valid() bool { return m == Agent || m == Plan }

// Permission contains the tool effects available to a turn. The zero value
// denies all four effects while still allowing tools that need none of them.
type Permission uint8

const (
	FileWrite Permission = 1 << iota
	Shell
	MCP
	Task

	MutatingEffects = FileWrite | Shell | MCP
	AllEffects      = MutatingEffects | Task
)

type Capabilities struct {
	Modes               []Mode
	Effects             Permission
	StrictPlan          bool
	NeedsApprovalBridge bool
	HostTasks           bool
	NativeResume        bool
	SupportsHandoff     bool
}

// Selection is the non-sensitive binding recorded for a committed turn.
type Selection struct {
	Driver        string     `json:"driver"`
	Provider      string     `json:"provider"`
	Model         string     `json:"model"`
	Role          string     `json:"role"`
	RequestedMode Mode       `json:"requested_mode"`
	Mode          Mode       `json:"effective_mode"`
	Permission    Permission `json:"effective_permission"`
	BackendRef    string     `json:"backend_ref"`
}

type SelectionError string

func (e SelectionError) Error() string { return string(e) }

const (
	InvalidSelection      SelectionError = "invalid_selection"
	UnknownDriver         SelectionError = "unknown_driver"
	UnknownProvider       SelectionError = "unknown_provider"
	UnknownModel          SelectionError = "unknown_model"
	UnknownRole           SelectionError = "unknown_role"
	ModelUnavailable      SelectionError = "model_unavailable"
	BindingMismatch       SelectionError = "binding_mismatch"
	PermissionEscalation  SelectionError = "permission_escalation"
	StrictPlanUnsupported SelectionError = "strict_plan_unsupported"
	PermissionUnsupported SelectionError = "permission_unsupported"
	ApprovalUnavailable   SelectionError = "approval_unavailable"
	ResumeUnsupported     SelectionError = "resume_unsupported"
)

type Admission struct {
	Ancestor       Permission
	Requested      Permission
	NodeLimit      *Permission
	ExplicitMode   bool
	Resume         bool
	ApprovalBridge bool
}

// Admit applies the same mode and permission rules to a root or a leaf.
func (s Selection) Admit(c Capabilities, a Admission) (Selection, error) {
	if !s.RequestedMode.Valid() {
		return Selection{}, InvalidSelection
	}
	ancestor := a.Ancestor
	wanted := a.Requested
	if s.RequestedMode == Plan || s.Role == RoleExplore {
		wanted &^= MutatingEffects
	}
	if a.NodeLimit != nil {
		ancestor &= *a.NodeLimit
		if a.ExplicitMode && wanted&^ancestor != 0 {
			return Selection{}, PermissionEscalation
		}
	}
	s.Mode = s.RequestedMode
	if s.Role == RoleExplore || ancestor&MutatingEffects == 0 {
		s.Mode = Plan
	}
	s.Permission = ancestor & wanted & c.Effects
	if s.Mode == Plan && (!c.StrictPlan || !slices.Contains(c.Modes, Plan)) {
		return Selection{}, StrictPlanUnsupported
	}
	if s.Permission != ancestor&wanted || !slices.Contains(c.Modes, s.Mode) {
		return Selection{}, PermissionUnsupported
	}
	if c.NeedsApprovalBridge && !a.ApprovalBridge {
		return Selection{}, ApprovalUnavailable
	}
	if a.Resume && !c.NativeResume {
		return Selection{}, ResumeUnsupported
	}
	return s, nil
}
