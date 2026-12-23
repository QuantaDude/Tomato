BEGIN;

-- idle_since: when the rider last had no live work (no active order, no pending offer).
--   Set when delivery or cancellation frees their LAST slot. NOT reset by an expired offer,
--   so ignoring offers can never make a rider look freshly idle.
-- ignored_streak / cooldown_until: consecutive expired offers and the time until which the
--   rider is skipped by dispatch. Reset on accept.
ALTER TABLE riders
    ADD COLUMN idle_since TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN ignored_streak INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN cooldown_until TIMESTAMPTZ,
    ADD CONSTRAINT riders_ignored_streak_nonneg CHECK (ignored_streak >= 0);

COMMIT;
