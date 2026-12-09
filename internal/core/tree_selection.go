package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

// A zero record means selection was absent. A present object must supply
// every field, including a permission mask whose valid value can be zero.
type selectionRecord driver.Selection

func (s *selectionRecord) UnmarshalJSON(raw []byte) error {
	var ref json.RawMessage
	if err := decodeRecordFields(raw, map[string]any{
		"driver": &s.Driver, "provider": &s.Provider, "model": &s.Model, "role": &s.Role,
		"requested_mode": &s.RequestedMode, "effective_mode": &s.Mode,
		"effective_permission": &s.Permission, "backend_ref": &ref,
	}, nil); err != nil {
		return err
	}
	if err := json.Unmarshal(ref, &s.BackendRef); err != nil {
		return err
	}
	if s.Driver == acp.ID && !losslessACPRef(ref, s.BackendRef) {
		return errors.New("invalid Unicode in committed ACP reference")
	}
	return validateRecordedSelection(driver.Selection(*s))
}

func decodeRecordFields(raw []byte, required, optional map[string]any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return errors.New("expected a Core record object")
	}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key := token.(string)
		field, ok := required[key]
		if !ok {
			field, ok = optional[key]
		}
		if !ok {
			return fmt.Errorf("unexpected or repeated Core record field %q", key)
		}
		delete(required, key)
		delete(optional, key)
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return err
		}
		if bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("null Core record field %q", key)
		}
		if err := json.Unmarshal(value, field); err != nil {
			return fmt.Errorf("Core record field %q: %w", key, err)
		}
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("unexpected data after Core record")
	}
	if len(required) != 0 {
		return errors.New("missing required Core record fields")
	}
	return nil
}

func validateRecordedSelection(s driver.Selection) error {
	provider, _, ok := driver.SplitModelRef(s.Model)
	validRef := driver.SelectionValue(s.BackendRef)
	if s.Driver == acp.ID {
		validRef = acp.ValidSessionID(s.BackendRef)
	}
	if !ok || provider != s.Provider || !driver.SelectionValue(s.Driver) ||
		!driver.ValidRole(s.Role) || (!validRef && !(isOfficialDriver(s.Driver) && s.BackendRef == "")) ||
		!s.RequestedMode.Valid() || !s.Mode.Valid() || s.Permission&^driver.AllEffects != 0 {
		return errors.New("invalid committed selection")
	}
	if ((s.Role == driver.RoleExplore || s.RequestedMode == driver.Plan) && s.Mode != driver.Plan) ||
		(s.Mode == driver.Plan && s.Permission&driver.MutatingEffects != 0) {
		return errors.New("invalid committed mode and permissions")
	}
	return nil
}

func (s *treeState) checkRootSelection(row startRecord, drivers map[string]registeredDriver) error {
	next := driver.Selection(row.Selection)
	previous := s.selection
	if next == (driver.Selection{}) {
		if previous.Driver != "" || row.Handoff != nil {
			return errors.New("committed root selection disappeared")
		}
		return nil // Older Core records predate selection.
	}
	if err := validateRecordedSelection(next); err != nil {
		return err
	}
	if !validBackendReference(next) || next.Role == driver.RoleWeb || (next.Mode != next.RequestedMode && next.Role != driver.RoleExplore) ||
		(next.Driver == driver.NativeID && previous.Driver == "" && next.BackendRef != s.view.TreeID) ||
		(s.workspace != "" && previous.Driver == "" && next.Driver != driver.NativeID) {
		return errors.New("invalid committed root binding")
	}
	if isOfficialDriver(next.Driver) && checkOfficialSelection(next) != nil {
		return errors.New("invalid committed official root permissions")
	}
	if limit := s.rootPermissionLimit(); limit != nil && next.Permission&^*limit != 0 {
		return errors.New("committed explore root exceeded its permission ceiling")
	}
	if row.Handoff != nil {
		return s.checkHandoffStart(row, next, drivers)
	}
	if previous.Driver != "" && (identityOf(previous) != identityOf(next) || previous.Role != next.Role ||
		(previous.Driver != driver.NativeID && previous.Model != next.Model)) {
		return errors.New("committed root binding changed")
	}
	if isOfficialDriver(next.Driver) && previous.Driver != "" && next.Permission != s.rootBackends[identityOf(next)].permission {
		return fmt.Errorf("committed %s root changed its registered tool permissions", officialName(next.Driver))
	}
	return nil
}

func (s *treeState) checkTaskOutput(row outputRecord) error {
	if s.schedulerVersion != 0 {
		return s.checkScheduledOutput(row)
	}
	if row.Event.State != "" {
		return errors.New("unexpected terminal state in legacy task output")
	}
	if s.limits == (treeLimits{}) {
		if row.AdmissionSeq != nil {
			return errors.New("unexpected admission reference in legacy task output")
		}
		if s.selection.Driver == driver.NativeID && s.nativeTaskStart(row.Event) && !idPattern.MatchString(row.Event.TaskID) {
			return errors.New("invalid legacy native task ID")
		}
		return s.checkLegacyTaskSelection(row)
	}
	event := row.Event
	call := s.calls[event.TaskID]
	if event.Type == "task_start" {
		node := s.nodes[event.TaskID]
		if node.source != nativeTask || event.TaskID == s.view.TreeID || call.state != admitted ||
			row.AdmissionSeq == nil || *row.AdmissionSeq != call.seq ||
			driver.Selection(row.Selection) != call.selection || event.Text != call.selection.Role {
			return errors.New("native task start does not match an active admission")
		}
		return nil
	}
	if row.AdmissionSeq != nil || row.Selection != (selectionRecord{}) {
		return errors.New("unexpected task output binding")
	}
	if event.TaskID == "" || event.TaskID == s.view.TreeID {
		if event.Type == "task_end" {
			return errors.New("task end cannot identify the root")
		}
		return nil
	}
	if call.state != running {
		return errors.New("driver output requires a running child")
	}
	return nil
}

func (s *treeState) checkLegacyTaskSelection(row outputRecord) error {
	selection := driver.Selection(row.Selection)
	parent := s.selection
	if selection == (driver.Selection{}) {
		if parent.Driver != driver.NativeID {
			return nil
		}
		if row.Event.Type == "task_start" {
			return errors.New("missing committed native task selection")
		}
		if id := row.Event.TaskID; id != "" && id != s.view.TreeID {
			if parent.Permission&driver.Task == 0 {
				return errors.New("committed native task event without parent task permission")
			}
			if !slices.ContainsFunc(s.view.TreeState[1:], func(node localipc.TreeNode) bool { return node.TaskID == id }) {
				return errors.New("committed native task event without a task start in this run")
			}
		}
		return nil
	}
	if err := validateRecordedSelection(selection); err != nil {
		return err
	}
	id := row.Event.TaskID
	if row.Event.Type != "task_start" || parent.Driver != driver.NativeID || selection.Driver != driver.NativeID ||
		!idPattern.MatchString(id) || id == s.view.TreeID || selection.BackendRef != id || selection.Role != row.Event.Text ||
		parent.Permission&driver.Task == 0 || selection.Permission&driver.Task != 0 || selection.Permission&^parent.Permission != 0 ||
		selection.RequestedMode != parent.Mode {
		return errors.New("invalid committed native task binding or permissions")
	}
	if first := s.nodes[id].selection; first.Driver != "" && (selection.Role != first.Role || selection.Model != first.Model ||
		selection.Permission&^first.Permission != 0 || (first.Mode == driver.Plan && selection.Mode != driver.Plan)) {
		return errors.New("committed task binding changed or exceeded its permission ceiling")
	}
	return nil
}
