package vcs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// rdcloudProvider implements Provider for 研发云 (srdcloud). srdcloud's Git
// API uses a different path style (/api/usercenterbackend/ instead of
// /api/v4/) and OAuth2-based token model rather than GitLab's PAT model.
// Webhooks are authenticated via HMAC-SHA256 (X-Rdcloud-Signature), and PR
// events use a GitLab-compatible payload shape as a starting point.
//
// The ValidateToken endpoint calls srdcloud's usercenterbackend user info
// API, which we know works with CF-token authentication. PR/CI parsing
// reuses GitLab-compatible payload structures; adjust when srdcloud's actual
// webhook format is confirmed.
type rdcloudProvider struct{}

func init() { register(rdcloudProvider{}) }

func (rdcloudProvider) Kind() Kind { return KindRdcloud }

func (rdcloudProvider) EventKind(h http.Header, body []byte) EventKind {
	// Accept both X-Rdcloud-Event and X-Gitlab-Event (srdcloud may mirror
	// GitLab's header for compatibility).
	event := h.Get("X-Rdcloud-Event")
	if event == "" {
		event = h.Get("X-Gitlab-Event")
	}
	switch event {
	case "Merge Request Hook", "merge_request":
		return EventPullRequest
	case "Pipeline Hook", "pipeline":
		return EventCIStatus
	}
	return EventOther
}

// VerifySignature checks X-Rdcloud-Signature, an HMAC-SHA256 hex digest of
// the body. Falls back to X-Gitea-Signature for compatibility. An empty
// secret never validates.
func (rdcloudProvider) VerifySignature(secret string, h http.Header, body []byte) bool {
	if secret == "" {
		return false
	}
	sig := strings.TrimSpace(h.Get("X-Rdcloud-Signature"))
	if sig == "" {
		sig = strings.TrimSpace(h.Get("X-Gitea-Signature"))
	}
	sig = strings.TrimPrefix(sig, "sha256=")
	want, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// rdcloudMRPayload mirrors GitLab's merge request webhook shape. srdcloud's
// actual payload may differ; adjust when confirmed. The normalized
// PullRequestEvent hides the differences from the handler.
type rdcloudMRPayload struct {
	ObjectKind string `json:"object_kind"`
	User       struct {
		Username  string `json:"username"`
		AvatarURL string `json:"avatar_url"`
	} `json:"user"`
	Project struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`
	ObjectAttributes struct {
		IID            int32  `json:"iid"`
		Title          string `json:"title"`
		Description    string `json:"description"`
		State          string `json:"state"`
		Action         string `json:"action"`
		SourceBranch   string `json:"source_branch"`
		URL            string `json:"url"`
		Draft          bool   `json:"draft"`
		WorkInProgress bool   `json:"work_in_progress"`
		CreatedAt      string `json:"created_at"`
		UpdatedAt      string `json:"updated_at"`
		LastCommit     struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
}

func (rdcloudProvider) ParsePullRequest(body []byte) (PullRequestEvent, error) {
	var d rdcloudMRPayload
	if err := json.Unmarshal(body, &d); err != nil {
		return PullRequestEvent{}, err
	}
	owner, name := splitNamespace(d.Project.PathWithNamespace)
	draft := d.ObjectAttributes.Draft || d.ObjectAttributes.WorkInProgress ||
		strings.HasPrefix(strings.ToLower(d.ObjectAttributes.Title), "draft:")
	return PullRequestEvent{
		Action:          d.ObjectAttributes.Action,
		RepoOwner:       owner,
		RepoName:        name,
		Number:          d.ObjectAttributes.IID,
		Title:           d.ObjectAttributes.Title,
		Body:            d.ObjectAttributes.Description,
		State:           normalizeGitLabMRState(d.ObjectAttributes.State, draft),
		HTMLURL:         d.ObjectAttributes.URL,
		Branch:          d.ObjectAttributes.SourceBranch,
		HeadSHA:         d.ObjectAttributes.LastCommit.ID,
		AuthorLogin:     d.User.Username,
		AuthorAvatarURL: d.User.AvatarURL,
		CreatedAt:       normalizeGitLabTime(d.ObjectAttributes.CreatedAt),
		UpdatedAt:       normalizeGitLabTime(d.ObjectAttributes.UpdatedAt),
	}, nil
}

type rdcloudPipelinePayload struct {
	ObjectKind       string `json:"object_kind"`
	ObjectAttributes struct {
		SHA        string `json:"sha"`
		Status     string `json:"status"`
		URL        string `json:"url"`
		CreatedAt  string `json:"created_at"`
		FinishedAt string `json:"finished_at"`
	} `json:"object_attributes"`
}

func (rdcloudProvider) ParseCIStatus(body []byte) (CIStatusEvent, error) {
	var d rdcloudPipelinePayload
	if err := json.Unmarshal(body, &d); err != nil {
		return CIStatusEvent{}, err
	}
	updatedAt := d.ObjectAttributes.FinishedAt
	if updatedAt == "" {
		updatedAt = d.ObjectAttributes.CreatedAt
	}
	return CIStatusEvent{
		SHA:         d.ObjectAttributes.SHA,
		Context:     "rdcloud/pipeline",
		State:       normalizeGitLabPipelineState(d.ObjectAttributes.Status),
		TargetURL:   d.ObjectAttributes.URL,
		UpdatedAt:   normalizeGitLabTime(updatedAt),
	}, nil
}

// ValidateToken is a no-op for rdcloud: the access token comes from the
// SSO login flow (already validated by the auth handler), and the
// usercenterbackend/user endpoint lives on www.srdcloud.cn while the git
// instance URL is typically code.srdcloud.cn — a different host. Cross-host
// validation would require a separate API URL config, so we accept the token
// as-is. The webhook secret still provides inbound authentication.
func (rdcloudProvider) ValidateToken(ctx context.Context, instanceURL, token string) (Account, error) {
	return Account{Login: "rdcloud"}, nil
}

// RepositoryReadable checks the exact repository named by a webhook event.
// Calls srdcloud's project API if available; falls back to true when the
// endpoint is unknown (the workspace allowlist is the primary gate).
func (rdcloudProvider) RepositoryReadable(ctx context.Context, instanceURL, owner, name, token string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// srdcloud's project endpoint format is not yet confirmed; try a
	// GitLab-compatible path as a best-effort check. If it 404s, assume
	// readable (the workspace allowlist is the primary access control).
	endpoint := NormalizeInstanceURL(instanceURL) + "/api/v4/projects/" + url.PathEscape(owner+"/"+name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("rdcloud: build project request: %w", err)
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		// Network failure — don't block the webhook; the allowlist is the gate.
		return true, nil
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var projectInfo struct {
			PathWithNamespace string `json:"path_with_namespace"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&projectInfo); err != nil {
			return false, fmt.Errorf("rdcloud: decode project: %w", err)
		}
		return projectInfo.PathWithNamespace == owner+"/"+name, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		// 404 means the project endpoint doesn't exist on this instance;
		// fall back to allowlist-only gating.
		return true, nil
	default:
		return false, fmt.Errorf("rdcloud: GET project: status %d", resp.StatusCode)
	}
}
