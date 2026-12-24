BEGIN;
-- registration lowercases before insert; fold any pre-existing rows and
-- pin the invariant so no path can reintroduce mixed case
UPDATE users SET email = lower(email);
ALTER TABLE users ADD CONSTRAINT users_email_lowercase_check
    CHECK (email = lower(email));
COMMIT;
