package workgroups

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"t10-collab/internal/types"
)

// Gates are what a stage asks of who holds and passes it, beside its holders:
// see docs/workflows.md, "Gates". Every gate is off unless an owner turns it on,
// so an all-agent route runs as it did before them.

const (
	// SkipByAnyone lets whoever holds the stage before skip this one, person or
	// agent, as before gates.
	SkipByAnyone = "anyone"
	// SkipByPeople lets only a person skip this stage.
	SkipByPeople = "people"

	minApprovals = 2
	maxApprovals = 5
	maxCondIn    = 12
	// PriorityField is the item field a way's condition may name besides the
	// stage's own outputs.
	PriorityField = "item.priority"
	outputPrefix  = "output."
)

// ErrBadGates means a stage's gates aren't valid: an agent on a people-only
// stage, a separation from a stage that isn't earlier, approvals on a stage
// that isn't people only or beyond its holders, or a condition on a field the
// stage doesn't have or a value it can't hold.
var ErrBadGates = errors.New("a stage's gates aren't valid")

// ErrBadLead means an agent lead can't lead this work group's workflow: it isn't
// on the work group or doesn't take work from it, or no person who owns the work
// group is named to escalate to, or the autonomy isn't from 1 to 20.
var ErrBadLead = errors.New("an agent lead must be on the work group and take work from it, with a person who owns it to escalate to, and autonomy from 1 to 20")

// Condition is a closed check: the field's value is one of In. The field is
// output.<key>, one of the stage's own choice or yes/no outputs, or
// item.priority.
type Condition struct {
	Field string `json:"field"`
	In    []any  `json:"in"`
}

// Holds reports whether the condition is true for a pass's output and the
// item's priority.
func (c Condition) Holds(output map[string]any, priority string) bool {
	var value any
	switch {
	case c.Field == PriorityField:
		value = priority
	case strings.HasPrefix(c.Field, outputPrefix):
		v, ok := output[strings.TrimPrefix(c.Field, outputPrefix)]
		if !ok {
			return false
		}
		value = v
	default:
		return false
	}
	return slices.ContainsFunc(c.In, func(in any) bool { return sameValue(in, value) })
}

// Key is the output key a condition on the stage's output names, or "".
func (c Condition) Key() string {
	if !strings.HasPrefix(c.Field, outputPrefix) {
		return ""
	}
	return strings.TrimPrefix(c.Field, outputPrefix)
}

// sameValue compares two JSON values by their encoding, so 1 and 1.0 match.
func sameValue(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

var priorities = []any{"low", "normal", "high"}

// allowed is what a condition's field can hold: an output's enum or yes/no, or
// the item's priorities. ok is false for a field a condition can't name.
func allowed(outputs *types.Outputs, field string, withPriority bool) ([]any, bool) {
	if field == PriorityField {
		return priorities, withPriority
	}
	key, found := strings.CutPrefix(field, outputPrefix)
	if !found || outputs.Empty() {
		return nil, false
	}
	f, ok := outputs.Properties[key]
	switch {
	case !ok:
		return nil, false
	case len(f.Enum) > 0:
		return f.Enum, true
	case f.Type == "boolean":
		return []any{true, false}, true
	}
	return nil, false
}

// checkCondition checks a condition against what its field can hold.
func checkCondition(c *Condition, outputs *types.Outputs, withPriority bool) bool {
	c.Field = strings.TrimSpace(c.Field)
	values, ok := allowed(outputs, c.Field, withPriority)
	if !ok || len(c.In) == 0 || len(c.In) > maxCondIn {
		return false
	}
	for _, v := range c.In {
		if !slices.ContainsFunc(values, func(a any) bool { return sameValue(a, v) }) {
			return false
		}
	}
	return true
}

// checkGates checks each stage's gates, once every stage has its ID. agent
// says whether a member is an agent account.
func checkGates(stages []Stage, agent func(string) bool) error {
	at := make(map[string]int, len(stages))
	for i, st := range stages {
		at[st.ID] = i
	}
	for i := range stages {
		st := &stages[i]
		switch st.SkipBy {
		case "":
			st.SkipBy = SkipByAnyone
		case SkipByAnyone, SkipByPeople:
		default:
			return ErrBadGates
		}
		if st.PeopleOnly && slices.ContainsFunc(st.Holders, agent) {
			return ErrBadGates
		}
		var seen []string
		for _, id := range st.NotHeldBy {
			k, ok := at[id]
			if !ok || k >= i || slices.Contains(seen, id) {
				return ErrBadGates
			}
			seen = append(seen, id)
		}
		if st.Approvals != 0 && (st.Approvals < minApprovals || st.Approvals > maxApprovals || !st.PeopleOnly || st.Approvals > len(st.Holders)) {
			return ErrBadGates
		}
		var keys []string
		for j := range st.PassIf {
			c := &st.PassIf[j]
			if !checkCondition(c, st.Outputs, false) || slices.Contains(keys, c.Field) {
				return ErrBadGates
			}
			keys = append(keys, c.Field)
		}
		checked, fallback := 0, 0
		for j := range st.Next {
			way := &st.Next[j]
			if way.If == nil {
				fallback++
				continue
			}
			checked++
			if !checkCondition(way.If, st.Outputs, true) {
				return ErrBadGates
			}
		}
		if checked > 0 && fallback != 1 {
			return ErrBadGates
		}
	}
	return nil
}

// Checked reports whether a stage's ways are chosen by their conditions.
func (s Stage) Checked() bool {
	return slices.ContainsFunc(s.Next, func(w Way) bool { return w.If != nil })
}

// Pick returns the way a pass takes at a stage with checked ways: the first
// whose condition holds, else the one without a condition.
func (s Stage) Pick(output map[string]any, priority string) (Way, bool) {
	var fallback *Way
	for i, w := range s.Next {
		if w.If == nil {
			fallback = &s.Next[i]
			continue
		}
		if w.If.Holds(output, priority) {
			return w, true
		}
	}
	if fallback == nil {
		return Way{}, false
	}
	return *fallback, true
}

// FailedPass returns, for each pass_if a pass's output doesn't meet, the
// values its field must have.
func (s Stage) FailedPass(output map[string]any) map[string][]any {
	failed := map[string][]any{}
	for _, c := range s.PassIf {
		if !c.Holds(output, "") {
			failed[c.Key()] = c.In
		}
	}
	return failed
}
