package srdcloud

import (
	"context"
	"encoding/json"
	"errors"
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
		if e.Message != "" {
			return fmt.Sprintf("srdcloud api: status %d: %s", e.Status, e.Message)
		}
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

// callAPI performs a signed request, retrying with adjusted signing timestamps
// when the upstream rejects the clock with "非法时间戳错误". It decodes the
// envelope's data into out when out is non-nil.
func (c *Client) callAPI(ctx context.Context, method, path string, query url.Values, body any, out any) (apiEnvelope, error) {
	offsets := []int64{0, -10, 10}
	var env apiEnvelope
	var err error
	for i, offset := range offsets {
		if i > 0 {
			c.clockOffset.Store(offset)
		}
		env, err = c.callAPIOnce(ctx, method, path, query, body, out)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden &&
			strings.Contains(apiErr.Message, "时间戳") && i < len(offsets)-1 {
			continue
		}
		return env, err
	}
	return env, err
}

func (c *Client) callAPIOnce(ctx context.Context, method, path string, query url.Values, body any, out any) (apiEnvelope, error) {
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
		// Error bodies from the gateway wrap the platform message inside
		// Detail (e.g. {"Status":417,"Detail":"{\"msg\":\"请求太频繁\",\"type\":\"apiLimit\"}"}).
		// Surface only that short message, never the raw body or credentials.
		msg := ""
		var body struct {
			Detail  string `json:"Detail"`
			Msg     string `json:"msg"`
			Message string `json:"message"`
		}
		if json.Unmarshal(resp.Body, &body) == nil {
			msg = strings.TrimSpace(body.Msg)
			if msg == "" {
				msg = strings.TrimSpace(body.Message)
			}
			if msg == "" && body.Detail != "" {
				var nested struct {
					Msg     string `json:"msg"`
					Message string `json:"message"`
					Type    string `json:"type"`
				}
				if json.Unmarshal([]byte(body.Detail), &nested) == nil {
					msg = strings.TrimSpace(nested.Msg)
					if msg == "" {
						msg = strings.TrimSpace(nested.Message)
					}
					if nested.Type != "" && msg != "" {
						msg += " (" + nested.Type + ")"
					}
				}
			}
		}
		return apiEnvelope{}, &APIError{Status: resp.StatusCode, Message: msg}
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

// Project is one 研发云 project the external account can see. Status and
// parent fields are populated by list-projects-with-subs; list-projects-by-user
// only returns the identity fields.
type Project struct {
	ID                string    `json:"projectId"`
	Name              string    `json:"projectName"`
	DisplayName       string    `json:"projectDisplayName"`
	CompanyName       string    `json:"companyName"`
	ParentID          string    `json:"parentProjectId"`
	ParentName        string    `json:"parentProjectName"`
	ParentDisplayName string    `json:"parentProjectDisplayName"`
	Status            string    `json:"projectStatus"`
	Subs              []Project `json:"subs"`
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

// ListActiveProjectsWithSubs lists projects and their sub-projects visible to
// the capability-open account (list-projects-with-subs). Unlike
// list-projects-by-user it carries projectStatus and parentProjectId metadata
// and supports filtering by status and display name. Nested subs are flattened
// into the returned slice; the platform caps pageDataCount at 50.
func (c *Client) ListActiveProjectsWithSubs(ctx context.Context, projectDisplayName, status string, page, pageSize int) (ProjectPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 50 {
		pageSize = 50
	}
	if status == "" {
		status = "actived"
	}
	q := url.Values{
		"pageNum":       {strconv.Itoa(page)},
		"pageDataCount": {strconv.Itoa(pageSize)},
		"projectStatus": {status},
	}
	if s := strings.TrimSpace(projectDisplayName); s != "" {
		q.Set("projectDisplayName", s)
	}
	var rows []Project
	env, err := c.callAPI(ctx, http.MethodGet, "/api/usercenterbackend/srdefadmin/v1/list-projects-with-subs", q, nil, &rows)
	if err != nil {
		return ProjectPage{}, err
	}
	total := env.TotalDataCount
	if total == 0 {
		total = len(rows)
	}
	outPage := env.PageNo
	if outPage == 0 {
		outPage = page
	}
	items := make([]Project, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	var flatten func(projects []Project)
	flatten = func(projects []Project) {
		for _, p := range projects {
			if p.ID != "" && seen[p.ID] {
				continue
			}
			if p.ID != "" {
				seen[p.ID] = true
			}
			subs := p.Subs
			p.Subs = nil
			items = append(items, p)
			for i := range subs {
				if subs[i].ParentID == "" {
					subs[i].ParentID = p.ID
				}
				if subs[i].ParentDisplayName == "" {
					subs[i].ParentDisplayName = p.DisplayName
				}
			}
			if len(subs) > 0 {
				flatten(subs)
			}
		}
	}
	flatten(rows)
	return ProjectPage{Items: items, Total: total, Page: outPage}, nil
}

// ResolveUserAccount resolves a 研发云 user id to the login account name that
// list-projects-by-user expects (list-by-users, lookup by userId).
func (c *Client) ResolveUserAccount(ctx context.Context, userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", fmt.Errorf("srdcloud api: user id is required")
	}
	body := map[string]any{"data": []map[string]string{{"userId": userID}}}
	var users []struct {
		UserID      string `json:"userId"`
		UserAccount string `json:"userAccount"`
		FailReason  string `json:"failReason"`
	}
	if _, err := c.callAPI(ctx, http.MethodPost, "/api/usercenterbackend/srdefadmin/v1/list-by-users", nil, body, &users); err != nil {
		return "", err
	}
	// Prefer the row whose id matches the request; fall back to the first
	// resolved account so gateways that echo a different id shape still work.
	for _, u := range users {
		if account := strings.TrimSpace(u.UserAccount); account != "" && (u.UserID == "" || u.UserID == userID) {
			return account, nil
		}
	}
	for _, u := range users {
		if account := strings.TrimSpace(u.UserAccount); account != "" {
			return account, nil
		}
	}
	return "", &APIError{Status: http.StatusOK, Code: "404", Message: "研发云 account not found"}
}

// ListUserProjects lists the projects a 研发云 account is a member of
// (list-projects-by-user). The platform returns every company group and its
// projects in one payload; groups are flattened into a single project list.
func (c *Client) ListUserProjects(ctx context.Context, userAccount string) ([]Project, error) {
	userAccount = strings.TrimSpace(userAccount)
	if userAccount == "" {
		return nil, fmt.Errorf("srdcloud api: user account is required")
	}
	q := url.Values{"userAccount": {userAccount}}
	var raw json.RawMessage
	if _, err := c.callAPI(ctx, http.MethodGet, "/api/usercenterbackend/srdefadmin/v1/list-projects-by-user", q, nil, &raw); err != nil {
		return nil, err
	}
	var groups []struct {
		CompanyName string    `json:"companyName"`
		Projects    []Project `json:"projects"`
	}
	if err := json.Unmarshal(raw, &groups); err == nil {
		out := make([]Project, 0)
		for _, g := range groups {
			for _, p := range g.Projects {
				if p.CompanyName == "" {
					p.CompanyName = g.CompanyName
				}
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	// Defensive: accept a flat project array as well as the documented
	// company-grouped shape.
	var flat []Project
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, fmt.Errorf("srdcloud api: decode user projects: %w", err)
	}
	return flat, nil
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
	return c.listRepositories(ctx, "/api/codebackend/codeoutward/srdcode/v2/searchAuthRepoList",
		url.Values{"projectId": {projectID}}, page, pageSize, search)
}

// ListUserRepositories lists the repositories of one project that a specific
// 研发云 user is authorized to access (searchAuthRepoListByUserId), optionally
// filtered by name. This is what the workspace repo picker uses so the list
// reflects the signed-in user's permissions, not the capability-open account's.
func (c *Client) ListUserRepositories(ctx context.Context, projectID, userID string, page, pageSize int, search string) (RepositoryPage, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return RepositoryPage{}, fmt.Errorf("srdcloud api: project id is required")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return RepositoryPage{}, fmt.Errorf("srdcloud api: user id is required")
	}
	return c.listRepositories(ctx, "/api/codebackend/codeoutward/srdcode/v2/searchAuthRepoListByUserId",
		url.Values{"projectId": {projectID}, "userId": {userID}}, page, pageSize, search)
}

func (c *Client) listRepositories(ctx context.Context, path string, base url.Values, page, pageSize int, search string) (RepositoryPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	q := url.Values{}
	for key, values := range base {
		q[key] = values
	}
	q.Set("pageNum", strconv.Itoa(page))
	q.Set("pageSize", strconv.Itoa(pageSize))
	if s := strings.TrimSpace(search); s != "" {
		q.Set("searchRepoName", s)
	}
	var data struct {
		DataList  []Repository `json:"dataList"`
		DataCount int          `json:"dataCount"`
		PageNum   int          `json:"pageNum"`
		PageCount int          `json:"pageCount"`
	}
	if _, err := c.callAPI(ctx, http.MethodGet, path, q, nil, &data); err != nil {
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

// ── Write operations ───────────────────────────────────────────────────────

// Branch is one branch returned by the capability-open branch listing.
type Branch struct {
	BranchID int64  `json:"branchId"`
	Name     string `json:"name"`
	Head     bool   `json:"head"`
	Personal bool   `json:"personal"`
}

// ListBranches returns the branches of a repository whose names contain the
// given search term. An empty term lists all branches the signed-in account
// can see. Used to resolve a branch name to the numeric id the write APIs
// require (repoId / targetBranchId).
func (c *Client) ListBranches(ctx context.Context, repoID int64, search string, page, pageSize int) ([]Branch, int, error) {
	q := url.Values{}
	q.Set("repoId", strconv.FormatInt(repoID, 10))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 100
	}
	q.Set("pageNum", strconv.Itoa(page))
	q.Set("pageSize", strconv.Itoa(pageSize))
	if search != "" {
		q.Set("searchBranchName", search)
	}
	var data struct {
		DataList  []Branch `json:"dataList"`
		PageCount int      `json:"pageCount"`
	}
	if _, err := c.callAPI(ctx, http.MethodGet, "/api/codebackend/codeoutward/srdcode/v2/searchAuthBranchList", q, nil, &data); err != nil {
		return nil, 0, err
	}
	return data.DataList, data.PageCount, nil
}

// ResolveBranchID finds one branch by exact name within a repository.
func (c *Client) ResolveBranchID(ctx context.Context, repoID int64, name string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("srdcloud api: empty branch name")
	}
	for page := 1; page <= 20; page++ {
		branches, pageCount, err := c.ListBranches(ctx, repoID, name, page, 100)
		if err != nil {
			return 0, err
		}
		for _, b := range branches {
			if b.Name == name && b.BranchID > 0 {
				return b.BranchID, nil
			}
		}
		if len(branches) == 0 || page >= pageCount {
			break
		}
	}
	return 0, fmt.Errorf("srdcloud api: branch %q not found in repository %d", name, repoID)
}

// CreateMergeRequestInput carries the fields needed to open a merge request.
// UserID is the 研发云 business-account id of the acting user, taken from the
// authenticated session; the capability-open account signs the request.
type CreateMergeRequestInput struct {
	RepoID         int64
	TargetBranchID int64
	Title          string
	Description    string
	SourceBranchID int64  // resourceType=0
	SourceCommitID string // resourceType=1
	SourceTag      string // resourceType=2
	ResourceType   int
	ReviewType     int
	Squash         bool
	DeleteSource   bool
	UserID         int64
}

// CreateMergeRequest opens a merge request and returns its numeric id.
func (c *Client) CreateMergeRequest(ctx context.Context, in CreateMergeRequestInput) (int64, error) {
	if in.RepoID <= 0 || in.TargetBranchID <= 0 || strings.TrimSpace(in.Title) == "" || in.UserID <= 0 {
		return 0, fmt.Errorf("srdcloud api: incomplete create-merge-request input")
	}
	if in.ResourceType != 0 && in.ResourceType != 1 && in.ResourceType != 2 {
		in.ResourceType = 0
	}
	body := map[string]any{
		"repoId":            in.RepoID,
		"targetBranchId":    in.TargetBranchID,
		"title":             in.Title,
		"isDeleteSrcBranch": in.DeleteSource,
		"reviewType":        in.ReviewType,
		"resourceType":      in.ResourceType,
		"squash":            in.Squash,
		"userId":            in.UserID,
	}
	switch in.ResourceType {
	case 0:
		if in.SourceBranchID <= 0 {
			return 0, fmt.Errorf("srdcloud api: source branch id required")
		}
		body["resourceBranchId"] = in.SourceBranchID
	case 1:
		body["resourceCommitId"] = in.SourceCommitID
	case 2:
		body["resourceTag"] = in.SourceTag
	}
	if in.Description != "" {
		body["description"] = in.Description
	}
	var data struct {
		MergeID int64  `json:"mergeId"`
		ID      int64  `json:"id"`
		Code    string `json:"code"`
	}
	if _, err := c.callAPI(ctx, http.MethodPost, "/api/codebackend/codeoutward/srdcode/v2/addCodeMerge", nil, body, &data); err != nil {
		return 0, err
	}
	if data.MergeID > 0 {
		return data.MergeID, nil
	}
	return data.ID, nil
}

// AddGlobalCommentInput posts a merge-request-level comment. Setting Robot to
// true marks it as a robot comment (研发云 renders it with the RobotName label)
// while UserID still attributes the action to the authenticated user.
type AddGlobalCommentInput struct {
	MergeID      int64
	RepoFullName string
	BranchName   string
	Comment      string
	UserID       int64
	Robot        bool
	RobotName    string
	NewThread    bool
}

// AddGlobalComment posts a global comment on a merge request and returns the
// new comment id when the API provides one.
func (c *Client) AddGlobalComment(ctx context.Context, in AddGlobalCommentInput) (int64, error) {
	if in.MergeID <= 0 || strings.TrimSpace(in.RepoFullName) == "" || strings.TrimSpace(in.BranchName) == "" || strings.TrimSpace(in.Comment) == "" || in.UserID <= 0 {
		return 0, fmt.Errorf("srdcloud api: incomplete add-global-comment input")
	}
	body := map[string]any{
		"mergeId":      in.MergeID,
		"repoFullName": in.RepoFullName,
		"branchName":   in.BranchName,
		"rowComment":   in.Comment,
		"robotComment": boolToInt(in.Robot),
		"userId":       in.UserID,
	}
	if in.RobotName != "" {
		body["robotName"] = in.RobotName
	}
	if in.NewThread {
		body["newThread"] = 1
	}
	var data struct {
		CommentID int64 `json:"commentId"`
		ID        int64 `json:"id"`
	}
	if _, err := c.callAPI(ctx, http.MethodPost, "/api/codebackend/codeoutward/srdcode/v2/addGlobalComment", nil, body, &data); err != nil {
		return 0, err
	}
	if data.CommentID > 0 {
		return data.CommentID, nil
	}
	return data.ID, nil
}

// AddInlineCommentInput posts a file/line comment on a merge request.
type AddInlineCommentInput struct {
	MergeID      int64
	RepoFullName string
	BranchName   string
	CommitID     string
	FilePath     string
	StartLine    int
	EndLine      int
	Comment      string
	UserID       int64
	Robot        bool
	RobotName    string
	DiffType     string
}

// AddInlineComment posts a line comment on a merge request.
func (c *Client) AddInlineComment(ctx context.Context, in AddInlineCommentInput) (int64, error) {
	if in.MergeID <= 0 || strings.TrimSpace(in.RepoFullName) == "" || strings.TrimSpace(in.BranchName) == "" ||
		strings.TrimSpace(in.CommitID) == "" || strings.TrimSpace(in.FilePath) == "" ||
		strings.TrimSpace(in.Comment) == "" || in.UserID <= 0 {
		return 0, fmt.Errorf("srdcloud api: incomplete add-comment input")
	}
	body := map[string]any{
		"mergeId":      in.MergeID,
		"repoFullName": in.RepoFullName,
		"branchName":   in.BranchName,
		"commitId":     in.CommitID,
		"filePath":     in.FilePath,
		"startLine":    in.StartLine,
		"endLine":      in.EndLine,
		"rowComment":   in.Comment,
		"robotComment": boolToInt(in.Robot),
		"userId":       in.UserID,
	}
	if in.RobotName != "" {
		body["robotName"] = in.RobotName
	}
	if in.DiffType != "" {
		body["diffType"] = in.DiffType
	}
	var data struct {
		CommentID int64 `json:"commentId"`
		ID        int64 `json:"id"`
	}
	if _, err := c.callAPI(ctx, http.MethodPost, "/api/codebackend/codeoutward/srdcode/v2/addComment", nil, body, &data); err != nil {
		return 0, err
	}
	if data.CommentID > 0 {
		return data.CommentID, nil
	}
	return data.ID, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
