package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

type modelSelector struct {
	id, current string
}

var (
	errModelOptions = fmt.Errorf("%w: ACP model selection is missing or invalid", driver.ModelUnavailable)
	errModelSet     = fmt.Errorf("%w: ACP model selection was not confirmed", driver.ModelUnavailable)
	errModelDrift   = fmt.Errorf("%w: ACP model selection changed", driver.ModelUnavailable)
)

func configOptions(raw json.RawMessage) json.RawMessage {
	fields, _ := decodeObject(raw)
	return fields["configOptions"]
}

func readModel(raw json.RawMessage, target string) (modelSelector, error) {
	var items []json.RawMessage
	if !hasToken(raw, '[') || json.Unmarshal(raw, &items) != nil {
		return modelSelector{}, errModelOptions
	}
	ids := make(map[string]bool, len(items))
	var model modelSelector
	for _, item := range items {
		fields, ok := capabilityObject(item)
		id, validID := readString(fields["id"])
		kind, validKind := readString(fields["type"])
		category, validCategory := readString(fields["category"])
		_, named := readString(fields["name"])
		if !ok || !validID || id == "" || ids[id] || !validKind || kind == "" || !named ||
			(!validCategory && !absentOrNull(fields["category"])) || !optionalString(fields["description"]) {
			return modelSelector{}, errModelOptions
		}
		ids[id] = true
		if kind != "select" {
			if kind == "boolean" && (string(fields["currentValue"]) != "true" && string(fields["currentValue"]) != "false") {
				return modelSelector{}, errModelOptions
			}
			continue
		}
		values, valid := selectValues(fields["options"])
		current, hasCurrent := readString(fields["currentValue"])
		if !valid || !hasCurrent || !values[current] {
			return modelSelector{}, errModelOptions
		}
		if category == "model" {
			if model.id != "" || !values[target] {
				return modelSelector{}, errModelOptions
			}
			model = modelSelector{id: id, current: current}
		}
	}
	if model.id == "" {
		return modelSelector{}, errModelOptions
	}
	return model, nil
}

func selectValues(raw json.RawMessage) (map[string]bool, bool) {
	var items []json.RawMessage
	if !hasToken(raw, '[') || json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil, false
	}
	values, groups := make(map[string]bool), make(map[string]bool)
	var grouped bool
	for i, item := range items {
		fields, ok := capabilityObject(item)
		if !ok {
			return nil, false
		}
		isGroup := fields["group"] != nil || fields["options"] != nil
		if i == 0 {
			grouped = isGroup
		}
		if isGroup != grouped {
			return nil, false
		}
		if !grouped {
			if !addSelectValue(fields, values) {
				return nil, false
			}
			continue
		}
		id, hasID := readString(fields["group"])
		_, named := readString(fields["name"])
		var members []json.RawMessage
		if !hasID || id == "" || groups[id] || !named || fields["value"] != nil ||
			!hasToken(fields["options"], '[') || json.Unmarshal(fields["options"], &members) != nil {
			return nil, false
		}
		groups[id] = true
		for _, raw := range members {
			member, ok := capabilityObject(raw)
			if !ok || !addSelectValue(member, values) {
				return nil, false
			}
		}
	}
	return values, true
}

func addSelectValue(fields map[string]json.RawMessage, values map[string]bool) bool {
	value, valid := readString(fields["value"])
	_, named := readString(fields["name"])
	if !valid || !named || values[value] || fields["group"] != nil || fields["options"] != nil ||
		!optionalString(fields["description"]) {
		return false
	}
	values[value] = true
	return true
}

func absentOrNull(raw json.RawMessage) bool { return raw == nil || string(raw) == "null" }

func optionalString(raw json.RawMessage) bool { return absentOrNull(raw) || hasToken(raw, '"') }

func (h *Handle) confirmModel(ctx context.Context) error {
	if h.model.current == h.modelID {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, startupWait)
	defer cancel()
	raw, err := h.transport.call(ctx, "session/set_config_option", map[string]string{
		"sessionId": h.ref, "configId": h.model.id, "value": h.modelID,
	}, func(m rpcMessage) error {
		_, err := checkUpdateSession(m, h.ref)
		return err
	})
	if err != nil {
		return errors.Join(errModelSet, err)
	}
	model, err := readModel(configOptions(raw), h.modelID)
	if err != nil || model.id != h.model.id || model.current != h.modelID {
		return errModelSet
	}
	h.model = model
	return nil
}

func (h *Handle) checkModelUpdate(update map[string]json.RawMessage) error {
	kind, _ := readString(update["sessionUpdate"])
	if kind != "config_option_update" || h.modelErr != nil || h.model.current != h.modelID {
		return nil
	}
	model, err := readModel(update["configOptions"], h.modelID)
	if err != nil || model.id != h.model.id || model.current != h.modelID {
		return errModelDrift
	}
	h.model = model
	return nil
}
