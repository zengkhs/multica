-- srdcloud (研发云) SSO identity binding.
--
-- One row per Multica user who has signed in through the 研发云 unified-auth
-- provider. The Multica user key stays the email (findOrCreateUser); this row
-- records the provider-side subject and the OAuth tokens sealed at rest with
-- MULTICA_RDCLOUD_SECRET_KEY (secretbox, AES-256-GCM). Token columns are NULL
-- when the deployment has no at-rest key configured — login still works, but
-- plaintext tokens are never stored.
CREATE TABLE IF NOT EXISTS rdcloud_identity (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
    rdcloud_user_id TEXT NOT NULL,
    email TEXT NOT NULL,
    access_token_enc BYTEA,
    refresh_token_enc BYTEA,
    token_expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id),
    UNIQUE (rdcloud_user_id)
);