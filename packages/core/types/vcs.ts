/**
 * Token-based Git provider integration types (Forgejo, Gitea, GitLab). Unlike
 * GitHub there is no App/installation model: each workspace stores a
 * token-based connection to a provider instance. Pull requests mirrored from any
 * of these providers surface through the shared GitHubPullRequest shape, tagged
 * with the matching `provider`.
 */

export type VCSProvider = "forgejo" | "gitea" | "gitlab" | "rdcloud";

export interface VCSConnection {
  id: string;
  workspace_id: string;
  provider: VCSProvider;
  /** Instance base URL, e.g. https://forgejo.example.com (no trailing slash). */
  instance_url: string;
  /** Login (user or org) the stored access token authenticates as. */
  account_login: string;
  /** Display name of the workspace member who connected this instance. Omitted
   * when unknown or when they no longer belong to the workspace. */
  connected_by?: string;
  /** Absolute webhook endpoint to register on the provider. Empty when the server
   * has no public URL configured; the UI then prefixes `webhook_path`. */
  webhook_url: string;
  webhook_path: string;
  created_at: string;
  /** Absent on older servers and providers without repository discovery. */
  repository_browse_configured?: boolean;
}

export interface VCSRepository {
  id: number;
  full_name: string;
  clone_url: string;
  description: string | null;
  private: boolean;
  archived: boolean;
}

export interface ListVCSRepositoriesResponse {
  repositories: VCSRepository[];
  next_page: number | null;
  /** Repositories omitted from this page because their clone URL has a different origin. */
  url_mismatch_count: number;
}

export interface ListVCSConnectionsResponse {
  connections: VCSConnection[];
  /** Whether this deployment offers the integration at all (self-host only;
   * off on the managed cloud). When false the section is hidden entirely.
   * Older backends omit it; treat as true so the existing self-host UI still
   * renders (visibility is also gated by vcs_integration_available on
   * /api/config, which is the authoritative deployment signal). */
  available?: boolean;
  /** Whether the deployment has MULTICA_VCS_SECRET_KEY configured. When false
   * the connect form is disabled. Older backends omit it; treat as false. */
  configured?: boolean;
  /** Whether the caller can connect / disconnect. Non-admins get false. */
  can_manage?: boolean;
}

export interface ConnectVCSRequest {
  provider: VCSProvider;
  instance_url: string;
  access_token: string;
  /** Git username for HTTPS clone/push (plaintext, not a secret). */
  git_username?: string;
  /** Git token for HTTPS clone/push (stored encrypted, used by daemon). */
  git_token?: string;
}

export interface ConnectVCSResponse extends VCSConnection {
  /** One-time plaintext webhook secret to paste into the provider (HMAC secret
   * for Forgejo/Gitea, X-Gitlab-Token value for GitLab). Not retrievable
   * afterwards (stored encrypted); reconnecting rotates it. */
  webhook_secret: string;
}

/** An active 研发云 project visible to the signed-in user. */
export interface RdcloudProject {
  id: string;
  name: string;
  display_name: string;
  company_name?: string;
  parent_project_id?: string;
  parent_project_display_name?: string;
  status?: string;
}

export interface ListRdcloudProjectsResponse {
  projects: RdcloudProject[];
  total: number;
  page: number;
}

/** A 研发云 repository that can be added to the workspace repo list. */
export interface RdcloudRepository {
  id: number;
  full_name: string;
  name: string;
  display_name: string;
  description?: string;
  project_id: number;
  project_name?: string;
  /** HTTPS clone URL derived from the repository's code-host base. */
  clone_url: string;
}

export interface ListRdcloudRepositoriesResponse {
  repositories: RdcloudRepository[];
  total: number;
  page: number;
  page_count: number;
}

export interface ListRdcloudRepositoriesParams {
  project_id: string;
  search?: string;
  page?: number;
  page_size?: number;
}

/** Input for opening a 研发云 merge request on behalf of the signed-in user. */
export interface CreateRdcloudMergeRequestInput {
  repo_id?: number;
  repo_full_name?: string;
  source_branch: string;
  target_branch: string;
  title: string;
  description?: string;
  review_type?: number;
  squash?: boolean;
  delete_source?: boolean;
}

export interface CreateRdcloudMergeRequestResponse {
  merge_id: number;
}

/** Input for a global or inline comment on a 研发云 merge request. */
export interface AddRdcloudCommentInput {
  repo_full_name: string;
  branch_name: string;
  comment: string;
  robot?: boolean;
  robot_name?: string;
  file_path?: string;
  commit_id?: string;
  start_line?: number;
  end_line?: number;
}

export interface AddRdcloudCommentResponse {
  comment_id: number;
}
