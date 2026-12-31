package handler

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Managed Bot writes for self-hosted VCS connections (研发云, Forgejo/Gitea,
// GitLab). GitHub mints a short-lived App installation token per repository
// (IssueDaemonGitHubRepoToken); the VCS path answers the same question from
// the workspace's stored connection: "which credential may this daemon use to
// fetch and push this repository, and as whom should commits be authored?".
//
// The daemon asks this endpoint (a) at checkout time to build the
// worktree-private Git identity and (b) from its local git-credential helper
// at push time, so tokens never rest on disk. When the workspace has not
// opted into Managed Bot identity, or no connection covers the repository's
// host, the endpoint answers managed=false and the daemon keeps its host
// credentials for local-owner tasks while refusing cross-user ones.

// Bot identity used for commits on self-hosted VCS providers. GitHub has a
// real bot account (`<slug>[bot]` with a noreply address); 研发云 has no such
// account, so the managed identity is a synthetic Multica agent identity.
// The human triggerer is attributed through the Co-authored-by trailer, the
// same way as on GitHub.
const (
	vcsBotLogin = "multica-agent"
	vcsBotEmail = "multica-agent@multica.ai"
)

type daemonVCSRepoTokenRequest struct {
	RepoURL string `json:"repo_url"`
}

type daemonVCSRepoTokenResponse struct {
	Managed  bool   `json:"managed"`
	Provider string `json:"provider,omitempty"`
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	BotLogin string `json:"bot_login,omitempty"`
	BotEmail string `json:"bot_email,omitempty"`
	Owner    string `json:"owner,omitempty"`
	Repo     string `json:"repo,omitempty"`
	CloneURL string `json:"clone_url,omitempty"`
}

// parsedVCSRepoURL is a repository URL decomposed for connection lookup.
type parsedVCSRepoURL struct {
	Host  string // lowercase host, no port
	Owner string // namespace, first path segment
	Repo  string // repository name, last path segment
	Path  string // full path without leading slash or .git suffix
}

// parseVCSRepoURL parses an HTTPS, HTTP, SSH or scp-style Git remote URL into
// host + repository path. GitHub hosts are rejected: they belong to the
// GitHub App installation path, never to a VCS connection credential.
func parseVCSRepoURL(rawURL string) (parsedVCSRepoURL, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return parsedVCSRepoURL{}, false
	}
	var host, pathPart string
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Hostname() == "" {
			return parsedVCSRepoURL{}, false
		}
		if parsed.Scheme != "https" && parsed.Scheme != "http" && parsed.Scheme != "ssh" {
			return parsedVCSRepoURL{}, false
		}
		host = parsed.Hostname()
		pathPart = parsed.Path
	} else {
		// scp-style: git@host:owner/name.git
		at := strings.Index(trimmed, "@")
		colon := strings.Index(trimmed, ":")
		if at <= 0 || colon <= at+1 || colon == len(trimmed)-1 {
			return parsedVCSRepoURL{}, false
		}
		host = trimmed[at+1 : colon]
		pathPart = trimmed[colon+1:]
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || host == "github.com" || host == "www.github.com" {
		return parsedVCSRepoURL{}, false
	}
	pathPart = strings.Trim(strings.TrimSpace(pathPart), "/")
	pathPart = strings.TrimSuffix(pathPart, ".git")
	pathPart = strings.Trim(pathPart, "/")
	segments := strings.Split(pathPart, "/")
	if len(segments) < 2 {
		return parsedVCSRepoURL{}, false
	}
	for _, seg := range segments {
		if seg == "" || strings.ContainsAny(seg, " \t\r\n@:") {
			return parsedVCSRepoURL{}, false
		}
	}
	return parsedVCSRepoURL{
		Host:  host,
		Owner: segments[0],
		Repo:  segments[len(segments)-1],
		Path:  pathPart,
	}, true
}

// IssueDaemonVCSRepoToken (POST /api/daemon/workspaces/{workspaceId}/vcs/repo-token)
// resolves the workspace's VCS connection credential for one repository when
// the workspace runs Managed Bot Git identity. It mirrors
// IssueDaemonGitHubRepoToken: managed=false means the repository is not
// covered (or bot mode is off), which lets the daemon apply its cross-user
// guard instead of silently borrowing host credentials.
func (h *Handler) IssueDaemonVCSRepoToken(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	if !h.requireDaemonWorkspaceAccess(w, r, workspaceID) {
		return
	}
	if !h.daemonCredentialSeesWorkspaceConfig(r, workspaceID) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !h.isVCSAvailable() || !h.isVCSConfigured() {
		writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{Managed: false})
		return
	}
	var req daemonVCSRepoTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	repoRef, ok := parseVCSRepoURL(req.RepoURL)
	if !ok {
		writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{Managed: false})
		return
	}
	wsUUID, err := parseStrictUUID(workspaceID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid workspace id")
		return
	}
	ws, err := h.Queries.GetWorkspace(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if workspaceAgentGitIdentityMode(ws.Settings) != AgentGitIdentityModeBot {
		writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{Managed: false})
		return
	}
	rows, err := h.Queries.ListVCSConnectionsByWorkspace(r.Context(), wsUUID)
	if err != nil {
		slog.WarnContext(r.Context(), "daemon vcs repo token: list connections failed",
			"workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list connections")
		return
	}
	conn, ok := matchVCSConnectionForHost(rows, repoRef.Host)
	if !ok {
		writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{Managed: false})
		return
	}
	username, token, ok := h.vcsConnectionGitCredential(conn)
	if !ok {
		writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{Managed: false})
		return
	}
	// The repository's own host is authoritative for the credential scope:
	// 研发云 connections may be saved with the portal URL
	// (https://www.srdcloud.cn) while repositories live on code.srdcloud.cn.
	cloneURL := "https://" + repoRef.Host + "/" + repoRef.Path + ".git"
	writeJSON(w, http.StatusOK, daemonVCSRepoTokenResponse{
		Managed:  true,
		Provider: conn.Provider,
		Token:    token,
		Username: username,
		BotLogin: vcsBotLogin,
		BotEmail: vcsBotEmail,
		Owner:    repoRef.Owner,
		Repo:     repoRef.Repo,
		CloneURL: cloneURL,
	})
}

// canonicalVCSHost normalizes known 研发云 portal hosts to the Git host.
// 研发云 SSO connections are often saved with the portal URL
// (https://www.srdcloud.cn, srdcloud.DefaultBaseURL), while repository clones
// are served from https://code.srdcloud.cn. Matching without this
// normalization leaves the daemon with no credential for the repo host and
// causes Managed Bot checkouts to skip identity/credential injection.
func canonicalVCSHost(hostPort string) string {
	host := strings.ToLower(strings.TrimSpace(hostPort))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = strings.ToLower(h)
	}
	if host == "www.srdcloud.cn" || host == "srdcloud.cn" {
		return "code.srdcloud.cn"
	}
	return host
}

// matchVCSConnectionForHost finds the connection whose instance URL host
// covers the repository host. Connections are host-scoped, matching the
// existing daemon git-credential map that is keyed by instance host.
func matchVCSConnectionForHost(rows []db.VcsConnection, host string) (db.VcsConnection, bool) {
	want := canonicalVCSHost(host)
	for _, row := range rows {
		if canonicalVCSHost(instanceURLHost(row.InstanceUrl)) == want {
			return row, true
		}
	}
	return db.VcsConnection{}, false
}

// vcsConnectionGitCredential returns the decrypted username/token the daemon
// may use for git operations on this connection. The dedicated git pair wins;
// when only the connection access token was stored (研发云's connect form
// treats it as the token the user pasted) it is used with the conventional
// "oauth2" username.
func (h *Handler) vcsConnectionGitCredential(conn db.VcsConnection) (username, token string, ok bool) {
	encrypted := conn.GitTokenEncrypted
	if encrypted == "" {
		encrypted = conn.AccessTokenEncrypted
	}
	if encrypted == "" {
		return "", "", false
	}
	plaintext, err := h.openVCSSecret(encrypted)
	if err != nil {
		slog.Warn("daemon vcs repo token: decrypt credential failed",
			"connection_id", uuidToString(conn.ID), "provider", conn.Provider, "error", err)
		return "", "", false
	}
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" {
		return "", "", false
	}
	username = strings.TrimSpace(conn.GitUsername)
	if username == "" {
		username = "oauth2"
	}
	return username, plaintext, true
}
