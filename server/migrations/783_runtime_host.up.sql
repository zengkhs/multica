-- Per-user runtime host provisioning (migration 783).
--
-- Plan A: when a user signs in through srdcloud SSO with an active binding,
-- the server asynchronously provisions ONE container "runtime host" per user
-- (primary workspace). The host runs the multica daemon plus codefree-o in
-- run mode and NEVER holds the srdcloud refresh token: it exchanges a
-- one-time bootstrap secret (SHA-256 hash at rest, short TTL, single use)
-- for an owner-bound PAT and a credential-gateway virtual key.
--
-- status: 'provisioning' = secret outstanding, host not yet confirmed;
-- 'active' = bootstrap consumed, daemon expected online; 'failed' = the last
-- provisioning attempt errored (next_attempt_at is the retry clock);
-- 'recycled' = host torn down (idle TTL / offboarding — later milestone).
--
-- Follows the rdcloud adaptation precedent (781): FK cascade + inline UNIQUE.
CREATE TABLE IF NOT EXISTS runtime_host (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
    driver TEXT NOT NULL DEFAULT 'docker',
    host_ref TEXT,
    status TEXT NOT NULL DEFAULT 'provisioning',
    bootstrap_secret_hash TEXT,
    bootstrap_expires_at TIMESTAMPTZ,
    pat_id UUID REFERENCES personal_access_token(id) ON DELETE SET NULL,
    next_attempt_at TIMESTAMPTZ,
    last_task_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, workspace_id)
);