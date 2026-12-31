// Package commitauthor derives platform-verified Git author identities for
// agent commits that are attributed to the run's authorizing human
// (workspace setting agent_commit_author = "triggerer").
//
// Only platform-owned sources are trusted:
//
//   - a linked personal GitHub account -> its immutable noreply address
//   - a bound 研发云 SSO identity -> the address the provider authenticated
//
// User-editable profile fields (git_name / git_email) are intentionally not
// part of User, because commit author is what per-person code metrics read.
package commitauthor

import (
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/srdcloud"
)

// User carries only platform-owned identity fields. GitName / GitEmail are
// deliberately omitted so a user cannot type an arbitrary commit author.
type User struct {
	DisplayName  string
	GithubUserID pgtype.Int8
	GithubLogin  pgtype.Text
}

// Identity holds the verified author name/email pairs for each remote host
// family. An empty pair means "no platform account bound for this host", and
// the daemon keeps the Managed Bot author instead of inventing one.
type Identity struct {
	VCSName     string
	VCSEmail    string
	GitHubName  string
	GitHubEmail string
}

// GitHubNoreplyEmail derives the immutable GitHub noreply address from the
// numeric account ID and linked login, or nil when the account is not linked.
func GitHubNoreplyEmail(userID pgtype.Int8, login pgtype.Text) *string {
	if !userID.Valid || userID.Int64 <= 0 || !login.Valid {
		return nil
	}
	trimmed := strings.TrimSpace(login.String)
	if trimmed == "" {
		return nil
	}
	v := fmt.Sprintf("%d+%s@users.noreply.github.com", userID.Int64, trimmed)
	return &v
}

// Resolve maps a platform user plus their SSO-authenticated 研发云 email to
// per-remote author identities. rdcloudEmail must come from rdcloud_identity,
// never from the user-editable profile.
func Resolve(user User, rdcloudEmail string) Identity {
	var id Identity
	displayName := strings.TrimSpace(user.DisplayName)

	if noreply := GitHubNoreplyEmail(user.GithubUserID, user.GithubLogin); noreply != nil {
		id.GitHubEmail = *noreply
		id.GitHubName = strings.TrimSpace(user.GithubLogin.String)
		if id.GitHubName == "" {
			id.GitHubName = displayName
		}
	}

	// On 研发云 deployments the login email IS the code-hosting account email;
	// the SSO binding records the provider-authenticated address, not a value
	// the user typed into their profile.
	if email, err := srdcloud.ValidateGitIdentityEmail(strings.TrimSpace(rdcloudEmail)); err == nil && email != "" {
		id.VCSEmail = email
		id.VCSName = displayName
	}

	return id
}
