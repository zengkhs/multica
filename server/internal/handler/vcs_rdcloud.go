package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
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

// srdcloudMCP returns the 研发云 MCP client used for project and repository
// browsing. Tests override Handler.SrdcloudMCP; production builds one from
// CODEFREE_SIGNING_SECRET / RDCLOUD_CLIENT_ID / RDCLOUD_MCP_API_URL.
func (h *Handler) srdcloudMCP() *srdcloud.MCPClient {
	if h.SrdcloudMCP != nil {
		return h.SrdcloudMCP
	}
	return srdcloud.MCPFromEnv()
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
	msg := "failed to " + action
	var apiErr *srdcloud.APIError
	if errors.As(err, &apiErr) {
		slog.Warn("rdcloud: "+action+" failed", "status", apiErr.Status, "code", apiErr.Code)
		if apiErr.Message != "" {
			msg += ": " + apiErr.Message
		}
	} else {
		slog.Warn("rdcloud: "+action+" failed", "err", err)
	}
	writeError(w, http.StatusBadGateway, msg)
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
const rdcloudActiveCatalogCacheKey = "active_catalog"
const rdcloudClosedCatalogCacheKey = "closed_catalog"
const (
	rdcloudRepositoryAggregatePageSize    = 100
	rdcloudRepositoryAggregateMaxPages    = 20
	rdcloudRepositoryAggregateInterval    = 350 * time.Millisecond
	rdcloudRepositoryAggregateMaxProjects = 50
)

func isTransientRdcloudAPIError(err error) bool {
	var apiErr *srdcloud.APIError
	if errors.As(err, &apiErr) {
		// The upstream gateway returns 403/417 when its API rate limit is hit.
		return apiErr.Status == http.StatusForbidden ||
			apiErr.Status == http.StatusExpectationFailed ||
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
			case <-time.After(time.Duration(attempt) * 700 * time.Millisecond):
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

// activeRdcloudProjects walks the capability-open project catalog
// (list-projects-with-subs) for one status. It only covers the external
// account's organization scope, so it is used to detect closed projects rather
// than to decide what the signed-in user may see.
func activeRdcloudProjects(ctx context.Context, client *srdcloud.Client) (map[string]srdcloud.Project, error) {
	return rdcloudProjectCatalog(ctx, client, "actived")
}

func rdcloudProjectCatalog(ctx context.Context, client *srdcloud.Client, status string) (map[string]srdcloud.Project, error) {
	projects := make(map[string]srdcloud.Project)
	for page := 1; page <= rdcloudActiveProjectsMaxPages; page++ {
		result, err := withRdcloudRetry(ctx, func() (srdcloud.ProjectPage, error) {
			return client.ListActiveProjectsWithSubs(ctx, "", status, page, rdcloudActiveProjectsPageSize)
		})
		if err != nil {
			return nil, err
		}
		for _, p := range result.Items {
			projects[p.ID] = p
		}
		if len(result.Items) == 0 || page*rdcloudActiveProjectsPageSize >= result.Total {
			break
		}
	}
	return projects, nil
}

// cachedActiveRdcloudProjects caches the capability-open active-project
// catalog across users. It is account-scoped (not user-scoped) and supplies
// both project status and the parent/child links used to aggregate a project
// set's repositories. Errors are never cached.
func cachedActiveRdcloudProjects(ctx context.Context, client *srdcloud.Client) (map[string]srdcloud.Project, error) {
	if cached, ok := rdcloudBrowseCache.get(rdcloudActiveCatalogCacheKey); ok {
		if active, ok := cached.(map[string]srdcloud.Project); ok {
			return active, nil
		}
	}
	active, err := activeRdcloudProjects(ctx, client)
	if err != nil {
		return nil, err
	}
	rdcloudBrowseCache.set(rdcloudActiveCatalogCacheKey, active, rdcloudActiveCatalogTTL)
	return active, nil
}

// cachedClosedRdcloudProjects caches the capability-open closed-project
// catalog across users. It is only a blacklist of known closed projects: the
// catalog covers the external account's organization scope, so projects absent
// from it are kept rather than dropped. Errors are never cached.
func cachedClosedRdcloudProjects(ctx context.Context, client *srdcloud.Client) (map[string]srdcloud.Project, error) {
	if cached, ok := rdcloudBrowseCache.get(rdcloudClosedCatalogCacheKey); ok {
		if closed, ok := cached.(map[string]srdcloud.Project); ok {
			return closed, nil
		}
	}
	closed, err := rdcloudProjectCatalog(ctx, client, "closed")
	if err != nil {
		return nil, err
	}
	rdcloudBrowseCache.set(rdcloudClosedCatalogCacheKey, closed, rdcloudActiveCatalogTTL)
	return closed, nil
}

// rdcloudMCPProjects lists the acting user's projects through the 用户中心 MCP
// tool `list_projects`, caching the successful result briefly per user so the
// picker and repository lookup share one call. Errors are never cached.
func rdcloudMCPProjects(ctx context.Context, mcp *srdcloud.MCPClient, cred *rdcloudCredential) ([]srdcloud.MCPProject, error) {
	if mcp == nil || !mcp.Enabled() {
		return nil, srdcloud.ErrDisabled
	}
	key := "mcp_projects:" + cred.RdcloudUserID
	if cached, ok := rdcloudBrowseCache.get(key); ok {
		if projects, ok := cached.([]srdcloud.MCPProject); ok {
			return projects, nil
		}
	}
	projects, err := withRdcloudRetry(ctx, func() ([]srdcloud.MCPProject, error) {
		return mcp.ListMCPProjects(ctx, cred.AccessToken, cred.RdcloudUserID)
	})
	if err != nil {
		return nil, err
	}
	rdcloudBrowseCache.set(key, projects, rdcloudProjectsCacheTTL)
	return projects, nil
}

// rdcloudProjectTreeIDs returns root followed by all active descendant
// project IDs in the catalog, in a stable breadth-first order. Cycles in the
// upstream parent links are ignored.
func rdcloudProjectTreeIDs(active map[string]srdcloud.Project, root string) []string {
	children := make(map[string][]string, len(active))
	for id, p := range active {
		if p.ParentID != "" {
			children[p.ParentID] = append(children[p.ParentID], id)
		}
	}
	for parent := range children {
		sort.Strings(children[parent])
	}
	ids := []string{root}
	seen := map[string]bool{root: true}
	for i := 0; i < len(ids); i++ {
		for _, child := range children[ids[i]] {
			if seen[child] {
				continue
			}
			seen[child] = true
			ids = append(ids, child)
		}
	}
	return ids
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
	if mcp := h.srdcloudMCP(); mcp.Enabled() {
		mcpProjects, err := rdcloudMCPProjects(r.Context(), mcp, cred)
		if err != nil {
			writeRdcloudAPIError(w, "list 研发云 projects", err)
			return
		}
		closed, closedErr := cachedClosedRdcloudProjects(r.Context(), client)
		if closedErr != nil {
			// The closed catalog only covers the external account's org
			// scope; without it we still honor the user's own project
			// permissions instead of hiding every project outside that scope.
			slog.Warn("rdcloud: closed project catalog unavailable; listing user projects without closed filtering", "err", closedErr)
			closed = nil
		}
		out := buildRdcloudMCPProjectResponse(mcpProjects, closed)
		rdcloudBrowseCache.set(cacheKey, out, rdcloudProjectsCacheTTL)
		writeJSON(w, http.StatusOK, out)
		return
	}
	account, err := withRdcloudRetry(r.Context(), func() (string, error) {
		return client.ResolveUserAccount(r.Context(), cred.RdcloudUserID)
	})
	if err != nil {
		writeRdcloudAPIError(w, "resolve 研发云 account", err)
		return
	}
	projects, err := withRdcloudRetry(r.Context(), func() ([]srdcloud.Project, error) {
		return client.ListUserProjects(r.Context(), account)
	})
	if err != nil {
		writeRdcloudAPIError(w, "list 研发云 projects", err)
		return
	}
	active, activeErr := cachedActiveRdcloudProjects(r.Context(), client)
	if activeErr != nil {
		// The active-project catalog is the only source of project status.
		// Falling back to raw membership would expose closed or unauthorized
		// projects, so fail closed rather than widening visibility.
		writeRdcloudAPIError(w, "list active 研发云 projects", activeErr)
		return
	}
	out := buildRdcloudProjectResponse(projects, active)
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

// buildRdcloudMCPProjectResponse turns the signed-in user's MCP project list
// into the picker response. MCP list_projects is scoped to the user's own
// permissions, so every project is kept except those present in the
// capability-open closed-project blacklist. Parent links are derived from the
// hierarchical project identifier (zhcszyb/zj-fhyyy -> zhcszyb) when the parent
// is also in the user's project list.
func buildRdcloudMCPProjectResponse(projects []srdcloud.MCPProject, closed map[string]srdcloud.Project) rdcloudProjectListResponse {
	kept := make([]srdcloud.MCPProject, 0, len(projects))
	byName := make(map[string]srdcloud.MCPProject, len(projects))
	for _, p := range projects {
		if p.ProjectID == "" {
			continue
		}
		if _, isClosed := closed[p.ProjectID]; isClosed {
			continue
		}
		kept = append(kept, p)
		if p.ProjectName != "" {
			byName[p.ProjectName] = p
		}
	}
	out := rdcloudProjectListResponse{
		Projects: make([]rdcloudProjectResponse, 0, len(kept)),
		Page:     1,
	}
	for _, p := range kept {
		parentID := ""
		parentDisplayName := ""
		if idx := strings.LastIndex(p.ProjectName, "/"); idx > 0 {
			if parent, ok := byName[p.ProjectName[:idx]]; ok && parent.ProjectID != p.ProjectID {
				parentID = parent.ProjectID
				parentDisplayName = parent.ProjectDisplayName
			}
		}
		out.Projects = append(out.Projects, rdcloudProjectResponse{
			ID:                p.ProjectID,
			Name:              p.ProjectName,
			DisplayName:       p.ProjectDisplayName,
			CompanyName:       p.CompanyName,
			ParentID:          parentID,
			ParentDisplayName: parentDisplayName,
			Status:            "actived",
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

// rdcloudCollectProjectRepositories walks all pages of one project's
// authorized repositories. Calls are paced because the upstream gateway
// rate-limits concurrent or burst requests with 417 apiLimit.
func rdcloudCollectProjectRepositories(ctx context.Context, client *srdcloud.Client, projectID, userID, search string) ([]srdcloud.Repository, error) {
	var all []srdcloud.Repository
	for page := 1; page <= rdcloudRepositoryAggregateMaxPages; page++ {
		if page > 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(rdcloudRepositoryAggregateInterval):
			}
		}
		result, err := withRdcloudRetry(ctx, func() (srdcloud.RepositoryPage, error) {
			return client.ListUserRepositories(ctx, projectID, userID, page, rdcloudRepositoryAggregatePageSize, search)
		})
		if err != nil {
			return nil, err
		}
		all = append(all, result.Items...)
		if len(result.Items) == 0 ||
			(result.PageCount > 0 && page >= result.PageCount) ||
			(result.PageCount == 0 && len(result.Items) < rdcloudRepositoryAggregatePageSize) {
			break
		}
	}
	return all, nil
}

// rdcloudCollectProjectTreeRepositories queries the selected project and all
// of its active descendants sequentially with pacing, deduplicates the result
// and sorts it by full name. Transient upstream errors fail the whole request
// so the user sees the upstream reason instead of a silently incomplete list;
// a business error scoped to one child project is logged and skipped.
func rdcloudCollectProjectTreeRepositories(ctx context.Context, client *srdcloud.Client, projectIDs []string, userID, search string) ([]srdcloud.Repository, error) {
	var merged []srdcloud.Repository
	for _, pid := range projectIDs {
		// Pace even the first call so it does not collide with the identity
		// and active-catalog calls that precede this sweep.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(rdcloudRepositoryAggregateInterval):
		}
		repos, err := rdcloudCollectProjectRepositories(ctx, client, pid, userID, search)
		if err != nil {
			if isTransientRdcloudAPIError(err) {
				return nil, fmt.Errorf("project %s: %w", pid, err)
			}
			slog.Warn("rdcloud: skip project repositories", "project", pid, "err", err)
			continue
		}
		merged = append(merged, repos...)
	}
	seen := make(map[string]bool, len(merged))
	out := make([]srdcloud.Repository, 0, len(merged))
	for _, repo := range merged {
		key := strings.TrimSpace(repo.FullName)
		if key == "" {
			key = strconv.FormatInt(repo.ID, 10)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, repo)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.FullName != b.FullName {
			return a.FullName < b.FullName
		}
		return a.ID < b.ID
	})
	return out, nil
}

// rdcloudRepoProjectName extracts the project identifier from a repository
// full name (zhcszyb/zj-fhyyy/lbm -> zhcszyb/zj-fhyyy).
func rdcloudRepoProjectName(fullName string) string {
	full := strings.Trim(strings.TrimSpace(fullName), "/")
	idx := strings.LastIndex(full, "/")
	if idx <= 0 {
		return ""
	}
	return full[:idx]
}

// listRdcloudRepositoriesViaMCP serves one page of repositories through the
// 代码库 MCP tool repository_list. isParentProj=1 makes the upstream return all
// sub-project repositories of a selected project set in a single call. It
// reports handled=false when the selected project is not present in the user's
// MCP project list, so the caller can fall back to the capability-open path.
func (h *Handler) listRdcloudRepositoriesViaMCP(w http.ResponseWriter, r *http.Request, mcp *srdcloud.MCPClient, cred *rdcloudCredential, projectID string, page, size int, search, cacheKey string) bool {
	projects, err := rdcloudMCPProjects(r.Context(), mcp, cred)
	if err != nil {
		writeRdcloudAPIError(w, "list 研发云 repositories", err)
		return true
	}
	var selected *srdcloud.MCPProject
	for i := range projects {
		if projects[i].ProjectID == projectID {
			selected = &projects[i]
			break
		}
	}
	if selected == nil || strings.TrimSpace(selected.ProjectName) == "" {
		return false
	}
	result, err := withRdcloudRetry(r.Context(), func() (srdcloud.MCPRepositoryPage, error) {
		return mcp.ListMCPRepositories(r.Context(), cred.AccessToken, cred.RdcloudUserID, selected.ProjectName, page, size, search)
	})
	if err != nil {
		writeRdcloudAPIError(w, "list 研发云 repositories", err)
		return true
	}
	byName := make(map[string]srdcloud.MCPProject, len(projects))
	for _, p := range projects {
		byName[p.ProjectName] = p
	}
	out := rdcloudRepositoryListResponse{
		Repositories: make([]rdcloudRepositoryResponse, 0, len(result.Items)),
		Total:        result.Total,
		Page:         result.Page,
		PageCount:    result.PageCount,
	}
	for _, repo := range result.Items {
		proj := byName[rdcloudRepoProjectName(repo.FullName)]
		var pid int64
		if proj.ProjectID != "" {
			pid, _ = strconv.ParseInt(proj.ProjectID, 10, 64)
		}
		out.Repositories = append(out.Repositories, rdcloudRepositoryResponse{
			ID:          repo.ID,
			FullName:    repo.FullName,
			Name:        repo.Name,
			DisplayName: repo.DisplayName,
			ProjectID:   pid,
			ProjectName: proj.ProjectDisplayName,
			CloneURL:    mcp.RepoCloneURL(repo.FullName),
		})
	}
	rdcloudBrowseCache.set(cacheKey, out, rdcloudRepositoriesCacheTTL)
	writeJSON(w, http.StatusOK, out)
	return true
}

// ListRdcloudRepositories (GET /workspaces/{id}/vcs/connections/{connectionId}/rdcloud/repositories?project_id=)
// lists the repositories of one 研发云 project that the signed-in user is
// authorized to access, with the clone URL the repository picker adds to the
// workspace. Selecting a parent project aggregates the repositories of the
// project itself and its active sub-projects, because the upstream
// searchAuthRepoListByUserId endpoint is not recursive.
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
	client := h.srdcloudAPI()
	if mcp := h.srdcloudMCP(); mcp.Enabled() {
		if h.listRdcloudRepositoriesViaMCP(w, r, mcp, cred, projectID, page, size, search, cacheKey) {
			return
		}
	}
	active, activeErr := cachedActiveRdcloudProjects(r.Context(), client)
	projectIDs := []string{projectID}
	if activeErr == nil && len(active) > 0 {
		projectIDs = rdcloudProjectTreeIDs(active, projectID)
		if len(projectIDs) > rdcloudRepositoryAggregateMaxProjects {
			slog.Warn("rdcloud: truncate project tree aggregation", "project", projectID, "count", len(projectIDs))
			projectIDs = projectIDs[:rdcloudRepositoryAggregateMaxProjects]
		}
	}
	if len(projectIDs) == 1 {
		result, err := withRdcloudRetry(r.Context(), func() (srdcloud.RepositoryPage, error) {
			return client.ListUserRepositories(r.Context(), projectID, cred.RdcloudUserID, page, size, search)
		})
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
		return
	}

	// Cache the full aggregated (and filtered) list so pagination and load-more
	// reuse one upstream sweep instead of repeating it per page.
	aggregateKey := "repos_tree:" + cred.RdcloudUserID + "\x00" + projectID + "\x00" + search
	var all []srdcloud.Repository
	if cached, ok := rdcloudBrowseCache.get(aggregateKey); ok {
		if repos, ok := cached.([]srdcloud.Repository); ok {
			all = repos
		}
	}
	if all == nil {
		var err error
		all, err = rdcloudCollectProjectTreeRepositories(r.Context(), client, projectIDs, cred.RdcloudUserID, search)
		if err != nil {
			writeRdcloudAPIError(w, "list 研发云 repositories", err)
			return
		}
		rdcloudBrowseCache.set(aggregateKey, all, rdcloudRepositoriesCacheTTL)
	}
	total := len(all)
	pageCount := (total + size - 1) / size
	if pageCount < 1 {
		pageCount = 1
	}
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	out := rdcloudRepositoryListResponse{
		Repositories: make([]rdcloudRepositoryResponse, 0, end-start),
		Total:        total,
		Page:         page,
		PageCount:    pageCount,
	}
	for _, repo := range all[start:end] {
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
