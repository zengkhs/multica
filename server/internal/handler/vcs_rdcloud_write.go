package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/srdcloud"
)

// 研发云 write proxy. These endpoints let an authenticated workspace member
// open a merge request / post comments through the capability-open account.
// The acting user's 研发云 business id (rdcloud_identity.rdcloud_user_id) is
// resolved from the session and passed as the API's userId parameter, so the
// write is attributed to the triggering user. The capability-open account only
// signs the request; it never replaces the user attribution.

type rdcloudWriteRequest struct {
	RepoFullName string `json:"repo_full_name"`
	RepoID       int64  `json:"repo_id"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	ReviewType   int    `json:"review_type"`
	Squash       bool   `json:"squash"`
	DeleteSource bool   `json:"delete_source"`
}

type rdcloudWriteCommentRequest struct {
	RepoFullName string `json:"repo_full_name"`
	MergeID      int64  `json:"merge_id"`
	BranchName   string `json:"branch_name"`
	Comment      string `json:"comment"`
	Robot        bool   `json:"robot"`
	RobotName    string `json:"robot_name"`
	FilePath     string `json:"file_path"`
	CommitID     string `json:"commit_id"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
}

// rdcloudActingUserID resolves X-User-ID to the 研发云 business-account id.
// A missing/expired rdcloud identity means the user has not linked 研发云 SSO,
// so the write cannot be attributed and is refused.
func (h *Handler) rdcloudActingUserID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	userID := strings.TrimSpace(requestUserID(r))
	if userID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return 0, false
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), parseUUID(userID))
	if err != nil {
		if errors.Is(err, errRdcloudNotUsable) {
			writeError(w, http.StatusForbidden, "研发云 account not linked or expired")
		} else {
			writeError(w, http.StatusServiceUnavailable, "failed to resolve 研发云 identity")
		}
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(cred.RdcloudUserID), 10, 64)
	if err != nil || n <= 0 {
		writeError(w, http.StatusBadGateway, "研发云 account id is not numeric")
		return 0, false
	}
	return n, true
}

// rdcloudRepoID resolves a repository id from the explicit id or full name.
func (h *Handler) rdcloudRepoID(w http.ResponseWriter, r *http.Request, req rdcloudWriteRequest) (int64, string, bool) {
	client := h.srdcloudAPI()
	if req.RepoID > 0 {
		if req.RepoFullName == "" {
			return req.RepoID, "", true
		}
		return req.RepoID, req.RepoFullName, true
	}
	if req.RepoFullName == "" {
		writeError(w, http.StatusBadRequest, "repo_full_name or repo_id is required")
		return 0, "", false
	}
	repo, err := client.RepoDetail(r.Context(), req.RepoFullName)
	if err != nil {
		writeRdcloudAPIError(w, "resolve 研发云 repository", err)
		return 0, "", false
	}
	if repo.ID <= 0 {
		writeError(w, http.StatusNotFound, "repository not found")
		return 0, "", false
	}
	return repo.ID, repo.FullName, true
}

// CreateRdcloudMergeRequest opens a 研发云 merge request on behalf of the
// authenticated member.
func (h *Handler) CreateRdcloudMergeRequest(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	actingUserID, ok := h.rdcloudActingUserID(w, r)
	if !ok {
		return
	}
	var req rdcloudWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	repoID, repoFullName, ok := h.rdcloudRepoID(w, r, req)
	if !ok {
		return
	}
	if strings.TrimSpace(req.SourceBranch) == "" || strings.TrimSpace(req.TargetBranch) == "" || strings.TrimSpace(req.Title) == "" {
		writeError(w, http.StatusBadRequest, "source_branch, target_branch and title are required")
		return
	}
	client := h.srdcloudAPI()
	sourceID, err := client.ResolveBranchID(r.Context(), repoID, req.SourceBranch)
	if err != nil {
		writeRdcloudAPIError(w, "resolve source branch", err)
		return
	}
	targetID, err := client.ResolveBranchID(r.Context(), repoID, req.TargetBranch)
	if err != nil {
		writeRdcloudAPIError(w, "resolve target branch", err)
		return
	}
	mergeID, err := client.CreateMergeRequest(r.Context(), srdcloud.CreateMergeRequestInput{
		RepoID: repoID, TargetBranchID: targetID, SourceBranchID: sourceID,
		Title: req.Title, Description: req.Description, UserID: actingUserID,
		ReviewType: req.ReviewType, Squash: req.Squash, DeleteSource: req.DeleteSource,
	})
	if err != nil {
		writeRdcloudAPIError(w, "create 研发云 merge request", err)
		return
	}
	_ = repoFullName
	writeJSON(w, http.StatusOK, map[string]any{"merge_id": mergeID})
}

// AddRdcloudMergeRequestComment posts a global or inline comment on a 研发云
// merge request on behalf of the authenticated member.
func (h *Handler) AddRdcloudMergeRequestComment(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	actingUserID, ok := h.rdcloudActingUserID(w, r)
	if !ok {
		return
	}
	var req rdcloudWriteCommentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.MergeID <= 0 || strings.TrimSpace(req.RepoFullName) == "" || strings.TrimSpace(req.BranchName) == "" || strings.TrimSpace(req.Comment) == "" {
		writeError(w, http.StatusBadRequest, "merge_id, repo_full_name, branch_name and comment are required")
		return
	}
	client := h.srdcloudAPI()
	var commentID int64
	var err error
	if strings.TrimSpace(req.FilePath) != "" {
		commentID, err = client.AddInlineComment(r.Context(), srdcloud.AddInlineCommentInput{
			MergeID: req.MergeID, RepoFullName: req.RepoFullName, BranchName: req.BranchName,
			CommitID: req.CommitID, FilePath: req.FilePath, StartLine: req.StartLine, EndLine: req.EndLine,
			Comment: req.Comment, UserID: actingUserID, Robot: req.Robot, RobotName: req.RobotName,
		})
	} else {
		commentID, err = client.AddGlobalComment(r.Context(), srdcloud.AddGlobalCommentInput{
			MergeID: req.MergeID, RepoFullName: req.RepoFullName, BranchName: req.BranchName,
			Comment: req.Comment, UserID: actingUserID, Robot: req.Robot, RobotName: req.RobotName,
		})
	}
	if err != nil {
		writeRdcloudAPIError(w, "post 研发云 comment", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comment_id": commentID})
}
