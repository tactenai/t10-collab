// Package events posts collab.outbox to t10-automations with t10-modkit/events:
// one event per agent account an item's change concerns, such as work offered
// to an agent teammate. Rows commit with the change and are posted at least
// once, in order per item, so t10-automations drops repeats by ID. A row not
// delivered within a day is dropped with an error line.
package events

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	kitevents "github.com/tactenai/t10-modkit/events"
	"github.com/tactenai/t10-modkit/svcauth"

	"t10-collab/internal/telemetry"
)

// Source is collab's service account, which automations checks.
const Source = "t10-collab"

// Event is what t10-automations receives from collab: the kit's envelope with
// Body's fields beside it. Ref names the record as <module>:<type>:<id>.
type Event struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Tenant string `json:"tenant"`
	Kind   string `json:"kind"`
	Ref    string `json:"ref,omitempty"`
	// For is the agent account the event concerns.
	For   string `json:"for"`
	Actor string `json:"actor"`
	// CauseGrant is the grant of the run that caused it, when an agent did, and
	// CauseChain that grant's chain, root first, which holds the grant the run
	// was started with.
	CauseGrant string   `json:"cause_grant,omitempty"`
	CauseChain []string `json:"cause_chain,omitempty"`
	// Hops counts agent sends, or agent comments if more, on the item since a
	// person last acted on it.
	Hops int `json:"hops"`
	// Route marks a move along the item's workflow: a person set that route and
	// its rounds bound its loops, so t10-automations takes Hops as sent instead
	// of counting on from the run that caused it.
	Route bool      `json:"route,omitempty"`
	At    time.Time `json:"at"`
}

// Ref names an item as the event's record, or nothing for an event about none.
func Ref(itemID string) string {
	if itemID == "" {
		return ""
	}
	return "collab:work_item:" + itemID
}

// Body is what collab posts beside the kit's envelope. The payload holds only
// IDs: an automation's run reads the item through its tools, under its own
// rights. For is the agent account it concerns; CauseGrant the grant of the run
// that caused it, when an agent did, with CauseChain that grant's chain, root
// first; Hops the agent sends, or comments if more, since a person last acted;
// Route, a move along the item's workflow, whose hops start again.
func Body(forUser, actor, causeGrant string, causeChain []string, hops int, route bool) map[string]any {
	body := map[string]any{"for": forUser, "actor": actor, "hops": hops}
	if route {
		body["route"] = true
	}
	if causeGrant != "" {
		body["cause_grant"] = causeGrant
	}
	if len(causeChain) > 0 {
		body["cause_chain"] = causeChain
	}
	return body
}

// New builds the poster for t10-automations at url. With no url, rows are
// marked sent on each pass, so a stack without t10-automations keeps no
// growing outbox.
func New(pool *pgxpool.Pool, url string, token func(context.Context) (string, error)) *kitevents.Poster {
	return &kitevents.Poster{
		Pool: pool, Outbox: kitevents.Outbox{Schema: "collab", Table: "outbox"}, Source: Source,
		URL: url, Tokens: svcauth.Func(token), Logged: telemetry.WithTenant, LogFields: []string{"for", "actor"},
	}
}
