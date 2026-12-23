package srdcloud

import (
	"errors"
	"net/mail"
	"strings"
	"unicode/utf8"
)

// MaxGitIdentityFieldLen bounds the git_name / git_email columns written into
// the user's profile. Kept in sync with the profile update endpoint.
const MaxGitIdentityFieldLen = 255

// ValidateGitIdentityName trims and validates a manual or synced Git commit
// name. It is the single source of truth shared by the profile update endpoint
// and the srdcloud login auto-sync.
func ValidateGitIdentityName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > MaxGitIdentityFieldLen {
		return "", errors.New("git_name exceeds 255 characters")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00<>") {
		return "", errors.New("git_name contains disallowed characters")
	}
	return trimmed, nil
}

// ValidateGitIdentityEmail trims and validates a manual or synced Git commit
// email. Invalid provider values are dropped rather than written into a
// Co-authored-by trailer.
func ValidateGitIdentityEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > MaxGitIdentityFieldLen {
		return "", errors.New("git_email exceeds 255 characters")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00<> \t") {
		return "", errors.New("invalid git_email")
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || addr == nil || addr.Address != trimmed || !strings.Contains(trimmed, "@") {
		return "", errors.New("invalid git_email")
	}
	return trimmed, nil
}

// GitIdentitySyncInput carries the current persisted Git identity plus the
// freshly fetched srdcloud profile, so the sync decision is a pure function.
type GitIdentitySyncInput struct {
	// CurrentGitName / CurrentGitEmail are the user's stored git_name /
	// git_email ("" when unset). A non-empty value is a user override and is
	// never clobbered.
	CurrentGitName  string
	CurrentGitEmail string
	// GithubLinked reports whether the user has a personal GitHub identity
	// linked. When true, the GitHub noreply email owns commit attribution and
	// srdcloud must not write its login email into git_email.
	GithubLinked bool
	// DisplayName and Email come from the srdcloud profile / login email.
	DisplayName string
	Email       string
}

// GitIdentitySyncResult holds only the fields that should be written back.
// An empty string means "leave the existing column untouched".
type GitIdentitySyncResult struct {
	GitName  string
	GitEmail string
}

// SyncGitIdentity derives the Git commit identity to persist after an srdcloud
// sign-in. It fills only empty fields, never overwrites an explicit manual
// override or a GitHub-linked identity, and drops invalid provider values.
// On srdcloud deployments the login email IS the code-hosting account email,
// so unlike the generic GitHub path it is safe to use as the commit email.
func SyncGitIdentity(in GitIdentitySyncInput) GitIdentitySyncResult {
	var out GitIdentitySyncResult
	if in.GithubLinked {
		return out
	}
	if strings.TrimSpace(in.CurrentGitName) == "" {
		if name, err := ValidateGitIdentityName(in.DisplayName); err == nil {
			out.GitName = name
		}
	}
	if strings.TrimSpace(in.CurrentGitEmail) == "" {
		if email, err := ValidateGitIdentityEmail(in.Email); err == nil {
			out.GitEmail = email
		}
	}
	return out
}
