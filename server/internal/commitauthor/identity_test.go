package commitauthor

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
func int8(v int64) pgtype.Int8  { return pgtype.Int8{Int64: v, Valid: true} }

func TestResolveUsesOnlyPlatformBoundIdentities(t *testing.T) {
	for _, tc := range []struct {
		name         string
		user         User
		rdcloudEmail string
		wantVCSName  string
		wantVCSEmail string
		wantGHName   string
		wantGHEmail  string
	}{
		{
			name:         "rdcloud SSO binding supplies VCS author identity",
			user:         User{DisplayName: "张三"},
			rdcloudEmail: "zhangsan@code.srdcloud.cn",
			wantVCSName:  "张三",
			wantVCSEmail: "zhangsan@code.srdcloud.cn",
		},
		{
			name:        "linked GitHub account supplies immutable noreply address",
			user:        User{DisplayName: "Alice Example", GithubUserID: int8(42), GithubLogin: text("alice")},
			wantGHName:  "alice",
			wantGHEmail: "42+alice@users.noreply.github.com",
		},
		{
			name: "blank GitHub login does not fabricate a noreply address",
			user: User{DisplayName: "Alice Example", GithubUserID: int8(42), GithubLogin: text("   ")},
		},
		{
			name:         "both bindings resolve independently per remote host",
			user:         User{DisplayName: "Alice Example", GithubUserID: int8(42), GithubLogin: text("alice")},
			rdcloudEmail: "alice@code.srdcloud.cn",
			wantVCSName:  "Alice Example",
			wantVCSEmail: "alice@code.srdcloud.cn",
			wantGHName:   "alice",
			wantGHEmail:  "42+alice@users.noreply.github.com",
		},
		{
			name: "no platform binding leaves both identities empty",
			user: User{DisplayName: "Unbound User"},
		},
		{
			name:         "unlinked GitHub ID without login does not invent an address",
			user:         User{DisplayName: "Unbound User", GithubUserID: int8(42)},
			rdcloudEmail: "alice@code.srdcloud.cn",
			wantVCSName:  "Unbound User",
			wantVCSEmail: "alice@code.srdcloud.cn",
		},
		{
			name:         "invalid rdcloud email is rejected rather than written to a commit",
			user:         User{DisplayName: "Alice Example"},
			rdcloudEmail: "Alice <alice@code.srdcloud.cn>",
		},
		{
			name:         "rdcloud email with header injection is rejected",
			user:         User{DisplayName: "Alice Example"},
			rdcloudEmail: "alice@code.srdcloud.cn\nBcc: victim@example.com",
		},
		{
			name:         "blank display name leaves VCS name empty but keeps verified email",
			user:         User{DisplayName: "   "},
			rdcloudEmail: "alice@code.srdcloud.cn",
			wantVCSEmail: "alice@code.srdcloud.cn",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(tc.user, tc.rdcloudEmail)
			if got.VCSName != tc.wantVCSName || got.VCSEmail != tc.wantVCSEmail ||
				got.GitHubName != tc.wantGHName || got.GitHubEmail != tc.wantGHEmail {
				t.Fatalf("Resolve() = %+v, want VCS(%q, %q) GitHub(%q, %q)",
					got, tc.wantVCSName, tc.wantVCSEmail, tc.wantGHName, tc.wantGHEmail)
			}
		})
	}
}

func TestGitHubNoreplyEmailRequiresLinkedAccount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    pgtype.Int8
		login pgtype.Text
		want  string
	}{
		{"valid", int8(280593070), text("multica-team"), "280593070+multica-team@users.noreply.github.com"},
		{"null id", pgtype.Int8{}, text("alice"), ""},
		{"zero id", int8(0), text("alice"), ""},
		{"negative id", int8(-1), text("alice"), ""},
		{"null login", int8(42), pgtype.Text{}, ""},
		{"blank login", int8(42), text("  "), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := GitHubNoreplyEmail(tc.id, tc.login)
			gotVal := ""
			if got != nil {
				gotVal = *got
			}
			if gotVal != tc.want {
				t.Fatalf("GitHubNoreplyEmail() = %q, want %q", gotVal, tc.want)
			}
		})
	}
}
