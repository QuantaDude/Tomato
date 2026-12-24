BEGIN;
-- the fold cannot be undone (the original spellings are gone), but the
-- constraint is removable for a schema-only rollback
ALTER TABLE users DROP CONSTRAINT users_email_lowercase_check;
COMMIT;
