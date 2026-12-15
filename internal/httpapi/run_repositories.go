package httpapi

import (
	"agentflow/internal/domain"
	"agentflow/internal/locale"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

type expandRunRepositoriesRequest struct {
	NodeID       string                        `json:"nodeId,omitempty"`
	Repositories []domain.RepositoryScopeEntry `json:"repositories,omitempty"`
	// Single-repository shorthand so callers can expand one repo without wrapping.
	RepositoryID string `json:"repositoryId,omitempty"`
	Project      string `json:"project,omitempty"`
	CloneURL     string `json:"cloneUrl,omitempty"`
	BaseBranch   string `json:"baseBranch,omitempty"`
	ReadOnly     bool   `json:"readOnly,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

func (h *runsHandlers) runRepositoryScope(c *gin.Context) {
	id := c.Param("id")
	snap, err := h.engine.RunRepositoryScope(id)
	if err != nil {
		respond(c, err)
		return
	}
	for i := range snap.Repositories {
		snap.Repositories[i] = domain.PublicRepositoryContext(snap.Repositories[i])
	}
	for i := range snap.Expanded {
		snap.Expanded[i] = domain.PublicRepositoryContext(snap.Expanded[i])
	}
	var available []domain.Repository
	if r, ok := h.repo.RunState(id); ok {
		projectID := strings.TrimSpace(r.ExecutionContext.ProjectID)
		for _, repoDef := range h.repo.Repositories() {
			if projectID == "" || repoDef.ProjectID == projectID {
				available = append(available, domain.PublicRepository(repoDef))
			}
		}
	}
	c.JSON(http.StatusOK, map[string]any{
		"runId":                 id,
		"dynamic":               snap.Dynamic,
		"bindingState":          snap.BindingState,
		"workBranch":            snap.WorkBranch,
		"trustedHost":           snap.TrustedHost,
		"trustedOrg":            snap.TrustedOrg,
		"artifactName":          snap.ArtifactName,
		"repositories":          snap.Repositories,
		"proposed":              snap.Proposed,
		"expanded":              snap.Expanded,
		"availableRepositories": available,
	})
}

func (h *runsHandlers) expandRunRepositories(c *gin.Context) {
	id := c.Param("id")
	if h.rejectNonSOPControl(c, id) {
		return
	}
	if rejectBlockedIssueRun(h.deps, c, id) {
		return
	}
	var req expandRunRepositoriesRequest
	if !decode(c, &req) {
		return
	}
	entries := req.Repositories
	if len(entries) == 0 && (strings.TrimSpace(req.RepositoryID) != "" || strings.TrimSpace(req.Project) != "" || strings.TrimSpace(req.CloneURL) != "") {
		entries = []domain.RepositoryScopeEntry{{
			RepositoryID: req.RepositoryID,
			Project:      req.Project,
			CloneURL:     req.CloneURL,
			BaseBranch:   req.BaseBranch,
			ReadOnly:     req.ReadOnly,
			Reason:       req.Reason,
		}}
	}
	updated, added, err := h.engine.ExpandRunRepositories(id, req.NodeID, entries)
	if err != nil {
		respond(c, err)
		return
	}
	publicAdded := make([]domain.RepositoryContext, len(added))
	for i := range added {
		publicAdded[i] = domain.PublicRepositoryContext(added[i])
	}
	c.JSON(http.StatusOK, map[string]any{
		"run":          publicRun(updated, false, locale.Request(c.Request)),
		"bindingState": updated.RepositoryBindingState(),
		"added":        publicAdded,
	})
}
