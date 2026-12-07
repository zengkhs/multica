ALTER TABLE rdcloud_identity
    DROP COLUMN IF EXISTS last_refresh_at,
    DROP COLUMN IF EXISTS status;