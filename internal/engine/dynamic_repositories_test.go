package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"agentflow/internal/apperr"
	"agentflow/internal/domain"
)

func seedDynamicRepoWorkflow(t *testing.T, e *Engine, st interface {
	PutProject(domain.Project) error
	PutRepository(domain.Repository) error
	PutWorkflow(domain.WorkflowDefinition) error
}) (domain.WorkflowDefinition, domain.Repository) {
	t.Helper()
	if err := st.PutProject(domain.Project{ID: "proj-dyn", Name: "Dynamic Project"}); err != nil {
		t.Fatal(err)
	}
	entry := domain.Repository{
		ID:            "repo-entry",
		ProjectID:     "proj-dyn",
		Provider:      domain.RepositoryProviderHTTPS,
		Name:          "arch-hub (feature-130)",
		WebURL:        "https://git.example.com/acme/platform/arch-hub",
		CloneURL:      "https://git.example.com/acme/platform/arch-hub.git",
		DefaultBranch: "feature-130",
	}
	if err := st.PutRepository(entry); err != nil {
		t.Fatal(err)
	}
	wf := domain.WorkflowDefinition{
		ID:                  "wf-dyn-repos",
		Name:                "Dynamic Repo Flow",
		Version:             1,
		Status:              "published",
		ProjectID:           "proj-dyn",
		SandboxProfileID:    "test-native",
		DynamicRepositories: true,
		Nodes: []domain.WorkflowNode{
			{ID: "approve-plan", Name: "Plan Approval", Type: "approval", FreezeRepositories: true, MaxAttempts: 1},
			{ID: "approve-delivery", Name: "Delivery Approval", Type: "approval", MaxAttempts: 1},
		},
		Edges: []domain.WorkflowEdge{
			{ID: "e1", Source: "approve-plan", Target: "approve-delivery", When: "success"},
		},
	}
	if err := st.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	return wf, entry
}

func TestDynamicRepositoriesLifecycleFreezeAndExpand(t *testing.T) {
	e, st := cvEEngine(t)
	e.mu.Lock()
	e.executeRuns = false
	e.mu.Unlock()

	wf, entry := seedDynamicRepoWorkflow(t, e, st)
	entryCtx := domain.RepositoryContext{
		RepositoryID:  entry.ID,
		Provider:      entry.Provider,
		Name:          entry.Name,
		WebURL:        entry.WebURL,
		CloneURL:      entry.CloneURL,
		BaseBranch:    entry.DefaultBranch,
		DefaultBranch: entry.DefaultBranch,
	}
	run, err := e.StartWithRepositoriesContext(wf.ID, "Cross-repo cleanup", []domain.RepositoryContext{entryCtx}, domain.TelemetryContext{
		ProjectID:   "proj-dyn",
		IssueID:     "iss-48",
		IssueNumber: 48,
	})
	if err != nil {
		t.Fatalf("StartWithRepositoriesContext: %v", err)
	}
	if run.RepositoryBindingState() != domain.RepositoryBindingProvisional {
		t.Fatalf("binding state = %q, want provisional", run.RepositoryBindingState())
	}
	if len(run.Repositories) != 1 || !run.Repositories[0].ReadOnly || run.Repositories[0].WorkBranch != "" {
		t.Fatalf("initial repo must be read-only without workBranch: %+v", run.Repositories)
	}
	if run.ExecutionContext.DynamicWorkBranch == "" {
		t.Fatal("DynamicWorkBranch must be allocated at start")
	}

	// Provisional prompt must explain discovery mode rather than exclusive single-repo freeze.
	provisionalPrompt := renderPromptSpec(wf, wf.Nodes[0], "仓库：{{repository}}\n需求：{{input}}", run)
	if !strings.Contains(provisionalPrompt, "调查态") || !strings.Contains(provisionalPrompt, "repository-scope.json") {
		t.Fatalf("unexpected provisional prompt:\n%s", provisionalPrompt)
	}

	// Simulate waiting at approve-plan with an upstream repository-scope artifact.
	run.Status = "waiting"
	run.Nodes["approve-plan"].Status = "waiting_approval"
	run.Nodes["approve-plan"].Attempt = 1
	scopeJSON, _ := json.Marshal(domain.RepositoryScopeArtifact{
		Repositories: []domain.RepositoryScopeEntry{
			{Project: "acme/platform/chat-service", BaseBranch: "feature-130", ReadOnly: false, Reason: "Retire legacy code"},
		},
	})
	appendArtifact(&run, "diagnose-plan", 1, DefaultRepositoryScopeArtifactName, "repository-scope.json", "application/json", scopeJSON)
	if err := st.PutRun(run); err != nil {
		t.Fatal(err)
	}

	// Before freeze, runtime expansion must be rejected.
	if _, _, err := e.ExpandRunRepositories(run.ID, "implement", []domain.RepositoryScopeEntry{
		{Project: "acme/platform/deploy-config", BaseBranch: "feature-130"},
	}); err == nil {
		t.Fatal("expected expand before freeze to fail")
	}

	// Approving approve-plan without explicit payload uses upstream repository-scope artifact,
	// auto-registers same-org chat-service, keeps entry repo read-only, and freezes run.Repositories.
	if err := e.ApproveWithRepositories(run.ID, "approve-plan", "approved", nil); err != nil {
		t.Fatalf("ApproveWithRepositories: %v", err)
	}
	frozen, ok := st.RunState(run.ID)
	if !ok {
		t.Fatal("run missing after approve")
	}
	if frozen.RepositoryBindingState() != domain.RepositoryBindingFrozen {
		t.Fatalf("binding state = %q, want frozen", frozen.RepositoryBindingState())
	}
	if len(frozen.Repositories) != 2 {
		t.Fatalf("expected 2 repos (read-only entry + writable chat-service), got %+v", frozen.Repositories)
	}
	var foundEntry, foundChat bool
	for _, rc := range frozen.Repositories {
		switch {
		case strings.Contains(rc.CloneURL, "arch-hub"):
			foundEntry = true
			if !rc.ReadOnly || rc.WorkBranch != "" {
				t.Fatalf("entry repo should remain read-only: %+v", rc)
			}
		case strings.Contains(rc.CloneURL, "chat-service"):
			foundChat = true
			if rc.ReadOnly || rc.WorkBranch != frozen.ExecutionContext.DynamicWorkBranch {
				t.Fatalf("chat-service should be writable on unified work branch %q: %+v", frozen.ExecutionContext.DynamicWorkBranch, rc)
			}
			if rc.BindingSource != domain.RepositoryBindingSourceApprovalFreeze {
				t.Fatalf("chat-service bindingSource = %q", rc.BindingSource)
			}
			if rc.WorkspaceDir == "" || rc.WorkspaceDir == frozen.Repositories[0].WorkspaceDir {
				t.Fatalf("chat-service workspaceDir collision: %+v", frozen.Repositories)
			}
		}
	}
	if !foundEntry || !foundChat {
		t.Fatalf("missing expected frozen repos: entry=%v chat=%v", foundEntry, foundChat)
	}
	// Verify auto-registered repository exists in CatalogRepo.
	if _, exists := st.Repository("auto-chat-service-feature-130"); !exists {
		t.Fatal("expected auto-registered chat-service repository in catalog")
	}

	// Frozen prompt lists both repositories and the controlled expansion endpoint.
	frozenPrompt := renderPromptSpec(wf, wf.Nodes[1], "仓库：{{repository}}\n需求：{{input}}", frozen)
	if !strings.Contains(frozenPrompt, "已冻结") || !strings.Contains(frozenPrompt, "chat-service") || !strings.Contains(frozenPrompt, "/repositories/expand") {
		t.Fatalf("unexpected frozen prompt:\n%s", frozenPrompt)
	}

	// Runtime expansion appends another same-org repo and records audit metadata.
	expandedRun, added, err := e.ExpandRunRepositories(run.ID, "implement", []domain.RepositoryScopeEntry{
		{Project: "acme/platform/deploy-config", BaseBranch: "feature-130", ReadOnly: false, Reason: "Update Helm values"},
		// Attempt to downgrade already-writable chat-service must be ignored (append-only).
		{Project: "acme/platform/chat-service", BaseBranch: "feature-130", ReadOnly: true},
	})
	if err != nil {
		t.Fatalf("ExpandRunRepositories: %v", err)
	}
	if len(added) != 1 || !strings.Contains(added[0].CloneURL, "deploy-config") {
		t.Fatalf("unexpected added repos: %+v", added)
	}
	if added[0].BindingSource != domain.RepositoryBindingSourceRuntimeExpanded || added[0].AddedByNodeID != "implement" {
		t.Fatalf("unexpected audit metadata: %+v", added[0])
	}
	if len(expandedRun.RuntimeExpandedRepositories()) != 1 {
		t.Fatalf("expected 1 runtime expanded repo, got %+v", expandedRun.RuntimeExpandedRepositories())
	}
	for _, rc := range expandedRun.Repositories {
		if strings.Contains(rc.CloneURL, "chat-service") && rc.ReadOnly {
			t.Fatal("append-only expand must never downgrade a writable repo to read-only")
		}
	}
}

func TestDynamicRepositoriesRejectsForeignOriginAndEmbeddedCredentials(t *testing.T) {
	e, st := cvEEngine(t)
	e.mu.Lock()
	e.executeRuns = false
	e.mu.Unlock()

	wf, entry := seedDynamicRepoWorkflow(t, e, st)
	entryCtx := domain.RepositoryContext{
		RepositoryID:  entry.ID,
		Provider:      entry.Provider,
		Name:          entry.Name,
		WebURL:        entry.WebURL,
		CloneURL:      entry.CloneURL,
		BaseBranch:    entry.DefaultBranch,
		DefaultBranch: entry.DefaultBranch,
	}
	run, err := e.StartWithRepositoriesContext(wf.ID, "Security check", []domain.RepositoryContext{entryCtx}, domain.TelemetryContext{ProjectID: "proj-dyn"})
	if err != nil {
		t.Fatal(err)
	}
	run.Status = "waiting"
	run.Nodes["approve-plan"].Status = "waiting_approval"
	run.Nodes["approve-plan"].Attempt = 1
	if err := st.PutRun(run); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		entry domain.RepositoryScopeEntry
		kind  apperr.Kind
	}{
		{
			name:  "foreign host",
			entry: domain.RepositoryScopeEntry{CloneURL: "https://evil.example.org/acme/platform/chat.git", BaseBranch: "main"},
			kind:  apperr.Forbidden,
		},
		{
			name:  "foreign org on same host",
			entry: domain.RepositoryScopeEntry{CloneURL: "https://git.example.com/other-org/chat.git", BaseBranch: "main"},
			kind:  apperr.Forbidden,
		},
		{
			name:  "embedded credentials",
			entry: domain.RepositoryScopeEntry{CloneURL: "https://user:secret@git.example.com/acme/platform/chat.git", BaseBranch: "main"},
			kind:  apperr.Invalid,
		},
		{
			name:  "invalid branch",
			entry: domain.RepositoryScopeEntry{Project: "acme/platform/chat", BaseBranch: "../bad"},
			kind:  apperr.Invalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.ApproveWithRepositories(run.ID, "approve-plan", "", []domain.RepositoryScopeEntry{tc.entry})
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			ae, ok := apperr.As(err)
			if !ok || ae.Kind != tc.kind {
				t.Fatalf("err = %v (apperr=%+v), want kind %v", err, ae, tc.kind)
			}
		})
	}
}
