-- Idle-TTL recycling for per-user runtime hosts (migration 785).
--
-- Migration 783 already reserved runtime_host.last_task_at and the 'recycled'
-- status but never wired either: no Go code wrote last_task_at, and no path
-- produced 'recycled'. This migration adds the teardown bookkeeping the idle
-- reaper needs.
--
-- recycled_at records WHEN the host was reclaimed (audit / observability).
-- Teardown completion is tracked by host_ref IS NOT NULL instead of a second
-- column: the reaper clears host_ref only after the container is gone AND the
-- host PAT is revoked, so a failed engine call self-heals on the next tick.
--
-- The idle clock is COALESCE(last_task_at, updated_at): a host that never ran
-- a task ages from its bootstrap activation instead of living forever. The
-- partial index matches the scan predicate exactly and only covers active
-- rows, so its size is the online-user count, not the host history.
ALTER TABLE runtime_host
    ADD COLUMN IF NOT EXISTS recycled_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS runtime_host_idle_idx
    ON runtime_host (COALESCE(last_task_at, updated_at))
    WHERE status = 'active';