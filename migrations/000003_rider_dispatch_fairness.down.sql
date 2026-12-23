BEGIN;
ALTER TABLE riders
    DROP CONSTRAINT IF EXISTS riders_ignored_streak_nonneg,
    DROP COLUMN IF EXISTS cooldown_until,
    DROP COLUMN IF EXISTS ignored_streak,
    DROP COLUMN IF EXISTS idle_since;
COMMIT;
