-- The outbox takes t10-modkit/events' columns, so the kit's poster sends it
-- (unify-service-plumbing). ref and body are what's posted beside the envelope;
-- the other columns stay for collab's own reads, such as who is working.
ALTER TABLE collab.outbox
    ADD COLUMN ref  text  NOT NULL DEFAULT '',
    ADD COLUMN body jsonb NOT NULL DEFAULT '{}';

UPDATE collab.outbox SET
    ref  = CASE WHEN item_id IS NULL OR item_id = '' THEN '' ELSE 'collab:work_item:' || item_id END,
    body = jsonb_strip_nulls(jsonb_build_object(
        'for', for_user_id,
        'actor', actor_user_id,
        'cause_grant', NULLIF(cause_grant_id, ''),
        'cause_chain', CASE WHEN cardinality(cause_chain) = 0 THEN NULL ELSE to_jsonb(cause_chain) END,
        'hops', hops))
WHERE sent_at IS NULL;

CREATE INDEX IF NOT EXISTS outbox_due ON collab.outbox (seq) WHERE sent_at IS NULL;
CREATE INDEX IF NOT EXISTS outbox_ref ON collab.outbox (tenant_id, ref, seq) WHERE sent_at IS NULL;
