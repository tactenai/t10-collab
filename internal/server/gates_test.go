package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// gatedTeam is a work group carol owns, with ada, bob and dan as owners too,
// so they hold stages without agreeing, and the three agent teammates on it
// taking its work.
func (h *harness) gatedTeam() (string, string) {
	h.t.Helper()
	list, mcp := h.workflowTeam()
	for _, person := range []string{"ada", "bob", "dan"} {
		h.want("carol", "PUT", "/v1/work-groups/"+list+"/members/"+person, map[string]any{"role": "owner"}, http.StatusNoContent)
	}
	for _, agent := range []string{"acc_lead", "acc_close", "acc_test"} {
		h.want("eve", "PUT", "/v1/admin/agents/"+agent+"/intake", map[string]any{"work_groups": []string{list}}, http.StatusOK)
	}
	return list, mcp
}

func testsOutput(required bool) map[string]any {
	out := map[string]any{"type": "object", "properties": map[string]any{
		"tests": map[string]any{"type": "string", "enum": []string{"passed", "failed"}, "title": "Tests"},
	}}
	if required {
		out["required"] = []string{"tests"}
	}
	return out
}

func stage(id, name string, holders ...string) map[string]any {
	return map[string]any{"id": id, "name": name, "holders": holders}
}

func (h *harness) startItem(list, title string) string {
	h.t.Helper()
	item := h.want("carol", "POST", "/v1/work-items", map[string]any{"title": title, "work_group_id": list}, http.StatusCreated)["id"].(string)
	h.want("carol", "POST", "/v1/work-items/"+item+"/stage", map[string]any{}, http.StatusOK)
	return item
}

func (h *harness) lastHandoff(reader, item string) map[string]any {
	h.t.Helper()
	all := h.want(reader, "GET", "/v1/work-items/"+item+"/handoffs", nil, http.StatusOK)["handoffs"].([]any)
	return all[len(all)-1].(map[string]any)
}

func (h *harness) lastDetail(reader, item string) map[string]any {
	h.t.Helper()
	events := h.want(reader, "GET", "/v1/work-items/"+item+"/events", nil, http.StatusOK)["events"].([]any)
	return events[len(events)-1].(map[string]any)["detail"].(map[string]any)
}

func advancePath(item string) string { return "/v1/work-items/" + item + "/advance" }

func TestSavingChecksGates(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	path := "/v1/work-groups/" + list + "/workflow"

	agentOnPeopleOnly := []map[string]any{stage("stg_build", "Build", "ada"), stage("stg_approve", "Approve", "carol", "acc_lead")}
	agentOnPeopleOnly[1]["people_only"] = true
	h.wantError("carol", "PUT", path, map[string]any{"stages": agentOnPeopleOnly}, http.StatusBadRequest, "invalid_workflow")

	twoWithOne := []map[string]any{stage("stg_build", "Build", "ada"), stage("stg_approve", "Approve", "carol")}
	twoWithOne[1]["people_only"], twoWithOne[1]["approvals"] = true, 2
	h.wantError("carol", "PUT", path, map[string]any{"stages": twoWithOne}, http.StatusBadRequest, "invalid_workflow")

	// A workflow saved without gates reads skip_by anyone.
	wf := h.want("carol", "PUT", path, map[string]any{"stages": []map[string]any{stage("stg_build", "Build", "ada")}}, http.StatusOK)
	if st := wf["stages"].([]any)[0].(map[string]any); st["skip_by"] != "anyone" || st["people_only"] != nil {
		t.Errorf("a stage without gates = %v", st)
	}
}

func TestSeparationOfDuties(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	path := "/v1/work-groups/" + list + "/workflow"
	route := []map[string]any{stage("stg_build", "Build", "ada"), stage("stg_approve", "Approve", "ada", "bob")}
	route[1]["not_held_by"] = []string{"stg_build"}
	h.want("carol", "PUT", path, map[string]any{"stages": route}, http.StatusOK)

	// The builder is also an approver: Approve goes to bob, though ada has
	// fewer open items and came first.
	item := h.startItem(list, "Second approver")
	h.want("ada", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
	h.wantStage("carol", item, "Approve", "bob", 0)

	// An owner who built it, come in by other means such as a share, can't
	// pass it.
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO collab.work_item_owners (tenant_id, item_id, user_id, added_by) VALUES ($1, $2, 'ada', 'bob')", acme, item); err != nil {
		t.Fatal(err)
	}
	if owners := strs(h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["owners"]); !slices.Contains(owners, "ada") {
		t.Fatalf("ada doesn't own it: %v", owners)
	}
	h.wantError("ada", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusForbidden, "separation_of_duties")

	// Nobody else can approve: the lead gets it.
	route[1]["holders"] = []string{"ada"}
	h.want("carol", "PUT", path, map[string]any{"stages": route}, http.StatusOK)
	other := h.startItem(list, "Refund limits")
	h.want("ada", "POST", advancePath(other), map[string]any{"result": "pass"}, http.StatusOK)
	h.wantStage("carol", other, "", "carol", 0)
	if last := h.lastHandoff("carol", other); last["result"] != "lead" {
		t.Errorf("last hand-off = %v", last)
	}
	if d := h.lastDetail("carol", other); d["reason"] != "separation_of_duties" {
		t.Errorf("move detail = %v", d)
	}
}

func TestApprovalsWaitForThatManyPeople(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	route := []map[string]any{stage("stg_build", "Build", "carol"), stage("stg_approve", "Approve", "bob", "dan", "ada")}
	route[1]["people_only"], route[1]["approvals"], route[1]["on_changes"] = true, 2, "stg_build"
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{"stages": route}, http.StatusOK)

	item := h.startItem(list, "Second approver")
	h.want("carol", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
	// Every eligible approver holds it.
	read := h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)
	if owners := strs(read["owners"]); len(owners) != 3 || !slices.Contains(owners, "bob") || !slices.Contains(owners, "dan") || !slices.Contains(owners, "ada") {
		t.Fatalf("owners at Approve = %v", owners)
	}

	h.want("bob", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
	place := h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["workflow"].(map[string]any)
	if st := place["stage"].(map[string]any); st["name"] != "Approve" {
		t.Fatalf("after one approval the item is at %v", st["name"])
	}
	if a := place["approvals"].(map[string]any); a["needed"].(float64) != 2 || !slices.Equal(strs(a["given"]), []string{"bob"}) {
		t.Errorf("approvals = %v", a)
	}
	if last := h.lastHandoff("carol", item); last["result"] != "approved" || last["by"] != "bob" {
		t.Errorf("last hand-off = %v", last)
	}
	h.wantError("bob", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusConflict, "already_approved")

	h.want("dan", "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
	if got := h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["status"]; got != "done" {
		t.Errorf("status after two approvals = %v", got)
	}
	if last := h.lastHandoff("carol", item); last["result"] != "pass" || !slices.Equal(strs(last["approvers"]), []string{"bob", "dan"}) {
		t.Errorf("last hand-off = %v", last)
	}

	// One sends it back: approvals start again.
	again := h.startItem(list, "Refund limits")
	h.want("carol", "POST", advancePath(again), map[string]any{"result": "pass"}, http.StatusOK)
	h.want("bob", "POST", advancePath(again), map[string]any{"result": "pass"}, http.StatusOK)
	h.want("ada", "POST", advancePath(again), map[string]any{"result": "changes", "note": "the limit is wrong"}, http.StatusOK)
	h.wantStage("carol", again, "Build", "carol", 1)
	h.want("carol", "POST", advancePath(again), map[string]any{"result": "pass"}, http.StatusOK)
	place = h.want("carol", "GET", "/v1/work-items/"+again, nil, http.StatusOK)["workflow"].(map[string]any)
	if a := place["approvals"].(map[string]any); len(strs(a["given"])) != 0 {
		t.Errorf("approvals after coming back = %v", a)
	}
}

func TestPassIfAndPeopleOnly(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.gatedTeam()
	route := []map[string]any{
		stage("stg_build", "Build", "acc_lead"), stage("stg_test", "Test", "acc_test"), stage("stg_approve", "Approve", "carol"),
	}
	route[0]["outputs"], route[0]["pass_if"] = testsOutput(true), []map[string]any{{"field": "output.tests", "in": []string{"passed"}}}
	route[1]["outputs"], route[1]["pass_if"], route[1]["on_changes"] = testsOutput(false), []map[string]any{{"field": "output.tests", "in": []string{"passed"}}}, "stg_build"
	route[2]["people_only"] = true
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{"stages": route}, http.StatusOK)

	item := h.startItem(list, "Second approver")
	// Builder reads its brief: the stage's gates show pass_if.
	brief := call(t, mcp, "teammate:acc_lead", "work_brief", map[string]any{"id": item})
	if brief.failed {
		t.Fatal(brief.text)
	}
	gates := brief.data["stage"].(map[string]any)["gates"].(map[string]any)
	if passIf, _ := gates["pass_if"].([]any); len(passIf) != 1 || passIf[0].(map[string]any)["field"] != "output.tests" || gates["skip_by"] != "anyone" {
		t.Errorf("brief's gates = %v", gates)
	}
	// Builder passes with failed tests.
	r := call(t, mcp, "teammate:acc_lead", "work_advance", map[string]any{"id": item, "result": "pass", "output": map[string]any{"tests": "failed"}})
	if !r.failed || !strings.Contains(r.text, "gate_failed") || !strings.Contains(r.text, "tests must be passed") {
		t.Errorf("a pass with failed tests = %v %s", r.failed, r.text)
	}
	h.wantStage("carol", item, "Build", "acc_lead", 0)
	status, body := h.request(acme+"/acc_lead", "POST", advancePath(item), map[string]any{"result": "pass", "output": map[string]any{"tests": "failed"}})
	if fields, _ := body["fields"].(map[string]any); status != http.StatusConflict || body["error"] != "gate_failed" || fields["tests"] == nil {
		t.Errorf("route answer = %d %v", status, body)
	}
	if r := call(t, mcp, "teammate:acc_lead", "work_advance", map[string]any{"id": item, "result": "pass", "output": map[string]any{"tests": "passed"}}); r.failed {
		t.Fatal(r.text)
	}
	// Tester sends back with failed tests: pass_if doesn't hold changes.
	if r := call(t, mcp, "teammate:acc_test", "work_advance", map[string]any{"id": item, "result": "changes", "note": "e2e fails", "output": map[string]any{"tests": "failed"}}); r.failed {
		t.Fatal(r.text)
	}
	h.wantStage("carol", item, "Build", "acc_lead", 1)

	// An agent that owns an item at a people-only stage can't move it.
	h.want("carol", "POST", "/v1/work-items/"+item+"/stage", map[string]any{"stage": "stg_approve"}, http.StatusOK)
	h.wantStage("carol", item, "Approve", "carol", 0)
	h.want("carol", "POST", "/v1/work-items/"+item+"/send", map[string]any{"to": "acc_lead", "mode": "share"}, http.StatusCreated)
	r = call(t, mcp, "teammate:acc_lead", "work_advance", map[string]any{"id": item, "result": "pass"})
	if !r.failed || !strings.Contains(r.text, "people_only") {
		t.Errorf("an agent's pass at a people-only stage = %v %s", r.failed, r.text)
	}
	if st := h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["workflow"].(map[string]any)["stage"].(map[string]any); st["name"] != "Approve" {
		t.Errorf("item left Approve: %v", st)
	}
}

func TestCheckedWays(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.gatedTeam()
	kind := map[string]any{"type": "object", "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"bug", "feature"}},
	}, "required": []string{"kind"}}
	route := []map[string]any{
		stage("stg_triage", "Triage", "acc_lead"), stage("stg_hotfix", "Hotfix", "carol"), stage("stg_fix", "Fix", "carol"),
		stage("stg_design", "Design", "carol"), stage("stg_ship", "Ship", "carol"),
	}
	route[0]["outputs"] = kind
	route[0]["next"] = []map[string]any{
		{"stage": "stg_hotfix", "if": map[string]any{"field": "item.priority", "in": []string{"high"}}},
		{"stage": "stg_fix", "if": map[string]any{"field": "output.kind", "in": []string{"bug"}}},
		{"stage": "stg_design"},
	}
	route[1]["next"] = []map[string]any{{"stage": "stg_ship"}}
	route[2]["next"] = []map[string]any{{"stage": "stg_ship"}}
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{"stages": route}, http.StatusOK)

	newItem := func(title, priority string) string {
		item := h.want("carol", "POST", "/v1/work-items", map[string]any{"title": title, "priority": priority, "work_group_id": list}, http.StatusCreated)["id"].(string)
		h.want("carol", "POST", "/v1/work-items/"+item+"/stage", map[string]any{}, http.StatusOK)
		return item
	}
	place := h.want("carol", "GET", "/v1/work-items/"+newItem("Look", "normal"), nil, http.StatusOK)["workflow"].(map[string]any)
	if place["checked"] != true {
		t.Errorf("place at a checked split = %v", place)
	}

	urgent := newItem("Refunds fail", "high")
	if r := call(t, mcp, "teammate:acc_lead", "work_advance", map[string]any{"id": urgent, "result": "pass", "output": map[string]any{"kind": "bug"}}); r.failed {
		t.Fatal(r.text)
	}
	h.wantStage("carol", urgent, "Hotfix", "carol", 0)
	if d := h.lastDetail("carol", urgent); d["if"] == nil {
		t.Errorf("move detail = %v", d)
	}

	feature := newItem("Refund export", "normal")
	h.want("acc_lead", "POST", advancePath(feature), map[string]any{"result": "pass", "output": map[string]any{"kind": "feature"}}, http.StatusOK)
	h.wantStage("carol", feature, "Design", "carol", 0)

	bug := newItem("Rounding", "normal")
	h.wantError("acc_lead", "POST", advancePath(bug), map[string]any{"result": "pass", "to": "stg_design", "output": map[string]any{"kind": "bug"}}, http.StatusConflict, "way_mismatch")
	h.wantStage("carol", bug, "Triage", "acc_lead", 0)
}

func TestOnlyPeopleSkipAStageWithSkipByPeople(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.gatedTeam()
	path := "/v1/work-groups/" + list + "/workflow"
	route := []map[string]any{stage("stg_review", "Review", "acc_close"), stage("stg_test", "Test", "acc_test"), stage("stg_approve", "Approve", "carol")}
	route[1]["skip_when"], route[1]["skip_by"] = "only docs changed", "people"
	h.want("carol", "PUT", path, map[string]any{"stages": route}, http.StatusOK)

	item := h.startItem(list, "Fix a typo")
	got := call(t, mcp, "teammate:acc_close", "work_workflow", map[string]any{"id": item})
	if skip, _ := got.data["workflow"].(map[string]any)["skip"].([]any); len(skip) != 0 {
		t.Errorf("an agent is offered skips %v", skip)
	}
	h.wantError("acc_close", "POST", advancePath(item), map[string]any{"result": "pass", "to": "stg_approve", "note": "docs only"}, http.StatusForbidden, "people_only")
	h.wantStage("carol", item, "Review", "acc_close", 0)

	// A person skips it.
	route[0]["holders"] = []string{"bob"}
	h.want("carol", "PUT", path, map[string]any{"stages": route}, http.StatusOK)
	person := h.startItem(list, "Fix another typo")
	h.want("bob", "POST", advancePath(person), map[string]any{"result": "pass", "to": "stg_approve", "note": "docs only"}, http.StatusOK)
	h.wantStage("carol", person, "Approve", "carol", 0)
	if d := h.lastDetail("carol", person); !slices.Equal(strs(d["skipped"]), []string{"stg_test"}) {
		t.Errorf("move detail = %v", d)
	}
}

// TestWorkflowMovesAreMarkedRoute: an agent's move along the workflow tells
// t10-automations it's a route move, so a route of agents isn't cut short by
// the hop limit; a plain send between agents isn't one.
func TestWorkflowMovesAreMarkedRoute(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.gatedTeam()
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{"stages": []map[string]any{
		stage("stg_build", "Build", "acc_lead"), stage("stg_review", "Review", "acc_close"), stage("stg_test", "Test", "acc_test"),
	}}, http.StatusOK)
	item := h.startItem(list, "Route marks")
	if r := call(t, mcp, "teammate:acc_lead", "work_advance", map[string]any{"id": item, "result": "pass", "note": "built"}); r.failed {
		t.Fatalf("pass = %v", r)
	}
	if r := call(t, mcp, "teammate:acc_close", "work_advance", map[string]any{"id": item, "result": "pass", "note": "reviewed"}); r.failed {
		t.Fatalf("pass = %v", r)
	}
	rows, err := h.pool.Query(context.Background(), "SELECT for_user_id, hops, body FROM collab.outbox WHERE kind = 'work.assigned' ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var moves []string
	for rows.Next() {
		var forUser string
		var hops int
		var body map[string]any
		if err := rows.Scan(&forUser, &hops, &body); err != nil {
			t.Fatal(err)
		}
		if body["route"] != true || hops != 0 {
			t.Errorf("the move to %s: hops %d, body %v", forUser, hops, body)
		}
		moves = append(moves, forUser)
	}
	if !slices.Equal(moves, []string{"acc_lead", "acc_close", "acc_test"}) {
		t.Errorf("moves told %v", moves)
	}
	// A plain send isn't a route move.
	other := h.want("carol", "POST", "/v1/work-items", map[string]any{"title": "Plain send"}, http.StatusCreated)["id"].(string)
	h.want("carol", "POST", "/v1/work-items/"+other+"/send", map[string]any{"to": "acc_lead"}, http.StatusCreated)
	var body map[string]any
	if err := h.pool.QueryRow(context.Background(), "SELECT body FROM collab.outbox WHERE item_id = $1 ORDER BY seq DESC LIMIT 1", other).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["route"]; ok {
		t.Errorf("a send's body = %v", body)
	}
}
