package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// opsToken is t10-ops' service token in the test verifier.
const opsToken = "svc-ops"

// opsReaders is AUDIT_READERS naming t10-ops.
var opsReaders = []string{"t10-ops"}

// audit reads path with token from a copy of the server whose AuditReaders
// are readers.
func (h *harness) audit(readers []string, token, path string) (int, []byte) {
	h.t.Helper()
	s := h.server
	s.Verifier = agents{}
	s.AuditReaders = readers
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// Only a service token from an account on AUDIT_READERS reaches the route;
// everything else, and everything while the list is empty, gets 404.
func TestTheAuditRouteTakesOnlyItsReaders(t *testing.T) {
	h := newHarness(t)
	item := h.item("ada")
	path := "/v1/audit/work-items/" + item
	for _, c := range []struct {
		readers []string
		token   string
	}{
		{nil, ""}, {nil, opsToken}, {nil, acme + "/ada"},
		{opsReaders, ""}, {opsReaders, "wrong"}, {opsReaders, acme + "/ada"}, {opsReaders, "agent-assistant"},
		{opsReaders, "svc-memory"},
	} {
		if status, _ := h.audit(c.readers, c.token, path); status != http.StatusNotFound {
			t.Errorf("readers %v, token %q: %d", c.readers, c.token, status)
		}
	}
	if status, _ := h.audit(opsReaders, opsToken, "/v1/audit/work-items/wi_unknown"); status != http.StatusNotFound {
		t.Errorf("an unknown item: %d", status)
	}
	if status, _ := h.audit(opsReaders, opsToken, path); status != http.StatusOK {
		t.Errorf("t10-ops' token: %d", status)
	}
	// The old route is gone.
	if status, _ := h.audit(opsReaders, opsToken, "/audit/work-items/"+item); status != http.StatusNotFound {
		t.Errorf("the old route: %d", status)
	}
}

// A task at Review, held by an agent account that asked the lead a question:
// the facts name the stage, the holder, the hand-off that brought it there and
// the open question, and none of the words people and agents wrote.
func TestAStalledItemsFacts(t *testing.T) {
	h := newHarness(t)
	list, mcp := h.deliveryTeam(3)
	words := []string{"Secret refund title", "Please build this secret", "built in secret", "https://git.example.com/secret/pull/9", "Which secret quarter?", "A secret comment"}
	item := h.want("carol", "POST", "/v1/work-items", map[string]any{"title": words[0], "work_group_id": list}, http.StatusCreated)["id"].(string)
	h.want("carol", "POST", "/v1/work-items/"+item+"/stage", map[string]any{"note": words[1]}, http.StatusOK)
	h.want("carol", "POST", "/v1/work-items/"+item+"/comments", map[string]any{"body": words[5]}, http.StatusCreated)
	mustAdvance(t, mcp, "acc_lead", item, "pass", words[2], map[string]any{"pull_request": words[3], "tests": "passed"})
	q := mustAsk(t, mcp, "acc_close", item, "carol", words[4])

	status, body := h.audit(opsReaders, opsToken, "/v1/audit/work-items/"+item)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	for _, w := range append(words, "git.example.com") {
		if strings.Contains(string(body), w) {
			t.Errorf("the facts hold %q: %s", w, body)
		}
	}
	var facts struct {
		At        string   `json:"at"`
		Service   string   `json:"service"`
		Action    string   `json:"action"`
		Outcome   string   `json:"outcome"`
		Tenant    string   `json:"tenant"`
		WorkGroup string   `json:"work_group"`
		Stage     string   `json:"stage"`
		StageName string   `json:"stage_name"`
		Owners    []string `json:"owners"`
		Handoffs  []struct {
			From, To, Result, By, For string
			Outputs                   []string
		} `json:"handoffs"`
		Questions []struct {
			ID, Asker, To, State string
			AskedAt              string `json:"asked_at"`
		} `json:"questions"`
		Offers []map[string]any               `json:"offers"`
		Events []struct{ Kind, Actor string } `json:"events"`
	}
	if err := json.Unmarshal(body, &facts); err != nil {
		t.Fatal(err)
	}
	if facts.At == "" || facts.Service != "t10-collab" || facts.Action != "work_item.state" || facts.Outcome != "ok" {
		t.Errorf("the shared fields = %s", body)
	}
	if facts.Tenant != acme || facts.WorkGroup != list || facts.Stage != "stg_review" || facts.StageName != "Review" ||
		len(facts.Owners) != 1 || facts.Owners[0] != "acc_close" {
		t.Errorf("the item = %s", body)
	}
	last := facts.Handoffs[len(facts.Handoffs)-1]
	if last.From != "stg_build" || last.To != "stg_review" || last.Result != "pass" || last.By != "acc_lead" || last.For != "acc_close" ||
		strings.Join(last.Outputs, ",") != "pull_request,tests" {
		t.Errorf("the hand-off = %+v", last)
	}
	if len(facts.Questions) != 1 || facts.Questions[0].ID != q || facts.Questions[0].State != "open" ||
		facts.Questions[0].Asker != "acc_close" || facts.Questions[0].To != "carol" || facts.Questions[0].AskedAt == "" {
		t.Errorf("the questions = %+v", facts.Questions)
	}
	if len(facts.Offers) == 0 || len(facts.Events) == 0 || facts.Events[0].Kind != "question.asked" {
		t.Errorf("offers %v, events %v", facts.Offers, facts.Events)
	}
}
