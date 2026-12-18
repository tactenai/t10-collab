-- An agent teammate may lead a workflow: the coordinator. It names a person to
-- escalate to, and each item counts what agents did since a person last acted,
-- against the workflow's autonomy. See docs/workflows.md, "An agent as lead".

ALTER TABLE collab.work_group_workflows
    ADD COLUMN escalate_to text NOT NULL DEFAULT '',
    ADD COLUMN autonomy integer NOT NULL DEFAULT 5 CHECK (autonomy BETWEEN 1 AND 20);

ALTER TABLE collab.work_items ADD COLUMN autonomy_used integer NOT NULL DEFAULT 0;

-- A question re-addressed to a coordinator that leaves it open goes once more,
-- to the person to escalate to.
ALTER TABLE collab.questions ADD COLUMN escalated_at timestamptz;
