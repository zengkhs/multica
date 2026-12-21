-- Store each self-hosted pull request's mergeability verdict so conflict
-- detection and the PR card work beyond GitHub. 研发云 reports it in the
-- merge request payload (mergeRequestStatus=5 means conflict); Forgejo/Gitea
-- and GitLab payloads that do not report it leave the column empty.
--
-- Values are normalized to '' (unknown) | 'mergeable' | 'conflicting'. The
-- column is NOT NULL with an empty default so existing rows read as unknown
-- without touching them, and `SELECT *` / RETURNING * keep a stable shape.

ALTER TABLE vcs_pull_request
    ADD COLUMN IF NOT EXISTS mergeable_state TEXT NOT NULL DEFAULT '';
