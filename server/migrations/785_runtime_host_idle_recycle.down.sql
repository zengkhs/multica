DROP INDEX IF EXISTS runtime_host_idle_idx;

ALTER TABLE runtime_host DROP COLUMN IF EXISTS recycled_at;