-- A stage that needs several approvals keeps each one that doesn't yet move
-- the item as a hand-off of its own, result 'approved'. See docs/workflows.md,
-- "Gates".

ALTER TABLE collab.handoffs DROP CONSTRAINT handoffs_result_check;
ALTER TABLE collab.handoffs ADD CONSTRAINT handoffs_result_check
    CHECK (result IN ('pass', 'changes', 'moved', 'started', 'lead', 'approved'));

-- The pass that completes a stage's approvals names everyone who approved.
ALTER TABLE collab.handoffs ADD COLUMN approvers text[] NOT NULL DEFAULT '{}';
