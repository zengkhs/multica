package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/vcs"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// ── Response mappers ────────────────────────────────────────────────────────

// vcsPullRequestToResponse maps a stored VCS PR onto the shared PR response
// shape for single-PR webhook broadcasts (no aggregated check counts; the
// frontend re-queries the issue's PR list for fresh counts).
func vcsPullRequestToResponse(p db.VcsPullRequest) GitHubPullRequestResponse {
	return GitHubPullRequestResponse{
		ID:               uuidToString(p.ID),
		Provider:         p.Provider,
		WorkspaceID:      uuidToString(p.WorkspaceID),
		RepoOwner:        p.RepoOwner,
		RepoName:         p.RepoName,
		Number:           p.PrNumber,
		Title:            p.Title,
		State:            p.State,
		HtmlURL:          p.HtmlUrl,
		Branch:           textToPtr(p.Branch),
		AuthorLogin:      textToPtr(p.AuthorLogin),
		AuthorAvatarURL:  textToPtr(p.AuthorAvatarUrl),
		MergedAt:         timestampToPtr(p.MergedAt),
		ClosedAt:         timestampToPtr(p.ClosedAt),
		PRCreatedAt:      timestampToString(p.PrCreatedAt),
		PRUpdatedAt:      timestampToString(p.PrUpdatedAt),
		MergeableState:   strPtrOrNil(p.MergeableState),
		Mergeable:        strPtrOrNil(p.MergeableState),
		ChecksConclusion: nil,
		Additions:        p.Additions,
		Deletions:        p.Deletions,
		ChangedFiles:     p.ChangedFiles,
	}
}

// vcsPullRequestRowToResponse maps an issue's PR-list row, which carries the
// aggregated commit-status counts, onto the shared response shape.
func vcsPullRequestRowToResponse(p db.ListVCSPullRequestsByIssueRow) GitHubPullRequestResponse {
	return GitHubPullRequestResponse{
		ID:               uuidToString(p.ID),
		Provider:         p.Provider,
		WorkspaceID:      uuidToString(p.WorkspaceID),
		RepoOwner:        p.RepoOwner,
		RepoName:         p.RepoName,
		Number:           p.PrNumber,
		Title:            p.Title,
		State:            p.State,
		HtmlURL:          p.HtmlUrl,
		Branch:           textToPtr(p.Branch),
		AuthorLogin:      textToPtr(p.AuthorLogin),
		AuthorAvatarURL:  textToPtr(p.AuthorAvatarUrl),
		MergedAt:         timestampToPtr(p.MergedAt),
		ClosedAt:         timestampToPtr(p.ClosedAt),
		PRCreatedAt:      timestampToString(p.PrCreatedAt),
		PRUpdatedAt:      timestampToString(p.PrUpdatedAt),
		MergeableState:   strPtrOrNil(p.MergeableState),
		Mergeable:        strPtrOrNil(p.MergeableState),
		ChecksConclusion: aggregateChecksConclusion(p.ChecksFailed, p.ChecksPassed, p.ChecksPending, p.ChecksTotal),
		ChecksTotal:      p.ChecksTotal,
		ChecksPassed:     p.ChecksPassed,
		ChecksFailed:     p.ChecksFailed,
		ChecksPending:    p.ChecksPending,
		ChecksRunning:    p.ChecksPending,
		FailedCheckNames: []string{},
		Additions:        p.Additions,
		Deletions:        p.Deletions,
		ChangedFiles:     p.ChangedFiles,
	}
}

// ── Webhook ─────────────────────────────────────────────────────────────────

// HandleVCSWebhook (POST /api/webhooks/vcs/{connectionId}) authenticates and
// mirrors webhooks from any token-based Git provider. The connection id in the path
// selects the workspace, the provider, and the decryption secret; the provider
// adapter handles the provider-specific signature scheme, event header, and
// payload shape, returning normalized events to the shared mirror logic below.
func (h *Handler) HandleVCSWebhook(w http.ResponseWriter, r *http.Request) {
	// Where the integration is off (the managed cloud) the endpoint behaves as
	// if it does not exist — a bare 404 that reveals nothing about config, the
	// same response a genuinely unknown connection id gets below.
	if !h.isVCSAvailable() {
		writeError(w, http.StatusNotFound, "unknown connection")
		return
	}
	if !h.isVCSConfigured() {
		writeError(w, http.StatusNotFound, "unknown connection")
		return
	}
	connUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "connectionId"), "connection id")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20)) // 10 MiB cap
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body failed")
		return
	}

	conn, err := h.Queries.GetVCSConnectionByID(r.Context(), connUUID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("vcs: lookup connection failed", "err", err)
		}
		writeError(w, http.StatusNotFound, "unknown connection")
		return
	}
	provider, ok := vcs.For(conn.Provider)
	if !ok {
		slog.Error("vcs: connection has unknown provider", "provider", conn.Provider)
		writeError(w, http.StatusInternalServerError, "unknown provider")
		return
	}

	// 研发云消息中心 pushes CloudEvents 1.0 batches with no signature headers
	// (the connection URL is the credential). Hand the batch to the provider's
	// batch adapter before signature verification; every other provider keeps
	// the signed single-payload path below.
	if batchParser, ok := provider.(vcs.CloudEventBatchParser); ok && isCloudEventsBatch(r, body) {
		h.handleVCSCloudEventBatch(w, r, conn, provider, batchParser, body)
		return
	}

	secret, err := h.openVCSSecret(conn.WebhookSecretEncrypted)
	if err != nil {
		slog.Error("vcs: decrypt webhook secret failed", "err", err)
		writeError(w, http.StatusInternalServerError, "secret error")
		return
	}
	if !provider.VerifySignature(secret, r.Header, body) {
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	systemHook := conn.Provider == string(vcs.KindGitLab) && r.Header.Get("X-Gitlab-Event") == "System Hook"
	switch provider.EventKind(r.Header, body) {
	case vcs.EventPullRequest:
		if pr, err := provider.ParsePullRequest(body); err != nil {
			slog.Warn("vcs: bad pull_request payload", "provider", conn.Provider, "err", err)
		} else {
			// The provider calls below share one budget so the webhook answers
			// well inside GitLab's default 10-second delivery timeout: under a
			// system hook, the stats lookup only gets what the access check left.
			lookupCtx, cancelLookups := context.WithTimeout(r.Context(), vcsWebhookLookupBudget)
			defer cancelLookups()
			if systemHook {
				ws, err := h.Queries.GetWorkspace(r.Context(), conn.WorkspaceID)
				if err != nil {
					slog.Warn("vcs: load workspace for system hook failed", "err", err)
					writeError(w, http.StatusServiceUnavailable, "workspace lookup failed")
					return
				}
				if !gitLabSystemHookRepoAllowed(ws.Repos, conn.InstanceUrl, pr.RepoOwner, pr.RepoName) {
					break
				}
				if checker, ok := provider.(vcs.RepositoryAccessChecker); ok {
					token, err := h.openVCSSecret(conn.AccessTokenEncrypted)
					if err != nil || token == "" {
						slog.Warn("vcs: open access token for system hook failed", "err", err)
						writeError(w, http.StatusInternalServerError, "access token error")
						return
					}
					readable, err := checker.RepositoryReadable(lookupCtx, conn.InstanceUrl, pr.RepoOwner, pr.RepoName, token)
					if err != nil {
						slog.Warn("vcs: system-hook repository access lookup failed", "provider", conn.Provider, "err", err)
						writeError(w, http.StatusServiceUnavailable, "repository access lookup failed")
						return
					}
					if !readable {
						break
					}
				}
			}
			pr = h.fillVCSPullRequestStats(lookupCtx, conn, provider, pr)
			h.mirrorVCSPullRequest(r.Context(), conn, pr)
		}
	case vcs.EventCIStatus:
		if st, err := provider.ParseCIStatus(body); err != nil {
			slog.Warn("vcs: bad status payload", "provider", conn.Provider, "err", err)
		} else {
			h.mirrorVCSCIStatus(r.Context(), conn, st)
		}
	default:
		// Acknowledge unmodelled events so the provider doesn't flag the hook.
	}
	w.WriteHeader(http.StatusAccepted)
}

// vcsWebhookLookupBudget caps the provider calls one pull request event can make
// (system-hook access check plus diff stats lookup). A variable so tests can
// time out a stalled provider sooner.
var vcsWebhookLookupBudget = 5 * time.Second

// isCloudEventsBatch reports whether the request is a CloudEvents 1.0 batch
// push: the message center sets application/cloudevents-batch+json, and the
// body is a JSON array. The body check keeps the route working behind proxies
// that drop or rewrite the content type.
func isCloudEventsBatch(r *http.Request, body []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/cloudevents-batch+json") {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// handleVCSCloudEventBatch serves a 研发云 message-center push: one request
// carries N events. An empty batch is the subscription reachability probe and
// answers 200 immediately. A malformed batch answers 400 (the sender records a
// permanent error instead of retrying); per-event parse failures are skipped
// and acknowledged so one poison event cannot wedge the subscription. Success
// is 200 — the sender retries only on 5xx.
func (h *Handler) handleVCSCloudEventBatch(w http.ResponseWriter, r *http.Request, conn db.VcsConnection, provider vcs.Provider, parser vcs.CloudEventBatchParser, body []byte) {
	events, err := parser.ParseCloudEventBatch(body)
	if err != nil {
		slog.Warn("vcs: bad cloudevents batch", "provider", conn.Provider, "err", err)
		writeError(w, http.StatusBadRequest, "invalid cloudevents batch")
		return
	}
	if len(events) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "accepted": 0})
		return
	}
	lookupCtx, cancelLookups := context.WithTimeout(r.Context(), vcsWebhookLookupBudget)
	defer cancelLookups()
	accepted := 0
	for _, ev := range events {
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
	writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "accepted": accepted})
}

// rdcloudFallbackMRURL builds a best-effort browser URL when a 研发云 event
// carries no link of its own. The platform's open API exposes no merge request
// URL field, so this follows the code-host layout; a payload that carries a
// url/webUrl always wins.
func rdcloudFallbackMRURL(instanceURL string, ev vcs.PullRequestEvent) string {
	base := strings.TrimRight(strings.TrimSpace(instanceURL), "/")
	if base == "" || ev.RepoOwner == "" || ev.RepoName == "" || ev.Number == 0 {
		return ""
	}
	return fmt.Sprintf("%s/%s/%s/merge_requests/%d", base, ev.RepoOwner, ev.RepoName, ev.Number)
}

// fillVCSPullRequestStats looks up diff stats for providers whose webhook
// payload omits them (GitLab). The lookup is best effort: on failure the event
// keeps the payload's zeros and the pull request is still mirrored. The upsert
// then keeps any counts already stored for the same head, so a failed lookup
// never erases them.
func (h *Handler) fillVCSPullRequestStats(ctx context.Context, conn db.VcsConnection, provider vcs.Provider, ev vcs.PullRequestEvent) vcs.PullRequestEvent {
	fetcher, ok := provider.(vcs.PullRequestStatsFetcher)
	if !ok || ev.Additions != 0 || ev.Deletions != 0 || ev.ChangedFiles != 0 {
		return ev
	}
	if ev.RepoOwner == "" || ev.RepoName == "" || ev.Number == 0 {
		return ev
	}
	token, err := h.openVCSSecret(conn.AccessTokenEncrypted)
	if err != nil || token == "" {
		return ev
	}
	stats, err := fetcher.PullRequestStats(ctx, conn.InstanceUrl, ev.RepoOwner, ev.RepoName, ev.Number, token)
	if err != nil {
		// err holds a fixed category and at most an HTTP status, never
		// provider response content.
		slog.Warn("vcs: pull request stats lookup failed", "provider", conn.Provider, "err", err)
		return ev
	}
	ev.Additions, ev.Deletions, ev.ChangedFiles = stats.Additions, stats.Deletions, stats.ChangedFiles
	return ev
}

// A system hook covers the entire GitLab instance. Only repositories explicitly
// configured in this workspace may affect its issues; a similarly named repo
// on another host or under another namespace must not match.
func gitLabSystemHookRepoAllowed(raw []byte, instanceURL, owner, name string) bool {
	var repos []workspaceRepoRef
	if json.Unmarshal(raw, &repos) != nil || owner == "" || name == "" {
		return false
	}
	instance, err := url.Parse(instanceURL)
	if err != nil || instance.Host == "" {
		return false
	}
	want := strings.Trim(instance.Path, "/")
	if want != "" {
		want += "/"
	}
	want += owner + "/" + name
	for _, repo := range repos {
		u, err := parseGitLabRepoURL(strings.TrimSpace(repo.URL))
		if err != nil || !gitLabRepoURLMatchesInstance(u, instance) {
			continue
		}
		path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		if path == want {
			return true
		}
	}
	return false
}

func parseGitLabRepoURL(raw string) (*url.URL, error) {
	if strings.Contains(raw, "://") {
		return url.Parse(raw)
	}
	at := strings.Index(raw, "@")
	colon := strings.Index(raw, ":")
	if at <= 0 || colon <= at+1 || colon == len(raw)-1 {
		return nil, errors.New("invalid scp-style repository URL")
	}
	return &url.URL{Scheme: "ssh", Host: raw[at+1 : colon], Path: "/" + raw[colon+1:], User: url.User(raw[:at])}, nil
}
func gitLabRepoURLMatchesInstance(repo, instance *url.URL) bool {
	if repo.RawQuery != "" || repo.Fragment != "" {
		return false
	}
	if repo.Scheme == "ssh" {
		return strings.EqualFold(repo.Hostname(), instance.Hostname()) && repo.User != nil && repo.User.Username() == "git"
	}
	if repo.Scheme == "https" || repo.Scheme == "http" {
		return repo.Scheme == instance.Scheme && strings.EqualFold(repo.Host, instance.Host) && repo.User == nil
	}
	return false
}

func (h *Handler) mirrorVCSPullRequest(ctx context.Context, conn db.VcsConnection, ev vcs.PullRequestEvent) {
	if ev.RepoOwner == "" || ev.RepoName == "" || ev.Number == 0 {
		slog.Warn("vcs: pull_request missing repo identity", "provider", conn.Provider)
		return
	}

	// The stored state before this event, so a merge completes issues once —
	// when it happens — and not again on a later event of a merged PR.
	prevState := ""
	if prev, err := h.Queries.GetVCSPullRequestByKey(ctx, db.GetVCSPullRequestByKeyParams{
		ConnectionID: conn.ID,
		RepoOwner:    ev.RepoOwner,
		RepoName:     ev.RepoName,
		PrNumber:     ev.Number,
	}); err == nil {
		prevState = prev.State
	}

	pr, err := h.Queries.UpsertVCSPullRequest(ctx, db.UpsertVCSPullRequestParams{
		WorkspaceID:     conn.WorkspaceID,
		ConnectionID:    conn.ID,
		Provider:        conn.Provider,
		RepoOwner:       ev.RepoOwner,
		RepoName:        ev.RepoName,
		PrNumber:        ev.Number,
		Title:           ev.Title,
		State:           ev.State,
		HtmlUrl:         ev.HTMLURL,
		Branch:          ptrToText(strPtrOrNil(ev.Branch)),
		AuthorLogin:     ptrToText(strPtrOrNil(ev.AuthorLogin)),
		AuthorAvatarUrl: ptrToText(strPtrOrNil(ev.AuthorAvatarURL)),
		MergedAt:        parseGHTime(ev.MergedAt),
		ClosedAt:        parseGHTime(ev.ClosedAt),
		PrCreatedAt:     parseGHTimeRequired(ev.CreatedAt),
		PrUpdatedAt:     parseGHTimeRequired(ev.UpdatedAt),
		Additions:       ev.Additions,
		Deletions:       ev.Deletions,
		ChangedFiles:    ev.ChangedFiles,
		HeadSha:         ev.HeadSHA,
		MergeableState:  ev.MergeableState,
	})
	if err != nil {
		slog.Warn("vcs: upsert pr failed", "err", err)
		return
	}

	// Out-of-order guard for the link write. UpsertVCSPullRequest keeps the
	// newer persisted row on a stale redelivery, so `pr` may reflect a newer
	// event than this `ev`. Everything the link pass decides below comes from
	// `ev`, so acting on a stale event would undo what the newer one already
	// recorded (e.g. a redelivered older event dropping a link the newer title
	// carries). If the persisted row is strictly newer than this event, the
	// newer event already linked and published — stop here. (An event with no
	// usable timestamp falls back to now(), which is never strictly after the
	// stored value, so it proceeds.)
	evUpdatedAt := parseGHTimeRequired(ev.UpdatedAt)
	if pr.PrUpdatedAt.Valid && evUpdatedAt.Valid && pr.PrUpdatedAt.Time.After(evUpdatedAt.Time) {
		return
	}

	workspaceID := uuidToString(conn.WorkspaceID)
	resp := vcsPullRequestToResponse(pr)

	// Auto-link to issues by identifiers in the title, branch, and closing
	// keywords. Auto-linking is a workspace-level setting shared with the
	// GitHub webhook, so a workspace that turned it off links nothing here
	// either; an unreadable settings blob fails closed and leaves links and
	// statuses unchanged for this delivery. The issue-side machinery is shared
	// with GitHub (reconcileAutoLinks, maybeAutoCompleteIssue). A connection
	// belongs to exactly one workspace, so there is no cross-workspace
	// ambiguity to settle.
	linkedIssueIDs := make([]string, 0)
	ws, err := h.Queries.GetWorkspace(ctx, conn.WorkspaceID)
	if err == nil {
		autoLink, settingsErr := prAutoLinkEnabledForWorkspace(ws)
		if settingsErr != nil {
			slog.Warn("vcs: cannot read workspace auto-link setting, leaving links unchanged for this delivery",
				"err", settingsErr, "workspace_id", workspaceID)
		} else {
			touched := map[pgtype.UUID]struct{}{}
			if autoLink {
				idents := prClaimedIdentifiers(ev.Title, ev.Body, ev.Branch)
				linkedIssueIDs, touched = h.reconcileAutoLinks(ctx, ws, pr.ID, ev.State, prAutoLinkInput{
					idents:    idents,
					permits:   func(string) bool { return true },
					ambiguous: func(string) bool { return false },
					link: func(issueID pgtype.UUID) (int64, error) {
						return h.Queries.LinkIssueToVCSPullRequest(ctx, db.LinkIssueToVCSPullRequestParams{IssueID: issueID, PullRequestID: pr.ID})
					},
					unlink: func(issueID pgtype.UUID) (int64, error) {
						return h.Queries.UnlinkIssueFromVCSPullRequest(ctx, db.UnlinkIssueFromVCSPullRequestParams{IssueID: issueID, PullRequestID: pr.ID})
					},
					listAuto: func() ([]pgtype.UUID, error) {
						return h.Queries.ListAutoLinkedIssueIDsForVCSPullRequest(ctx, pr.ID)
					},
				})
			}
			// A merge is a PR event for every issue this PR is already linked
			// to, manual links included — even with auto-link off.
			if ev.State == "merged" && prevState != "merged" {
				issueIDs, err := h.Queries.ListIssueIDsForVCSPullRequest(ctx, pr.ID)
				if err != nil {
					slog.Warn("vcs: list linked issues failed", "err", err)
				}
				for _, id := range issueIDs {
					touched[id] = struct{}{}
				}
			}
			resolver := issuestatus.NewResolver(conn.WorkspaceID)
			for issueID := range touched {
				h.maybeAutoCompleteIssue(ctx, conn.WorkspaceID, issueID, resolver)
			}
		}
	} else {
		slog.Warn("vcs: load workspace failed", "err", err)
	}

	h.publish(protocol.EventPullRequestUpdated, workspaceID, "system", "", map[string]any{
		"pull_request":     resp,
		"linked_issue_ids": linkedIssueIDs,
	})
}

func (h *Handler) mirrorVCSCIStatus(ctx context.Context, conn db.VcsConnection, ev vcs.CIStatusEvent) {
	if ev.SHA == "" || ev.State == "" {
		return
	}
	// Use the provider's own event timestamp so UpsertVCSCommitStatus's
	// monotonic guard has something real to compare — writing time.Now() here
	// made the guard always true, so an out-of-order redelivery could regress a
	// status. Falls back to now() only when the payload carried no timestamp.
	if err := h.Queries.UpsertVCSCommitStatus(ctx, db.UpsertVCSCommitStatusParams{
		ConnectionID: conn.ID,
		Sha:          ev.SHA,
		Context:      ev.Context,
		State:        ev.State,
		TargetUrl:    ptrToText(strPtrOrNil(ev.TargetURL)),
		Description:  ptrToText(strPtrOrNil(ev.Description)),
		UpdatedAt:    parseGHTimeRequired(ev.UpdatedAt),
	}); err != nil {
		slog.Warn("vcs: upsert commit status failed", "err", err)
		return
	}

	issueIDs, err := h.Queries.ListIssueIDsForVCSPRHead(ctx, db.ListIssueIDsForVCSPRHeadParams{
		ConnectionID: conn.ID,
		HeadSha:      ev.SHA,
	})
	if err != nil {
		slog.Warn("vcs: lookup issues for status failed", "err", err)
		return
	}
	workspaceID := uuidToString(conn.WorkspaceID)
	for _, issueID := range issueIDs {
		h.publish(protocol.EventPullRequestUpdated, workspaceID, "system", "", map[string]any{
			"issue_id": uuidToString(issueID),
		})
	}
}
