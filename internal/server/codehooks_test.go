package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"t10-collab/internal/codehost"
	"t10-collab/internal/sweep"
)

const testHookKey = "test-code-hook-key"

// deliver posts a fixture from internal/codehost/testdata/github to a hook,
// signed with secret, as GitHub would.
func (h *harness) deliver(hook, secret, event, delivery, fixture string) (int, map[string]any) {
	h.t.Helper()
	body, err := os.ReadFile("../codehost/testdata/github/" + fixture + ".json")
	if err != nil {
		h.t.Fatal(err)
	}
	return h.deliverBody(hook, codehost.Sign(secret, body), event, delivery, body)
}

func (h *harness) deliverBody(hook, signature, event, delivery string, body []byte) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequest("POST", h.url+"/hooks/v1/code/"+hook, bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", signature)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (h *harness) wantDelivery(hook, secret, event, delivery, fixture string, status int) map[string]any {
	h.t.Helper()
	got, out := h.deliver(hook, secret, event, delivery, fixture)
	if got != status {
		h.t.Fatalf("delivery %s %s = %d, want %d: %v", event, fixture, got, status, out)
	}
	return out
}

const pr42 = "https://github.com/acme/payments-api/pull/42"

// codeTeam is the Payments work group with Build (ada), Review (bob, taking
// checks_failed) and Approve (dan, taking merged and closed), carol leading,
// and a GitHub hook on it. It returns the work group, the hook and its secret.
func (h *harness) codeTeam() (string, string, string) {
	h.t.Helper()
	list, _ := h.gatedTeam()
	build, review, approve := stage("stg_build", "Build", "ada"), stage("stg_review", "Review", "bob"), stage("stg_approve", "Approve", "dan")
	review["on_changes"], review["code_events"] = "stg_build", []string{"checks_failed"}
	approve["on_changes"], approve["code_events"] = "stg_build", []string{"merged", "closed"}
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/workflow", map[string]any{"stages": []map[string]any{build, review, approve}}, http.StatusOK)
	hook := h.want("carol", "POST", "/v1/work-groups/"+list+"/code-hooks", map[string]any{"provider": "github", "name": "payments-api"}, http.StatusCreated)
	return list, hook["id"].(string), hook["secret"].(string)
}

// linkedItem starts an item on the work group, links pull request 42 and
// passes it on until it reaches stage ("Build", "Review" or "Approve").
func (h *harness) linkedItem(list, stageName string) string {
	h.t.Helper()
	item := h.startItem(list, "Refund limits")
	h.want("ada", "POST", "/v1/work-items/"+item+"/links", map[string]any{"url": pr42 + "/", "kind": "pull_request"}, http.StatusCreated)
	for _, step := range []struct{ at, by string }{{"Build", "ada"}, {"Review", "bob"}} {
		if step.at == stageName {
			return item
		}
		h.want(step.by, "POST", advancePath(item), map[string]any{"result": "pass"}, http.StatusOK)
	}
	return item
}

func (h *harness) handoffCount(item string) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), "SELECT count(*) FROM collab.handoffs WHERE item_id = $1", item).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestRajConnectsGitHub(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	path := "/v1/work-groups/" + list + "/code-hooks"
	hook := h.want("carol", "POST", path, map[string]any{"provider": "github", "name": " payments-api "}, http.StatusCreated)
	id, _ := hook["id"].(string)
	if !strings.HasPrefix(id, "hk_") || len(id) != 35 || hook["path"] != "/hooks/v1/code/"+id || hook["name"] != "payments-api" {
		t.Fatalf("hook = %v", hook)
	}
	if secret, _ := hook["secret"].(string); secret != codehost.Secret(testHookKey, acme, id) {
		t.Fatalf("secret = %v", hook["secret"])
	}
	hooks := h.want("ada", "GET", path, nil, http.StatusOK)["hooks"].([]any)
	if len(hooks) != 1 || hooks[0].(map[string]any)["name"] != "payments-api" || hooks[0].(map[string]any)["secret"] != nil {
		t.Fatalf("hooks = %v", hooks)
	}
	var added int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM collab.events WHERE kind = 'work_group.code_hook_added' AND detail->>'work_group_id' = $1", list).Scan(&added); err != nil || added != 1 {
		t.Errorf("the work group's history has %d hook additions: %v", added, err)
	}

	// A sixth hook.
	for i := 2; i <= codehost.MaxHooks; i++ {
		h.want("carol", "POST", path, map[string]any{"provider": "github", "name": "repo"}, http.StatusCreated)
	}
	h.wantError("carol", "POST", path, map[string]any{"provider": "github", "name": "one more"}, http.StatusBadRequest, "too_many_hooks")
	if n := len(h.want("carol", "GET", path, nil, http.StatusOK)["hooks"].([]any)); n != codehost.MaxHooks {
		t.Errorf("the work group has %d hooks", n)
	}
	h.wantError("carol", "POST", path, map[string]any{"provider": "gitlab", "name": "x"}, http.StatusBadRequest, "invalid_request")

	// Removing one: later deliveries answer 404, and the history says so.
	h.want("carol", "DELETE", path+"/"+id, nil, http.StatusNoContent)
	h.want("carol", "DELETE", path+"/"+id, nil, http.StatusNotFound)
	h.wantDelivery(id, hook["secret"].(string), "ping", "d-ping", "ping", http.StatusNotFound)
	var removed int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM collab.events WHERE kind = 'work_group.code_hook_removed' AND detail->>'hook_id' = $1", id).Scan(&removed); err != nil || removed != 1 {
		t.Errorf("the work group's history has %d hook removals: %v", removed, err)
	}
}

func TestAMemberTriesToAddAHook(t *testing.T) {
	h := newHarness(t)
	list, _ := h.gatedTeam()
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/members/eve", map[string]any{"role": "member"}, http.StatusNoContent)
	path := "/v1/work-groups/" + list + "/code-hooks"
	h.wantError("eve", "POST", path, map[string]any{"provider": "github", "name": "payments-api"}, http.StatusForbidden, "forbidden")
	h.wantError("eve", "GET", path, nil, http.StatusForbidden, "forbidden")
	// Someone not on it doesn't learn it's there.
	h.wantError("gus", "GET", path, nil, http.StatusNotFound, "not_found")
}

func TestAForgedMerge(t *testing.T) {
	h := newHarness(t)
	list, hook, _ := h.codeTeam()
	item := h.linkedItem(list, "Approve")
	before := h.handoffCount(item)
	if status, _ := h.deliver(hook, "not-the-secret", "pull_request", "d-forged", "pull_request_merged"); status != http.StatusUnauthorized {
		t.Fatalf("forged = %d", status)
	}
	if status, _ := h.deliverBody(hook, "", "pull_request", "d-unsigned", []byte(`{}`)); status != http.StatusUnauthorized {
		t.Fatalf("unsigned = %d", status)
	}
	h.wantStage("carol", item, "Approve", "dan", 0)
	var kept int
	if err := h.pool.QueryRow(context.Background(), "SELECT count(*) FROM collab.code_deliveries").Scan(&kept); err != nil || kept != 0 {
		t.Errorf("%d deliveries kept from refused requests: %v", kept, err)
	}
	if n := h.handoffCount(item); n != before {
		t.Errorf("hand-offs %d, want %d", n, before)
	}
	// An unknown hook, and a body over 5 MB.
	if status, _ := h.deliver("hk_00000000000000000000000000000000", "x", "ping", "d-1", "ping"); status != http.StatusNotFound {
		t.Errorf("unknown hook = %d", status)
	}
	big := bytes.Repeat([]byte(" "), 5<<20+1)
	if status, _ := h.deliverBody(hook, "sha256=00", "pull_request", "d-big", big); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over 5 MB = %d", status)
	}
}

func TestGitHubsPingAndEventsCollabDoesntRead(t *testing.T) {
	h := newHarness(t)
	_, hook, secret := h.codeTeam()
	h.wantDelivery(hook, secret, "ping", "d-ping", "ping", http.StatusOK)
	h.wantDelivery(hook, secret, "issues", "d-issue", "ping", http.StatusAccepted)
}

func TestTheLeadMergesOnGitHub(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	item := h.linkedItem(list, "Approve")
	out := h.wantDelivery(hook, secret, "pull_request", "d-merge", "pull_request_merged", http.StatusOK)
	if out["outcome"] != "moved" || len(out["items"].([]any)) != 1 {
		t.Fatalf("delivery = %v", out)
	}
	got := h.want("carol", "GET", "/v1/work-items/"+item, nil, http.StatusOK)
	if got["status"] != "done" {
		t.Errorf("status = %v, want done", got["status"])
	}
	last := h.lastHandoff("carol", item)
	if last["result"] != "pass" || last["source"] != "code_host" || last["by"] != hook {
		t.Errorf("last hand-off = %v", last)
	}
	if d := h.lastDetail("carol", item); d["source"] != "code_host" || d["hook_id"] != hook || d["delivery_id"] != "d-merge" || d["code_event"] != "merged" {
		t.Errorf("move detail = %v", d)
	}
	// Earlier hand-offs read as a person's.
	all := h.want("carol", "GET", "/v1/work-items/"+item+"/handoffs", nil, http.StatusOK)["handoffs"].([]any)
	if all[0].(map[string]any)["source"] != "person" {
		t.Errorf("first hand-off = %v", all[0])
	}

	// GitHub redelivers.
	n := h.handoffCount(item)
	if again := h.wantDelivery(hook, secret, "pull_request", "d-merge", "pull_request_merged", http.StatusOK); again["repeated"] != true {
		t.Errorf("redelivery = %v", again)
	}
	if h.handoffCount(item) != n {
		t.Error("the redelivery moved the item again")
	}

	// The owner sees what it did.
	hooks := h.want("carol", "GET", "/v1/work-groups/"+list+"/code-hooks", nil, http.StatusOK)["hooks"].([]any)
	deliveries := hooks[0].(map[string]any)["deliveries"].([]any)
	if len(deliveries) != 1 || deliveries[0].(map[string]any)["outcome"] != "moved" || deliveries[0].(map[string]any)["pull_url"] != pr42 {
		t.Errorf("deliveries = %v", deliveries)
	}
}

func TestCIFailsAfterBuildPassed(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	h.wantDelivery(hook, secret, "pull_request", "d-open", "pull_request_opened", http.StatusOK)
	item := h.linkedItem(list, "Review")
	out := h.wantDelivery(hook, secret, "check_suite", "d-ci", "check_suite_failure", http.StatusOK)
	if out["outcome"] != "moved" {
		t.Fatalf("delivery = %v", out)
	}
	h.wantStage("carol", item, "Build", "ada", 1)
	last := h.lastHandoff("carol", item)
	if note, _ := last["note"].(string); last["result"] != "changes" || last["source"] != "code_host" || !strings.Contains(note, "check suite") ||
		!strings.Contains(note, "https://github.com/acme/payments-api/commit/abc123/checks") {
		t.Errorf("last hand-off = %v", last)
	}
	// The next holder is told, as for any move.
	var told bool
	if err := h.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM collab.notifications n JOIN collab.events e ON e.tenant_id = n.tenant_id AND e.id = n.event_id
		 WHERE n.user_id = 'ada' AND e.kind = 'workflow.moved' AND e.detail->>'source' = 'code_host' AND e.item_id = $1)`, item).Scan(&told); err != nil || !told {
		t.Errorf("ada wasn't told: %v", err)
	}
}

func TestAFailureOnAnOldCommit(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	h.wantDelivery(hook, secret, "pull_request", "d-open", "pull_request_opened", http.StatusOK)
	h.wantDelivery(hook, secret, "pull_request", "d-push", "pull_request_synchronize", http.StatusOK)
	item := h.linkedItem(list, "Review")
	if out := h.wantDelivery(hook, secret, "check_suite", "d-old", "check_suite_failure", http.StatusOK); out["outcome"] != "stale_commit" {
		t.Errorf("delivery = %v", out)
	}
	h.wantStage("carol", item, "Review", "bob", 0)
}

func TestAnEventForAStageThatDoesntListen(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	item := h.linkedItem(list, "Build")
	if out := h.wantDelivery(hook, secret, "pull_request", "d-merge", "pull_request_merged", http.StatusOK); out["outcome"] != "no_stage" {
		t.Errorf("delivery = %v", out)
	}
	h.wantStage("carol", item, "Build", "ada", 0)
	// A check that passed says nothing.
	if out := h.wantDelivery(hook, secret, "check_suite", "d-green", "check_suite_success", http.StatusOK); out["outcome"] != "ignored" {
		t.Errorf("delivery = %v", out)
	}
}

func TestAnItemOnAnotherWorkGroup(t *testing.T) {
	h := newHarness(t)
	_, hook, secret := h.codeTeam()
	other, otherHook, _ := h.codeTeam()
	_ = otherHook
	item := h.linkedItem(other, "Approve")
	if out := h.wantDelivery(hook, secret, "pull_request", "d-merge", "pull_request_merged", http.StatusOK); out["outcome"] != "no_item" {
		t.Errorf("delivery = %v", out)
	}
	h.wantStage("carol", item, "Approve", "dan", 0)
}

func TestClosedWithoutMergingGoesToTheLead(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	item := h.linkedItem(list, "Approve")
	h.wantDelivery(hook, secret, "pull_request", "d-close", "pull_request_closed", http.StatusOK)
	h.wantStage("carol", item, "", "carol", 0)
	if last := h.lastHandoff("carol", item); last["result"] != "lead" || last["source"] != "code_host" {
		t.Errorf("last hand-off = %v", last)
	}
	if d := h.lastDetail("carol", item); d["reason"] != "pull_request_closed" {
		t.Errorf("move detail = %v", d)
	}
}

func TestTheWorkGroupIsArchived(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	h.want("carol", "PATCH", "/v1/work-groups/"+list, map[string]any{"archived": true}, http.StatusOK)
	h.wantDelivery(hook, secret, "ping", "d-ping", "ping", http.StatusNotFound)
}

func TestAHookOutlivesItsMaker(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	// ada added nothing; carol added the hook, and stops being an owner.
	h.want("carol", "PUT", "/v1/work-groups/"+list+"/members/carol", map[string]any{"role": "member"}, http.StatusNoContent)
	h.wantDelivery(hook, secret, "ping", "d-ping", "ping", http.StatusOK)
}

func TestHooksWithoutAKey(t *testing.T) {
	ts := httptest.NewServer(New(Deps{Verifier: tokens{}}).Handler())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/hooks/v1/code/hk_1", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("delivery without a key = %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/v1/work-groups/lst_1/code-hooks", strings.NewReader(`{"provider":"github","name":"x"}`))
	req.Header.Set("Authorization", "Bearer "+acme+"/carol")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("adding a hook without a key = %d", resp.StatusCode)
	}
}

func TestTheSweepForgetsOldDeliveries(t *testing.T) {
	h := newHarness(t)
	_, hook, secret := h.codeTeam()
	h.wantDelivery(hook, secret, "pull_request", "d-old", "pull_request_opened", http.StatusOK)
	h.wantDelivery(hook, secret, "pull_request", "d-new", "pull_request_synchronize", http.StatusOK)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, "UPDATE collab.code_deliveries SET created_at = now() - interval '8 days' WHERE delivery_id = 'd-old'"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, "UPDATE collab.code_pulls SET updated_at = now() - interval '91 days'"); err != nil {
		t.Fatal(err)
	}
	if err := sweep.New(h.pool, h.org).Once(ctx); err != nil {
		t.Fatal(err)
	}
	var deliveries, pulls int
	if err := h.pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM collab.code_deliveries), (SELECT count(*) FROM collab.code_pulls)").Scan(&deliveries, &pulls); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 || pulls != 0 {
		t.Errorf("after the sweep: %d deliveries, %d pull request heads; want 1 and 0", deliveries, pulls)
	}
}

// The holder at Review knows a failing check sends the item back without
// them, and the holder at Build sees the code host made the move.
func TestTheBriefShowsCodeEvents(t *testing.T) {
	h := newHarness(t)
	list, hook, secret := h.codeTeam()
	item := h.linkedItem(list, "Review")
	b := h.want("bob", "GET", "/v1/work-items/"+item+"/brief", nil, http.StatusOK)
	ce, _ := b["stage"].(map[string]any)["code_events"].(map[string]any)
	if ce == nil || strs(ce["events"])[0] != "checks_failed" || !strings.Contains(ce["says"].(string), "goes back to Build without you") {
		t.Fatalf("Review's code events = %v", b["stage"])
	}
	// work_workflow's place carries the stage's code_events too.
	wf := h.want("bob", "GET", "/v1/work-items/"+item, nil, http.StatusOK)["workflow"].(map[string]any)
	if got := strs(wf["stage"].(map[string]any)["code_events"]); len(got) != 1 || got[0] != "checks_failed" {
		t.Errorf("the place's stage = %v", wf["stage"])
	}

	h.wantDelivery(hook, secret, "check_run", "d-run", "check_run_timed_out", http.StatusOK)
	b = h.want("ada", "GET", "/v1/work-items/"+item+"/brief", nil, http.StatusOK)
	if hf := b["handoff"].(map[string]any); hf["by"] != hook || hf["by_kind"] != "code_host" || !strings.Contains(hf["note"].(string), "unit tests") {
		t.Errorf("Build's hand-off = %v", hf)
	}
	if b["stage"].(map[string]any)["code_events"] != nil {
		t.Errorf("Build takes no code events: %v", b["stage"])
	}
}
