package engine

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestResolveRunnerResumeSessionIDPrefersEngineOption(t *testing.T) {
	t.Parallel()
	run := domain.Run{Nodes: map[string]*domain.NodeRun{
		"review": {NodeID: "review", ResumeSessionID: "node-session", SessionID: "observed-session"},
	}}
	// The missing-submit recovery path puts the just-observed SessionID into
	// options while nr.ResumeSessionID may already be cleared by telemetry.
	got := resolveRunnerResumeSessionID(run, "review", runtime.InvocationOptions{ResumeSessionID: "recovery-session"})
	if got != "recovery-session" {
		t.Fatalf("engine option must win, got %q", got)
	}
	// Without an option, the durable node field is the fallback.
	got = resolveRunnerResumeSessionID(run, "review", runtime.InvocationOptions{})
	if got != "node-session" {
		t.Fatalf("node field fallback, got %q", got)
	}
	// Unknown node and no option → empty (fresh session).
	got = resolveRunnerResumeSessionID(run, "missing", runtime.InvocationOptions{})
	if got != "" {
		t.Fatalf("expected empty resume id, got %q", got)
	}
	// Blank option must not shadow a usable node field.
	got = resolveRunnerResumeSessionID(run, "review", runtime.InvocationOptions{ResumeSessionID: "   "})
	if got != "node-session" {
		t.Fatalf("blank option should fall through to node field, got %q", got)
	}
}

func TestGateCommandInvocationCarriesResponsibleCredentialReference(t *testing.T) {
	t.Parallel()
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.PutUser(domain.User{ID: 3, LoginName: "private", GitToken: "tok_gate"}); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{
		ID: "run-gate",
		ExecutionContext: domain.TelemetryContext{
			ProjectID:         "skillhub",
			ResponsibleUserID: 3,
		},
		Repositories: []domain.RepositoryContext{{
			RepositoryID: "skillhub",
			Name:         "skillhub",
			CloneURL:     "https://git.example.com/example/team-project.git",
			BaseBranch:   "agentflow/integration",
			WorkBranch:   "feature/fix-issue-67",
			WorkspaceDir: "skillhub",
		}},
	}
	invocation := (&Engine{repo: s}).gateCommandInvocation(run, "fix")
	if invocation == nil || len(invocation.Repositories) != 1 {
		t.Fatalf("invocation = %+v", invocation)
	}
	got := invocation.Repositories[0]
	if got.GitToken != "" || got.Dir != "skillhub" || got.WorkBranch != "feature/fix-issue-67" {
		t.Fatalf("repository = %+v", got)
	}
	if invocation.GitUserName != "private" || invocation.GitUserEmail != "private@users.noreply.loopforge.invalid" {
		t.Fatalf("git identity = %q <%s>", invocation.GitUserName, invocation.GitUserEmail)
	}
}

func TestBindRunnerRepositoriesUsesConfiguredMainBranchWhenBaseIsEmpty(t *testing.T) {
	t.Parallel()
	repository := domain.RepositoryContext{RepositoryID: "repo", Name: "Service", CloneURL: "https://example.test/service.git", DefaultBranch: "release/configured-main", WorkBranch: "feature/work", RequireExistingWorkBranch: true}
	for _, run := range []domain.Run{
		{Repository: repository},
		{Repositories: []domain.RepositoryContext{repository}},
	} {
		invocation := &domain.RunnerInvocation{}
		bindRunnerRepositories(invocation, run, "", "")
		if len(invocation.Repositories) != 1 || invocation.Repositories[0].Ref != repository.DefaultBranch {
			t.Fatalf("runner must receive the configured main branch: %+v", invocation)
		}
		if invocation.Repository != nil && invocation.Repository.Ref != repository.DefaultBranch {
			t.Fatalf("legacy runner binding lost the configured main branch: %+v", invocation.Repository)
		}
		if !invocation.Repositories[0].RequireExistingWorkBranch || (invocation.Repository != nil && !invocation.Repository.RequireExistingWorkBranch) {
			t.Fatal("runner invocation lost the existing-branch requirement")
		}
	}
}

func TestBindRunnerRepositoriesCarriesShallowCloneDecision(t *testing.T) {
	for _, tt := range []struct {
		name, branch                         string
		readOnly, alignOnly, requireExisting bool
		shallow                              bool
	}{
		{name: "new work branch", branch: "feature/work", shallow: true},
		{name: "base", branch: "release"},
		{name: "configured default", branch: "trunk"},
		{name: "integration", branch: "integration"},
		{name: "main", branch: "main"},
		{name: "master", branch: "master"},
		{name: "no work branch"},
		{name: "read only", branch: "feature/work", readOnly: true},
		{name: "align only", branch: "feature/work", alignOnly: true},
		{name: "existing work branch", branch: "feature/work", requireExisting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repository := domain.RepositoryContext{
				RepositoryID: "repo", CloneURL: "https://example.test/service.git",
				BaseBranch: "release", DefaultBranch: "trunk", IntegrateBranch: "integration",
				WorkBranch: tt.branch, ReadOnly: tt.readOnly, AlignOnly: tt.alignOnly,
				RequireExistingWorkBranch: tt.requireExisting,
			}
			invocation := &domain.RunnerInvocation{}
			bindRunnerRepositories(invocation, domain.Run{Repository: repository}, "", "")
			if len(invocation.Repositories) != 1 || invocation.Repositories[0].ShallowClone != tt.shallow {
				t.Fatalf("runner repository should use shallow = %t: %+v", tt.shallow, invocation.Repositories)
			}
			if invocation.Repository == nil || invocation.Repository.ShallowClone != tt.shallow {
				t.Fatalf("legacy binding should use shallow = %t: %+v", tt.shallow, invocation.Repository)
			}
		})
	}
}

func TestDispatchRunnerTaskReattachesActiveNodeTaskOnRecovery(t *testing.T) {
	e, _ := cvEEngine(t)
	runner := cvERunner(t, e, "reattach-runner", domain.RunnerStatusOnline, "codex")
	run := cvERunnerRun("run-reattach", runner.ID)
	run.Nodes = map[string]*domain.NodeRun{
		"reconcile": {NodeID: "reconcile", Attempt: 2, SessionID: "codex-sess-1", ResumeSessionID: "codex-sess-1"},
	}
	node := domain.WorkflowNode{ID: "reconcile", Type: "agent"}
	oldGatePath := gateResultPath("reconcile", 1)
	newGatePath := gateResultPath("reconcile", 2)
	leaseUntil := time.Now().UTC().Add(time.Minute)
	existing := domain.RunnerTask{
		ID:         "rt-existing-reconcile",
		RunnerID:   runner.ID,
		Provider:   "codex",
		Prompt:     "original full prompt before restart",
		Workspace:  "workspace",
		Status:     domain.RunnerTaskRunning,
		LeaseOwner: runner.ID,
		LeaseUntil: &leaseUntil,
		RunID:      run.ID,
		NodeID:     node.ID,
		Invocation: &domain.RunnerInvocation{
			RunID:          run.ID,
			NodeID:         node.ID,
			Executor:       domain.ExecutorDefinition{ID: "codex", Kind: "codex", Model: "gpt-5.4"},
			GateResultPath: oldGatePath,
		},
	}
	if err := e.repo.PutRunnerTask(existing); err != nil {
		t.Fatal(err)
	}
	reported := newReportedOutputs(nil)
	sb := &runEnvironment{reported: map[string]*reportedOutputs{node.ID: reported}}
	var events []string
	sink := func(ev domain.TelemetryEvent) { events = append(events, ev.Name) }

	go func() {
		time.Sleep(25 * time.Millisecond)
		outputs := &domain.RunnerTaskOutputs{
			Files:            map[string]string{oldGatePath: `{"decision":"pass","reason":"reattached ok"}`},
			FreshOutputFiles: []string{oldGatePath},
		}
		if err := e.repo.CompleteRunnerTask(existing.ID, runner.ID, domain.RunnerTaskSuccess, nil, "recovered result", "", nil, outputs, time.Now().UTC()); err != nil {
			t.Errorf("complete existing task: %v", err)
		}
		e.NotifyRunnerTaskChanged(existing.ID)
	}()

	got, err := e.dispatchRunnerTask(
		context.Background(), runner.ID, run, node, sb, "workspace",
		domain.ExecutorDefinition{ID: "codex", Kind: "codex", Model: "gpt-5.4"},
		domain.AgentDefinition{ID: "role"}, domain.AgentAssetBundle{},
		"请从刚才中断的位置继续执行。", "reconcile-2-1",
		runtime.InvocationOptions{ResumeSessionID: "codex-sess-1", GateResultPath: newGatePath},
		sink,
	)
	if err != nil {
		t.Fatalf("dispatchRunnerTask reattach failed: %v", err)
	}
	if got != "recovered result" {
		t.Fatalf("result = %q, want recovered result", got)
	}
	tasks := e.repo.RunnerTasks()
	if len(tasks) != 1 || tasks[0].ID != existing.ID {
		t.Fatalf("expected reattach without creating duplicate task, got %d tasks", len(tasks))
	}
	if !strings.Contains(strings.Join(events, ","), "runner.reattach") {
		t.Fatalf("expected runner.reattach event, got %v", events)
	}
	gate, err := readGateResultFrom(reported, newGatePath)
	if err != nil || gate == nil || gate.Decision != "pass" {
		t.Fatalf("reattached gate result not aliased to attempt-2 path: gate=%+v err=%v", gate, err)
	}
}

func TestDispatchRunnerTaskCancelsAndWaitsIncompatibleActiveTask(t *testing.T) {
	prevPoll := activeRunnerTaskPollInterval
	prevWait := activeRunnerTaskSettleWait
	activeRunnerTaskPollInterval = 10 * time.Millisecond
	activeRunnerTaskSettleWait = 2 * time.Second
	t.Cleanup(func() {
		activeRunnerTaskPollInterval = prevPoll
		activeRunnerTaskSettleWait = prevWait
	})

	e, _ := cvEEngine(t)
	runner := cvERunner(t, e, "cancel-wait-runner", domain.RunnerStatusOnline, "codex")
	run := cvERunnerRun("run-cancel-wait", runner.ID)
	node := domain.WorkflowNode{ID: "implement", Type: "agent"}
	leaseUntil := time.Now().UTC().Add(time.Minute)
	stale := domain.RunnerTask{
		ID:           "rt-stale-implement",
		RunnerID:     runner.ID,
		Provider:     "codex",
		Prompt:       "old prompt before SOP refresh",
		Workspace:    "workspace",
		Status:       domain.RunnerTaskRunning,
		DesiredState: domain.RunnerTaskDesiredCancel,
		LeaseOwner:   runner.ID,
		LeaseUntil:   &leaseUntil,
		RunID:        run.ID,
		NodeID:       node.ID,
		Invocation: &domain.RunnerInvocation{
			RunID:    run.ID,
			NodeID:   node.ID,
			Executor: domain.ExecutorDefinition{ID: "codex", Kind: "codex"},
		},
	}
	if err := e.repo.PutRunnerTask(stale); err != nil {
		t.Fatal(err)
	}
	var staleSettled atomic.Bool
	e.SetRunnerControlNotify(func(rID, taskID, desired string) {
		if taskID != stale.ID {
			return
		}
		go func() {
			time.Sleep(40 * time.Millisecond)
			staleSettled.Store(true)
			_ = e.repo.CompleteRunnerTask(stale.ID, runner.ID, domain.RunnerTaskCanceled, nil, "", "canceled", nil, nil, time.Now().UTC())
			e.NotifyRunnerTaskChanged(stale.ID)
		}()
	})
	var newTaskSawStaleSettled atomic.Bool
	e.SetRunnerDispatchNotify(func(provider string) {
		newTaskSawStaleSettled.Store(staleSettled.Load())
		go func() {
			for _, task := range e.repo.RunnerTasks() {
				if task.ID != stale.ID && task.Status == domain.RunnerTaskQueued {
					claimed, ok, err := e.repo.ClaimRunnerTask(runner.ID, []string{"codex"}, time.Now().UTC(), time.Minute)
					if err == nil && ok && claimed.ID == task.ID {
						_ = e.repo.CompleteRunnerTask(claimed.ID, runner.ID, domain.RunnerTaskSuccess, nil, "fresh result", "", nil, nil, time.Now().UTC())
						e.NotifyRunnerTaskChanged(claimed.ID)
					}
				}
			}
		}()
	})

	sb := &runEnvironment{reported: map[string]*reportedOutputs{node.ID: newReportedOutputs(nil)}}
	got, err := e.dispatchRunnerTask(
		context.Background(), runner.ID, run, node, sb, "workspace",
		domain.ExecutorDefinition{ID: "codex", Kind: "codex"},
		domain.AgentDefinition{ID: "role"}, domain.AgentAssetBundle{},
		"new prompt after refresh", "implement-2-1",
		runtime.InvocationOptions{}, nil,
	)
	if err != nil {
		t.Fatalf("dispatchRunnerTask failed: %v", err)
	}
	if got != "fresh result" {
		t.Fatalf("result = %q, want fresh result", got)
	}
	if !newTaskSawStaleSettled.Load() {
		t.Fatal("new task was dispatched before stale task reached terminal state")
	}
}

func TestDispatchRunnerTaskBacksOffOnActiveWriterConflict(t *testing.T) {
	prevBackoffs := activeWriterRetryBackoffs
	activeWriterRetryBackoffs = []time.Duration{15 * time.Millisecond, 20 * time.Millisecond}
	t.Cleanup(func() { activeWriterRetryBackoffs = prevBackoffs })

	e, _ := cvEEngine(t)
	runner := cvERunner(t, e, "backoff-runner", domain.RunnerStatusOnline, "codex")
	run := cvERunnerRun("run-backoff", runner.ID)
	node := domain.WorkflowNode{ID: "reconcile", Type: "agent"}
	var dispatches atomic.Int32
	e.SetRunnerDispatchNotify(func(provider string) {
		go func() {
			claimed, ok, err := e.repo.ClaimRunnerTask(runner.ID, []string{"codex"}, time.Now().UTC(), time.Minute)
			if err != nil || !ok {
				return
			}
			n := dispatches.Add(1)
			if n == 1 {
				_ = e.repo.CompleteRunnerTask(claimed.ID, runner.ID, domain.RunnerTaskFailed, nil, "", "codex resume failed: thread already has an active writer", nil, nil, time.Now().UTC())
			} else {
				_ = e.repo.CompleteRunnerTask(claimed.ID, runner.ID, domain.RunnerTaskSuccess, nil, "succeeded after writer backoff", "", nil, nil, time.Now().UTC())
			}
			e.NotifyRunnerTaskChanged(claimed.ID)
		}()
	})

	var events []string
	start := time.Now()
	got, err := e.dispatchRunnerTask(
		context.Background(), runner.ID, run, node, &runEnvironment{reported: map[string]*reportedOutputs{node.ID: newReportedOutputs(nil)}}, "workspace",
		domain.ExecutorDefinition{ID: "codex", Kind: "codex"},
		domain.AgentDefinition{ID: "role"}, domain.AgentAssetBundle{},
		"resume prompt", "reconcile-1-1",
		runtime.InvocationOptions{ResumeSessionID: "codex-sess-2"},
		func(ev domain.TelemetryEvent) { events = append(events, ev.Name) },
	)
	if err != nil {
		t.Fatalf("dispatchRunnerTask backoff failed: %v", err)
	}
	if got != "succeeded after writer backoff" {
		t.Fatalf("result = %q, want succeeded after writer backoff", got)
	}
	if dispatches.Load() != 2 {
		t.Fatalf("dispatches = %d, want 2", dispatches.Load())
	}
	if time.Since(start) < 15*time.Millisecond {
		t.Fatalf("expected backoff delay >= 15ms, elapsed=%v", time.Since(start))
	}
	if !strings.Contains(strings.Join(events, ","), "runner.writer_backoff") {
		t.Fatalf("expected runner.writer_backoff event, got %v", events)
	}
}
