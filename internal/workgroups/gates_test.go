package workgroups

import (
	"encoding/json"
	"errors"
	"testing"

	"t10-collab/internal/types"
)

// delivery is Triage, Build, Review, Test and Approve, held by people and
// agents, with the outputs the gates name.
func delivery(t *testing.T) WorkflowInput {
	t.Helper()
	outputs := func(raw string) *types.Outputs {
		var o types.Outputs
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			t.Fatal(err)
		}
		return &o
	}
	return WorkflowInput{Stages: []Stage{
		{ID: "stg_triage", Name: "Triage", Holders: []string{"raj"},
			Outputs: outputs(`{"type":"object","properties":{"kind":{"type":"string","enum":["bug","feature"]}},"required":["kind"]}`)},
		{ID: "stg_build", Name: "Build", Holders: []string{"acc_builder", "ada"},
			Outputs: outputs(`{"type":"object","properties":{"tests":{"type":"string","enum":["passed","failed"]},"notes":{"type":"string"},"green":{"type":"boolean"}},"required":["tests"]}`)},
		{ID: "stg_review", Name: "Review", Holders: []string{"acc_reviewer"}, OnChanges: "stg_build"},
		{ID: "stg_test", Name: "Test", Holders: []string{"acc_tester"}, OnChanges: "stg_build", SkipWhen: "only docs changed"},
		{ID: "stg_approve", Name: "Approve", Holders: []string{"raj", "mei", "lin"}, OnChanges: "stg_build"},
	}}
}

func TestGatesSave(t *testing.T) {
	in := delivery(t)
	in.Stages[1].PassIf = []Condition{{Field: "output.tests", In: []any{"passed"}}, {Field: "output.green", In: []any{true}}}
	in.Stages[2].NotHeldBy = []string{"stg_build"}
	in.Stages[3].SkipBy = SkipByPeople
	in.Stages[4].PeopleOnly, in.Stages[4].NotHeldBy, in.Stages[4].Approvals = true, []string{"stg_build"}, 2
	if err := in.clean("raj"); err != nil {
		t.Fatal(err)
	}
	if in.Stages[0].SkipBy != SkipByAnyone {
		t.Errorf("a stage without skip_by reads %q, want anyone", in.Stages[0].SkipBy)
	}
}

func TestAWorkflowWithoutGatesReadsAnyone(t *testing.T) {
	var st Stage
	if err := json.Unmarshal([]byte(`{"id":"stg_a","name":"A","holders":["raj"]}`), &st); err != nil {
		t.Fatal(err)
	}
	st.fill()
	if st.SkipBy != SkipByAnyone || st.PeopleOnly || st.Approvals != 0 || len(st.NotHeldBy) != 0 || len(st.PassIf) != 0 {
		t.Errorf("stage read as %+v, want no gates and skip_by anyone", st)
	}
}

func TestBadGatesAreRefused(t *testing.T) {
	for name, change := range map[string]func(*WorkflowInput){
		"an agent on a people-only stage": func(in *WorkflowInput) { in.Stages[1].PeopleOnly = true },
		"separated from itself":           func(in *WorkflowInput) { in.Stages[2].NotHeldBy = []string{"stg_review"} },
		"separated from a later stage":    func(in *WorkflowInput) { in.Stages[2].NotHeldBy = []string{"stg_test"} },
		"separated from no stage":         func(in *WorkflowInput) { in.Stages[2].NotHeldBy = []string{"stg_gone"} },
		"approvals without people only":   func(in *WorkflowInput) { in.Stages[4].Approvals = 2 },
		"two approvals with one holder": func(in *WorkflowInput) {
			in.Stages[0].PeopleOnly, in.Stages[0].Approvals = true, 2
		},
		"one approval": func(in *WorkflowInput) { in.Stages[4].PeopleOnly, in.Stages[4].Approvals = true, 1 },
		"six approvals": func(in *WorkflowInput) {
			in.Stages[4].PeopleOnly, in.Stages[4].Approvals = true, 6
		},
		"pass_if on a free text output": func(in *WorkflowInput) {
			in.Stages[1].PassIf = []Condition{{Field: "output.notes", In: []any{"ok"}}}
		},
		"pass_if on an output the stage hasn't": func(in *WorkflowInput) {
			in.Stages[1].PassIf = []Condition{{Field: "output.kind", In: []any{"bug"}}}
		},
		"pass_if with a value the field can't hold": func(in *WorkflowInput) {
			in.Stages[1].PassIf = []Condition{{Field: "output.tests", In: []any{"green"}}}
		},
		"pass_if on priority": func(in *WorkflowInput) {
			in.Stages[1].PassIf = []Condition{{Field: "item.priority", In: []any{"high"}}}
		},
		"pass_if with no values": func(in *WorkflowInput) {
			in.Stages[1].PassIf = []Condition{{Field: "output.tests"}}
		},
		"an unknown skip_by": func(in *WorkflowInput) { in.Stages[3].SkipBy = "agents" },
		"checked ways without a fallback": func(in *WorkflowInput) {
			in.Stages[0].Next = []Way{
				{Stage: "stg_build", If: &Condition{Field: "output.kind", In: []any{"bug"}}},
				{Stage: "stg_review", If: &Condition{Field: "output.kind", In: []any{"feature"}}},
			}
		},
		"checked ways with two fallbacks": func(in *WorkflowInput) {
			in.Stages[0].Next = []Way{
				{Stage: "stg_build", If: &Condition{Field: "output.kind", In: []any{"bug"}}},
				{Stage: "stg_review", When: "a"}, {Stage: "stg_test", When: "b"},
			}
		},
	} {
		in := delivery(t)
		change(&in)
		if err := in.clean("raj"); !errors.Is(err, ErrBadGates) {
			t.Errorf("%s: err = %v, want ErrBadGates", name, err)
		}
	}
}

func TestCheckedWaysNeedNoWhen(t *testing.T) {
	in := delivery(t)
	in.Stages[0].Next = []Way{
		{Stage: "stg_review", If: &Condition{Field: "item.priority", In: []any{"high"}}},
		{Stage: "stg_build"},
	}
	in.Stages[1].Next = []Way{{Stage: "stg_review"}}
	if err := in.clean("raj"); err != nil {
		t.Fatal(err)
	}
}

func TestPickTakesTheFirstThatHolds(t *testing.T) {
	st := Stage{Next: []Way{
		{Stage: "stg_hotfix", If: &Condition{Field: "item.priority", In: []any{"high"}}},
		{Stage: "stg_fix", If: &Condition{Field: "output.kind", In: []any{"bug"}}},
		{Stage: "stg_design", When: "otherwise"},
	}}
	for _, c := range []struct {
		priority, kind, want string
	}{
		{"high", "bug", "stg_hotfix"},
		{"normal", "bug", "stg_fix"},
		{"normal", "feature", "stg_design"},
		{"high", "feature", "stg_hotfix"},
	} {
		got, ok := st.Pick(map[string]any{"kind": c.kind}, c.priority)
		if !ok || got.Stage != c.want {
			t.Errorf("%s %s: picked %q, want %q", c.priority, c.kind, got.Stage, c.want)
		}
	}
}

func TestFailedPassNamesTheFields(t *testing.T) {
	st := Stage{PassIf: []Condition{{Field: "output.tests", In: []any{"passed"}}, {Field: "output.green", In: []any{true}}}}
	failed := st.FailedPass(map[string]any{"tests": "failed", "green": true})
	if len(failed) != 1 || failed["tests"] == nil {
		t.Errorf("failed = %v, want tests", failed)
	}
	if got := st.FailedPass(map[string]any{"tests": "passed", "green": true}); len(got) != 0 {
		t.Errorf("a pass that meets pass_if failed %v", got)
	}
	if got := st.FailedPass(map[string]any{"tests": "passed"}); got["green"] == nil {
		t.Errorf("a missing value should fail pass_if, got %v", got)
	}
}

func TestCleanChecksAnAgentLead(t *testing.T) {
	route := func() []Stage { return []Stage{{Name: "Build", Holders: []string{"acc_build"}}} }
	for name, in := range map[string]WorkflowInput{
		"no one to escalate to":   {Stages: route(), Lead: "acc_coord"},
		"an agent to escalate to": {Stages: route(), Lead: "acc_coord", EscalateTo: "acc_build"},
		"too much autonomy":       {Stages: route(), Lead: "acc_coord", EscalateTo: "raj", Autonomy: 21},
		"no autonomy":             {Stages: route(), Lead: "acc_coord", EscalateTo: "raj", Autonomy: -1},
	} {
		if err := in.clean("raj"); !errors.Is(err, ErrBadLead) {
			t.Errorf("%s: err = %v, want ErrBadLead", name, err)
		}
	}
	in := WorkflowInput{Stages: route(), Lead: "acc_coord", EscalateTo: "raj"}
	if err := in.clean("raj"); err != nil || in.Autonomy != 5 {
		t.Errorf("default autonomy: %v %d", err, in.Autonomy)
	}
	person := WorkflowInput{Stages: route(), Lead: "raj", EscalateTo: "mei", Autonomy: 9}
	if err := person.clean("raj"); err != nil || person.EscalateTo != "" || person.Autonomy != 5 {
		t.Errorf("a person lead keeps %q %d: %v", person.EscalateTo, person.Autonomy, err)
	}
}
