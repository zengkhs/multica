-- One-click CLI configuration for per-user runtime hosts (opencode).
--
-- The runtime host container already holds a virtual key for the credential
-- gateway; the UI lets the user pick which gateway models and MCP servers to
-- write into the container's opencode config. The selection lives here and is
-- delivered to the host daemon on its next heartbeat (version > applied_version),
-- so no server-side exec into the container is needed.
--
-- version bumps on every save (including revoke); applied_version is the last
-- version the host daemon confirmed. applied_at / last_error surface the result
-- back to the UI. A row with empty models and mcps means "revoke": the daemon
-- removes only the entries the helper itself wrote, leaving user config alone.
CREATE TABLE IF NOT EXISTS runtime_host_cli_config (
    user_id UUID NOT NULL,
    cli TEXT NOT NULL DEFAULT 'opencode',
    models TEXT[] NOT NULL DEFAULT '{}',
    mcps TEXT[] NOT NULL DEFAULT '{}',
    version BIGINT NOT NULL DEFAULT 1,
    applied_version BIGINT NOT NULL DEFAULT 0,
    applied_at TIMESTAMPTZ,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, cli)
);
