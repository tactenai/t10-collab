// Package roles reads who administers collab: a tenant admin, or a member whose
// business role grants work:admin. The auth service holds the roles; collab
// reads them fresh on each admin request and never keeps them.
package roles

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/tactenai/t10-modkit/module"
	"github.com/tactenai/t10-modkit/people"
	"github.com/tactenai/t10-modkit/svcauth"
)

// Module is collab's entry in the auth service's permission catalog.
const Module = "collab"

// Admin is the permission that makes a member collab's admin without tenant
// admin rights. Collab's keys sit under its action prefix, work, like its agent
// actions.
const Admin = "work:admin"

// Org reads a member's tenant role.
type Org interface {
	Member(ctx context.Context, tenantID, userID string) (people.Member, error)
}

// Client asks the auth service's entitlements route as collab's own service,
// through t10-modkit/module, as every module does.
type Client struct {
	ent *module.Entitlements
	org Org
}

// New reads entitlements at url with collab's service token. org answers for
// tenant admins when this deployment's catalog doesn't name collab.
func New(url string, token func(context.Context) (string, error), org Org) *Client {
	return &Client{
		ent: &module.Entitlements{URL: url, Module: Module, Prefix: "work", Tokens: svcauth.Func(token), HTTP: &http.Client{Timeout: 10 * time.Second}},
		org: org,
	}
}

// Administers answers whether a person may use collab's admin routes. A failed
// read is never a yes: it answers people.ErrUnavailable.
func (c *Client) Administers(ctx context.Context, tenantID, userID string) (bool, error) {
	e, err := c.ent.Read(ctx, tenantID, userID)
	switch {
	case errors.Is(err, module.ErrUnknownModule):
		// This deployment gives collab no business roles, so only tenant admins.
		return TenantAdmin(ctx, c.org, tenantID, userID)
	case errors.Is(err, module.ErrNoStanding):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%w: entitlements: %v", people.ErrUnavailable, err)
	}
	return e.Active && (e.TenantAdmin || e.Holds(Admin)), nil
}

// TenantAdmin answers whether a person is an active admin of the tenant.
func TenantAdmin(ctx context.Context, org Org, tenantID, userID string) (bool, error) {
	member, err := org.Member(ctx, tenantID, userID)
	if errors.Is(err, people.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return member.Active() && member.Role == "admin", nil
}
