package driver

import (
	"errors"
	"testing"
)

func TestAdmissionIntersectsPermissionsAndEnforcesCeiling(t *testing.T) {
	caps := Capabilities{Modes: []Mode{Agent, Plan}, Effects: AllEffects, StrictPlan: true, NativeResume: true}
	for _, tc := range []struct {
		name string
		mode Mode
		role string
		args Admission
		want Mode
		mask Permission
		err  error
	}{
		{"plan root keeps task", Plan, RoleGeneral, Admission{Ancestor: AllEffects, Requested: AllEffects}, Plan, Task, nil},
		{"explore always narrows", Agent, RoleExplore, Admission{Ancestor: AllEffects, Requested: AllEffects, ExplicitMode: true}, Plan, Task, nil},
		{"read-only ancestor", Agent, RoleGeneral, Admission{Ancestor: Task, Requested: MutatingEffects}, Plan, 0, nil},
		{"explicit restricted node escalation", Agent, RoleGeneral, Admission{Ancestor: AllEffects, Requested: MutatingEffects, NodeLimit: new(Permission(0)), ExplicitMode: true, Resume: true}, "", 0, PermissionEscalation},
		{"implicit restricted node continues", Agent, RoleGeneral, Admission{Ancestor: AllEffects, Requested: MutatingEffects, NodeLimit: new(Permission(0)), Resume: true}, Plan, 0, nil},
		{"subset of writable ancestor", Agent, RoleGeneral, Admission{Ancestor: FileWrite | MCP, Requested: FileWrite | Shell}, Agent, FileWrite, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := (Selection{RequestedMode: tc.mode, Role: tc.role}).Admit(caps, tc.args)
			if !errors.Is(err, tc.err) || selected.Mode != tc.want || selected.Permission != tc.mask {
				t.Fatalf("Admit = %+v, %v; want %s, %d, %v", selected, err, tc.want, tc.mask, tc.err)
			}
		})
	}
}
