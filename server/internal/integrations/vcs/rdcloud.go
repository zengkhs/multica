package vcs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/srdcloud"
)

// rdcloudOpenAPI builds the signed capability-open client used for lookups
// the webhook payload does not carry (merge request diff stats). It reads
// SRDCLOUD_ACCOUNT / SRDCLOUD_SECRET / SRDCLOUD_BASE_URL; overridable in
// tests.
var rdcloudOpenAPI = func() *srdcloud.Client { return srdcloud.FromEnv() }

// rdcloudProvider implements Provider for 研发云 (srdcloud). srdcloud's Git
// API uses a different path style (/api/usercenterbackend/ instead of
// /api/v4/) and OAuth2-based token model rather than GitLab's PAT model.
// Webhooks are authenticated via HMAC-SHA256 (X-Rdcloud-Signature) for
// signed single-payload deliveries, and by the connection URL itself for
// message-center CloudEvents batches; PR events use a GitLab-compatible
// payload shape as a starting point.
//
// Connection validation and repository lookups go through the signed
// capability-open client (rdcloudOpenAPI) with the deployment's external
// account; PR/CI parsing reuses GitLab-compatible payload structures and also
// understands the platform's flat camelCase CloudEvents data rows.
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
		MergeStatus    string `json:"merge_status"`
		DetailedStatus string `json:"detailed_merge_status"`
		HasConflicts   *bool  `json:"has_conflicts"`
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
		MergeableState:  rdcloudMergeable(d.ObjectAttributes.MergeStatus, d.ObjectAttributes.DetailedStatus, d.ObjectAttributes.HasConflicts),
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
		SHA:       d.ObjectAttributes.SHA,
		Context:   "rdcloud/pipeline",
		State:     normalizeGitLabPipelineState(d.ObjectAttributes.Status),
		TargetURL: d.ObjectAttributes.URL,
		UpdatedAt: normalizeGitLabTime(updatedAt),
	}, nil
}

// PullRequestStats fetches a merge request's diff totals through 研发云's
// capability-open API (mergeRequest/fileChanges). The webhook payload carries
// no line counts, so the shared VCS handler calls this for every merge
// request event; failures are best-effort and never block the PR mirror.
// The capability-open API needs the external-account credentials, not the
// connection's SSO token, so token is unused.
func (rdcloudProvider) PullRequestStats(ctx context.Context, instanceURL, owner, name string, number int32, token string) (PullRequestStats, error) {
	if owner == "" || name == "" || number <= 0 {
		return PullRequestStats{}, fmt.Errorf("rdcloud: incomplete merge request identity")
	}
	client := rdcloudOpenAPI()
	if !client.Enabled() {
		return PullRequestStats{}, fmt.Errorf("rdcloud: capability-open api client is not configured")
	}
	stats, err := client.MRDiffStats(ctx, owner+"/"+name, strconv.Itoa(int(number)))
	if err != nil {
		return PullRequestStats{}, err
	}
	return PullRequestStats{
		Additions:    stats.Additions,
		Deletions:    stats.Deletions,
		ChangedFiles: stats.ChangedFiles,
	}, nil
}

// ValidateToken confirms the connection by probing the deployment's 研发云
// capability-open credentials (list-projects-by-project) through the signed
// client. The connection's own access token is the SSO/git credential, which
// the capability-open API cannot check — it authenticates with the
// external-account pair instead — so validation proves the deployment can
// actually reach and authenticate against 研发云 before a connection is
// stored. When the capability-open client is not configured (SRDCLOUD_ACCOUNT
// / SRDCLOUD_SECRET unset) there is nothing to probe; the token is accepted
// as-is, matching the previous behaviour for deployments that only receive
// message-center webhooks.
func (rdcloudProvider) ValidateToken(ctx context.Context, instanceURL, token string) (Account, error) {
	if strings.TrimSpace(token) == "" {
		return Account{}, ErrUnauthorized
	}
	client := rdcloudOpenAPI()
	if !client.Enabled() {
		return Account{Login: "rdcloud"}, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := client.ListProjects(probeCtx, 1, 1); err != nil {
		if errors.Is(err, srdcloud.ErrDisabled) {
			return Account{Login: "rdcloud"}, nil
		}
		return Account{}, rdcloudValidationError(err)
	}
	return Account{Login: "rdcloud"}, nil
}

// rdcloudValidationError maps a capability-open failure onto the shared
// connect-time errors. A 401/403 HTTP status or business code means the
// platform rejected the deployment's credentials, which is the closest
// equivalent of a rejected token; anything else stays an opaque transport /
// platform failure so the handler reports "could not reach".
func rdcloudValidationError(err error) error {
	var apiErr *srdcloud.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden:
			return ErrUnauthorized
		case apiErr.Status == http.StatusOK && (apiErr.Code == "401" || apiErr.Code == "403"):
			return ErrUnauthorized
		}
	}
	return err
}

// RepositoryReadable checks the exact repository named by a webhook event
// through 研发云's capability-open repoDetail API. Without capability-open
// credentials there is nothing to query, so the workspace allowlist stays the
// only gate and the repository is treated as readable (the pre-existing
// behaviour). Transport failures likewise do not block webhook mirroring; a
// definite not-found / forbidden answer does.
func (rdcloudProvider) RepositoryReadable(ctx context.Context, instanceURL, owner, name, token string) (bool, error) {
	if owner == "" || name == "" {
		return false, nil
	}
	client := rdcloudOpenAPI()
	if !client.Enabled() {
		return true, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	repo, err := client.RepoDetail(probeCtx, owner+"/"+name)
	if err != nil {
		if errors.Is(err, srdcloud.ErrDisabled) {
			return true, nil
		}
		var apiErr *srdcloud.APIError
		if errors.As(err, &apiErr) {
			switch {
			case apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusUnauthorized:
				return false, nil
			case apiErr.Status == http.StatusOK && (apiErr.Code == "401" || apiErr.Code == "403" || apiErr.Code == "404"):
				return false, nil
			}
		}
		// Network or platform failure — the allowlist is the gate.
		return true, nil
	}
	if repo.FullName == "" {
		return true, nil
	}
	return strings.EqualFold(strings.Trim(repo.FullName, "/"), owner+"/"+name), nil
}

// ── CloudEvents batch (研发云消息中心) ──────────────────────────────────────
//
// 研发云's message center pushes a CloudEvents 1.0 batch
// (application/cloudevents-batch+json) to the connection's webhook URL. The
// contract carries no signature headers, and each event's `data` is the
// platform's own row shape — flat camelCase fields, sometimes wrapped in a
// Debezium-style {op, after} envelope — rather than the GitLab webhook shape
// the single-payload adapter assumes. ParseCloudEventBatch normalizes both
// known shapes (and the GitLab-compatible one, in case a subscription
// forwards it verbatim) into the same PullRequestEvent / CIStatusEvent the
// handler already mirrors.

// rdcloudPlatformZone is the platform's local time zone for the
// "2006-01-02 15:04:05" timestamps returned without an offset.
var rdcloudPlatformZone = time.FixedZone("CST", 8*60*60)

type rdcloudCloudEvent struct {
	ID          string          `json:"id"`
	Source      string          `json:"source"`
	SpecVersion string          `json:"specversion"`
	Type        string          `json:"type"`
	Time        string          `json:"time"`
	Data        json.RawMessage `json:"data"`
	// Wire names verified against the vendor's cloud-event-sink SDK
	// (GenericSrdCloudEventMessage, fastjson2 @JSONField / Jackson @JsonProperty).
	Cursor             string `json:"cursor"`
	PreviousEventTypes string `json:"previouseventtypes"`
}

// ParseCloudEventBatch decodes one message-center push. The body must be a
// JSON array; an empty array (the subscription reachability probe) yields an
// empty slice and no error. A single malformed event is skipped rather than
// failing the batch, so one poison event cannot block its neighbours.
func (rdcloudProvider) ParseCloudEventBatch(body []byte) ([]CloudEvent, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("rdcloud: empty cloudevents batch")
	}
	var envelopes []rdcloudCloudEvent
	if err := json.Unmarshal(trimmed, &envelopes); err != nil {
		return nil, fmt.Errorf("rdcloud: decode cloudevents batch: %w", err)
	}
	out := make([]CloudEvent, 0, len(envelopes))
	for _, env := range envelopes {
		ev := CloudEvent{
			ID: env.ID, Source: env.Source, Type: env.Type, Time: env.Time,
			Cursor: env.Cursor, PreviousEventTypes: env.PreviousEventTypes,
		}
		switch rdcloudEventKind(env.Type, env.Data) {
		case EventPullRequest:
			if pr, ok := parseRdcloudMREvent(env.Data, env.Time); ok {
				ev.PullRequest = &pr
			}
		case EventCIStatus:
			if st, ok := parseRdcloudCIEvent(env.Data, env.Time); ok {
				ev.CIStatus = &st
			}
		}
		out = append(out, ev)
	}
	return out, nil
}

// rdcloudEventKind classifies an event by its CloudEvent type (研发云's
// "<center>.<app>.<kind>" naming), falling back to the payload shape when the
// type is unfamiliar so a renamed event still lands.
func rdcloudEventKind(eventType string, data json.RawMessage) EventKind {
	tokens := rdcloudTypeTokens(eventType)
	if rdcloudHasToken(tokens, "mr", "mergerequest", "pullrequest") ||
		(rdcloudHasToken(tokens, "merge", "pull") && rdcloudHasToken(tokens, "request", "requests", "pr")) {
		return EventPullRequest
	}
	if rdcloudHasToken(tokens, "pipeline", "build", "ci", "check", "checkrun", "status") {
		return EventCIStatus
	}
	return rdcloudDataKind(data)
}

func rdcloudTypeTokens(eventType string) []string {
	return strings.FieldsFunc(strings.ToLower(eventType), func(r rune) bool {
		switch r {
		case '.', '-', '_', '/', ' ', ':':
			return true
		}
		return false
	})
}

func rdcloudHasToken(tokens []string, want ...string) bool {
	for _, t := range tokens {
		for _, w := range want {
			if t == w {
				return true
			}
		}
	}
	return false
}

// rdcloudDataKind sniffs the payload shape: an MR row carries merge-request
// fields, a CI row carries a commit sha plus a state.
func rdcloudDataKind(data json.RawMessage) EventKind {
	for _, candidate := range rdcloudCandidates(data) {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(candidate, &fields); err != nil {
			continue
		}
		for _, key := range []string{"mergeRequestStatus", "mergeRequestResult", "resourceBranchName", "sourceBranch", "source_branch", "merge_request", "mergeRequest"} {
			if _, ok := fields[key]; ok {
				return EventPullRequest
			}
		}
		if nested, ok := fields["object_attributes"]; ok {
			var attrs struct {
				SourceBranch string `json:"source_branch"`
				SHA          string `json:"sha"`
			}
			if json.Unmarshal(nested, &attrs) == nil {
				if attrs.SourceBranch != "" {
					return EventPullRequest
				}
				if attrs.SHA != "" {
					return EventCIStatus
				}
			}
		}
		_, hasSHA := fields["sha"]
		_, hasCommit := fields["commitId"]
		_, hasHead := fields["headSha"]
		_, hasStatus := fields["status"]
		_, hasState := fields["state"]
		if (hasSHA || hasCommit || hasHead) && (hasStatus || hasState) {
			return EventCIStatus
		}
	}
	return EventOther
}

// rdcloudCandidates returns the payload shapes to try in order: the raw data,
// then the common wrappers (Debezium `after`, a nested merge_request, ...).
func rdcloudCandidates(data json.RawMessage) []json.RawMessage {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	out := []json.RawMessage{trimmed}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &wrapper); err != nil {
		return out
	}
	for _, key := range []string{"after", "merge_request", "mergeRequest", "mergeRequestVo", "object_attributes", "data"} {
		raw, ok := wrapper[key]
		if !ok {
			continue
		}
		if nested := bytes.TrimSpace(raw); len(nested) > 0 && nested[0] == '{' {
			out = append(out, nested)
		}
	}
	return out
}

func parseRdcloudMREvent(data json.RawMessage, eventTime string) (PullRequestEvent, bool) {
	for _, candidate := range rdcloudCandidates(data) {
		if ev, ok := parseRdcloudMRCandidate(candidate, eventTime); ok {
			return ev, true
		}
	}
	return PullRequestEvent{}, false
}

// rdcloudMRData models the flat merge-request row 研发云 pushes (its
// capability-open MergeRequest shape). Alternative field names cover the
// snake_case / camelCase spellings different subscriptions emit.
type rdcloudMRData struct {
	ID                int32  `json:"id"`
	MergeID           int32  `json:"mergeId"`
	IID               int32  `json:"iid"`
	Number            int32  `json:"number"`
	RepoFullName      string `json:"repoFullName"`
	RepoOwner         string `json:"repoOwner"`
	RepoName          string `json:"repoName"`
	ProjectPath       string `json:"path_with_namespace"`
	Title             string `json:"title"`
	Description       string `json:"description"`
	Body              string `json:"body"`
	ResourceBranch    string `json:"resourceBranchName"`
	SourceBranch      string `json:"sourceBranch"`
	SourceBranchSnake string `json:"source_branch"`
	TargetBranch      string `json:"targetBranchName"`
	TargetBranchAlt   string `json:"targetBranch"`
	TargetBranchSnake string `json:"target_branch"`
	ResourceCommitID  string `json:"resourceCommitId"`
	SourceCommitID    string `json:"sourceCommitId"`
	SourceCommitSnake string `json:"source_commit_id"`
	HeadSHA           string `json:"headSha"`
	LastCommit        struct {
		ID string `json:"id"`
	} `json:"last_commit"`
	Status         json.RawMessage `json:"mergeRequestStatus"`
	StatusAlt      json.RawMessage `json:"status"`
	Result         json.RawMessage `json:"mergeRequestResult"`
	ResultAlt      json.RawMessage `json:"result"`
	State          string          `json:"state"`
	Action         string          `json:"action"`
	Draft          bool            `json:"draft"`
	CreateUserName string          `json:"createUserName"`
	AuthorName     string          `json:"authorName"`
	CreateTime     string          `json:"createTime"`
	UpdateTime     string          `json:"updateTime"`
	CreatedAt      string          `json:"created_at"`
	UpdatedAt      string          `json:"updated_at"`
	URL            string          `json:"url"`
	HTMLURL        string          `json:"htmlUrl"`
	WebURL         string          `json:"webUrl"`
	MergeStatus    string          `json:"mergeStatus"`
	DetailedStatus string          `json:"detailedMergeStatus"`
	HasConflicts   *bool           `json:"hasConflicts"`
	Conflict       *bool           `json:"conflict"`
	User           struct {
		Username string `json:"username"`
	} `json:"user"`
}

func parseRdcloudMRCandidate(raw json.RawMessage, eventTime string) (PullRequestEvent, bool) {
	// GitLab-compatible payload (object_attributes + project + user): reuse
	// the single-payload parser, then layer on mergeability if present.
	var gl rdcloudMRPayload
	if err := json.Unmarshal(raw, &gl); err == nil && gl.ObjectAttributes.IID != 0 &&
		(gl.Project.PathWithNamespace != "" || gl.ObjectAttributes.URL != "") {
		if ev, err := (rdcloudProvider{}).ParsePullRequest(raw); err == nil {
			if ev.UpdatedAt == "" {
				ev.UpdatedAt = normalizeRdcloudTime(eventTime)
			}
			return ev, true
		}
	}

	var d rdcloudMRData
	if err := json.Unmarshal(raw, &d); err != nil {
		return PullRequestEvent{}, false
	}
	number := rdcloudFirstNonZero(d.MergeID, d.ID, d.IID, d.Number)
	owner, name := splitNamespace(d.RepoFullName)
	if owner == "" || name == "" {
		owner, name = splitNamespace(d.ProjectPath)
	}
	if owner == "" && d.RepoOwner != "" {
		owner, name = d.RepoOwner, d.RepoName
	}
	if owner == "" || name == "" || number == 0 {
		return PullRequestEvent{}, false
	}
	status := rdcloudIntPtr(d.Status)
	if status == nil {
		status = rdcloudIntPtr(d.StatusAlt)
	}
	result := rdcloudIntPtr(d.Result)
	if result == nil {
		result = rdcloudIntPtr(d.ResultAlt)
	}
	draft := d.Draft || rdcloudDraftTitle(d.Title)
	state := rdcloudMRState(d.State, status, result, draft)
	action := strings.TrimSpace(d.Action)
	if action == "" {
		switch state {
		case "merged":
			action = "merge"
		case "closed":
			action = "close"
		default:
			action = "opened"
		}
	}
	updatedAt := normalizeRdcloudTime(rdcloudFirstNonEmpty(d.UpdateTime, d.UpdatedAt))
	if updatedAt == "" {
		updatedAt = normalizeRdcloudTime(eventTime)
	}
	ev := PullRequestEvent{
		Action:         action,
		RepoOwner:      owner,
		RepoName:       name,
		Number:         number,
		Title:          d.Title,
		Body:           rdcloudFirstNonEmpty(d.Description, d.Body),
		State:          state,
		HTMLURL:        rdcloudFirstNonEmpty(d.URL, d.HTMLURL, d.WebURL),
		Branch:         rdcloudFirstNonEmpty(d.ResourceBranch, d.SourceBranch, d.SourceBranchSnake),
		HeadSHA:        rdcloudFirstNonEmpty(d.ResourceCommitID, d.SourceCommitID, d.SourceCommitSnake, d.HeadSHA, d.LastCommit.ID),
		AuthorLogin:    rdcloudFirstNonEmpty(d.CreateUserName, d.AuthorName, d.User.Username),
		MergeableState: rdcloudMergeableFromStatus(status, d.MergeStatus, d.DetailedStatus, d.HasConflicts, d.Conflict),
		CreatedAt:      normalizeRdcloudTime(rdcloudFirstNonEmpty(d.CreateTime, d.CreatedAt)),
		UpdatedAt:      updatedAt,
	}
	if state == "merged" {
		ev.MergedAt = updatedAt
	}
	if state == "closed" {
		ev.ClosedAt = updatedAt
	}
	return ev, true
}

// rdcloudMRState maps 研发云's result/status codes (and any raw GitLab-style
// state string) onto open/closed/merged/draft.
func rdcloudMRState(rawState string, status, result *int, draft bool) string {
	if s := strings.ToLower(strings.TrimSpace(rawState)); s != "" {
		return normalizeGitLabMRState(s, draft)
	}
	if result != nil && *result == srdcloud.MRResultMerged {
		return "merged"
	}
	if status != nil && *status == srdcloud.MRStatusMerged {
		return "merged"
	}
	if result != nil && *result == srdcloud.MRResultClosed {
		return "closed"
	}
	if status != nil && *status == srdcloud.MRStatusRejected {
		return "closed"
	}
	if draft {
		return "draft"
	}
	return "open"
}

func rdcloudDraftTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(t, "draft:") || strings.HasPrefix(t, "wip:") || strings.HasPrefix(t, "[wip]")
}

func rdcloudMergeableFromStatus(status *int, mergeStatus, detailed string, hasConflicts, conflict *bool) string {
	if s := rdcloudMergeable(mergeStatus, detailed, hasConflicts); s != "" {
		return s
	}
	if conflict != nil {
		if *conflict {
			return "conflicting"
		}
		return "mergeable"
	}
	if status == nil {
		return ""
	}
	switch *status {
	case srdcloud.MRStatusConflict:
		return "conflicting"
	case srdcloud.MRStatusNew, srdcloud.MRStatusReviewing, srdcloud.MRStatusChecking, srdcloud.MRStatusMerging:
		return "mergeable"
	}
	return ""
}

// rdcloudMergeable normalizes a GitLab-style mergeability verdict (or an
// explicit has_conflicts flag) to "conflicting" | "mergeable" | "".
func rdcloudMergeable(mergeStatus, detailed string, hasConflicts *bool) string {
	if hasConflicts != nil && *hasConflicts {
		return "conflicting"
	}
	s := strings.ToLower(strings.TrimSpace(detailed))
	if s == "" {
		s = strings.ToLower(strings.TrimSpace(mergeStatus))
	}
	switch s {
	case "conflict", "conflicting", "cannot_be_merged", "dirty":
		return "conflicting"
	case "mergeable", "can_be_merged", "clean":
		return "mergeable"
	}
	if hasConflicts != nil {
		return "mergeable"
	}
	return ""
}

// rdcloudCIData models a flat pipeline/job/check row pushed by the message
// center. The GitLab-compatible {object_attributes:{sha,status}} shape is
// handled by ParseCIStatus via the candidate loop.
type rdcloudCIData struct {
	SHA          string `json:"sha"`
	CommitID     string `json:"commitId"`
	HeadSHA      string `json:"headSha"`
	Status       string `json:"status"`
	State        string `json:"state"`
	Result       string `json:"result"`
	Context      string `json:"context"`
	Name         string `json:"name"`
	JobName      string `json:"jobName"`
	PipelineName string `json:"pipelineName"`
	URL          string `json:"url"`
	TargetURL    string `json:"targetUrl"`
	WebURL       string `json:"webUrl"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
	FinishedAt   string `json:"finishedAt"`
	UpdateTime   string `json:"updateTime"`
	Time         string `json:"time"`
}

func parseRdcloudCIEvent(data json.RawMessage, eventTime string) (CIStatusEvent, bool) {
	for _, candidate := range rdcloudCandidates(data) {
		var gl rdcloudPipelinePayload
		if err := json.Unmarshal(candidate, &gl); err == nil && gl.ObjectAttributes.SHA != "" && gl.ObjectAttributes.Status != "" {
			if st, err := (rdcloudProvider{}).ParseCIStatus(candidate); err == nil {
				if st.UpdatedAt == "" {
					st.UpdatedAt = normalizeRdcloudTime(eventTime)
				}
				return st, true
			}
		}
		var d rdcloudCIData
		if err := json.Unmarshal(candidate, &d); err != nil {
			continue
		}
		sha := rdcloudFirstNonEmpty(d.SHA, d.CommitID, d.HeadSHA)
		rawState := rdcloudFirstNonEmpty(d.Status, d.State, d.Result)
		if sha == "" || rawState == "" {
			continue
		}
		ctx := rdcloudFirstNonEmpty(d.Context, d.PipelineName, d.JobName, d.Name)
		if ctx == "" {
			ctx = "rdcloud/pipeline"
		}
		updatedAt := normalizeRdcloudTime(rdcloudFirstNonEmpty(d.FinishedAt, d.UpdatedAt, d.UpdateTime, d.CreatedAt, d.Time))
		if updatedAt == "" {
			updatedAt = normalizeRdcloudTime(eventTime)
		}
		return CIStatusEvent{
			SHA:       sha,
			Context:   ctx,
			State:     rdcloudCIState(rawState),
			TargetURL: rdcloudFirstNonEmpty(d.TargetURL, d.URL, d.WebURL),
			UpdatedAt: updatedAt,
		}, true
	}
	return CIStatusEvent{}, false
}

func rdcloudCIState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "success", "successful", "passed", "pass", "ok", "skipped":
		return "passed"
	case "failed", "failure", "error", "canceled", "cancelled", "aborted", "timeout", "timed_out":
		return "failed"
	default:
		return "pending"
	}
}

// normalizeRdcloudTime accepts RFC3339 (with offset) and the platform's
// zone-less "2006-01-02 15:04:05" form, returning RFC3339Nano in UTC.
func normalizeRdcloudTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if v := normalizeGitLabTime(s); v != "" {
		return v
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, rdcloudPlatformZone); err == nil {
			return t.UTC().Format(time.RFC3339Nano)
		}
	}
	return ""
}

func rdcloudFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func rdcloudFirstNonZero(values ...int32) int32 {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

// rdcloudIntPtr reads an integer that may arrive as a JSON number or a numeric
// string; nil when absent or not an integer.
func rdcloudIntPtr(raw json.RawMessage) *int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	s := strings.Trim(string(trimmed), `"`)
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	return &n
}
