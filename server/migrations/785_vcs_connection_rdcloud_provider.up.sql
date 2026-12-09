-- Add 'rdcloud' to the provider CHECK constraint on vcs_connection and
-- vcs_pull_request so 研发云 (srdcloud) can be connected as a VCS provider.
-- The constraint is recreated with the new value set; existing rows are
-- unaffected.

ALTER TABLE vcs_connection DROP CONSTRAINT IF EXISTS vcs_connection_provider_check;
ALTER TABLE vcs_connection ADD CONSTRAINT vcs_connection_provider_check
    CHECK (provider IN ('forgejo', 'gitea', 'gitlab', 'rdcloud'));

ALTER TABLE vcs_pull_request DROP CONSTRAINT IF EXISTS vcs_pull_request_provider_check;
ALTER TABLE vcs_pull_request ADD CONSTRAINT vcs_pull_request_provider_check
    CHECK (provider IN ('forgejo', 'gitea', 'gitlab', 'rdcloud'));
