BEGIN;

-- idle_since: last time the rider had no live work; NOT reset by an expired
--   offer, so ignoring offers can never make a rider look freshly idle.
-- ignored_streak / cooldown_until: expired-offer streak and skip window; reset on accept.
ALTER TABLE riders
    ADD COLUMN idle_since TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN ignored_streak INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN cooldown_until TIMESTAMPTZ,
    ADD CONSTRAINT riders_ignored_streak_nonneg CHECK (ignored_streak >= 0);

COMMIT;
