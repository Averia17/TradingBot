ALTER TABLE jupiter_research_follow_up_handoffs
    ADD COLUMN IF NOT EXISTS shadow_quotes jsonb;
