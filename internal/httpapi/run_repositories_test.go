package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"agentflow/internal/tracker"
)

func TestDynamicRepositoryDispatchScopeApproveAndExpandHTTP(t *testing.T) {
	root := t.TempDir()
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	entry := domain.Repository{
		ID:            "repo-arch",
		ProjectID:     "platform",
		Provider:      domain.RepositoryProviderHTTPS,
		Name:          "arch-hub (feature-130)",
		WebURL:        "https://git.example.com/acme/team/arch-hub",
		CloneURL:      "https://git.example.com/acme/team/arch-hub.git",
		DefaultBranch: "feature-130",
	}
	if err := s.PutRepository(entry); err != nil {
		t.Fatal(err)
	}
	wf := domain.WorkflowDefinition{
		ID:                  "wf-http-dyn",
		Name:                "Dynamic Delivery",
		Version:             1,
		Status:              "published",
		ProjectID:           "platform",
		SandboxProfileID:    "test-native",
		DynamicRepositories: true,
		Nodes: []domain.WorkflowNode{
			{ID: "approve-plan", Name: "Plan Gate", Type: "approval", FreezeRepositories: true, MaxAttempts: 1},
			{ID: "approve-delivery", Name: "Delivery Gate", Type: "approval", MaxAttempts: 1},
		},
		Edges: []domain.WorkflowEdge{
			{ID: "e1", Source: "approve-plan", Target: "approve-delivery", When: "success"},
		},
	}
	if err := s.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIssue(domain.Issue{
		ID:            "iss-dyn-1",
		ProjectID:     "platform",
		Title:         "Cross-repo retirement",
		Description:   "Inspect arch-hub and retire chat-svc",
		Status:        "todo",
		Kind:          "requirement",
		WorkflowID:    wf.ID,
		RepositoryID:  entry.ID,
		RepositoryIDs: []string{entry.ID},
	}); err != nil {
		t.Fatal(err)
	}

	e := engine.New(s, runtime.NewManager(filepath.Join(root, "workspaces")))
	h := New(s, e, tracker.NewService(), "", "")

	// 1. Dispatch issue: run.Input must NOT contain static "Repository context (frozen)".
	task := requestJSON[domain.Task](t, h, http.MethodPost, "/api/issues/iss-dyn-1/dispatch", map[string]any{}, http.StatusCreated)
	run, ok := s.RunState(task.RunID)
	if !ok {
		t.Fatalf("run %s not found", task.RunID)
	}
	if strings.Contains(run.Input, "Repository context (frozen)") {
		t.Fatalf("dynamic workflow run.Input must not freeze single repository statically: %s", run.Input)
	}
	if run.RepositoryBindingState() != domain.RepositoryBindingProvisional {
		t.Fatalf("binding state = %q, want provisional", run.RepositoryBindingState())
	}

	// Put run cleanly into waiting_approval at approve-plan.
	run.Status = "waiting"
	run.Nodes["approve-plan"].Status = "waiting_approval"
	run.Nodes["approve-plan"].Attempt = 1
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}

	// 2. GET /api/runs/:id/repository-scope returns trusted host/org and available repos.
	scopeResp := requestJSON[map[string]any](t, h, http.MethodGet, "/api/runs/"+run.ID+"/repository-scope", nil, http.StatusOK)
	if scopeResp["dynamic"] != true || scopeResp["bindingState"] != "provisional" {
		t.Fatalf("unexpected scope response: %+v", scopeResp)
	}
	if scopeResp["trustedHost"] != "git.example.com" || scopeResp["trustedOrg"] != "acme/team" {
		t.Fatalf("unexpected trusted origin: %+v", scopeResp)
	}

	// 3. POST /api/runs/:id/approve with confirmed repositories freezes them atomically.
	approveBody, _ := json.Marshal(map[string]any{
		"nodeId": "approve-plan",
		"repositories": []map[string]any{
			{"project": "acme/team/chat-svc", "baseBranch": "feature-130", "readOnly": false, "reason": "Main business repo"},
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/runs/"+run.ID+"/approve", bytes.NewReader(approveBody))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/runs/:id/repositories/expand appends a same-org repo and rejects a foreign repo.
	expandResp := requestJSON[map[string]any](t, h, http.MethodPost, "/api/runs/"+run.ID+"/repositories/expand", map[string]any{
		"nodeId":     "implement",
		"project":    "acme/team/deploy-svc",
		"baseBranch": "feature-130",
		"reason":     "Discovered Helm update needed",
	}, http.StatusOK)
	if expandResp["bindingState"] != "frozen" {
		t.Fatalf("unexpected expand response: %+v", expandResp)
	}
	added, _ := expandResp["added"].([]any)
	if len(added) != 1 {
		t.Fatalf("expected 1 added repo, got %+v", expandResp["added"])
	}

	badBody, _ := json.Marshal(map[string]any{
		"nodeId":     "implement",
		"cloneUrl":   "https://evil.example.net/acme/team/bad.git",
		"baseBranch": "feature-130",
	})
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPost, "/api/runs/"+run.ID+"/repositories/expand", bytes.NewReader(badBody))
	badReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign repo expand, got %d body=%s", badRec.Code, badRec.Body.String())
	}
}
