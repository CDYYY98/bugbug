-- Per-Hub Sub2 import control for extra.openai_long_context_billing_enabled.
-- Default false: Codex / ChatGPT Team OAuth is not billed at OpenAI API long-context rates.

ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS openai_long_context_billing_enabled BOOLEAN NOT NULL DEFAULT FALSE;
