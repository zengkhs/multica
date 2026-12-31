package handler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// commitAuthorStubDB answers the two queries platformCommitIdentity issues
// without needing a live Postgres instance.
type commitAuthorStubDB struct {
	user         db.User
	userErr      error
	rdcloudEmail string
	rdcloudErr   error
}

func (s *commitAuthorStubDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (s *commitAuthorStubDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query call")
}

func (s *commitAuthorStubDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, `FROM "user"`):
		return commitAuthorStubRow{user: s.user, err: s.userErr}
	case strings.Contains(sql, "FROM rdcloud_identity"):
		return commitAuthorStubRow{rdcloudEmail: s.rdcloudEmail, err: s.rdcloudErr}
	default:
		return commitAuthorStubRow{err: fmt.Errorf("unexpected SQL: %s", sql)}
	}
}

type commitAuthorStubRow struct {
	user         db.User
	rdcloudEmail string
	err          error
}

func (r commitAuthorStubRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) == 1 {
		if s, ok := dest[0].(*string); ok {
			*s = r.rdcloudEmail
			return nil
		}
	}
	// GetUser scans the db.User columns in generated model order; only the
	// identity fields matter here.
	if len(dest) < 23 {
		return fmt.Errorf("unexpected GetUser scan arity %d", len(dest))
	}
	set := func(i int, val any) {
		v := reflect.ValueOf(dest[i]).Elem()
		v.Set(reflect.ValueOf(val))
	}
	set(1, r.user.Name)
	set(19, r.user.GithubUserID)
	set(20, r.user.GithubLogin)
	set(21, r.user.GitName)
	set(22, r.user.GitEmail)
	return nil
}

func TestPlatformCommitIdentityIgnoresEditableProfileFields(t *testing.T) {
	userID := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	h := &Handler{}

	// No DB / invalid UUID must fail closed.
	if vcsName, vcsEmail, ghName, ghEmail := h.platformCommitIdentity(context.Background(), pgtype.UUID{}); vcsName != "" || vcsEmail != "" || ghName != "" || ghEmail != "" {
		t.Fatalf("invalid user ID must not yield an identity")
	}

	stub := commitAuthorStubDB{
		user: db.User{
			Name:         "Alice Example",
			GithubUserID: pgtype.Int8{Int64: 42, Valid: true},
			GithubLogin:  pgtype.Text{String: "alice", Valid: true},
			// Editable profile fields contain a forged identity and must be ignored.
			GitName:  pgtype.Text{String: "Someone Else", Valid: true},
			GitEmail: pgtype.Text{String: "forged@example.com", Valid: true},
		},
		rdcloudEmail: "alice@code.srdcloud.cn",
	}
	h.Queries = db.New(&stub)
	h.DB = &stub

	vcsName, vcsEmail, ghName, ghEmail := h.platformCommitIdentity(context.Background(), userID)
	if vcsName != "Alice Example" || vcsEmail != "alice@code.srdcloud.cn" {
		t.Fatalf("VCS identity = (%q, %q), want (\"Alice Example\", \"alice@code.srdcloud.cn\")", vcsName, vcsEmail)
	}
	if ghName != "alice" || ghEmail != "42+alice@users.noreply.github.com" {
		t.Fatalf("GitHub identity = (%q, %q), want (\"alice\", \"42+alice@users.noreply.github.com\")", ghName, ghEmail)
	}

	// Missing rdcloud_identity row leaves only the GitHub pair.
	stub.rdcloudErr = pgx.ErrNoRows
	vcsName, vcsEmail, ghName, ghEmail = h.platformCommitIdentity(context.Background(), userID)
	if vcsName != "" || vcsEmail != "" || ghName != "alice" || ghEmail != "42+alice@users.noreply.github.com" {
		t.Fatalf("missing SSO binding = (%q, %q, %q, %q)", vcsName, vcsEmail, ghName, ghEmail)
	}

	// A DB error or malformed SSO email must never leak into a commit.
	stub.rdcloudErr = errors.New("db unavailable")
	if got := h.rdcloudIdentityEmail(context.Background(), userID); got != "" {
		t.Fatalf("rdcloud lookup error returned %q", got)
	}
	stub.rdcloudErr = nil
	stub.rdcloudEmail = "alice@code.srdcloud.cn\nBcc: victim@example.com"
	if got := h.rdcloudIdentityEmail(context.Background(), userID); got != "" {
		t.Fatalf("malformed SSO email returned %q", got)
	}
}
