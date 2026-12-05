package core

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

type utcTime time.Time

func (t utcTime) IsZero() bool { return time.Time(t).IsZero() }

func (t utcTime) MarshalJSON() ([]byte, error) { return time.Time(t).UTC().MarshalJSON() }

func (t *utcTime) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || at.IsZero() || at.UTC().Format(time.RFC3339Nano) != text {
		return errors.New("expected a UTC RFC3339Nano timestamp")
	}
	*t = utcTime(at.UTC())
	return nil
}

type budgetRecord driver.TaskBudget

func (b budgetRecord) MarshalJSON() ([]byte, error) {
	var steps *int
	if b.LimitedSteps {
		steps = &b.Steps
	}
	return json.Marshal(struct {
		Steps    *int          `json:"steps,omitempty"`
		Duration time.Duration `json:"duration_ns"`
		Deadline utcTime       `json:"deadline,omitzero"`
	}{steps, b.Duration, utcTime(b.Deadline)})
}

func (b *budgetRecord) UnmarshalJSON(raw []byte) error {
	var steps *int
	var deadline utcTime
	if err := decodeRecordFields(raw, map[string]any{"duration_ns": &b.Duration},
		map[string]any{"steps": &steps, "deadline": &deadline}); err != nil {
		return err
	}
	if steps != nil {
		b.Steps, b.LimitedSteps = *steps, true
	}
	b.Deadline = time.Time(deadline)
	return nil
}

func (b budgetRecord) available(at time.Time) bool {
	return b.Duration > 0 && (!b.LimitedSteps || b.Steps > 0) &&
		(b.Deadline.IsZero() || b.Deadline.After(at))
}

func (b budgetRecord) within(ceiling budgetRecord) bool {
	return b.Duration <= ceiling.Duration &&
		(!ceiling.LimitedSteps || (b.LimitedSteps && b.Steps <= ceiling.Steps)) &&
		(ceiling.Deadline.IsZero() || (!b.Deadline.IsZero() && !b.Deadline.After(ceiling.Deadline)))
}

func (b budgetRecord) intersect(ceiling budgetRecord) budgetRecord {
	if ceiling.LimitedSteps && (!b.LimitedSteps || ceiling.Steps < b.Steps) {
		b.LimitedSteps, b.Steps = true, ceiling.Steps
	}
	if !ceiling.Deadline.IsZero() && (b.Deadline.IsZero() || ceiling.Deadline.Before(b.Deadline)) {
		b.Deadline = ceiling.Deadline
	}
	b.Duration = min(b.Duration, ceiling.Duration)
	return b
}

func (b budgetRecord) narrow(req driver.BudgetRequest, at time.Time) (budgetRecord, error) {
	next := b
	if req.Steps != nil {
		next.LimitedSteps, next.Steps = true, *req.Steps
	}
	if req.Duration != nil {
		next.Duration = *req.Duration
	}
	if req.Deadline != nil {
		if req.Deadline.IsZero() || req.Deadline.UTC().Year() < 1 || req.Deadline.UTC().Year() > 9999 {
			return budgetRecord{}, driver.TaskBudgetExceeded
		}
		next.Deadline = req.Deadline.UTC()
	}
	if !b.available(at) || !next.available(at) || !next.within(b) {
		return budgetRecord{}, driver.TaskBudgetExceeded
	}
	return next, nil
}
