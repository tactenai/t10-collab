package events

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	kitevents "github.com/tactenai/t10-modkit/events"
)

// trigger is every kind collab posts (the manifest's trigger_events).
var trigger = []string{"work.offered", "work.assigned", "work.accepted", "work.declined", "work.commented", "work_group.item_added", "work.asked", "work.answered", "work.resumed"}

// TestPostedJSONUnchanged holds each event kind's posted JSON to what collab's
// own poster sent before the kit's: the same fields, the same values, the same
// fields left out when empty.
func TestPostedJSONUnchanged(t *testing.T) {
	at := time.Date(2026, 12, 12, 8, 30, 0, 123000000, time.UTC)
	cases := []struct {
		name             string
		item, causeGrant string
		chain            []string
		hops             int
		route            bool
	}{
		{"a person's change about an item", "wi_1", "", []string{}, 0, false},
		{"an agent's change with its chain", "wi_2", "grt_b", []string{"grt_a", "grt_b"}, 2, false},
		{"about no item", "", "", nil, 0, false},
		{"an agent's move along the workflow", "wi_3", "grt_b", []string{"grt_a", "grt_b"}, 0, true},
	}
	for _, kind := range trigger {
		for _, c := range cases {
			// Before: collab's own Event, as its poster marshaled it.
			before, _ := json.Marshal(Event{ID: "obx_1", Source: Source, Tenant: "ten_a", Kind: kind, Ref: Ref(c.item),
				For: "acc_lead", Actor: "usr_ada", CauseGrant: c.causeGrant, CauseChain: c.chain, Hops: c.hops, Route: c.route, At: at})
			// After: the body as activity writes it, through a JSON column, and the kit's envelope.
			body, _ := json.Marshal(Body("acc_lead", "usr_ada", c.causeGrant, c.chain, c.hops, c.route))
			after, err := kitevents.Encode(Source, "ten_a", "obx_1", kind, Ref(c.item), at, body)
			if err != nil {
				t.Fatal(err)
			}
			var b, a map[string]any
			_ = json.Unmarshal(before, &b)
			_ = json.Unmarshal(after, &a)
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s, %s:\nbefore %s\n after %s", kind, c.name, before, after)
			}
		}
	}
}
