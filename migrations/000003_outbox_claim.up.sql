ALTER TABLE outbox ADD COLUMN IF NOT EXISTS claimed_at TIMESTAMPTZ;
ALTER TABLE outbox ADD COLUMN IF NOT EXISTS attempts INT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_outbox_unsent_claim ON outbox(id) WHERE sent_at IS NULL;

INSERT INTO schema_migrations (version) VALUES ('000003_outbox_claim')
ON CONFLICT (version) DO NOTHING;
