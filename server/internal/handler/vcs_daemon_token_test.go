package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseVCSRepoURL(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		wantOK   bool
		wantHost string
		wantPath string
		wantOwn  string
		wantRepo string
	}{
		{"https", "https://code.srdcloud.cn/acme/demo", true, "code.srdcloud.cn", "acme/demo", "acme", "demo"},
		{"https with .git and slash", "https://code.srdcloud.cn/acme/demo.git/", true, "code.srdcloud.cn", "acme/demo", "acme", "demo"},
		{"scp style", "git@code.srdcloud.cn:acme/demo.git", true, "code.srdcloud.cn", "acme/demo", "acme", "demo"},
		{"ssh url", "ssh://git@code.srdcloud.cn/acme/demo.git", true, "code.srdcloud.cn", "acme/demo", "acme", "demo"},
		{"nested group", "https://gitlab.example.com/group/sub/demo.git", true, "gitlab.example.com", "group/sub/demo", "group", "demo"},
		{"github https is not a vcs repo", "https://github.com/acme/demo", false, "", "", "", ""},
		{"github scp is not a vcs repo", "git@github.com:acme/demo.git", false, "", "", "", ""},
		{"missing repo", "https://code.srdcloud.cn/acme", false, "", "", "", ""},
		{"empty", "  ", false, "", "", "", ""},
		{"unsupported scheme", "file:///tmp/repo.git", false, "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseVCSRepoURL(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("ok = %t, want %t (%+v)", ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Host != tc.wantHost || got.Path != tc.wantPath || got.Owner != tc.wantOwn || got.Repo != tc.wantRepo {
				t.Fatalf("got %+v, want host=%q path=%q owner=%q repo=%q", got, tc.wantHost, tc.wantPath, tc.wantOwn, tc.wantRepo)
			}
		})
	}
}

func TestIssueDaemonVCSRepoToken(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	box := withVCSBox(t)
	seedVCSConnection(t, ctx, box, "rdcloud", "https://code.srdcloud.cn")
	t.Cleanup(func() { cleanupVCS(context.Background(), "") })

	var previous []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = $1 WHERE id = $2`, previous, testWorkspaceID)
	})
	setBotMode := func(t *testing.T, on bool) {
		t.Helper()
		if on {
			dbfx.Exec(t, `UPDATE workspace SET settings = COALESCE(settings, '{}'::jsonb) || '{"agent_git_identity_mode":"bot"}'::jsonb WHERE id = $1`, testWorkspaceID)
			return
		}
		dbfx.Exec(t, `UPDATE workspace SET settings = COALESCE(settings, '{}'::jsonb) || '{"agent_git_identity_mode":"host"}'::jsonb WHERE id = $1`, testWorkspaceID)
	}
	call := func(t *testing.T, repoURL string) daemonVCSRepoTokenResponse {
		t.Helper()
		w := httptest.NewRecorder()
		req := withURLParam(
			newRequest("POST", "/api/daemon/workspaces/"+testWorkspaceID+"/vcs/repo-token", map[string]any{"repo_url": repoURL}),
			"workspaceId", testWorkspaceID,
		)
		testHandler.IssueDaemonVCSRepoToken(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		var resp daemonVCSRepoTokenResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return resp
	}

	t.Run("bot mode resolves the connection credential", func(t *testing.T) {
		setBotMode(t, true)
		resp := call(t, "https://code.srdcloud.cn/acme/demo.git")
		if !resp.Managed {
			t.Fatalf("managed = false, want true: %+v", resp)
		}
		if resp.Provider != "rdcloud" || resp.Token != "tok" || resp.Username != "oauth2" {
			t.Fatalf("credential = %+v, want provider=rdcloud token=tok username=oauth2", resp)
		}
		if resp.BotLogin != vcsBotLogin || resp.BotEmail != vcsBotEmail {
			t.Fatalf("bot identity = %q <%q>, want %q <%q>", resp.BotLogin, resp.BotEmail, vcsBotLogin, vcsBotEmail)
		}
		if resp.Owner != "acme" || resp.Repo != "demo" {
			t.Fatalf("repo identity = %q/%q, want acme/demo", resp.Owner, resp.Repo)
		}
		if resp.CloneURL != "https://code.srdcloud.cn/acme/demo.git" {
			t.Fatalf("clone_url = %q", resp.CloneURL)
		}
	})

	t.Run("scp style remote resolves too", func(t *testing.T) {
		setBotMode(t, true)
		resp := call(t, "git@code.srdcloud.cn:acme/demo.git")
		if !resp.Managed || resp.CloneURL != "https://code.srdcloud.cn/acme/demo.git" {
			t.Fatalf("resp = %+v", resp)
		}
	})

	t.Run("host mode returns managed=false", func(t *testing.T) {
		setBotMode(t, false)
		if resp := call(t, "https://code.srdcloud.cn/acme/demo.git"); resp.Managed || resp.Token != "" {
			t.Fatalf("resp = %+v, want unmanaged", resp)
		}
	})

	t.Run("unknown host returns managed=false", func(t *testing.T) {
		setBotMode(t, true)
		if resp := call(t, "https://other.example.com/acme/demo.git"); resp.Managed || resp.Token != "" {
			t.Fatalf("resp = %+v, want unmanaged", resp)
		}
	})

	t.Run("github url stays on the GitHub path", func(t *testing.T) {
		setBotMode(t, true)
		if resp := call(t, "https://github.com/acme/demo.git"); resp.Managed || resp.Token != "" {
			t.Fatalf("resp = %+v, want unmanaged", resp)
		}
	})
}
