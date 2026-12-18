package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// coordinated gives the gated team a workflow led by the agent acc_close, the
// coordinator, with carol to escalate to: Build (acc_lead or dan), then Test
// (acc_test), which sends back to Build, then Approve, for people only (bob).
// An item may go back once.
func (h *harness) coordinated(autonomy int) (list, mcp string) {
	h.t.Helper()
	list, mcp = h.gatedTeam()
	test := stage("stg_test", "Test", "acc_test")
	test["on_changes"] = "stg_build"
	approve := stage("stg_approve", "Approve", "bob")
	approve["people_only"] = true
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{
		"stages": []map[string]any{stage("stg_build", "Build", "acc_lead", "dan"), test, approve},
		"rounds": 1, "lead": "acc_close", "escalate_to": "carol", "autonomy": autonomy,
	}, http.StatusOK)
	return list, mcp
}

func (h *harness) workflowOf(list string) map[string]any {
	h.t.Helper()
	wf, _ := h.want("ada", "GET", "/v1/work-groups/"+list, nil, http.StatusOK)["workflow"].(map[string]any)
	return wf
}

func (h *harness) autonomyUsed(item string) int {
	h.t.Helper()
	var used int
	if err := h.pool.QueryRow(context.Background(), "SELECT autonomy_used FROM collab.work_items WHERE id = $1", item).Scan(&used); err != nil {
		h.t.Fatal(err)
	}
	return used
}

// backTooOften has the builder pass and acc_test send back twice: the second
// time is a round too many.
func (h *harness) backTooOften(mcp, item string) {
	h.t.Helper()
	for range 2 {
		builder := strs(h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["owners"])[0]
		if strings.HasPrefix(builder, "acc_") {
			mustAdvance(h.t, mcp, builder, item, "pass", "built", nil)
		} else {
			h.want(builder, "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
		}
		if r := call(h.t, mcp, "teammate:acc_test", "work_advance", map[string]any{"id": item, "result": "changes", "note": "tests fail"}); r.failed {
			h.t.Fatalf("send back: %s", r.text)
		}
	}
}

func TestAnAgentLeadsAWorkflow(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	path := "/v1/work-groups/" + list + "/workflow"
	route := []map[string]any{stage("stg_build", "Build", "acc_lead")}

	// Raj names a coordinator.
	wf := h.want("carol", "PUT", path, map[string]any{"stages": route, "lead": "acc_close", "escalate_to": "carol", "autonomy": 5}, http.StatusOK)
	if wf["lead"] != "acc_close" || wf["lead_kind"] != "agent" || wf["escalate_to"] != "carol" || wf["autonomy"] != float64(5) {
		t.Errorf("saved = %v", wf)
	}
	read := h.workflowOf(list)
	if read["escalate_to"] != "carol" || read["autonomy"] != float64(5) {
		t.Errorf("read = %v", read)
	}
	// Autonomy defaults to 5.
	if wf := h.want("carol", "PUT", path, map[string]any{"stages": route, "lead": "acc_close", "escalate_to": "dan"}, http.StatusOK); wf["autonomy"] != float64(5) {
		t.Errorf("default autonomy = %v", wf["autonomy"])
	}

	for name, body := range map[string]map[string]any{
		"no one to escalate to":       {"stages": route, "lead": "acc_close"},
		"an agent to escalate to":     {"stages": route, "lead": "acc_close", "escalate_to": "acc_test"},
		"too much autonomy":           {"stages": route, "lead": "acc_close", "escalate_to": "carol", "autonomy": 21},
		"an agent not on the group":   {"stages": route, "lead": "acc_other", "escalate_to": "carol"},
		"a person who doesn't own it": {"stages": route, "lead": "acc_close", "escalate_to": "erin"},
	} {
		if got, out := h.as("carol", "PUT", path, body); got != http.StatusBadRequest && got != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %v", name, got, out)
		} else if got == http.StatusBadRequest && out["error"] != "invalid_workflow" && out["error"] != "invalid_recipient" {
			t.Errorf("%s: %v", name, out)
		}
	}
	h.wantError("carol", "PUT", path, map[string]any{"stages": route, "lead": "acc_close"}, http.StatusBadRequest, "invalid_workflow")

	// An agent whose intake doesn't take the work group's work can't lead it.
	h.want("eve", "PUT", "/v1/admin/agents/acc_close/intake", map[string]any{"work_groups": []string{}}, http.StatusOK)
	h.wantError("carol", "PUT", path, map[string]any{"stages": route, "lead": "acc_close", "escalate_to": "carol"}, http.StatusBadRequest, "invalid_workflow")
	h.want("eve", "PUT", "/v1/admin/agents/acc_close/intake", map[string]any{"work_groups": []string{list}}, http.StatusOK)

	// A person lead ignores escalate_to and autonomy.
	if wf := h.want("carol", "PUT", path, map[string]any{"stages": route, "lead": "carol", "escalate_to": "dan", "autonomy": 3}, http.StatusOK); wf["escalate_to"] != nil || wf["autonomy"] != nil || wf["lead_kind"] != "person" {
		t.Errorf("a person lead = %v", wf)
	}

	// The person to escalate to stops owning the work group: the person who has
	// owned it longest takes over, and the coordinator stays.
	h.want("carol", "PUT", path, map[string]any{"stages": route, "lead": "acc_close", "escalate_to": "dan"}, http.StatusOK)
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/members/dan", map[string]any{"role": "member"}, http.StatusNoContent)
	if wf := h.workflowOf(list); wf["lead"] != "acc_close" || wf["escalate_to"] != "carol" {
		t.Errorf("after dan stopped owning it = %v", wf)
	}
}

func TestTheCoordinatorGetsWhatNeedsTheLead(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.coordinated(5)
	item := h.startItem(list, "Refund limits")
	h.clearOutbox()
	h.backTooOften(mcp, item)

	// A round too many: the coordinator holds it off the workflow, woken, one
	// unit used.
	h.wantStage("carol", item, "", "acc_close", 0)
	if last := h.lastHandoff("carol", item); last["result"] != "lead" {
		t.Errorf("last hand-off = %v", last)
	}
	if used := h.autonomyUsed(item); used != 1 {
		t.Errorf("autonomy_used = %d, want 1", used)
	}
	woken := false
	for _, row := range h.outbox() {
		woken = woken || (row.kind == "work.assigned" && row.forUser == "acc_close")
	}
	if !woken {
		t.Error("the coordinator wasn't woken")
	}

	// Coordinator reads why it holds the item.
	brief := call(t, mcp, "teammate:acc_close", "work_brief", map[string]any{"id": item})
	co, _ := brief.data["coordinator"].(map[string]any)
	why, _ := co["why"].(map[string]any)
	if co["autonomy_used"] != float64(1) || co["autonomy"] != float64(5) || why["reason"] != "rounds" ||
		!strings.Contains(why["says"].(string), "more than 1 rounds") {
		t.Errorf("brief's coordinator = %v", co)
	}
	// Anyone else reads the budget, not why.
	if co := call(t, mcp, "teammate:acc_lead", "work_brief", map[string]any{"id": item}).data["coordinator"].(map[string]any); co["why"] != nil || co["autonomy_used"] != float64(1) {
		t.Errorf("acc_lead's brief = %v", co)
	}

	// Another agent tries.
	failedWith(t, call(t, mcp, "teammate:acc_lead", "work_move", map[string]any{"id": item, "stage": "stg_build", "note": "mine"}), "not_lead")
	// A holder the stage doesn't have.
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_test", "holder": "acc_lead", "note": "test it"}), "invalid_request")
	// A note is needed.
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_build", "note": " "}), "invalid_request")

	// Coordinator gives the stuck build to the other builder.
	if r := call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_build", "holder": "dan", "note": "acc_lead keeps failing the same test"}); r.failed {
		t.Fatalf("move: %s", r.text)
	}
	h.wantStage("carol", item, "Build", "dan", 0)
	if last := h.lastHandoff("carol", item); last["result"] != "moved" || last["by"] != "acc_close" {
		t.Errorf("the move's hand-off = %v", last)
	}
	if used := h.autonomyUsed(item); used != 2 {
		t.Errorf("autonomy_used = %d, want 2", used)
	}

	// Gates still hold: Approve, for people only, goes to a person.
	if r := call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_approve", "note": "ready"}); r.failed {
		t.Fatalf("move to Approve: %s", r.text)
	}
	h.wantStage("carol", item, "Approve", "bob", 0)

	// work_start starts an item that isn't on the workflow, at the first stage.
	loose := h.want("carol", "POST", "/v1/work-items", map[string]any{"title": "Loose", "work_group_id": list}, http.StatusCreated)["id"].(string)
	if r := call(t, mcp, "teammate:acc_close", "work_start", map[string]any{"id": loose}); r.failed {
		t.Fatalf("start: %s", r.text)
	}
	h.wantStage("carol", loose, "Build", "acc_lead", 0)
	if last := h.lastHandoff("carol", loose); last["result"] != "started" || last["by"] != "acc_close" {
		t.Errorf("the start's hand-off = %v", last)
	}
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_start", map[string]any{"id": loose}), "invalid_request")
}

func TestTheBudgetEscalatesToAPerson(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.coordinated(2)
	item := h.startItem(list, "Flaky checkout")
	h.backTooOften(mcp, item)
	if r := call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_build", "holder": "acc_lead", "note": "try again"}); r.failed {
		t.Fatalf("move: %s", r.text)
	}
	if used := h.autonomyUsed(item); used != 2 {
		t.Fatalf("autonomy_used = %d, want 2", used)
	}

	// Escalation instead of a third trip to the coordinator.
	h.backTooOften(mcp, item)
	h.wantStage("carol", item, "", "carol", 0)
	last := h.lastHandoff("carol", item)
	if last["result"] != "lead" || !strings.Contains(last["note"].(string), "budget of 2") || !strings.Contains(last["note"].(string), "Test changes") {
		t.Errorf("escalation hand-off = %v", last)
	}
	if d := h.lastDetail("carol", item); d["reason"] != "autonomy_spent" || d["to"] != "carol" {
		t.Errorf("escalation detail = %v", d)
	}

	// The budget runs out: the coordinator's act changes nothing.
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_move", map[string]any{"id": item, "stage": "stg_build", "note": "once more"}), "autonomy_spent")
	h.wantStage("carol", item, "", "carol", 0)

	// A person steps in.
	h.want("carol", "POST", "/v1/work-items/"+item+"/comments", map[string]any{"body": "Looking at it."}, http.StatusCreated)
	if used := h.autonomyUsed(item); used != 0 {
		t.Errorf("after carol's comment, autonomy_used = %d", used)
	}
}

func TestStallsWakeTheCoordinator(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.coordinated(5)
	item := h.startItem(list, "Webhook retries")
	h.want("carol", "POST", "/v1/work-items/"+item+"/comments", map[string]any{"body": "Go."}, http.StatusCreated)
	if _, err := h.pool.Exec(context.Background(), "UPDATE collab.work_items SET autonomy_used = 4 WHERE id = $1", item); err != nil {
		t.Fatal(err)
	}
	h.clearOutbox()

	// On a workflow led by a coordinator: the mark names it, and wakes it
	// without spending the budget.
	if got := h.runEnded("fir_1", item, "acc_lead", "failed", "no_runner", "", time.Now().Add(-time.Minute)); got != http.StatusNoContent {
		t.Fatalf("result = %d", got)
	}
	marks := h.marks("carol", item)
	if len(marks) != 1 || marks[0]["user_id"] != "acc_lead" {
		t.Fatalf("marks = %v", marks)
	}
	var attention string
	if err := h.pool.QueryRow(context.Background(), "SELECT attention_user_id FROM collab.stalls WHERE item_id = $1", item).Scan(&attention); err != nil || attention != "acc_close" {
		t.Errorf("the mark names %q: %v", attention, err)
	}
	var stalled []string
	for _, row := range h.outbox() {
		if row.kind == "work.agent_stalled" {
			stalled = append(stalled, row.forUser)
		}
	}
	if !slices.Equal(stalled, []string{"acc_close"}) {
		t.Errorf("work.agent_stalled went to %v", stalled)
	}
	if h.stallNotices("carol") != 0 {
		t.Error("carol was told")
	}
	if used := h.autonomyUsed(item); used != 4 {
		t.Errorf("being told spent the budget: %d", used)
	}

	// The coordinator resumes Builder, which spends a unit; anyone else can't.
	failedWith(t, call(t, mcp, "teammate:acc_test", "work_resume", map[string]any{"id": item, "agent": "acc_lead"}), "not_lead")
	if r := call(t, mcp, "teammate:acc_close", "work_resume", map[string]any{"id": item, "agent": "acc_lead"}); r.failed {
		t.Fatalf("resume: %s", r.text)
	}
	if got := h.stalled("carol", item); len(got) != 0 {
		t.Errorf("stalled after the resume = %v", got)
	}
	if used := h.autonomyUsed(item); used != 5 {
		t.Errorf("a coordinator's resume keeps the counts: %d, want 5", used)
	}
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_resume", map[string]any{"id": item, "agent": "acc_lead"}), "autonomy_spent")

	// Builder's run fails again with the budget spent: all the coordinator
	// could do is refused, so its person is named and told instead.
	h.clearOutbox()
	if got := h.runEnded("fir_3", item, "acc_lead", "failed", "error", "", time.Now().Add(-time.Minute)); got != http.StatusNoContent {
		t.Fatalf("result = %d", got)
	}
	if err := h.pool.QueryRow(context.Background(), "SELECT attention_user_id FROM collab.stalls WHERE item_id = $1", item).Scan(&attention); err != nil || attention != "carol" {
		t.Errorf("a stall past the budget names %q: %v", attention, err)
	}
	if h.stallNotices("carol") != 1 {
		t.Error("carol wasn't told of a stall past the budget")
	}
	for _, row := range h.outbox() {
		if row.kind == "work.agent_stalled" && row.forUser == "acc_close" {
			t.Error("a stall past the budget woke the coordinator")
		}
	}

	// The coordinator itself stalls: its person is named and told.
	other := h.startItem(list, "Ledger export")
	h.backTooOften(mcp, other)
	h.wantStage("carol", other, "", "acc_close", 0)
	h.runEnded("fir_2", other, "acc_close", "skipped", "daily_limit", "", time.Now().Add(-time.Minute))
	if err := h.pool.QueryRow(context.Background(), "SELECT attention_user_id FROM collab.stalls WHERE item_id = $1", other).Scan(&attention); err != nil || attention != "carol" {
		t.Errorf("the coordinator's own mark names %q: %v", attention, err)
	}
	if h.stallNotices("carol") != 2 { // The stall past the budget, then this one.
		t.Error("carol wasn't told of the coordinator's stall")
	}
}

func TestQuestionsGoOnFromTheCoordinator(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.coordinated(5)
	item := h.startItem(list, "Currency rounding")
	q := mustAsk(t, mcp, "acc_lead", item, "acc_test", "Which rounding mode?")

	// The coordinator answers: it is asked first, and woken.
	h.age(q, "61 minutes")
	h.clearOutbox()
	h.sweep()
	if got := questionState(h, "carol", item, q); got["to"] != "acc_close" {
		t.Fatalf("after the agent wait = %v", got)
	}
	woken := false
	for _, row := range h.outbox() {
		woken = woken || (row.kind == "work.asked" && row.forUser == "acc_close")
	}
	if !woken {
		t.Error("the coordinator wasn't woken by work.asked")
	}

	// It doesn't answer either: its person is asked, once.
	h.sweep()
	if got := questionState(h, "carol", item, q); got["to"] != "acc_close" {
		t.Errorf("escalated before the wait = %v", got)
	}
	h.age(q, "61 minutes")
	h.sweep()
	if got := questionState(h, "carol", item, q); got["to"] != "carol" || got["first_to"] != "acc_test" {
		t.Errorf("after the coordinator's wait = %v", got)
	}
	h.age(q, "3 days")
	h.sweep()
	if got := questionState(h, "carol", item, q); got["to"] != "carol" {
		t.Errorf("re-addressed a third time = %v", got)
	}
}

func TestTheCoordinatorEscalatesWhatItDoesNotHold(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.coordinated(5)
	item := h.startItem(list, "Webhook retries")
	h.runEnded("fir_1", item, "acc_lead", "failed", "error", "", time.Now().Add(-time.Minute))

	// Only to the person to escalate to, and only by the coordinator.
	failedWith(t, call(t, mcp, "teammate:acc_close", "work_send", map[string]any{"id": item, "to": "dan", "note": "Take it."}), "forbidden")
	failedWith(t, call(t, mcp, "teammate:acc_test", "work_send", map[string]any{"id": item, "to": "carol", "note": "Take it."}), "forbidden")

	if r := call(t, mcp, "teammate:acc_close", "work_send", map[string]any{"id": item, "to": "carol", "note": "The runner can't reach its model; please check its settings."}); r.failed {
		t.Fatalf("escalate: %s", r.text)
	}
	h.wantStage("carol", item, "", "carol", 0)
	var reason, note string
	if err := h.pool.QueryRow(context.Background(),
		"SELECT detail->>'reason', detail->>'note' FROM collab.events WHERE item_id = $1 AND kind = 'workflow.moved' ORDER BY seq DESC LIMIT 1", item).Scan(&reason, &note); err != nil {
		t.Fatal(err)
	}
	if reason != "coordinator" || !strings.Contains(note, "runner") {
		t.Errorf("the move's reason %q, note %q", reason, note)
	}
	if used := h.autonomyUsed(item); used != 0 {
		t.Errorf("escalating spent the budget: %d", used)
	}
}
