package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/commitauthor"
)

// Commit author identity for workspaces that attribute commits to the run's
// authorizing human (agent_commit_author = "triggerer").
//
// Unlike the Co-authored-by path (effectiveUserGitIdentity), this identity is
// resolved from platform-verified sources ONLY:
//
//   - a linked personal GitHub identity -> the immutable GitHub noreply address
//   - a bound 研发云 SSO identity -> the address the provider authenticated
//
// The user-editable profile git_name / git_email are deliberately ignored.
// Commit author is what per-person commit metrics read, so an identity a user
// can type into their own profile would let them attribute other people's work
// to themselves (or hide their own). When no platform account is bound, no
// identity is returned and the daemon keeps the Managed Bot author instead of
// inventing one.

// platformCommitIdentity resolves the commit author identity for one user.
// Empty name/email pairs mean "no platform account bound for this host", and
// the daemon falls back to the Managed Bot author for that remote.
func (h *Handler) platformCommitIdentity(ctx context.Context, userID pgtype.UUID) (vcsName, vcsEmail, githubName, githubEmail string) {
	if h.Queries == nil || !userID.Valid {
		return "", "", "", ""
	}
	user, err := h.Queries.GetUser(ctx, userID)
	if err != nil {
		slog.WarnContext(ctx, "commit author identity: user lookup failed", "user_id", uuidToString(userID), "error", err)
		return "", "", "", ""
	}

	// 研发云 / self-hosted VCS: the SSO binding records the address the
	// provider authenticated for this account. On those deployments the login
	// email IS the code-hosting account email (see srdcloud.SyncGitIdentity),
	// which is why it is safe here and not on the generic GitHub path.
	identity := commitauthor.Resolve(commitauthor.User{
		DisplayName:  user.Name,
		GithubUserID: user.GithubUserID,
		GithubLogin:  user.GithubLogin,
	}, h.rdcloudIdentityEmail(ctx, userID))
	return identity.VCSName, identity.VCSEmail, identity.GitHubName, identity.GitHubEmail
}

// rdcloudIdentityEmail returns the email recorded on the user's 研发云 SSO
// binding, or "" when the user never signed in through 研发云 (or the table is
// unavailable). The row is written by the SSO callback, never by a profile
// edit, so it is a platform-verified address.
func (h *Handler) rdcloudIdentityEmail(ctx context.Context, userID pgtype.UUID) string {
	if h.DB == nil || !userID.Valid {
		return ""
	}
	var email string
	err := h.DB.QueryRow(ctx,
		`SELECT email FROM rdcloud_identity WHERE user_id = $1`, userID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		slog.WarnContext(ctx, "commit author identity: rdcloud identity lookup failed",
			"user_id", uuidToString(userID), "error", err)
		return ""
	}
	trimmed := strings.TrimSpace(email)
	if trimmed == "" {
		return ""
	}
	// Reuse the profile validator so a malformed provider value never reaches
	// a commit header.
	validated, err := validateGitIdentityEmail(trimmed)
	if err != nil {
		slog.WarnContext(ctx, "commit author identity: rdcloud identity email rejected",
			"user_id", uuidToString(userID), "error", err)
		return ""
	}
	return validated
}
