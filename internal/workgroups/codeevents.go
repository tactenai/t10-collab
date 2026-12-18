package workgroups

import (
	"errors"
	"slices"
)

// Code events are what a stage takes from its work group's code host: see
// docs/code-host.md. Each has a fixed effect, so an owner only chooses which
// stages listen.
const (
	// CodeMerged is a pull request merged: the stage passes, with no output.
	CodeMerged = "merged"
	// CodeChecksFailed is a check on the pull request's latest commit that
	// failed or timed out: the stage sends the item back, with the check named.
	CodeChecksFailed = "checks_failed"
	// CodeClosed is a pull request closed without merging: the item goes to
	// the lead, off the workflow.
	CodeClosed = "closed"
)

// CodeEvents are the code events a stage may take, in the order they show.
var CodeEvents = []string{CodeMerged, CodeChecksFailed, CodeClosed}

// ErrBadCodeEvents means a stage takes a code event it couldn't act on: an
// event collab doesn't know or named twice, merged on a stage that owes
// required outputs, needs approvals, has pass_if, or whose ways the holder
// picks, or checks_failed on a stage with no stage to send changes back to.
var ErrBadCodeEvents = errors.New("a stage's code events aren't valid: merged needs a stage that owes no required outputs, has no approvals or pass_if and whose ways are checked, and checks_failed needs a stage to send changes back to")

// Takes reports whether the stage takes a code event.
func (s Stage) Takes(event string) bool { return slices.Contains(s.CodeEvents, event) }

// checkCodeEvents checks each stage's code events, so a move a code event
// makes can always happen: a merged pass carries no output and no approver,
// and a failed check needs somewhere to go back to.
func checkCodeEvents(stages []Stage) error {
	for i := range stages {
		st := &stages[i]
		var seen []string
		for _, ev := range st.CodeEvents {
			if !slices.Contains(CodeEvents, ev) || slices.Contains(seen, ev) {
				return ErrBadCodeEvents
			}
			seen = append(seen, ev)
		}
		// Kept in a fixed order, so a save compares as unchanged.
		slices.SortFunc(seen, func(a, b string) int { return slices.Index(CodeEvents, a) - slices.Index(CodeEvents, b) })
		st.CodeEvents = seen
		if len(st.CodeEvents) == 0 {
			st.CodeEvents = nil
		}
		if st.Takes(CodeMerged) {
			if (st.Outputs != nil && len(st.Outputs.Required) > 0) || st.Approvals > 0 || len(st.PassIf) > 0 ||
				(len(st.Next) > 1 && !st.Checked()) {
				return ErrBadCodeEvents
			}
		}
		if st.Takes(CodeChecksFailed) && st.OnChanges == "" {
			return ErrBadCodeEvents
		}
	}
	return nil
}
