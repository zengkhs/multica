package srdcloud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Typed wrappers over the 研发云 capability-open code-platform endpoints.
// Every call rides on Client.Do, which attaches the external-account
// signature headers (account / time-stamp / authorization) the platform
// expects. Endpoints answer HTTP 200 with a business code inside the body
// ("0" for the admin/usercenter APIs, "200" for the code-platform v2 APIs),
// so both are accepted as success.

// APIError is a non-success reply: a non-2xx HTTP status, or a 2xx body whose
// business code is not a success code. It never carries credentials or the
// raw response body.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Status != http.StatusOK {
		return fmt.Sprintf("srdcloud api: status %d", e.Status)
	}
	return fmt.Sprintf("srdcloud api: code %s: %s", e.Code, e.Message)
}

type apiEnvelope struct {
	Code           json.RawMessage `json:"code"`
	Message        string          `json:"message"`
	Msg            string          `json:"msg"`
	Data           json.RawMessage `json:"data"`
	TotalDataCount int             `json:"totalDataCount"`
	PageNo         int             `json:"pageNo"`
}

func (e apiEnvelope) message() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Msg
}

func apiCodeOK(raw json.RawMessage) bool {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	switch s {
	case "", "0", "200", "success", "ok":
		return true
	}
	return false
}

// callAPI performs one signed request and decodes the envelope's data into
// out when out is non-nil. It returns the whole envelope so paginated
// endpoints can read totals carried beside data.
func (c *Client) callAPI(ctx context.Context, method, path string, query url.Values, body any, out any) (apiEnvelope, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return apiEnvelope{}, fmt.Errorf("srdcloud api: encode request: %w", err)
		}
		payload = b
	}
	resp, err := c.Do(ctx, Request{Method: method, Path: path, Query: query, Body: payload})
	if err != nil {
		return apiEnvelope{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return apiEnvelope{}, &APIError{Status: resp.StatusCode}
	}
	var env apiEnvelope
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return apiEnvelope{}, fmt.Errorf("srdcloud api: decode response: %w", err)
	}
	if !apiCodeOK(env.Code) {
		return env, &APIError{
			Status:  http.StatusOK,
			Code:    strings.Trim(string(env.Code), `"`),
			Message: env.message(),
		}
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return env, fmt.Errorf("srdcloud api: decode data: %w", err)
		}
	}
	return env, nil
}

// ── Projects ────────────────────────────────────────────────────────────────

// Project is one 研发云 project the external account can see.
type Project struct {
	ID          string `json:"projectId"`
	Name        string `json:"projectName"`
	DisplayName string `json:"projectDisplayName"`
	CompanyName string `json:"companyName"`
	ParentID    string `json:"parentProjectId"`
}

// ProjectPage is one page of ListProjects.
type ProjectPage struct {
	Items []Project
	Total int
	Page  int
}

// ListProjects lists the projects the configured external account has access
// to (list-projects-by-project). pageDataCount is capped by the platform.
func (c *Client) ListProjects(ctx context.Context, page, pageSize int) (ProjectPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 50
	}
	q := url.Values{
		"pageNum":       {strconv.Itoa(page)},
		"pageDataCount": {strconv.Itoa(pageSize)},
	}
	var items []Project
	env, err := c.callAPI(ctx, http.MethodGet, "/api/usercenterbackend/srdefadmin/v1/list-projects-by-project", q, nil, &items)
	if err != nil {
		return ProjectPage{}, err
	}
	total := env.TotalDataCount
	if total == 0 {
		total = len(items)
	}
	outPage := env.PageNo
	if outPage == 0 {
		outPage = page
	}
	return ProjectPage{Items: items, Total: total, Page: outPage}, nil
}

// ── Repositories ────────────────────────────────────────────────────────────

// Repository is one 研发云 code repository.
type Repository struct {
	ID                 int64  `json:"id"`
	FullName           string `json:"repoFullName"`
	Name               string `json:"repositoryName"`
	DisplayName        string `json:"repositoryDisplayName"`
	Description        string `json:"comment"`
	ProjectID          int64  `json:"projId"`
	ProjectDisplayName string `json:"projDisplayName"`
	GitType            int    `json:"gitType"`
	ClusterURL         string `json:"gerritClusterUrl"`
	CreateTime         string `json:"createTime"`
	UpdateTime         string `json:"updateTime"`
	CreateUserAccount  string `json:"createUserAccount"`
}

// CloneURL derives the HTTPS clone URL from the repository's code-host base
// (gerritClusterUrl, e.g. https://code.srdcloud.cn/) and its full name. The
// codeRepoUrl endpoint returns a browser URL, not a clone URL.
func (r Repository) CloneURL() string {
	base := strings.TrimRight(strings.TrimSpace(r.ClusterURL), "/")
	full := strings.Trim(strings.TrimSpace(r.FullName), "/")
	if base == "" || full == "" {
		return ""
	}
	return base + "/" + full + ".git"
}

// RepositoryPage is one page of ListRepositories.
type RepositoryPage struct {
	Items     []Repository
	Total     int
	Page      int
	PageCount int
}

// ListRepositories lists the repositories of one project that the external
// account can access (searchAuthRepoList), optionally filtered by name.
func (c *Client) ListRepositories(ctx context.Context, projectID string, page, pageSize int, search string) (RepositoryPage, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return RepositoryPage{}, fmt.Errorf("srdcloud api: project id is required")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	q := url.Values{
		"projectId": {projectID},
		"pageNum":   {strconv.Itoa(page)},
		"pageSize":  {strconv.Itoa(pageSize)},
	}
	if s := strings.TrimSpace(search); s != "" {
		q.Set("searchRepoName", s)
	}
	var data struct {
		DataList  []Repository `json:"dataList"`
		DataCount int          `json:"dataCount"`
		PageNum   int          `json:"pageNum"`
		PageCount int          `json:"pageCount"`
	}
	if _, err := c.callAPI(ctx, http.MethodGet, "/api/codebackend/codeoutward/srdcode/v2/searchAuthRepoList", q, nil, &data); err != nil {
		return RepositoryPage{}, err
	}
	pageNum := data.PageNum
	if pageNum == 0 {
		pageNum = page
	}
	return RepositoryPage{Items: data.DataList, Total: data.DataCount, Page: pageNum, PageCount: data.PageCount}, nil
}

// RepoDetail resolves a repository by full name (repoDetail).
func (c *Client) RepoDetail(ctx context.Context, repoFullName string) (Repository, error) {
	full := strings.Trim(strings.TrimSpace(repoFullName), "/")
	if full == "" {
		return Repository{}, fmt.Errorf("srdcloud api: repository full name is required")
	}
	var repo Repository
	q := url.Values{"repoFullName": {full}}
	if _, err := c.callAPI(ctx, http.MethodGet, "/api/codebackend/codeoutward/srdcode/v2/repoDetail", q, nil, &repo); err != nil {
		return Repository{}, err
	}
	if repo.FullName == "" {
		repo.FullName = full
	}
	return repo, nil
}

// ── Merge requests ──────────────────────────────────────────────────────────

// Merge request status values carried by MergeRequest.Status.
const (
	MRStatusNew       = 0
	MRStatusReviewing = 1
	MRStatusRejected  = 2
	MRStatusChecking  = 3
	MRStatusMerging   = 4
	MRStatusConflict  = 5
	MRStatusMerged    = 6
)

// Merge request result values carried by MergeRequest.Result.
const (
	MRResultOpen   = 0
	MRResultMerged = 1
	MRResultClosed = 2
)

// MergeRequest is one 研发云 merge request (mergeRequestList item).
type MergeRequest struct {
	ID             int32  `json:"id"`
	RepoID         int64  `json:"repoId"`
	RepoFullName   string `json:"repoFullName"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	SourceBranch   string `json:"resourceBranchName"`
	TargetBranch   string `json:"targetBranchName"`
	SourceCommitID string `json:"resourceCommitId"`
	TargetCommitID string `json:"targetCommitId"`
	Result         int    `json:"mergeRequestResult"`
	Status         int    `json:"mergeRequestStatus"`
	CreateTime     string `json:"createTime"`
	UpdateTime     string `json:"updateTime"`
	CreateUserID   int64  `json:"createUserId"`
}

// MergeRequestPage is one page of ListMergeRequests.
type MergeRequestPage struct {
	Items     []MergeRequest
	Total     int
	Page      int
	PageCount int
}

// ListMergeRequests lists merge requests of one repository filtered by source
// and target branch. Every query parameter is required by the platform, so
// empty strings are sent when a filter is unused. status uses MRResult*
// values (0 open, 1 merged, 2 closed).
func (c *Client) ListMergeRequests(ctx context.Context, repoFullName, sourceBranch, targetBranch string, status, page, pageSize int, createUserName, reviewer string) (MergeRequestPage, error) {
	repoFullName = strings.Trim(strings.TrimSpace(repoFullName), "/")
	if repoFullName == "" {
		return MergeRequestPage{}, fmt.Errorf("srdcloud api: repository full name is required")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	q := url.Values{
		"repoFullName":       {repoFullName},
		"targetBranchName":   {targetBranch},
		"resourceBranchName": {sourceBranch},
		"status":             {strconv.Itoa(status)},
		"pageNum":            {strconv.Itoa(page)},
		"pageSize":           {strconv.Itoa(pageSize)},
		"createUserName":     {createUserName},
		"reviewer":           {reviewer},
	}
	var data struct {
		DataList  []MergeRequest `json:"dataList"`
		DataCount int            `json:"dataCount"`
		PageNum   int            `json:"pageNum"`
		PageCount int            `json:"pageCount"`
	}
	if _, err := c.callAPI(ctx, http.MethodGet, "/api/codebackend/codeoutward/srdcode/v2/mergeRequestList", q, nil, &data); err != nil {
		return MergeRequestPage{}, err
	}
	pageNum := data.PageNum
	if pageNum == 0 {
		pageNum = page
	}
	return MergeRequestPage{Items: data.DataList, Total: data.DataCount, Page: pageNum, PageCount: data.PageCount}, nil
}

// ── Diff stats ──────────────────────────────────────────────────────────────

// DiffFile is one changed file of a merge request (mergeRequest/fileChanges).
type DiffFile struct {
	FileName string `json:"fileName"`
	DiffType string `json:"diffType"`
	AddLines int32  `json:"addLines"`
	DelLines int32  `json:"delLines"`
}

// DiffStats are the aggregated diff totals shown on a PR card.
type DiffStats struct {
	Additions    int32
	Deletions    int32
	ChangedFiles int32
}

const (
	mrFileChangesPageSize = 100
	mrFileChangesMaxPages = 20
)

// MRFileChanges reads one page of a merge request's changed files. mergeID is
// the platform merge request id (MergeRequest.ID / the webhook's MR number).
func (c *Client) MRFileChanges(ctx context.Context, repoID int64, repoFullName, mergeID string, page, pageSize int) ([]DiffFile, int, error) {
	repoFullName = strings.Trim(strings.TrimSpace(repoFullName), "/")
	mergeID = strings.TrimSpace(mergeID)
	if repoID <= 0 || repoFullName == "" || mergeID == "" {
		return nil, 0, fmt.Errorf("srdcloud api: merge request file changes require repo id, repo full name and merge id")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = mrFileChangesPageSize
	}
	body := map[string]any{
		"repoId":       repoID,
		"repoFullName": repoFullName,
		"mergeId":      mergeID,
		"pageConfig": map[string]any{
			"pageNum":  page,
			"pageSize": pageSize,
		},
	}
	var data struct {
		DataList  []DiffFile `json:"dataList"`
		DataCount int        `json:"dataCount"`
	}
	if _, err := c.callAPI(ctx, http.MethodPost, "/api/codebackend/codeoutward/srdcode/v2/mergeRequest/fileChanges", nil, body, &data); err != nil {
		return nil, 0, err
	}
	total := data.DataCount
	if total == 0 {
		total = len(data.DataList)
	}
	return data.DataList, total, nil
}

// MRDiffStats aggregates a merge request's changed files into diff totals.
// It resolves the repository id first and caps the pages walked so one
// webhook can never loop unbounded.
func (c *Client) MRDiffStats(ctx context.Context, repoFullName, mergeID string) (DiffStats, error) {
	repo, err := c.RepoDetail(ctx, repoFullName)
	if err != nil {
		return DiffStats{}, err
	}
	if repo.ID <= 0 {
		return DiffStats{}, fmt.Errorf("srdcloud api: repository not found")
	}
	var stats DiffStats
	seen := 0
	for page := 1; page <= mrFileChangesMaxPages; page++ {
		files, total, err := c.MRFileChanges(ctx, repo.ID, repo.FullName, mergeID, page, mrFileChangesPageSize)
		if err != nil {
			return DiffStats{}, err
		}
		for _, f := range files {
			stats.Additions += f.AddLines
			stats.Deletions += f.DelLines
		}
		seen += len(files)
		if len(files) == 0 || seen >= total {
			break
		}
	}
	if seen > 0 {
		stats.ChangedFiles = int32(seen)
	}
	return stats, nil
}
