-- Keep a per-(user, workspace) runtime-host daemon_id stable across container
-- recreation. Without this, the ephemeral ~/.multica/daemon.id inside the
-- recreated host mints a fresh daemon_id, UpsertAgentRuntime inserts new
-- agent_runtime rows, and existing agents stay bound to stale offline rows.
--
-- daemon_id: NULL until first provisioning after this migration, then pinned
-- (adopted from an existing host runtime row when available) and injected as
-- MULTICA_DAEMON_ID on every container/Pod recreate.
-- legacy_daemon_ids: prior daemon_ids of the same runtime-host captured during
-- initial adoption, merged into the pinned daemon's rows on registration.
ALTER TABLE runtime_host ADD COLUMN IF NOT EXISTS daemon_id TEXT;
ALTER TABLE runtime_host ADD COLUMN IF NOT EXISTS legacy_daemon_ids TEXT[] NOT NULL DEFAULT '{}';
