-- External OpenAI-compatible model API virtual keys (Scheme A).
--
-- Separate from the per-user runtime host key: the credential gateway stores
-- both under (user_id, kind) so rotating or revoking an external key never
-- invalidates the runtime host's key (and vice versa). Only the owning user
-- can read/rotate their key; the gateway still stores just the hash.
CREATE TABLE IF NOT EXISTS rdcloud_external_model_api_key (
    user_id     UUID PRIMARY KEY,
    virtual_key TEXT NOT NULL,
    vk_fp       TEXT NOT NULL,
    vk_hash     TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
