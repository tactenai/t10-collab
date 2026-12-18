package offers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/tactenai/t10-modkit/ids"
	"github.com/tactenai/t10-modkit/people"

	"t10-collab/internal/activity"
	"t10-collab/internal/policy"
	"t10-collab/internal/types"
	"t10-collab/internal/workgroups"
	"t10-collab/internal/workitems"
)

// Results of a workflow stage.
const (
	ResultPass    = "pass"
	ResultChanges = "changes"
)

// Results a hand-off records besides pass and changes: a work group owner's move,
// a start at a stage, and a move to the lead, past the rounds or with no
// holder left.
const (
	ResultMoved   = "moved"
	ResultStarted = "started"
	ResultLead    = "lead"
	// ResultApproved is one approval at a stage that needs several, which
	// doesn't move the item yet.
	ResultApproved = "approved"
)

// Reasons an item goes to the lead instead of a stage's holder.
const (
	ReasonRounds          = "rounds"
	ReasonHolderGone      = "holder_gone"
	ReasonSeparation      = "separation_of_duties"
	ReasonTooFewApprovers = "too_few_approvers"
	// ReasonAutonomySpent is a move that would have gone to the coordinator,
	// an agent lead, after agents used the item's budget: it goes to the
	// person to escalate to instead.
	ReasonAutonomySpent = "autonomy_spent"
	// ReasonCoordinator is the coordinator's own escalation: it sent an item
	// of its workflow to the person to escalate to, with its note.
	ReasonCoordinator = "coordinator"
)

// GateError means a pass doesn't meet its stage's pass_if. Fields names each
// output whose value isn't allowed, with the values it must have: the
// stage's own keys and values, never a value anyone wrote.
type GateError struct {
	Fields map[string][]any
}

func (e *GateError) Error() string {
	parts := make([]string, 0, len(e.Fields))
	for _, key := range slices.Sorted(maps.Keys(e.Fields)) {
		values := make([]string, 0, len(e.Fields[key]))
		for _, v := range e.Fields[key] {
			values = append(values, fmt.Sprint(v))
		}
		parts = append(parts, key+" must be "+strings.Join(values, " or "))
	}
	return "this stage passes only when " + strings.Join(parts, ", ") +
		": send the item back with changes, or fix it and pass again"
}

// OutputError means a pass's output doesn't do for its stage. Fields names
// each field that doesn't, with why: missing, invalid or unknown. The keys
// are the stage's own field keys, never a value anyone wrote.
type OutputError struct {
	Fields map[string]string
}

func (e *OutputError) Error() string {
	parts := make([]string, 0, len(e.Fields))
	for _, key := range slices.Sorted(maps.Keys(e.Fields)) {
		parts = append(parts, key+" is "+e.Fields[key])
	}
	return "the output doesn't do for this stage: " + strings.Join(parts, ", ")
}

var (
	// ErrNotOnWorkflow means the item isn't at a stage of its work group's workflow.
	ErrNotOnWorkflow = errors.New("this item isn't at a stage of a workflow")
	// ErrTypedNotOnWorkflow means the item's type has its own states, which a
	// workflow's stages would fight with.
	ErrTypedNotOnWorkflow = errors.New("an item whose type has states can't go on a workflow")
	// ErrNoWayBack means the item's stage has nowhere to send changes back to.
	ErrNoWayBack = errors.New("this stage only passes: it has no stage to send changes back to")
	// ErrCantSkip means a pass asked to go to a stage it can't reach: a later
	// one with only stages that may be skipped between.
	ErrCantSkip = errors.New("the item can pass only to the next stage, or over stages that may be skipped")
	// ErrChooseWay means a pass didn't name a way at a stage that goes on to
	// several: it must pass to one of them.
	ErrChooseWay = errors.New("this stage goes on to several ways: pass to one of them")
	// ErrPeopleOnly means an agent account tried to pass, send back or skip
	// over a stage only people may.
	ErrPeopleOnly = errors.New("only people may pass, send back or skip this stage")
	// ErrSeparation means the caller did a stage this one is kept apart from,
	// so someone else must hold it.
	ErrSeparation = errors.New("whoever did an earlier stage of this item can't hold this one: someone else must")
	// ErrAlreadyApproved means the caller already approved the item at this
	// stage, which needs approvals from different people.
	ErrAlreadyApproved = errors.New("you already approved this item at this stage: it waits for someone else's approval")
	// ErrWayMismatch means a pass named a way other than the one the stage's
	// conditions pick.
	ErrWayMismatch = errors.New("this stage's ways are chosen by their conditions, and the pass's output and the item lead another way: pass without to")
)

// Step is where a result would take an item.
type Step struct {
	Stage string `json:"stage,omitempty"`
	Name  string `json:"name,omitempty"`
	// To gets the item. Empty when it's done, or when the stage has several
	// holders, so who gets it is picked at the move.
	To string `json:"to,omitempty"`
	// Holders are the stage's holders when it has several.
	Holders []string `json:"holders,omitempty"`
	// Skips are the stages a skip passes over.
	Skips []string `json:"skips,omitempty"`
	// When says when to take this way, at a stage that goes on to several.
	When string `json:"when,omitempty"`
	// If is the condition that takes this way, at a stage whose ways are
	// checked.
	If   *workgroups.Condition `json:"if,omitempty"`
	Done bool                  `json:"done,omitempty"`
	// Reason says why it leaves the workflow: rounds when it went back too
	// often, so it goes to the lead.
	Reason string `json:"reason,omitempty"`
}

// Place is where an item stands on its work group's workflow, and where each result
// takes it, for the task page and for an agent at the stage.
type Place struct {
	Workflow *workgroups.Workflow `json:"workflow"`
	// Stage is the item's stage, nil when it isn't on the workflow.
	Stage *workgroups.Stage `json:"stage"`
	// Pass and Changes are where each result takes it. Changes is nil when the
	// stage only passes. Pass is nil when the stage goes on to several ways.
	Pass    *Step `json:"pass,omitempty"`
	Changes *Step `json:"changes,omitempty"`
	// Ways are where a pass may go when the stage goes on to several: the
	// holder picks one by its when.
	Ways []Step `json:"ways,omitempty"`
	// Skip are the later stages a pass may go to instead, over stages whose
	// skip_when the holder judges true.
	Skip   []Step `json:"skip,omitempty"`
	Rounds int    `json:"rounds"`
	// Checked says the stage's ways are chosen by their conditions, so a pass
	// names none: collab takes the first whose if holds, else the one without.
	Checked bool `json:"checked,omitempty"`
	// Excluded are who may not hold the stage for this item, because they did a
	// stage it's kept apart from.
	Excluded []string `json:"excluded,omitempty"`
	// Approvals is how many approvals the stage needs and who gave them since
	// the item reached it, at a stage that needs several.
	Approvals *Approvals `json:"approvals,omitempty"`
	// AutonomyUsed is what agents used of the coordinator's budget for the
	// item, on a workflow an agent leads.
	AutonomyUsed int `json:"autonomy_used,omitempty"`
}

// Approvals are where a stage that needs several approvals stands.
type Approvals struct {
	Needed int      `json:"needed"`
	Given  []string `json:"given"`
}

// stepTo is a move to a stage.
func stepTo(st workgroups.Stage) Step {
	if len(st.Holders) > 1 {
		return Step{Stage: st.ID, Name: st.Name, Holders: st.Holders}
	}
	return Step{Stage: st.ID, Name: st.Name, To: st.Holder}
}

// PlaceOf returns where an item stands on its work group's workflow, or nil if its
// list has none, as the caller sees it: an agent isn't offered skips only
// people may make. The caller can read the item.
func (s *Service) PlaceOf(ctx context.Context, c policy.Caller, item workitems.Item) (*Place, error) {
	if item.WorkGroupID == "" {
		return nil, nil
	}
	wf, err := workgroups.ReadWorkflow(ctx, s.pool, c.TenantID, item.WorkGroupID)
	if err != nil || wf == nil {
		return nil, err
	}
	p := place(wf, item, people.IsAgentID(c.UserID))
	if wf.Coordinated() {
		p.AutonomyUsed = item.AutonomyUsed
	}
	if p.Stage == nil {
		return p, nil
	}
	if p.Excluded, err = excluded(ctx, s.pool, c.TenantID, item.ID, p.Stage.NotHeldBy); err != nil {
		return nil, err
	}
	if p.Stage.Approvals > 0 {
		given, err := approved(ctx, s.pool, c.TenantID, item.ID, p.Stage.ID)
		if err != nil {
			return nil, err
		}
		p.Approvals = &Approvals{Needed: p.Stage.Approvals, Given: given}
	}
	return p, nil
}

// rowsQuerier is a pool or a transaction, for reads of several rows.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// excluded returns who passed or approved one of the stages since the item
// last started on its workflow: they don't hold a stage kept apart from those.
func excluded(ctx context.Context, q rowsQuerier, tenantID, itemID string, stages []string) ([]string, error) {
	if len(stages) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`SELECT DISTINCT by_user_id FROM collab.handoffs
		 WHERE tenant_id = $1 AND item_id = $2 AND result IN ('pass', 'approved') AND from_stage = ANY($3)
		   AND seq > COALESCE((SELECT max(seq) FROM collab.handoffs WHERE tenant_id = $1 AND item_id = $2 AND result = 'started'), 0)
		 ORDER BY by_user_id`, tenantID, itemID, stages)
	if err != nil {
		return nil, fmt.Errorf("read who did earlier stages: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read who did earlier stages: %w", err)
	}
	return found, nil
}

// approved returns who approved the item at its stage since it last reached
// the stage, in the order they did.
func approved(ctx context.Context, q rowsQuerier, tenantID, itemID, stage string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT by_user_id FROM collab.handoffs
		 WHERE tenant_id = $1 AND item_id = $2 AND result = 'approved' AND from_stage = $3
		   AND seq > COALESCE((SELECT max(seq) FROM collab.handoffs WHERE tenant_id = $1 AND item_id = $2 AND to_stage = $3), 0)
		 GROUP BY by_user_id ORDER BY min(seq)`, tenantID, itemID, stage)
	if err != nil {
		return nil, fmt.Errorf("read approvals: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read approvals: %w", err)
	}
	if found == nil {
		found = []string{}
	}
	return found, nil
}

// wayTo is a pass along a way, and the place of the stage it goes to.
func wayTo(wf *workgroups.Workflow, way workgroups.Way) (Step, int) {
	st, k, _ := wf.Stage(way.Stage)
	step := stepTo(st)
	step.When, step.If = way.When, way.If
	return step, k
}

func indexOf(wf *workgroups.Workflow, stageID string) int {
	_, i, _ := wf.Stage(stageID)
	return i
}

// place is where an item stands. An agent caller isn't offered skips over a
// stage only people may skip.
func place(wf *workgroups.Workflow, item workitems.Item, agent bool) *Place {
	p := &Place{Workflow: wf, Rounds: item.Rounds}
	st, i, ok := wf.Stage(item.Stage)
	if !ok || item.Closed() {
		return p
	}
	p.Stage = &st
	ways := wf.Ways(i)
	switch len(ways) {
	case 0:
		p.Pass = &Step{Done: true}
	case 1:
		next, _ := wayTo(wf, ways[0])
		p.Pass = &next
	default:
		for _, way := range ways {
			step, _ := wayTo(wf, way)
			p.Ways = append(p.Ways, step)
		}
		p.Checked = st.Checked()
	}
	// A pass may go over a stage the holder judges may be skipped, along single
	// ways only: a stage that goes on to several needs its holder to choose.
	var skips []string
	if p.Pass != nil && !p.Pass.Done {
		for _, j := 0, indexOf(wf, p.Pass.Stage); wf.Stages[j].SkipWhen != "" && !(agent && wf.Stages[j].SkipBy == workgroups.SkipByPeople); {
			next := wf.Ways(j)
			if len(next) != 1 {
				break
			}
			skips = append(skips, wf.Stages[j].ID)
			to, k := wayTo(wf, next[0])
			to.Skips = slices.Clone(skips)
			p.Skip = append(p.Skip, to)
			j = k
		}
	}
	if back, _, ok := wf.Stage(st.OnChanges); ok {
		back := stepTo(back)
		p.Changes = &back
		if item.Rounds >= wf.Rounds {
			p.Changes = &Step{To: wf.Lead, Reason: ReasonRounds}
		}
	}
	return p
}

// Advance finishes the caller's stage of an item: pass sends it to the next
// stage's holder, or marks it done after the last; changes sends it back, with
// the note saying what to fix, or to the lead past the workflow's rounds. At a
// stage that goes on to several ways, a pass names one with to. A pass with to
// may instead go to a later stage over stages that may be skipped, with the
// note saying why. A pass gives output, the fields the stage owes; changes
// needs none.
func (s *Service) Advance(ctx context.Context, c policy.Caller, itemID, result, note, to string, output map[string]any) (workitems.Item, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > maxNote || (result != ResultPass && result != ResultChanges) ||
		(result == ResultChanges && note == "") || (to != "" && result != ResultPass) {
		return workitems.Item{}, ErrInvalid
	}
	item, _, err := s.items.Read(ctx, c, itemID)
	if err != nil {
		return workitems.Item{}, err
	}
	if !slices.Contains(item.Owners, c.UserID) {
		return workitems.Item{}, policy.ErrForbidden
	}
	p, err := s.PlaceOf(ctx, c, item)
	if err != nil {
		return workitems.Item{}, err
	}
	if p == nil || p.Stage == nil {
		return workitems.Item{}, ErrNotOnWorkflow
	}
	agent := people.IsAgentID(c.UserID)
	if agent && p.Stage.PeopleOnly {
		return workitems.Item{}, ErrPeopleOnly
	}
	// An owner may have come in by a send, so the separation is checked here
	// as well as at the move.
	if slices.Contains(p.Excluded, c.UserID) {
		return workitems.Item{}, ErrSeparation
	}
	clean, problems := p.Stage.Outputs.Check(output)
	if result == ResultChanges {
		for key, why := range problems {
			if why == "missing" {
				delete(problems, key)
			}
		}
	}
	if len(problems) > 0 {
		return workitems.Item{}, &OutputError{Fields: problems}
	}
	if result == ResultPass {
		if failed := p.Stage.FailedPass(clean); len(failed) > 0 {
			return workitems.Item{}, &GateError{Fields: failed}
		}
	}
	m := move{from: p.Stage.ID, result: result, note: note, rounds: item.Rounds, output: clean, outputs: p.Stage.Outputs}
	way := slices.IndexFunc(p.Ways, func(st Step) bool { return st.Stage == to })
	switch {
	case result == ResultPass && p.Checked:
		picked, ok := p.Stage.Pick(clean, item.Priority)
		if !ok {
			return workitems.Item{}, ErrChooseWay
		}
		if to != "" && to != picked.Stage {
			if way >= 0 {
				return workitems.Item{}, ErrWayMismatch
			}
			return workitems.Item{}, ErrCantSkip
		}
		m.step, _ = wayTo(p.Workflow, picked)
	case result == ResultPass && way >= 0:
		m.step = p.Ways[way]
	case to != "" && (p.Pass == nil || p.Pass.Done || to != p.Pass.Stage):
		i := slices.IndexFunc(p.Skip, func(st Step) bool { return st.Stage == to })
		if i < 0 {
			// An agent asking for a skip only people may make is told why.
			if agent && slices.ContainsFunc(place(p.Workflow, item, false).Skip, func(st Step) bool { return st.Stage == to }) {
				return workitems.Item{}, ErrPeopleOnly
			}
			return workitems.Item{}, ErrCantSkip
		}
		if note == "" {
			return workitems.Item{}, ErrInvalid
		}
		m.step = p.Skip[i]
	case result == ResultPass && p.Pass == nil:
		return workitems.Item{}, ErrChooseWay
	case result == ResultPass:
		m.step = *p.Pass
	case p.Changes == nil:
		return workitems.Item{}, ErrNoWayBack
	default:
		m.step = *p.Changes
		m.rounds++
	}
	if result == ResultPass && p.Approvals != nil {
		if slices.Contains(p.Approvals.Given, c.UserID) {
			return workitems.Item{}, ErrAlreadyApproved
		}
		if len(p.Approvals.Given)+1 < p.Approvals.Needed {
			return s.approve(ctx, c, item, p, m)
		}
		m.approvers = append(slices.Clone(p.Approvals.Given), c.UserID)
	}
	return s.moveItem(ctx, c, item, p.Workflow, m)
}

// approve keeps one approval at a stage that needs several, short of the
// last: a hand-off of result approved, the item staying where it is.
func (s *Service) approve(ctx context.Context, c policy.Caller, item workitems.Item, p *Place, m move) (workitems.Item, error) {
	var out workitems.Item
	var handoff string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		locked, err := workitems.LockRow(ctx, tx, c.TenantID, item.ID)
		if err != nil {
			return err
		}
		if locked.Version != item.Version {
			return workitems.ErrVersionConflict
		}
		// Two approvers at once are kept apart by the item's lock and version.
		m.step, m.kept, m.result = Step{}, ResultApproved, ""
		handoff, err = recordHandoff(ctx, tx, c, item, p.Workflow, m)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE collab.work_items SET version = version + 1, updated_at = now() WHERE tenant_id = $1 AND id = $2",
			c.TenantID, item.ID); err != nil {
			return fmt.Errorf("approve: %w", err)
		}
		notify, err := activity.PeopleOn(ctx, tx, c.TenantID, item.ID)
		if err != nil {
			return err
		}
		detail := map[string]any{"stage": m.from, "handoff_id": handoff, "approvals": len(p.Approvals.Given) + 1, "needed": p.Approvals.Needed}
		if m.note != "" {
			detail["note"] = m.note
		}
		if err := activity.Record(ctx, tx, c, activity.Change{ItemID: item.ID, Kind: "workflow.approved", Detail: detail, Notify: notify}); err != nil {
			return err
		}
		out, err = workitems.LockRow(ctx, tx, c.TenantID, item.ID)
		return err
	})
	if err != nil {
		return workitems.Item{}, err
	}
	logHandoff(ctx, c, item, handoff, m)
	return out, nil
}

// PutAtStage starts an item at a stage of its work group's workflow, the first when
// stageID is empty, or moves it there. An owner of the item may start it, and
// any work group member may start an item nobody owns at the first stage, as they
// may claim it; a work group owner may put it anywhere at any time. Either way its rounds start over:
// a person has looked at it.
func (s *Service) PutAtStage(ctx context.Context, c policy.Caller, itemID, stageID, note string) (workitems.Item, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > maxNote {
		return workitems.Item{}, ErrInvalid
	}
	item, relation, err := s.items.Read(ctx, c, itemID)
	if err != nil {
		return workitems.Item{}, err
	}
	if item.Closed() {
		return workitems.Item{}, ErrItemClosed
	}
	if item.WorkGroupID == "" {
		return workitems.Item{}, ErrNotOnWorkflow
	}
	if item.State != "" {
		return workitems.Item{}, ErrTypedNotOnWorkflow
	}
	wf, err := workgroups.ReadWorkflow(ctx, s.pool, c.TenantID, item.WorkGroupID)
	if err != nil {
		return workitems.Item{}, err
	}
	if wf == nil {
		return workitems.Item{}, ErrNotOnWorkflow
	}
	var listOwner bool
	if err := s.pool.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM collab.work_group_members WHERE tenant_id = $1 AND work_group_id = $2 AND user_id = $3 AND role = 'owner')",
		c.TenantID, item.WorkGroupID, c.UserID).Scan(&listOwner); err != nil {
		return workitems.Item{}, fmt.Errorf("read work group role: %w", err)
	}
	if stageID == "" {
		stageID = wf.Stages[0].ID
	}
	starting := item.Stage == "" && (slices.Contains(item.Owners, c.UserID) || (relation.CanClaim() && stageID == wf.Stages[0].ID))
	if !listOwner && !starting {
		return workitems.Item{}, policy.ErrForbidden
	}
	st, _, ok := wf.Stage(stageID)
	if !ok {
		return workitems.Item{}, ErrInvalid
	}
	result := ResultMoved
	if item.Stage == "" {
		result = ResultStarted
	}
	return s.moveItem(ctx, c, item, wf, move{from: item.Stage, note: note, step: stepTo(st), kept: result})
}

// Coordinate is the coordinator's start (work_start) or move (work_move) of an
// item on a work group whose workflow it leads, to any stage, with holder, when
// given, as the stage's holder if eligible. It is a move as an owner's is: the
// rounds start over, and the target stage's gates hold. It spends one unit of
// the item's budget, or answers workitems.ErrAutonomySpent and changes
// nothing; an agent that doesn't lead the work group gets workitems.ErrNotLead.
func (s *Service) Coordinate(ctx context.Context, c policy.Caller, itemID, stageID, holder, note string, start bool) (workitems.Item, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > maxNote || (!start && (note == "" || stageID == "")) {
		return workitems.Item{}, ErrInvalid
	}
	item, _, err := s.items.Read(ctx, c, itemID)
	if err != nil {
		return workitems.Item{}, err
	}
	if item.Closed() {
		return workitems.Item{}, ErrItemClosed
	}
	if item.WorkGroupID == "" {
		return workitems.Item{}, ErrNotOnWorkflow
	}
	if item.State != "" {
		return workitems.Item{}, ErrTypedNotOnWorkflow
	}
	wf, err := workgroups.ReadWorkflow(ctx, s.pool, c.TenantID, item.WorkGroupID)
	if err != nil {
		return workitems.Item{}, err
	}
	if wf == nil {
		return workitems.Item{}, ErrNotOnWorkflow
	}
	if wf.Lead != c.UserID || !wf.Coordinated() {
		return workitems.Item{}, workitems.ErrNotLead
	}
	if start && item.Stage != "" {
		return workitems.Item{}, ErrInvalid
	}
	if stageID == "" {
		stageID = wf.Stages[0].ID
	}
	st, _, ok := wf.Stage(stageID)
	if !ok || (holder != "" && !slices.Contains(st.Holders, holder)) {
		return workitems.Item{}, ErrInvalid
	}
	result := ResultMoved
	if start {
		result = ResultStarted
	}
	return s.moveItem(ctx, c, item, wf, move{from: item.Stage, note: note, step: stepTo(st), kept: result, coordinator: true, prefer: holder})
}

// Escalate is the coordinator's send of an item of the workflow it leads to
// the person to escalate to, which it may do without holding the item: the
// item leaves the workflow to them as a lead hand-off with reason coordinator
// and the coordinator's note. It spends none of the budget, so a coordinator
// can always hand over. ok is false when the caller isn't the item's
// coordinator or to isn't its escalate-to person: an ordinary send then.
func (s *Service) Escalate(ctx context.Context, c policy.Caller, itemID, to, note string) (out workitems.Item, ok bool, err error) {
	if !people.IsAgentID(c.UserID) || people.IsAgentID(to) {
		return workitems.Item{}, false, nil
	}
	item, _, err := s.items.Read(ctx, c, itemID)
	if err != nil || item.WorkGroupID == "" || item.State != "" {
		return workitems.Item{}, false, err
	}
	wf, err := workgroups.ReadWorkflow(ctx, s.pool, c.TenantID, item.WorkGroupID)
	if err != nil || wf == nil || !wf.Coordinated() || wf.Lead != c.UserID || wf.EscalateTo != to {
		return workitems.Item{}, false, err
	}
	note = strings.TrimSpace(note)
	if note == "" || utf8.RuneCountInString(note) > maxNote {
		return workitems.Item{}, true, ErrInvalid
	}
	if item.Closed() {
		return workitems.Item{}, true, ErrItemClosed
	}
	out, err = s.moveItem(ctx, c, item, wf, move{from: item.Stage, note: note, step: Step{To: to, Reason: ReasonCoordinator}})
	return out, true, err
}

// escalationNote is the note on an item escalated with a spent budget, made
// from collab's own rows, never from anything an agent wrote: the budget, the
// rounds, the last three hand-offs and the open stall marks.
func escalationNote(ctx context.Context, tx pgx.Tx, tenantID string, item workitems.Item, wf *workgroups.Workflow, used int) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Agents acted on this task %d times since a person last did, the coordinator's budget of %d.", used, wf.Autonomy)
	fmt.Fprintf(&b, " Rounds back: %d.", item.Rounds)
	rows, err := tx.Query(ctx,
		`SELECT COALESCE(from_stage, ''), result FROM collab.handoffs WHERE tenant_id = $1 AND item_id = $2 ORDER BY created_at DESC, id DESC LIMIT 3`,
		tenantID, item.ID)
	if err != nil {
		return "", fmt.Errorf("read hand-offs: %w", err)
	}
	type handoff struct{ Stage, Result string }
	last, err := pgx.CollectRows(rows, pgx.RowToStructByPos[handoff])
	if err != nil {
		return "", fmt.Errorf("read hand-offs: %w", err)
	}
	if len(last) > 0 {
		parts := make([]string, 0, len(last))
		for _, h := range last {
			name := "start"
			if st, _, ok := wf.Stage(h.Stage); ok {
				name = st.Name
			}
			parts = append(parts, name+" "+h.Result)
		}
		fmt.Fprintf(&b, " Last hand-offs, newest first: %s.", strings.Join(parts, ", "))
	}
	rows, err = tx.Query(ctx, `SELECT state, reason FROM collab.stalls WHERE tenant_id = $1 AND item_id = $2 ORDER BY since`, tenantID, item.ID)
	if err != nil {
		return "", fmt.Errorf("read stalls: %w", err)
	}
	type mark struct{ State, Reason string }
	marks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mark])
	if err != nil {
		return "", fmt.Errorf("read stalls: %w", err)
	}
	for _, mk := range marks {
		if mk.Reason != "" {
			fmt.Fprintf(&b, " An agent's run %s (%s).", mk.State, mk.Reason)
		} else {
			fmt.Fprintf(&b, " An agent's run %s.", mk.State)
		}
	}
	return b.String(), nil
}

// StartNew starts a new item at the first stage when its work group's workflow
// starts each new item. The work group's owner chose that, so it needs no right of
// the caller's beyond creating the item; an item already moved is left as is.
func (s *Service) StartNew(ctx context.Context, c policy.Caller, item workitems.Item) (workitems.Item, error) {
	if item.Version != 1 {
		return item, nil
	}
	return s.StartJoined(ctx, c, item)
}

// StartJoined starts an item that has just joined its work group, made on it or put
// on it, at the first stage when the work group's workflow starts each new item.
func (s *Service) StartJoined(ctx context.Context, c policy.Caller, item workitems.Item) (workitems.Item, error) {
	// A type with states moves by its own moves, so it's never started on one.
	if item.WorkGroupID == "" || item.Stage != "" || item.Closed() || item.State != "" {
		return item, nil
	}
	wf, err := workgroups.ReadWorkflow(ctx, s.pool, c.TenantID, item.WorkGroupID)
	if err != nil || wf == nil || !wf.AutoStart {
		return item, err
	}
	return s.moveItem(ctx, c, item, wf, move{step: stepTo(wf.Stages[0]), reason: "auto_start", kept: ResultStarted})
}

// move is one move of an item along its workflow.
type move struct {
	from, result, note string
	step               Step
	rounds             int
	// reason says why a move no holder asked for happened.
	reason string
	// kept is the hand-off's result for a move that isn't a holder's pass or
	// changes: moved or started.
	kept string
	// output is what a pass handed on, checked against outputs, the stage's.
	output  map[string]any
	outputs *types.Outputs
	// approvers are who approved, on the pass that completes a stage's
	// approvals.
	approvers []string
	// coordinator marks the coordinator's own start or move, which spends one
	// unit of the item's budget; prefer is the holder it named.
	coordinator bool
	prefer      string
	// source is code_host for a code host hook's move; extra goes into the
	// event's detail with it: the hook, the delivery and the event.
	source string
	extra  map[string]any
}

// handoffResult is the result a hand-off records for a move.
func (m move) handoffResult() string {
	switch {
	case m.step.Reason != "":
		return ResultLead
	case m.result != "":
		return m.result
	case m.kept != "":
		return m.kept
	}
	return ResultMoved
}

// moveItem makes a move. The holders' org reads run before the transaction;
// holders who have left the organization or the work group don't get the item, and
// with none left it goes to the lead. The item must still be as it was read,
// or the move fails with a version conflict, so two holders' results can't
// both land.
func (s *Service) moveItem(ctx context.Context, c policy.Caller, item workitems.Item, wf *workgroups.Workflow, m move) (workitems.Item, error) {
	var holders []string
	target, _, _ := wf.Stage(m.step.Stage)
	if m.step.Stage != "" {
		for _, id := range append([]string{m.step.To}, m.step.Holders...) {
			// A people-only stage passes agents over, whatever was saved.
			if id == "" || slices.Contains(holders, id) || (target.PeopleOnly && people.IsAgentID(id)) {
				continue
			}
			holder, err := s.org.Member(ctx, c.TenantID, id)
			if err != nil && !errors.Is(err, people.ErrNotFound) {
				return workitems.Item{}, err
			}
			if err == nil && holder.Active() {
				holders = append(holders, id)
			}
		}
	}
	if m.step.Stage == "" {
		m.rounds = 0
	}
	var out workitems.Item
	var handoff string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		locked, err := workitems.LockRow(ctx, tx, c.TenantID, item.ID)
		if err != nil {
			return err
		}
		if locked.Version != item.Version {
			return workitems.ErrVersionConflict
		}
		// What agents have used of the item's budget: none once a person acts,
		// as this move's own event will record.
		used := locked.AutonomyUsed
		if !people.IsAgentID(c.UserID) && c.UserID != policy.System {
			used = 0
		}
		if m.coordinator {
			if err := workitems.SpendAutonomy(ctx, tx, c, locked); err != nil {
				return err
			}
			used++
		}
		var tos []string
		if m.step.Stage != "" {
			eligible, reason, err := s.holdersFor(ctx, tx, c, item, target, m, holders)
			if err != nil {
				return err
			}
			if reason != "" {
				m.step, m.rounds = Step{To: wf.Lead, Reason: reason}, 0
			} else {
				tos, m.step.To = eligible, eligible[0]
			}
		}
		// A move to the coordinator spends a unit of the budget, or, with
		// none left, goes to the person to escalate to, with the facts.
		if wf.Coordinated() && m.step.Reason != "" && m.step.To == wf.Lead {
			if used+1 > wf.Autonomy && wf.EscalateTo != "" {
				note, err := escalationNote(ctx, tx, c.TenantID, locked, wf, used)
				if err != nil {
					return err
				}
				m.step, m.note = Step{To: wf.EscalateTo, Reason: ReasonAutonomySpent}, note
				tos = nil
			} else {
				used++
			}
		}
		if len(tos) == 0 && m.step.To != "" {
			tos = []string{m.step.To}
		}
		detail := map[string]any{"from_stage": m.from, "to_stage": m.step.Stage, "to": m.step.To, "round": m.rounds}
		if len(m.step.Skips) > 0 {
			detail["skipped"] = m.step.Skips
		}
		if m.step.When != "" {
			detail["when"] = m.step.When
		}
		if m.step.If != nil {
			detail["if"] = m.step.If
		}
		if len(tos) > 1 {
			detail["approvers_to"] = tos
		}
		if len(m.approvers) > 0 {
			detail["approvers"] = m.approvers
		}
		if m.reason != "" {
			detail["reason"] = m.reason
		}
		if m.result != "" {
			detail["result"] = m.result
		}
		if m.note != "" {
			detail["note"] = m.note
		}
		if m.step.Reason != "" {
			detail["reason"] = m.step.Reason
		}
		if m.source != "" {
			detail["source"] = m.source
		}
		maps.Copy(detail, m.extra)
		if err := linkOutputs(ctx, tx, c, item.ID, m.outputs, m.output); err != nil {
			return err
		}
		handoff, err = recordHandoff(ctx, tx, c, item, wf, m)
		if err != nil {
			return err
		}
		detail["handoff_id"] = handoff
		status := locked.Status
		if m.step.Done {
			status = workitems.StatusDone
			detail["done"] = true
		} else {
			offers, err := handTo(ctx, tx, c, locked, tos, m.note)
			if err != nil {
				return err
			}
			if len(offers) > 0 {
				detail["offer_id"] = offers[0]
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE collab.work_items SET stage = NULLIF($3, ''), rounds = $4, status = $5, version = version + 1, updated_at = now()
			 WHERE tenant_id = $1 AND id = $2`, c.TenantID, item.ID, m.step.Stage, m.rounds, status); err != nil {
			return fmt.Errorf("move item: %w", err)
		}
		if m.step.Done {
			if err := workitems.WithdrawOffers(ctx, tx, c, item.ID, workitems.OfferScope{}, "item_closed"); err != nil {
				return err
			}
		}
		notify, err := activity.PeopleOn(ctx, tx, c.TenantID, item.ID)
		if err != nil {
			return err
		}
		if err := activity.Record(ctx, tx, c, activity.Change{ItemID: item.ID, Kind: "workflow.moved", Detail: detail, Notify: notify}); err != nil {
			return err
		}
		if wf.Coordinated() {
			if _, err := tx.Exec(ctx, "UPDATE collab.work_items SET autonomy_used = $3 WHERE tenant_id = $1 AND id = $2",
				c.TenantID, item.ID, used); err != nil {
				return fmt.Errorf("count autonomy: %w", err)
			}
		}
		out, err = workitems.LockRow(ctx, tx, c.TenantID, item.ID)
		return err
	})
	if err != nil {
		return workitems.Item{}, err
	}
	logHandoff(ctx, c, item, handoff, m)
	return out, nil
}

// logHandoff logs a move for operators: IDs, stages, the result and the names
// of the outputs given, never the note or an output's value.
func logHandoff(ctx context.Context, c policy.Caller, item workitems.Item, handoff string, m move) {
	outputs := make([]string, 0, len(m.output))
	for key := range m.output {
		outputs = append(outputs, key)
	}
	slices.Sort(outputs)
	reason := m.reason
	if m.step.Reason != "" {
		reason = m.step.Reason
	}
	slog.InfoContext(ctx, "handoff", "item", item.ID, "work_group", item.WorkGroupID, "handoff", handoff,
		"from", m.from, "to", m.step.Stage, "result", m.handoffResult(), "round", m.rounds,
		"by", c.UserID, "grant", c.GrantID, "for", m.step.To, "done", m.step.Done, "reason", reason, "outputs", strings.Join(outputs, ","),
		"source", m.source)
}

// holdersFor returns who of a stage's holders get an item it moves to, in
// the order pickHolders gives: the first alone, or each of them at a stage
// that needs several approvals. With none to give it to, it returns why the
// item goes to the lead instead: no holder left, the only ones did a stage
// this one is kept apart from, or too few for the approvals.
func (s *Service) holdersFor(ctx context.Context, tx pgx.Tx, c policy.Caller, item workitems.Item, target workgroups.Stage, m move, holders []string) ([]string, string, error) {
	out, err := excluded(ctx, tx, c.TenantID, item.ID, target.NotHeldBy)
	if err != nil {
		return nil, "", err
	}
	// This move's own pass isn't recorded yet.
	if m.result == ResultPass && slices.Contains(target.NotHeldBy, m.from) {
		out = append(append(out, c.UserID), m.approvers...)
	}
	kept := slices.DeleteFunc(slices.Clone(holders), func(id string) bool { return slices.Contains(out, id) })
	eligible, err := pickHolders(ctx, tx, c.TenantID, item, kept)
	if err != nil {
		return nil, "", err
	}
	if target.Approvals > 0 && len(eligible) >= target.Approvals {
		return eligible, "", nil
	}
	if target.Approvals == 0 && len(eligible) > 0 {
		if m.prefer != "" && slices.Contains(eligible, m.prefer) {
			return []string{m.prefer}, "", nil
		}
		return eligible[:1], "", nil
	}
	if len(kept) < len(holders) {
		// Was anyone left to hold it but for the separation?
		all, err := pickHolders(ctx, tx, c.TenantID, item, holders)
		if err != nil {
			return nil, "", err
		}
		if len(all) > len(eligible) && (target.Approvals == 0 || len(all) >= target.Approvals) {
			return nil, ReasonSeparation, nil
		}
	}
	if target.Approvals > 0 {
		return nil, ReasonTooFewApprovers, nil
	}
	return nil, ReasonHolderGone, nil
}

// pickHolders orders who of a stage's holders may get the item. Each must
// still be on the work group; a person who is a plain member must have agreed
// to hold stages, as only the reporting line gives work without asking; and
// an agent must still take work from the work group, as its admin may have
// changed that since the workflow was saved. First the ones that held it
// before and handed it on, so are collaborators now, then by fewest open
// items on the work group, then as named. Owning it now doesn't count:
// whoever makes an item doesn't keep every one. It returns none when nobody
// is left on the work group, as a holder taken off it since the workflow was
// saved.
func pickHolders(ctx context.Context, tx pgx.Tx, tenantID string, item workitems.Item, holders []string) ([]string, error) {
	if len(holders) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT h.id FROM unnest($4::text[]) WITH ORDINALITY h(id, n)
		 WHERE EXISTS (SELECT 1 FROM collab.work_group_members m WHERE m.tenant_id = $1 AND m.work_group_id = $2 AND m.user_id = h.id
		                AND (m.role = 'owner' OR m.holds_at IS NOT NULL OR h.id LIKE 'acc\_%'))
		   AND (h.id NOT LIKE 'acc\_%' OR EXISTS (SELECT 1 FROM collab.agent_intake a
		        WHERE a.tenant_id = $1 AND a.user_id = h.id AND (a.everyone OR $2 = ANY(a.work_groups))))
		 ORDER BY EXISTS (SELECT 1 FROM collab.work_item_collaborators o WHERE o.tenant_id = $1 AND o.item_id = $3 AND o.user_id = h.id) DESC,
		   (SELECT count(*) FROM collab.work_item_owners o
		    JOIN collab.work_items i ON i.tenant_id = o.tenant_id AND i.id = o.item_id
		    WHERE o.tenant_id = $1 AND o.user_id = h.id AND i.work_group_id = $2 AND i.id <> $3
		      AND i.status IN ('todo', 'doing') AND i.deleted_at IS NULL),
		   h.n`, tenantID, item.WorkGroupID, item.ID, holders)
	if err != nil {
		return nil, fmt.Errorf("pick holder: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("pick holder: %w", err)
	}
	return found, nil
}

// handTo makes tos the item's owners: one holder, or each approver at a
// stage that needs several approvals. The owners before become
// collaborators, so they're told about it but not woken, and pending offers
// end. Each move is recorded as an assignment from the caller, as a send is.
// It returns those offers' IDs, none for who already held it.
func handTo(ctx context.Context, tx pgx.Tx, c policy.Caller, item workitems.Item, tos []string, note string) ([]string, error) {
	if len(item.Owners) == len(tos) && !slices.ContainsFunc(tos, func(id string) bool { return !slices.Contains(item.Owners, id) }) {
		return nil, nil
	}
	var offers []string
	for _, to := range tos {
		if slices.Contains(item.Owners, to) {
			continue
		}
		offer := ids.New("ofr")
		if _, err := tx.Exec(ctx,
			`INSERT INTO collab.offers (tenant_id, id, item_id, from_user_id, to_user_id, mode, note, state)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			c.TenantID, offer, item.ID, c.UserID, to, ModeTransfer, note, StateAssigned); err != nil {
			return nil, fmt.Errorf("record move: %w", err)
		}
		offers = append(offers, offer)
	}
	if err := workitems.WithdrawOffers(ctx, tx, c, item.ID, workitems.OfferScope{}, "workflow_moved"); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO collab.work_item_collaborators (tenant_id, item_id, user_id, added_by)
		 SELECT tenant_id, item_id, user_id, $3 FROM collab.work_item_owners WHERE tenant_id = $1 AND item_id = $2 AND NOT user_id = ANY($4)
		 ON CONFLICT DO NOTHING`, c.TenantID, item.ID, c.UserID, tos); err != nil {
		return nil, fmt.Errorf("keep holders as collaborators: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM collab.work_item_owners WHERE tenant_id = $1 AND item_id = $2 AND NOT user_id = ANY($3)",
		c.TenantID, item.ID, tos); err != nil {
		return nil, fmt.Errorf("remove holders: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO collab.work_item_owners (tenant_id, item_id, user_id, added_by) SELECT $1, $2, t, $4 FROM unnest($3::text[]) t ON CONFLICT DO NOTHING`,
		c.TenantID, item.ID, tos, c.UserID); err != nil {
		return nil, fmt.Errorf("add holder: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM collab.work_item_collaborators WHERE tenant_id = $1 AND item_id = $2 AND user_id = ANY($3)",
		c.TenantID, item.ID, tos); err != nil {
		return nil, fmt.Errorf("promote holder: %w", err)
	}
	return offers, nil
}

// recordHandoff keeps a move as a hand-off, in the move's transaction, and
// returns its ID.
func recordHandoff(ctx context.Context, tx pgx.Tx, c policy.Caller, item workitems.Item, wf *workgroups.Workflow, m move) (string, error) {
	id := ids.New("hof")
	output := m.output
	if output == nil {
		output = map[string]any{}
	}
	approvers := m.approvers
	if approvers == nil {
		approvers = []string{}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO collab.handoffs (tenant_id, id, item_id, work_group_id, workflow_version, from_stage, to_stage, result, round,
		   by_user_id, to_user_id, note, output, approvers, source)
		 VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, $9, $10, NULLIF($11, ''), $12, $13, $14, $15)`,
		c.TenantID, id, item.ID, item.WorkGroupID, wf.Version, m.from, m.step.Stage, m.handoffResult(), m.rounds,
		c.UserID, m.step.To, m.note, output, approvers, m.source); err != nil {
		return "", fmt.Errorf("record hand-off: %w", err)
	}
	return id, nil
}

// linkOutputs adds each link a pass handed on to the item's links, once, so
// the task's links show the pull request without a second call.
func linkOutputs(ctx context.Context, tx pgx.Tx, c policy.Caller, itemID string, outputs *types.Outputs, output map[string]any) error {
	if outputs == nil {
		return nil
	}
	for _, key := range outputs.Order {
		if outputs.Properties[key].Type != types.KindLink {
			continue
		}
		link, ok := output[key].(map[string]any)
		if !ok {
			continue
		}
		u, _ := link["url"].(string)
		title, _ := link["title"].(string)
		if title == "" {
			title = outputs.Properties[key].Title
		}
		if err := workitems.AddLinkIn(ctx, tx, c, itemID, workitems.NewLink{URL: u, Title: title}); err != nil {
			return err
		}
	}
	return nil
}
