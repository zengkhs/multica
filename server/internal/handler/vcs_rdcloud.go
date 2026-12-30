package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/integrations/vcs"
	"github.com/multica-ai/multica/server/internal/srdcloud"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// 研发云 repository browsing. A rdcloud connection only stores the instance
// URL and token, so these endpoints let a workspace admin list the projects
// and repositories that the signed-in user's own 研发云 identity has access to
// and add the chosen repositories to the workspace's repo list. The capability-
// open account only signs the outbound calls; visibility is scoped to the
// current user's permissions.

type rdcloudProjectResponse struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	DisplayName       string `json:"display_name"`
	CompanyName       string `json:"company_name,omitempty"`
	ParentID          string `json:"parent_project_id,omitempty"`
	ParentDisplayName string `json:"parent_project_display_name,omitempty"`
	Status            string `json:"status,omitempty"`
}

type rdcloudProjectListResponse struct {
	Projects []rdcloudProjectResponse `json:"projects"`
	Total    int                      `json:"total"`
	Page     int                      `json:"page"`
}

type rdcloudRepositoryResponse struct {
	ID          int64  `json:"id"`
	FullName    string `json:"full_name"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description,omitempty"`
	ProjectID   int64  `json:"project_id"`
	ProjectName string `json:"project_name,omitempty"`
	CloneURL    string `json:"clone_url"`
}

type rdcloudRepositoryListResponse struct {
	Repositories []rdcloudRepositoryResponse `json:"repositories"`
	Total        int                         `json:"total"`
	Page         int                         `json:"page"`
	PageCount    int                         `json:"page_count"`
}

// srdcloudAPI returns the signed capability-open client. Tests override
// Handler.SrdcloudAPI; production builds one from the SRDCLOUD_* env vars.
func (h *Handler) srdcloudAPI() *srdcloud.Client {
	if h.SrdcloudAPI != nil {
		return h.SrdcloudAPI
	}
	return srdcloud.FromEnv()
}

// loadRdcloudConnection resolves {connectionId} inside workspace {id} and
// rejects anything that is not an 研发云 connection. It writes the error
// response itself and reports ok=false on failure.
func (h *Handler) loadRdcloudConnection(w http.ResponseWriter, r *http.Request) (db.VcsConnection, bool) {
	wsUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workspace id")
	if !ok {
		return db.VcsConnection{}, false
	}
	connUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "connectionId"), "connection id")
	if !ok {
		return db.VcsConnection{}, false
	}
	conn, err := h.Queries.GetVCSConnectionByID(r.Context(), connUUID)
	if err != nil || uuidToString(conn.WorkspaceID) != uuidToString(wsUUID) {
		writeError(w, http.StatusNotFound, "vcs connection not found")
		return db.VcsConnection{}, false
	}
	if conn.Provider != string(vcs.KindRdcloud) {
		writeError(w, http.StatusBadRequest, "this endpoint only supports 研发云 connections")
		return db.VcsConnection{}, false
	}
	return conn, true
}

func parsePageParams(r *http.Request, defaultSize, maxSize int) (page, size int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	size, _ = strconv.Atoi(r.URL.Query().Get("page_size"))
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = defaultSize
	}
	if size > maxSize {
		size = maxSize
	}
	return page, size
}

func writeRdcloudAPIError(w http.ResponseWriter, action string, err error) {
	if errors.Is(err, srdcloud.ErrDisabled) {
		writeFeatureDisabled(w, "srdcloud_not_configured", "研发云 capability-open API is not configured (SRDCLOUD_ACCOUNT / SRDCLOUD_SECRET unset)")
		return
	}
	var apiErr *srdcloud.APIError
	if errors.As(err, &apiErr) {
		slog.Warn("rdcloud: "+action+" failed", "status", apiErr.Status, "code", apiErr.Code)
	} else {
		slog.Warn("rdcloud: "+action+" failed", "err", err)
	}
	writeError(w, http.StatusBadGateway, "failed to "+action)
}

// rdcloudActingCredential resolves the authenticated caller's 研发云 binding.
// Browsing and write calls are signed by the deployment's capability-open
// account but scoped to the signed-in user's permissions, so an unlinked or
// expired binding is refused instead of falling back to the external account.
func (h *Handler) rdcloudActingCredential(w http.ResponseWriter, r *http.Request) (*rdcloudCredential, bool) {
	userID := strings.TrimSpace(requestUserID(r))
	if userID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), parseUUID(userID))
	if err != nil {
		if errors.Is(err, errRdcloudNotUsable) {
			writeError(w, http.StatusForbidden, "研发云 account not linked or expired")
		} else {
			writeError(w, http.StatusServiceUnavailable, "failed to resolve 研发云 identity")
		}
		return nil, false
	}
	return cred, true
}

const rdcloudActiveProjectsPageSize = 50
const rdcloudActiveProjectsMaxPages = 100
const rdcloudMaxTransientAttempts = 3

func isTransientRdcloudAPIError(err error) bool {
	var apiErr *srdcloud.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusExpectationFailed ||
			apiErr.Status == http.StatusTooManyRequests ||
			apiErr.Status >= http.StatusInternalServerError
	}
	return true
}

// withRdcloudRetry retries transient upstream failures (gateway 417, 429,
// 5xx, transport errors) before giving up. Business failures and 403s are
// returned immediately so callers can decide how to scope visibility.
func withRdcloudRetry[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	var err error
	for attempt := 0; attempt < rdcloudMaxTransientAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
			}
		}
		var result T
		result, err = fn()
		if err == nil || !isTransientRdcloudAPIError(err) {
			return result, err
		}
	}
	return zero, err
}

// activeRdcloudProjects walks the capability-open active-project catalog
// (list-projects-with-subs) to obtain status and parent/child metadata. It is
// used only to annotate and filter the acting user's own membership, never to
// widen visibility.
func activeRdcloudProjects(ctx context.Context, client *srdcloud.Client) (map[string]srdcloud.Project, error) {
	active := make(map[string]srdcloud.Project)
	for page := 1; page <= rdcloudActiveProjectsMaxPages; page++ {
		result, err := withRdcloudRetry(ctx, func() (srdcloud.ProjectPage, error) {
			return client.ListActiveProjectsWithSubs(ctx, "", "actived", page, rdcloudActiveProjectsPageSize)
		})
		if err != nil {
			return nil, err
		}
		for _, p := range result.Items {
			active[p.ID] = p
		}
		if len(result.Items) == 0 || page*rdcloudActiveProjectsPageSize >= result.Total {
			break
		}
	}
	return active, nil
}

// ListRdcloudProjects (GET /workspaces/{id}/vcs/connections/{connectionId}/rdcloud/projects)
// lists the 研发云 active projects the signed-in user is a member of. The
// capability-open account signs the request and supplies status/parent metadata,
// but visibility stays scoped to the current user's own project membership.
func (h *Handler) ListRdcloudProjects(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.loadRdcloudConnection(w, r); !ok {
		return
	}
	cred, ok := h.rdcloudActingCredential(w, r)
	if !ok {
		return
	}
	cacheKey := "projects:" + cred.RdcloudUserID
	if cached, ok := rdcloudBrowseCache.get(cacheKey); ok {
		writeJSON(w, http.StatusOK, cached)
		return
	}
	client := h.srdcloudAPI()
	account, err := client.ResolveUserAccount(r.Context(), cred.RdcloudUserID)
	if err != nil {
		writeRdcloudAPIError(w, "resolve 研发云 account", err)
		return
	}
	projects, err := client.ListUserProjects(r.Context(), account)
	if err != nil {
		writeRdcloudAPIError(w, "list 研发云 projects", err)
		return
	}
	active, activeErr := activeRdcloudProjects(r.Context(), client)
	if activeErr != nil {
		// The active-project catalog is the only source of project status.
		// Falling back to raw membership would expose closed or unauthorized
		// projects, so fail closed rather than widening visibility.
		writeRdcloudAPIError(w, "list active 研发云 projects", activeErr)
		return
	}
	out := buildRdcloudProjectResponse(projects, active)
	// Active status and membership do not imply code-repository permission.
	// Keep only projects where the acting user can actually see a repository.
	out.Projects = filterProjectsWithUserRepositories(r.Context(), client, cred.RdcloudUserID, out.Projects)
	out.Total = len(out.Projects)
	rdcloudBrowseCache.set(cacheKey, out, rdcloudProjectsCacheTTL)
	writeJSON(w, http.StatusOK, out)
}

// buildRdcloudProjectResponse intersects the acting user's project membership
// with the capability-open active-project catalog so closed projects and
// projects unknown to the capability-open account are never listed.
func buildRdcloudProjectResponse(projects []srdcloud.Project, active map[string]srdcloud.Project) rdcloudProjectListResponse {
	out := rdcloudProjectListResponse{
		Projects: make([]rdcloudProjectResponse, 0, len(projects)),
		Page:     1,
	}
	for _, p := range projects {
		meta, ok := active[p.ID]
		if !ok {
			continue
		}
		if meta.Status != "" && meta.Status != "actived" {
			continue
		}
		if meta.DisplayName != "" {
			p.DisplayName = meta.DisplayName
		}
		p.ParentID = meta.ParentID
		p.ParentDisplayName = meta.ParentDisplayName
		p.Status = meta.Status
		out.Projects = append(out.Projects, rdcloudProjectResponse{
			ID:                p.ID,
			Name:              p.Name,
			DisplayName:       p.DisplayName,
			CompanyName:       p.CompanyName,
			ParentID:          p.ParentID,
			ParentDisplayName: p.ParentDisplayName,
			Status:            p.Status,
		})
	}
	sort.Slice(out.Projects, func(i, j int) bool {
		a, b := out.Projects[i], out.Projects[j]
		if a.ParentDisplayName != b.ParentDisplayName {
			return a.ParentDisplayName < b.ParentDisplayName
		}
		if a.DisplayName != b.DisplayName {
			return a.DisplayName < b.DisplayName
		}
		return a.ID < b.ID
	})
	out.Total = len(out.Projects)
	return out
}

const rdcloudProjectPermissionConcurrency = 3

// filterProjectsWithUserRepositories drops projects where the acting user has
// no authorized repositories (searchAuthRepoListByUserId). Only an explicit
// successful empty result means no access; upstream errors must not hide
// otherwise active projects.
func filterProjectsWithUserRepositories(ctx context.Context, client *srdcloud.Client, userID string, projects []rdcloudProjectResponse) []rdcloudProjectResponse {
	if len(projects) == 0 {
		return projects
	}
	type check struct {
		id      string
		allowed bool
	}
	results := make(chan check, len(projects))
	sem := make(chan struct{}, rdcloudProjectPermissionConcurrency)
	var wg sync.WaitGroup
	for _, project := range projects {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			page, err := withRdcloudRetry(ctx, func() (srdcloud.RepositoryPage, error) {
				return client.ListUserRepositories(ctx, id, userID, 1, 1, "")
			})
			if err != nil {
				slog.Warn("rdcloud: check user repository permission failed, keeping project", "project", id, "err", err)
			}
			results <- check{id: id, allowed: err != nil || len(page.Items) > 0}
		}(project.ID)
	}
	wg.Wait()
	close(results)
	allowed := make(map[string]bool, len(projects))
	for result := range results {
		if result.allowed {
			allowed[result.id] = true
		}
	}
	filtered := make([]rdcloudProjectResponse, 0, len(allowed))
	for _, project := range projects {
		if allowed[project.ID] {
			filtered = append(filtered, project)
		}
	}
	return filtered
}

// ListRdcloudRepositories (GET /workspaces/{id}/vcs/connections/{connectionId}/rdcloud/repositories?project_id=)
// lists the repositories of one 研发云 project that the signed-in user is
// authorized to access, with the clone URL the repository picker adds to the
// workspace.
func (h *Handler) ListRdcloudRepositories(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.loadRdcloudConnection(w, r); !ok {
		return
	}
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "project_id is required")
		return
	}
	cred, ok := h.rdcloudActingCredential(w, r)
	if !ok {
		return
	}
	page, size := parsePageParams(r, 20, 100)
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	cacheKey := "repos:" + cred.RdcloudUserID + "\x00" + projectID + "\x00" +
		strconv.Itoa(page) + "\x00" + strconv.Itoa(size) + "\x00" + search
	if cached, ok := rdcloudBrowseCache.get(cacheKey); ok {
		writeJSON(w, http.StatusOK, cached)
		return
	}
	result, err := h.srdcloudAPI().ListUserRepositories(r.Context(), projectID, cred.RdcloudUserID, page, size, search)
	if err != nil {
		writeRdcloudAPIError(w, "list 研发云 repositories", err)
		return
	}
	out := rdcloudRepositoryListResponse{
		Repositories: make([]rdcloudRepositoryResponse, 0, len(result.Items)),
		Total:        result.Total,
		Page:         result.Page,
		PageCount:    result.PageCount,
	}
	for _, repo := range result.Items {
		out.Repositories = append(out.Repositories, rdcloudRepositoryResponse{
			ID:          repo.ID,
			FullName:    repo.FullName,
			Name:        repo.Name,
			DisplayName: repo.DisplayName,
			Description: repo.Description,
			ProjectID:   repo.ProjectID,
			ProjectName: repo.ProjectDisplayName,
			CloneURL:    repo.CloneURL(),
		})
	}
	rdcloudBrowseCache.set(cacheKey, out, rdcloudRepositoriesCacheTTL)
	writeJSON(w, http.StatusOK, out)
}
