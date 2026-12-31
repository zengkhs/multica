import type { Workspace } from "../types";

export type AgentGitIdentityMode = "bot" | "host";

/**
 * Who owns the commit author and committer fields in Managed Bot mode.
 * `"agent"` keeps `<AgentName> (Multica)` as author and the bot as committer;
 * `"triggerer"` makes the run's authorizing human both author and committer
 * while push credentials stay with the managed bot.
 */
export type AgentCommitAuthor = "agent" | "triggerer";

export interface GitHubSettings {
  /** Master switch. When false, every GitHub integration affordance and side-effect is gated off. */
  enabled: boolean;
  /**
   * Issue-detail PR sidebar visibility. Workspace-level and provider-agnostic
   * (GitHub and self-hosted Git hosts share it), so it does not follow
   * `enabled`.
   */
  prSidebar: boolean;
  /**
   * Append `Co-authored-by: multica-agent <github@multica.ai>` in non-managed
   * checkouts (host mode, unconnected repos, self-hosted Git). Implies
   * `enabled`. Managed Bot triggerer attribution is controlled independently by
   * each member's personal Git identity in Settings -> Profile (MUL-11664).
   */
  coAuthor: boolean;
  /**
   * Auto-link issues ↔ PRs from webhook payloads. Workspace-level and
   * provider-agnostic, so it does not follow `enabled`.
   */
  autoLinkPRs: boolean;
  /**
   * Workspace agent Git execution identity mode (MUL-10855).
   * Defaults to `"host"` when absent so existing workspaces upgrade without
   * changing commit/PR behavior until opted in.
   */
  agentGitIdentityMode: AgentGitIdentityMode;
  /**
   * Commit author attribution under Managed Bot identity. Defaults to
   * `"triggerer"` so commits count toward the run's authorizing human
   * (server-resolved, platform account only) while the bot stays committer;
   * `"agent"` opts out and keeps the bot as author.
   */
  agentCommitAuthor: AgentCommitAuthor;
}

/**
 * Pure derivation from a workspace's settings JSONB. Defaults every flag to
 * true so workspaces predating MUL-2414 keep the historical "all on" behavior.
 */
export function deriveGitHubSettings(
  workspace: Pick<Workspace, "settings"> | null | undefined,
): GitHubSettings {
  const s = (workspace?.settings ?? {}) as Record<string, unknown>;
  const enabled = s.github_enabled !== false;
  const agentGitIdentityMode: AgentGitIdentityMode =
    s.agent_git_identity_mode === "bot" ? "bot" : "host";
  const agentCommitAuthor: AgentCommitAuthor =
    s.agent_commit_author === "agent" ? "agent" : "triggerer";
  return {
    enabled,
    // The PR sidebar and auto-linking span every Git provider, so the GitHub
    // master switch does not turn them off (same rule as `pr_merge_status`).
    prSidebar: s.github_pr_sidebar_enabled !== false,
    coAuthor: enabled && s.co_authored_by_enabled !== false,
    autoLinkPRs: s.github_auto_link_prs_enabled !== false,
    agentGitIdentityMode,
    agentCommitAuthor,
  };
}

/** The `pr_merge_status` value that leaves an issue's status alone. */
export const PR_MERGE_STATUS_NONE = "none";

/**
 * What merging every PR linked to an issue does (MUL-7726): `"none"`, or the
 * key of the status the issue moves to. Without the key it follows the retired
 * `pr_auto_complete_enabled` switch (off → none, else Done), as the server does.
 * Not GitHub-specific — self-hosted providers follow the same setting — so it
 * ignores the GitHub master switch. The server re-validates the key against
 * the status catalog.
 */
export function derivePRMergeStatus(
  workspace: Pick<Workspace, "settings"> | null | undefined,
): string {
  const s = (workspace?.settings ?? {}) as Record<string, unknown>;
  const value = s.pr_merge_status;
  if (value === undefined || value === null) {
    const legacy = s.pr_auto_complete_enabled;
    return legacy === undefined || legacy === null || legacy === true ? "done" : PR_MERGE_STATUS_NONE;
  }
  if (typeof value !== "string") return PR_MERGE_STATUS_NONE;
  return value.trim().toLowerCase() || PR_MERGE_STATUS_NONE;
}
