package codehost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tactenai/t10-modkit/ids"

	"t10-collab/internal/activity"
	"t10-collab/internal/offers"
	"t10-collab/internal/policy"
	"t10-collab/internal/workgroups"
)

const (
	// MaxHooks is how many hooks a work group may have.
	MaxHooks = 5
	maxName  = 100
	// recentDeliveries is how many deliveries a hook's list shows.
	recentDeliveries = 10
	// PerMinute is how many deliveries a hook takes a minute.
	PerMinute = 60
	// DeliveriesKept is how long a taken delivery is kept.
	DeliveriesKept = 7 * 24 * time.Hour
	// PullsKept is how long a pull request's head is kept with no new one.
	PullsKept = 90 * 24 * time.Hour
	// PathPrefix is where deliveries arrive, followed by the hook's ID.
	PathPrefix = "/hooks/v1/code/"
)

// Outcomes of a delivery.
const (
	OutcomeMoved   = "moved"
	OutcomeNoItem  = "no_item"
	OutcomeNoStage = "no_stage"
	OutcomeStale   = "stale_commit"
	OutcomeIgnored = "ignored"
)

var (
	// ErrNoKey means CODE_HOOK_KEY isn't set: the hook routes answer 503.
	ErrNoKey = errors.New("code host hooks aren't set up on this deployment")
	// ErrInvalid means a hook to add isn't valid: a provider other than
	// github, or a name empty or over 100 characters.
	ErrInvalid = errors.New("a hook needs provider github and a name of 1 to 100 characters")
	// ErrTooMany means the work group already has MaxHooks hooks.
	ErrTooMany = errors.New("a work group has at most 5 code host hooks")
	// ErrArchived means the work group is archived.
	ErrArchived = errors.New("the work group is archived")
	// ErrUnsigned means a delivery's signature isn't the hook's.
	ErrUnsigned = errors.New("the delivery isn't signed with the hook's secret")
	// ErrRateLimited means the hook took PerMinute deliveries this minute.
	ErrRateLimited = errors.New("too many deliveries to this hook: GitHub retries")
	// ErrNoDelivery means a delivery has no X-GitHub-Delivery.
	ErrNoDelivery = errors.New("a delivery needs X-GitHub-Delivery")
)

// Hook is a work group's code host hook. Its secret is only in the answer to
// adding it.
type Hook struct {
	ID          string     `json:"id"`
	WorkGroupID string     `json:"work_group_id"`
	Provider    string     `json:"provider"`
	Name        string     `json:"name"`
	Path        string     `json:"path"`
	CreatedBy   string     `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	Secret      string     `json:"secret,omitempty"`
	Deliveries  []Delivery `json:"deliveries"`
}

// Delivery is one delivery a hook took, and what it did.
type Delivery struct {
	ID      string    `json:"id"`
	Event   string    `json:"event"`
	PullURL string    `json:"pull_url,omitempty"`
	Outcome string    `json:"outcome"`
	Items   []string  `json:"items"`
	At      time.Time `json:"at"`
}

// Service keeps hooks and takes their deliveries.
type Service struct {
	pool   *pgxpool.Pool
	key    string
	offers *offers.Service
	limit  *limiter
}

// NewService builds a Service. An empty key turns hooks off.
func NewService(pool *pgxpool.Pool, key string, o *offers.Service) *Service {
	return &Service{pool: pool, key: key, offers: o, limit: &limiter{seen: map[string][]time.Time{}}}
}

// Enabled reports whether CODE_HOOK_KEY is set.
func (s *Service) Enabled() bool { return s != nil && s.key != "" }

// Add adds a hook to a work group, for one of its owners, and returns it with
// its secret, which no later read carries.
func (s *Service) Add(ctx context.Context, c policy.Caller, workGroupID, provider, name string) (Hook, error) {
	if !s.Enabled() {
		return Hook{}, ErrNoKey
	}
	name = strings.TrimSpace(name)
	if provider != ProviderGitHub || name == "" || utf8.RuneCountInString(name) > maxName {
		return Hook{}, ErrInvalid
	}
	h := Hook{ID: ids.New("hk"), WorkGroupID: workGroupID, Provider: provider, Name: name, CreatedBy: c.UserID, Deliveries: []Delivery{}}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := workgroups.LockOwned(ctx, tx, c, workGroupID); err != nil {
			return err
		}
		var archived bool
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT g.archived_at IS NOT NULL,
			        (SELECT count(*) FROM collab.code_hooks h WHERE h.tenant_id = g.tenant_id AND h.work_group_id = g.id AND h.removed_at IS NULL)
			 FROM collab.work_groups g WHERE g.tenant_id = $1 AND g.id = $2`, c.TenantID, workGroupID).Scan(&archived, &n); err != nil {
			return fmt.Errorf("read work group: %w", err)
		}
		if archived {
			return ErrArchived
		}
		if n >= MaxHooks {
			return ErrTooMany
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO collab.code_hooks (tenant_id, id, work_group_id, provider, name, created_by) VALUES ($1, $2, $3, $4, $5, $6)
			 RETURNING created_at`, c.TenantID, h.ID, workGroupID, provider, name, c.UserID).Scan(&h.CreatedAt); err != nil {
			return fmt.Errorf("add hook: %w", err)
		}
		return activity.Record(ctx, tx, c, activity.Change{Kind: "work_group.code_hook_added",
			Detail: map[string]any{"work_group_id": workGroupID, "hook_id": h.ID, "provider": provider, "name": name}})
	})
	if err != nil {
		return Hook{}, err
	}
	h.Path = PathPrefix + h.ID
	h.Secret = Secret(s.key, c.TenantID, h.ID)
	return h, nil
}

// List returns a work group's hooks with their recent deliveries, newest
// first, for one of its owners.
func (s *Service) List(ctx context.Context, c policy.Caller, workGroupID string) ([]Hook, error) {
	if !s.Enabled() {
		return nil, ErrNoKey
	}
	var out []Hook
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := workgroups.LockOwned(ctx, tx, c, workGroupID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`SELECT id, work_group_id, provider, name, created_by, created_at FROM collab.code_hooks
			 WHERE tenant_id = $1 AND work_group_id = $2 AND removed_at IS NULL ORDER BY created_at, id`, c.TenantID, workGroupID)
		if err != nil {
			return fmt.Errorf("read hooks: %w", err)
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Hook, error) {
			var h Hook
			err := row.Scan(&h.ID, &h.WorkGroupID, &h.Provider, &h.Name, &h.CreatedBy, &h.CreatedAt)
			h.Path = PathPrefix + h.ID
			return h, err
		})
		if err != nil {
			return fmt.Errorf("read hooks: %w", err)
		}
		for i := range out {
			rows, err := tx.Query(ctx,
				`SELECT delivery_id, event, pull_url, outcome, items, created_at FROM collab.code_deliveries
				 WHERE tenant_id = $1 AND hook_id = $2 AND outcome <> '' ORDER BY created_at DESC, delivery_id LIMIT $3`,
				c.TenantID, out[i].ID, recentDeliveries)
			if err != nil {
				return fmt.Errorf("read deliveries: %w", err)
			}
			out[i].Deliveries, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Delivery])
			if err != nil {
				return fmt.Errorf("read deliveries: %w", err)
			}
			if out[i].Deliveries == nil {
				out[i].Deliveries = []Delivery{}
			}
		}
		return nil
	})
	if out == nil {
		out = []Hook{}
	}
	return out, err
}

// Remove removes a hook, for one of the work group's owners: later
// deliveries to it answer 404.
func (s *Service) Remove(ctx context.Context, c policy.Caller, workGroupID, hookID string) error {
	if !s.Enabled() {
		return ErrNoKey
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := workgroups.LockOwned(ctx, tx, c, workGroupID); err != nil {
			return err
		}
		var name string
		err := tx.QueryRow(ctx,
			`UPDATE collab.code_hooks SET removed_at = now() WHERE tenant_id = $1 AND work_group_id = $2 AND id = $3 AND removed_at IS NULL
			 RETURNING name`, c.TenantID, workGroupID, hookID).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return policy.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("remove hook: %w", err)
		}
		return activity.Record(ctx, tx, c, activity.Change{Kind: "work_group.code_hook_removed",
			Detail: map[string]any{"work_group_id": workGroupID, "hook_id": hookID, "name": name}})
	})
}

// target is the hook a delivery names, as it stands.
type target struct {
	tenantID, workGroupID, provider string
}

// lookup finds a live hook on a live work group by its ID alone: a delivery
// carries no tenant.
func (s *Service) lookup(ctx context.Context, hookID string) (target, error) {
	var t target
	err := s.pool.QueryRow(ctx,
		`SELECT h.tenant_id, h.work_group_id, h.provider FROM collab.code_hooks h
		 JOIN collab.work_groups g ON g.tenant_id = h.tenant_id AND g.id = h.work_group_id
		 WHERE h.id = $1 AND h.removed_at IS NULL AND g.archived_at IS NULL`, hookID).Scan(&t.tenantID, &t.workGroupID, &t.provider)
	if errors.Is(err, pgx.ErrNoRows) {
		return target{}, policy.ErrNotFound
	}
	if err != nil {
		return target{}, fmt.Errorf("read hook: %w", err)
	}
	return t, nil
}

// Result is what a delivery did, as its answer says.
type Result struct {
	// Status is 200 for a delivery taken or already taken, and for a ping;
	// 202 for an event collab doesn't read.
	Status  int      `json:"-"`
	Outcome string   `json:"outcome,omitempty"`
	Items   []string `json:"items,omitempty"`
	// Repeated says the delivery ID was taken before, so nothing changed.
	Repeated bool `json:"repeated,omitempty"`
}

// Deliver takes one delivery to a hook: it finds the hook, checks the
// signature over the exact body, then reads the event and makes its moves.
// Nothing is recorded or read from a request that fails a check. The body is
// never kept or logged.
func (s *Service) Deliver(ctx context.Context, hookID, event, deliveryID, signature string, body []byte) (Result, error) {
	if !s.Enabled() {
		return Result{}, ErrNoKey
	}
	if !strings.HasPrefix(hookID, "hk_") {
		return Result{}, policy.ErrNotFound
	}
	t, err := s.lookup(ctx, hookID)
	if err != nil {
		return Result{}, err
	}
	if !Signed(Secret(s.key, t.tenantID, hookID), body, signature) {
		return Result{}, ErrUnsigned
	}
	if !s.limit.allow(hookID, time.Now()) {
		return Result{}, ErrRateLimited
	}
	if event == "ping" {
		return Result{Status: 200}, nil
	}
	events, err := ReadGitHub(event, body)
	if errors.Is(err, ErrUnread) {
		return Result{Status: 202}, nil
	}
	if err != nil {
		// Signed, but not what GitHub sends for this event.
		return Result{}, ErrInvalid
	}
	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID == "" || utf8.RuneCountInString(deliveryID) > 100 {
		return Result{}, ErrNoDelivery
	}
	pull := ""
	if len(events) > 0 {
		pull = events[0].PullURL
	}
	// The delivery is claimed first, so one sent twice at once moves once.
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO collab.code_deliveries (tenant_id, hook_id, delivery_id, event, pull_url) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT DO NOTHING`, t.tenantID, hookID, deliveryID, event, pull)
	if err != nil {
		return Result{}, fmt.Errorf("keep delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Result{Status: 200, Repeated: true}, nil
	}
	res, err := s.apply(ctx, t, hookID, deliveryID, events)
	if err != nil {
		// Let GitHub's retry try again.
		_, _ = s.pool.Exec(context.WithoutCancel(ctx), "DELETE FROM collab.code_deliveries WHERE tenant_id = $1 AND hook_id = $2 AND delivery_id = $3",
			t.tenantID, hookID, deliveryID)
		return Result{}, err
	}
	if _, err := s.pool.Exec(ctx, "UPDATE collab.code_deliveries SET outcome = $4, items = $5 WHERE tenant_id = $1 AND hook_id = $2 AND delivery_id = $3",
		t.tenantID, hookID, deliveryID, res.Outcome, res.Items); err != nil {
		return Result{}, fmt.Errorf("keep delivery: %w", err)
	}
	slog.InfoContext(ctx, "code host delivery", "tenant", t.tenantID, "hook", hookID, "delivery", deliveryID, "event", event,
		"outcome", res.Outcome, "items", len(res.Items))
	res.Status = 200
	return res, nil
}

// rank orders outcomes for a delivery about several pull requests: the most
// telling wins.
var rank = map[string]int{OutcomeIgnored: 0, OutcomeNoItem: 1, OutcomeNoStage: 2, OutcomeStale: 3, OutcomeMoved: 4}

// apply makes a delivery's events' moves and returns its outcome.
func (s *Service) apply(ctx context.Context, t target, hookID, deliveryID string, events []Event) (Result, error) {
	res := Result{Outcome: OutcomeIgnored, Items: []string{}}
	better := func(o string) {
		if rank[o] > rank[res.Outcome] {
			res.Outcome = o
		}
	}
	for _, ev := range events {
		if ev.Kind == KindHead {
			if ev.HeadSHA != "" {
				if _, err := s.pool.Exec(ctx,
					`INSERT INTO collab.code_pulls (tenant_id, url, head_sha) VALUES ($1, $2, $3)
					 ON CONFLICT (tenant_id, url) DO UPDATE SET head_sha = $3, updated_at = now()`, t.tenantID, ev.PullURL, ev.HeadSHA); err != nil {
					return Result{}, fmt.Errorf("keep pull request head: %w", err)
				}
			}
			continue
		}
		if ev.Kind == KindChecksFailed {
			var head string
			err := s.pool.QueryRow(ctx, "SELECT head_sha FROM collab.code_pulls WHERE tenant_id = $1 AND url = $2", t.tenantID, ev.PullURL).Scan(&head)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return Result{}, fmt.Errorf("read pull request head: %w", err)
			}
			// With no head known, the failure counts: better than missing one.
			if head != "" && ev.HeadSHA != "" && head != ev.HeadSHA {
				better(OutcomeStale)
				continue
			}
		}
		items, err := s.itemsLinking(ctx, t, ev.PullURL)
		if err != nil {
			return Result{}, err
		}
		if len(items) == 0 {
			better(OutcomeNoItem)
			continue
		}
		for _, itemID := range items {
			_, err := s.offers.MoveForCode(ctx, itemID, offers.CodeMove{
				TenantID: t.tenantID, HookID: hookID, DeliveryID: deliveryID, Event: ev.Kind, Note: note(ev)})
			switch {
			case errors.Is(err, offers.ErrStageNotListening):
				better(OutcomeNoStage)
			case err != nil:
				return Result{}, err
			default:
				better(OutcomeMoved)
				res.Items = append(res.Items, itemID)
			}
		}
	}
	return res, nil
}

// note is a move's note, made from the event alone.
func note(ev Event) string {
	switch ev.Kind {
	case KindChecksFailed:
		if ev.CheckURL != "" {
			return "GitHub: " + ev.Check + " on " + ev.PullURL + ": " + ev.CheckURL
		}
		return "GitHub: " + ev.Check + " on " + ev.PullURL
	case KindClosed:
		return "GitHub: pull request closed without merging: " + ev.PullURL
	case KindMerged:
		return "GitHub: pull request merged: " + ev.PullURL
	}
	return ""
}

// itemsLinking returns the open items on the hook's work group that link the
// pull request, compared as NormalizeURL compares.
func (s *Service) itemsLinking(ctx context.Context, t target, pullURL string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT i.id FROM collab.work_items i
		 JOIN collab.work_item_links l ON l.tenant_id = i.tenant_id AND l.item_id = i.id
		 WHERE i.tenant_id = $1 AND i.work_group_id = $2 AND i.deleted_at IS NULL AND i.status IN ('todo', 'doing')
		   AND lower(split_part(rtrim(split_part(split_part(l.url, '#', 1), '?', 1), '/'), '://', 2)) = lower(split_part($3, '://', 2))
		 ORDER BY i.id`, t.tenantID, t.workGroupID, pullURL)
	if err != nil {
		return nil, fmt.Errorf("find items: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find items: %w", err)
	}
	return found, nil
}

// Prune forgets deliveries kept past DeliveriesKept, and pull request heads
// not updated for PullsKept, for the sweep.
func Prune(ctx context.Context, pool *pgxpool.Pool, now time.Time) (deliveries, pulls int64, err error) {
	tag, err := pool.Exec(ctx, "DELETE FROM collab.code_deliveries WHERE created_at < $1", now.Add(-DeliveriesKept))
	if err != nil {
		return 0, 0, fmt.Errorf("prune deliveries: %w", err)
	}
	deliveries = tag.RowsAffected()
	tag, err = pool.Exec(ctx, "DELETE FROM collab.code_pulls WHERE updated_at < $1", now.Add(-PullsKept))
	if err != nil {
		return deliveries, 0, fmt.Errorf("prune pull request heads: %w", err)
	}
	return deliveries, tag.RowsAffected(), nil
}

// limiter allows PerMinute deliveries a minute to each hook, on this replica.
type limiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

func (l *limiter) allow(hookID string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-time.Minute)
	kept := l.seen[hookID][:0]
	for _, at := range l.seen[hookID] {
		if at.After(cut) {
			kept = append(kept, at)
		}
	}
	if len(kept) >= PerMinute {
		l.seen[hookID] = kept
		return false
	}
	l.seen[hookID] = append(kept, now)
	// Hooks gone quiet are forgotten, so the map stays small.
	if len(l.seen) > 10000 {
		for id, times := range l.seen {
			if len(times) == 0 || !times[len(times)-1].After(cut) {
				delete(l.seen, id)
			}
		}
	}
	return true
}
