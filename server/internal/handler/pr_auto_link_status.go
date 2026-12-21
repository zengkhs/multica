package handler

import (
	"context"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// prAutoLinkResponse tells a client whether pull requests can link to this
// workspace's issues at all. PRs only arrive through a connected GitHub App
// installation or a Git host connection, so with neither, an empty PR list
// next to an enabled auto-complete rule is not "nothing merged yet": no PR
// event can ever reach the workspace.
type prAutoLinkResponse struct {
	Active bool `json:"active"`
	// Reason is set only when Active is false.
	Reason string `json:"reason,omitempty"`
}

const (
	// No GitHub App installation or Git host connection belongs to the
	// workspace.
	prAutoLinkReasonNoIntegration = "no_integration"
	// A GitHub App is connected, but the workspace turned GitHub or PR
	// auto-linking off in its settings.
	prAutoLinkReasonDisabled = "disabled"
)

// prAutoLinkStatus mirrors the gates the webhook handlers apply before they
// link a PR. Auto-linking is a workspace-level setting shared by every
// provider: while it is off, no PR links, whichever host it came from. On top
// of that, a GitHub App installation links only while the GitHub master switch
// is on, whereas a Git host connection has no master switch of its own
// (connecting it is the opt-in).
func (h *Handler) prAutoLinkStatus(ctx context.Context, ws db.Workspace) (prAutoLinkResponse, error) {
	hasVCSConnection := false
	if h.isVCSAvailable() {
		conns, err := h.Queries.ListVCSConnectionsByWorkspace(ctx, ws.ID)
		if err != nil {
			return prAutoLinkResponse{}, err
		}
		hasVCSConnection = len(conns) > 0
	}
	insts, err := h.Queries.ListGitHubInstallationsByWorkspace(ctx, ws.ID)
	if err != nil {
		return prAutoLinkResponse{}, err
	}
	if !hasVCSConnection && len(insts) == 0 {
		return prAutoLinkResponse{Reason: prAutoLinkReasonNoIntegration}, nil
	}
	// Same reading as the webhook's link step: an unreadable settings blob
	// keeps the default (on).
	autoLink, _ := prAutoLinkEnabledForWorkspace(ws)
	if !autoLink {
		return prAutoLinkResponse{Reason: prAutoLinkReasonDisabled}, nil
	}
	// GitHub links only while its master switch is on; a paused GitHub with no
	// Git host connection to fall back on means nothing can link.
	if !hasVCSConnection && !githubFeaturesEnabled(ws) {
		return prAutoLinkResponse{Reason: prAutoLinkReasonDisabled}, nil
	}
	return prAutoLinkResponse{Active: true}, nil
}
