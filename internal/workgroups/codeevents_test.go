package workgroups

import (
	"errors"
	"slices"
	"testing"
)

func TestCodeEventsSave(t *testing.T) {
	in := delivery(t)
	in.Stages[2].CodeEvents = []string{CodeChecksFailed}
	in.Stages[3].CodeEvents = []string{CodeChecksFailed}
	in.Stages[4].CodeEvents = []string{CodeClosed, CodeMerged}
	if err := in.clean("raj"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(in.Stages[4].CodeEvents, []string{CodeMerged, CodeClosed}) {
		t.Errorf("Approve takes %v, want merged then closed", in.Stages[4].CodeEvents)
	}
	if in.Stages[0].CodeEvents != nil {
		t.Errorf("a stage saved without code_events takes %v", in.Stages[0].CodeEvents)
	}
}

func TestBadCodeEventsAreRefused(t *testing.T) {
	for name, change := range map[string]func(*WorkflowInput){
		// Merged on a stage that owes outputs: Triage requires kind.
		"merged on a stage that owes outputs": func(in *WorkflowInput) { in.Stages[0].CodeEvents = []string{CodeMerged} },
		"merged on a stage with approvals": func(in *WorkflowInput) {
			in.Stages[4].PeopleOnly, in.Stages[4].Approvals, in.Stages[4].CodeEvents = true, 2, []string{CodeMerged}
		},
		"merged on a stage whose holder picks the way": func(in *WorkflowInput) {
			in.Stages[2].Next = []Way{{Stage: "stg_test", When: "code"}, {Stage: "stg_approve", When: "docs"}}
			in.Stages[2].CodeEvents = []string{CodeMerged}
		},
		"checks_failed with nowhere to go back": func(in *WorkflowInput) { in.Stages[1].CodeEvents = []string{CodeChecksFailed} },
		"an unknown event":                      func(in *WorkflowInput) { in.Stages[2].CodeEvents = []string{"checks_passed"} },
		"an event twice":                        func(in *WorkflowInput) { in.Stages[2].CodeEvents = []string{CodeClosed, CodeClosed} },
	} {
		t.Run(name, func(t *testing.T) {
			in := delivery(t)
			change(&in)
			if err := in.clean("raj"); !errors.Is(err, ErrBadCodeEvents) {
				t.Fatalf("got %v, want ErrBadCodeEvents", err)
			}
		})
	}
}

func TestMergedAtACheckedSplit(t *testing.T) {
	in := delivery(t)
	in.Stages[2].Next = []Way{{Stage: "stg_test", If: &Condition{Field: PriorityField, In: []any{"high"}}}, {Stage: "stg_approve"}}
	in.Stages[2].CodeEvents = []string{CodeMerged}
	if err := in.clean("raj"); err != nil {
		t.Fatal(err)
	}
}
