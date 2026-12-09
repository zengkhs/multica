-- Add git credential storage to vcs_connection so the daemon can clone/push
-- repos from/to self-hosted Git providers. The access_token column stores
-- the API token used for webhook validation and PR mirroring; git_username
-- and git_token_encrypted store the credentials used for git HTTPS operations
-- (clone/fetch/push). For GitLab/Gitea/Forgejo these are often the same token,
-- but separating them lets a workspace use a read-only API token for webhooks
-- and a read-write token for git operations.
--
-- git_username is plaintext (not a secret); git_token_encrypted is base64
-- secretbox ciphertext, same mechanism as access_token_encrypted.

ALTER TABLE vcs_connection ADD COLUMN IF NOT EXISTS git_username TEXT NOT NULL DEFAULT '';
ALTER TABLE vcs_connection ADD COLUMN IF NOT EXISTS git_token_encrypted TEXT NOT NULL DEFAULT '';
