package srdcloud

import (
	"strings"
	"testing"
)

func TestValidateGitIdentityName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "empty", raw: "   ", want: ""},
		{name: "ascii", raw: "  Alice Zhang  ", want: "Alice Zhang"},
		{name: "cjk", raw: "曾现华", want: "曾现华"},
		{name: "newline rejected", raw: "A\nCo-authored-by: x", wantErr: true},
		{name: "carriage return rejected", raw: "A\rB", wantErr: true},
		{name: "angle brackets rejected", raw: "A <bad>", wantErr: true},
		{name: "nul rejected", raw: "A\x00B", wantErr: true},
		{name: "too many runes", raw: strings.Repeat("中", 256), wantErr: true},
		{name: "255 runes ok", raw: strings.Repeat("中", 255), want: strings.Repeat("中", 255)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateGitIdentityName(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateGitIdentityName(%q) error = %v, wantErr %t", tc.raw, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ValidateGitIdentityName(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestValidateGitIdentityEmail(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "empty", raw: "", want: ""},
		{name: "plain", raw: "  zeng@example.com ", want: "zeng@example.com"},
		{name: "plus tag", raw: "zeng+rd@example.com", want: "zeng+rd@example.com"},
		{name: "no at sign", raw: "not-an-email", wantErr: true},
		{name: "display name form rejected", raw: "Alice <alice@example.com>", wantErr: true},
		{name: "space rejected", raw: "a b@example.com", wantErr: true},
		{name: "newline rejected", raw: "a@example.com\n>,x", wantErr: true},
		{name: "angle brackets rejected", raw: "<a@example.com>", wantErr: true},
		{name: "too long", raw: strings.Repeat("a", 250) + "@example.com", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateGitIdentityEmail(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateGitIdentityEmail(%q) error = %v, wantErr %t", tc.raw, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ValidateGitIdentityEmail(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestSyncGitIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   GitIdentitySyncInput
		want GitIdentitySyncResult
	}{
		{
			name: "first rdcloud login fills both fields",
			in: GitIdentitySyncInput{
				DisplayName: "曾现华",
				Email:       "zeng@company.example",
			},
			want: GitIdentitySyncResult{GitName: "曾现华", GitEmail: "zeng@company.example"},
		},
		{
			name: "manual overrides are preserved",
			in: GitIdentitySyncInput{
				CurrentGitName:  "Manual Name",
				CurrentGitEmail: "manual@example.com",
				DisplayName:     "曾现华",
				Email:           "zeng@company.example",
			},
			want: GitIdentitySyncResult{},
		},
		{
			name: "partial manual override fills only the empty field",
			in: GitIdentitySyncInput{
				CurrentGitEmail: "manual@example.com",
				DisplayName:     "曾现华",
				Email:           "zeng@company.example",
			},
			want: GitIdentitySyncResult{GitName: "曾现华"},
		},
		{
			name: "github linked identity is untouched",
			in: GitIdentitySyncInput{
				GithubLinked: true,
				DisplayName:  "曾现华",
				Email:        "zeng@company.example",
			},
			want: GitIdentitySyncResult{},
		},
		{
			name: "invalid provider values are dropped",
			in: GitIdentitySyncInput{
				DisplayName: "Bad\nName",
				Email:       "not-an-email",
			},
			want: GitIdentitySyncResult{},
		},
		{
			name: "invalid name does not block valid email",
			in: GitIdentitySyncInput{
				DisplayName: "Bad<>Name",
				Email:       "zeng@company.example",
			},
			want: GitIdentitySyncResult{GitEmail: "zeng@company.example"},
		},
		{
			name: "empty display name leaves name unset",
			in: GitIdentitySyncInput{
				Email: "zeng@company.example",
			},
			want: GitIdentitySyncResult{GitEmail: "zeng@company.example"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SyncGitIdentity(tc.in)
			if got != tc.want {
				t.Fatalf("SyncGitIdentity(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}
