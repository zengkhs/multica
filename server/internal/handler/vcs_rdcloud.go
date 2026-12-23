package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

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
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	CompanyName string `json:"company_name,omitempty"`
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

// ListRdcloudProjects (GET /workspaces/{id}/vcs/connections/{connectionId}/rdcloud/projects)
// lists the 研发云 projects the signed-in user is a member of. The
// capability-open account only signs the request; visibility is the current
// user's own project membership.
func (h *Handler) ListRdcloudProjects(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.loadRdcloudConnection(w, r); !ok {
		return
	}
	cred, ok := h.rdcloudActingCredential(w, r)
	if !ok {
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
	out := rdcloudProjectListResponse{
		Projects: make([]rdcloudProjectResponse, 0, len(projects)),
		Total:    len(projects),
		Page:     1,
	}
	for _, p := range projects {
		out.Projects = append(out.Projects, rdcloudProjectResponse{
			ID:          p.ID,
			Name:        p.Name,
			DisplayName: p.DisplayName,
			CompanyName: p.CompanyName,
		})
	}
	writeJSON(w, http.StatusOK, out)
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
	result, err := h.srdcloudAPI().ListUserRepositories(r.Context(), projectID, cred.RdcloudUserID, page, size, r.URL.Query().Get("search"))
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
	writeJSON(w, http.StatusOK, out)
}
