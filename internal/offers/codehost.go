package offers

import (
	"context"
	"errors"

	"t10-collab/internal/policy"
	"t10-collab/internal/workgroups"
	"t10-collab/internal/workitems"
)

// ReasonCodeClosed is a pull request closed without merging: the item goes to
// the lead, off the workflow.
const ReasonCodeClosed = "pull_request_closed"

// CodeMove is one code host event for one item, as a hook makes it.
type CodeMove struct {
	TenantID, HookID, DeliveryID string
	// Event is workgroups.CodeMerged, CodeChecksFailed or CodeClosed.
	Event string
	// Note is the hand-off's note: the failed check and its link, or the
	// closed pull request.
	Note string
}

// ErrStageNotListening means the item's stage doesn't take the event, or the
// item isn't at a stage of its workflow.
var ErrStageNotListening = errors.New("the item's stage doesn't take this code event")

// MoveForCode makes a code host event's move on an item: merged passes,
// checks_failed sends back as changes, and closed goes to the lead. The hook
// is the maker, with source code_host, so no person appears to have done
// what the code host did. It returns ErrStageNotListening, changing nothing,
// when the item's stage doesn't take the event. A move that loses a race with
// another is tried again on the item as it then is.
func (s *Service) MoveForCode(ctx context.Context, itemID string, cm CodeMove) (workitems.Item, error) {
	c := policy.Caller{TenantID: cm.TenantID, UserID: cm.HookID}
	for try := 0; ; try++ {
		item, err := workitems.ReadAny(ctx, s.pool, cm.TenantID, itemID)
		if err != nil {
			return workitems.Item{}, err
		}
		if item.Closed() || item.WorkGroupID == "" {
			return workitems.Item{}, ErrStageNotListening
		}
		wf, err := workgroups.ReadWorkflow(ctx, s.pool, cm.TenantID, item.WorkGroupID)
		if err != nil {
			return workitems.Item{}, err
		}
		if wf == nil {
			return workitems.Item{}, ErrStageNotListening
		}
		p := place(wf, item, false)
		if p.Stage == nil || !p.Stage.Takes(cm.Event) {
			return workitems.Item{}, ErrStageNotListening
		}
		m := move{from: p.Stage.ID, rounds: item.Rounds, note: cm.Note, source: SourceCodeHost,
			extra: map[string]any{"hook_id": cm.HookID, "delivery_id": cm.DeliveryID, "code_event": cm.Event}}
		switch cm.Event {
		case workgroups.CodeMerged:
			// Save keeps required outputs, approvals and pass_if off such a
			// stage, and its ways single or checked.
			m.result = ResultPass
			switch {
			case p.Checked:
				way, ok := p.Stage.Pick(nil, item.Priority)
				if !ok {
					return workitems.Item{}, ErrChooseWay
				}
				m.step, _ = wayTo(wf, way)
			case p.Pass != nil:
				m.step = *p.Pass
			default:
				return workitems.Item{}, ErrChooseWay
			}
		case workgroups.CodeChecksFailed:
			if p.Changes == nil {
				return workitems.Item{}, ErrNoWayBack
			}
			m.result, m.step = ResultChanges, *p.Changes
			m.rounds++
		case workgroups.CodeClosed:
			m.step = Step{To: wf.Lead, Reason: ReasonCodeClosed}
		default:
			return workitems.Item{}, ErrStageNotListening
		}
		out, err := s.moveItem(ctx, c, item, wf, m)
		if errors.Is(err, workitems.ErrVersionConflict) && try < 2 {
			continue
		}
		return out, err
	}
}
