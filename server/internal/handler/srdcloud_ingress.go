package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/integrations/vcs"
	"github.com/multica-ai/multica/server/pkg/db/generated"
)

// HandleSrdcloudGlobalIngress serves the single message-center subscription
// shared by the whole deployment. Unlike the per-connection webhook, one
// subscription pushes every account's/repository's events to this one URL, so
// each event is routed to the connection that owns the repository it names.
//
// Routing keys, in priority order:
//  1. A custom marker on the subscription URL (?repo=, ?connection=) — the
//     caller pins all events of this subscription to one repo/connection.
//  2. data.after.code / data.after.project (CDC project rows, e.g.
//     "Pro111718/pro1181802").
//  3. data.refupdate.project (branch-push events, e.g. "p/sp/ruby2").
//  4. The MR/CI repoFullName the vcs adapter already normalizes.
//
// A repository key is matched against each workspace's configured repos, whose
// clone URLs look like https://code.srdcloud.cn/<owner>/<repo>.git. Matching is
// namespace-suffix based so a project code can be shorter than the clone path.
const (
	srdcloudIngressRepoQuery       = "repo"
	srdcloudIngressConnectionQuery = "connection"
)

type srdcloudIngressTarget struct {
	Conn  db.VcsConnection
	Repos []RepoData
}

// srdcloudRepoIdentity extracts the repository key carried by one raw event.
// Returns "" when the event names no repository.
func srdcloudRepoIdentity(raw json.RawMessage, normalized vcs.CloudEvent) string {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) == nil {
		var data map[string]json.RawMessage
		if json.Unmarshal(env.Data, &data) == nil {
			// (2)+ CDC after.code / after.project.
			if after, ok := data["after"]; ok {
				var row map[string]json.RawMessage
				if json.Unmarshal(after, &row) == nil {
					for _, key := range []string{"code", "project", "repoFullName", "repo_full_name", "fullName"} {
						if v, ok := row[key]; ok {
							var s string
							if json.Unmarshal(v, &s) == nil && s != "" {
								return s
							}
						}
					}
				}
			}
			// (3) ref-updated project path.
			if ref, ok := data["refupdate"]; ok {
				var ru struct {
					Project string `json:"project"`
				}
				if json.Unmarshal(ref, &ru) == nil && ru.Project != "" {
					return ru.Project
				}
			}
			// Flat data variants.
			for _, key := range []string{"repoFullName", "repo_full_name", "project", "code"} {
				if v, ok := data[key]; ok {
					var s string
					if json.Unmarshal(v, &s) == nil && s != "" {
						return s
					}
				}
			}
		}
	}
	// (4) normalized MR/CI repo name.
	if normalized.PullRequest != nil {
		owner, name := normalized.PullRequest.RepoOwner, normalized.PullRequest.RepoName
		if owner != "" && name != "" {
			return owner + "/" + name
		}
	}
	return ""
}

// normalizeRepoKey reduces a repository key or clone URL to a lowercase
// owner/repo path for comparison.
func normalizeRepoKey(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	if u, err := url.Parse(s); err == nil && u.Host != "" {
		s = strings.Trim(u.Path, "/")
	}
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	return s
}

// repoKeyMatches reports whether the event's repository key belongs to the
// configured clone URL. Suffix matching lets a short project code
// ("pro111718/pro1181802") match a fuller clone path
// ("group/pro111718/pro1181802").
func repoKeyMatches(eventKey, cloneURL string) bool {
	key := normalizeRepoKey(eventKey)
	repo := normalizeRepoKey(cloneURL)
	if key == "" || repo == "" {
		return false
	}
	return key == repo || strings.HasSuffix(repo, "/"+key) || strings.HasSuffix(key, "/"+repo)
}

// loadSrdcloudIngressTargets returns every rdcloud connection with its
// workspace's configured repositories, for routing one shared-subscription
// event to the right owner.
func (h *Handler) loadSrdcloudIngressTargets(ctx context.Context) ([]srdcloudIngressTarget, error) {
	rows, err := h.DB.Query(ctx, `
		SELECT c.id, c.workspace_id, c.provider, c.instance_url, c.account_login,
		       c.access_token_encrypted, c.webhook_secret_encrypted,
		       c.git_username, c.git_token_encrypted, c.connected_by_id,
		       c.created_at, c.updated_at, w.repos
		FROM vcs_connection c
		JOIN workspace w ON w.id = c.workspace_id
		WHERE c.provider = 'rdcloud'
		ORDER BY c.created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []srdcloudIngressTarget
	for rows.Next() {
		var c db.VcsConnection
		var reposRaw []byte
		if err := rows.Scan(
			&c.ID, &c.WorkspaceID, &c.Provider, &c.InstanceUrl, &c.AccountLogin,
			&c.AccessTokenEncrypted, &c.WebhookSecretEncrypted,
			&c.GitUsername, &c.GitTokenEncrypted, &c.ConnectedByID,
			&c.CreatedAt, &c.UpdatedAt, &reposRaw,
		); err != nil {
			return nil, err
		}
		out = append(out, srdcloudIngressTarget{Conn: c, Repos: parseWorkspaceRepos(reposRaw)})
	}
	return out, rows.Err()
}

// routeSrdcloudIngressEvents resolves which targets each event should be
// delivered to. A pinned subscription URL marker wins over per-event keys.
func routeSrdcloudIngressEvents(targets []srdcloudIngressTarget, pinnedRepo, pinnedConnID string, events []json.RawMessage, normalized []vcs.CloudEvent) map[int][]srdcloudIngressTarget {
	routes := make(map[int][]srdcloudIngressTarget, len(events))
	for i, raw := range events {
		var ev vcs.CloudEvent
		if i < len(normalized) {
			ev = normalized[i]
		}
		key := srdcloudRepoIdentity(raw, ev)
		for _, target := range targets {
			if pinnedConnID != "" {
				if uuidToString(target.Conn.ID) == pinnedConnID {
					routes[i] = append(routes[i], target)
				}
				continue
			}
			if pinnedRepo != "" {
				if targetOwnsRepo(target, pinnedRepo) {
					routes[i] = append(routes[i], target)
				}
				continue
			}
			if key != "" && targetOwnsRepo(target, key) {
				routes[i] = append(routes[i], target)
			}
		}
	}
	return routes
}

func targetOwnsRepo(target srdcloudIngressTarget, key string) bool {
	for _, repo := range target.Repos {
		if repoKeyMatches(key, repo.URL) {
			return true
		}
	}
	return false
}

// HandleSrdcloudGlobalIngress is registered at
// POST /api/webhooks/srdcloud/ingress.
func (h *Handler) HandleSrdcloudGlobalIngress(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pinnedRepo := strings.TrimSpace(q.Get(srdcloudIngressRepoQuery))
	pinnedConn := strings.TrimSpace(q.Get(srdcloudIngressConnectionQuery))

	r.Body = http.MaxBytesReader(w, r.Body, maxSrdcloudWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	body = stripBOM(body)
	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		writeError(w, http.StatusBadRequest, "body must be a CloudEvents 1.0 batch (JSON array)")
		return
	}
	if len(batch) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "accepted": 0})
		return
	}
	if len(batch) > maxSrdcloudBatchEvents {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("batch exceeds %d events", maxSrdcloudBatchEvents))
		return
	}

	provider, ok := vcs.For(string(vcs.KindRdcloud))
	if !ok {
		writeError(w, http.StatusInternalServerError, "rdcloud provider unavailable")
		return
	}
	parser, ok := provider.(vcs.CloudEventBatchParser)
	if !ok {
		writeError(w, http.StatusInternalServerError, "rdcloud provider cannot parse batches")
		return
	}
	normalized, err := parser.ParseCloudEventBatch(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid cloudevents batch")
		return
	}

	targets, err := h.loadSrdcloudIngressTargets(r.Context())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "accepted": 0})
			return
		}
		slog.ErrorContext(r.Context(), "srdcloud ingress: load targets failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to resolve subscriptions")
		return
	}
	routes := routeSrdcloudIngressEvents(targets, pinnedRepo, pinnedConn, batch, normalized)

	lookupCtx, cancel := context.WithTimeout(r.Context(), vcsWebhookLookupBudget)
	defer cancel()
	accepted := 0
	for i, ev := range normalized {
		for _, target := range routes[i] {
			conn := target.Conn
			switch {
			case ev.PullRequest != nil:
				pr := *ev.PullRequest
				if pr.HTMLURL == "" {
					pr.HTMLURL = rdcloudFallbackMRURL(conn.InstanceUrl, pr)
				}
				pr = h.fillVCSPullRequestStats(lookupCtx, conn, provider, pr)
				h.mirrorVCSPullRequest(r.Context(), conn, pr)
				accepted++
			case ev.CIStatus != nil:
				h.mirrorVCSCIStatus(r.Context(), conn, *ev.CIStatus)
				accepted++
			}
		}
	}
	if accepted == 0 {
		slog.WarnContext(r.Context(), "srdcloud ingress: no matching connection", "events", len(batch))
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "accepted": accepted})
}
