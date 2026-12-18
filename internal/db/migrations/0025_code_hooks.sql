-- A work group's code host hooks, the deliveries they took and each pull
-- request's latest commit. A hook's secret is derived from CODE_HOOK_KEY, never
-- stored, and no payload is kept. See docs/code-host.md.

CREATE TABLE collab.code_hooks (
    tenant_id     text NOT NULL,
    id            text NOT NULL,
    work_group_id text NOT NULL,
    provider      text NOT NULL CHECK (provider IN ('github')),
    name          text NOT NULL CHECK (name <> '' AND char_length(name) <= 100),
    created_by    text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    removed_at    timestamptz,
    PRIMARY KEY (tenant_id, id),
    FOREIGN KEY (tenant_id, work_group_id) REFERENCES collab.work_groups (tenant_id, id)
);
-- A delivery names its hook alone, so hook IDs are unique across tenants.
CREATE UNIQUE INDEX code_hooks_id ON collab.code_hooks (id);
CREATE INDEX code_hooks_work_group ON collab.code_hooks (tenant_id, work_group_id) WHERE removed_at IS NULL;

-- Each taken delivery, for 7 days: so a redelivery changes nothing, and an
-- owner sees what each one did.
CREATE TABLE collab.code_deliveries (
    tenant_id   text NOT NULL,
    hook_id     text NOT NULL,
    delivery_id text NOT NULL,
    event       text NOT NULL,
    pull_url    text NOT NULL DEFAULT '',
    outcome     text NOT NULL DEFAULT '' CHECK (outcome IN ('', 'moved', 'no_item', 'no_stage', 'stale_commit', 'ignored')),
    items       text[] NOT NULL DEFAULT '{}',
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, hook_id, delivery_id),
    FOREIGN KEY (tenant_id, hook_id) REFERENCES collab.code_hooks (tenant_id, id)
);
CREATE INDEX code_deliveries_recent ON collab.code_deliveries (tenant_id, hook_id, created_at DESC);
CREATE INDEX code_deliveries_age ON collab.code_deliveries (created_at);

-- Each pull request's latest head commit, so a failed check on an older one
-- moves nothing.
CREATE TABLE collab.code_pulls (
    tenant_id  text NOT NULL,
    url        text NOT NULL,
    head_sha   text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, url)
);
CREATE INDEX code_pulls_age ON collab.code_pulls (updated_at);

-- Who made a move: '' reads as person or agent from the maker's ID, and
-- code_host is a hook, whose ID is by_user_id.
ALTER TABLE collab.handoffs ADD COLUMN source text NOT NULL DEFAULT '' CHECK (source IN ('', 'code_host'));
