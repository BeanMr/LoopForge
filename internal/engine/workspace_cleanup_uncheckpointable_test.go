package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newRunnerUncheckpointableFixture(t *testing.T, id, status string, idleAge time.Duration, exportResp domain.RunnerWorkspaceResponse) (*Engine, *repo.Store, domain.Run, string) {
	t.Helper()
	e, s := newRecoveryEngine(t)
	runner := domain.Runner{ID: "runner-409", OwnerUserID: 1, Status: domain.RunnerStatusOnline}
	if err := s.PutRunner(runner); err != nil {
		t.Fatal(err)
	}
	ec := domain.TelemetryContext{
		ProjectID:         "hipilot",
		ExecutionMode:     domain.ExecutionModeRunner,
		ExecutionRunnerID: runner.ID,
	}
	run := domain.Run{
		ID:               id,
		WorkflowID:       "hipilot-defect-delivery-v1",
		Status:           status,
		AdmissionState:   "held",
		ExecutionContext: ec,
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run = setSOPIdleTime(t, s, run, now.Add(-idleAge))

	root := filepath.Join(t.TempDir(), "runner-workspace")
	writeSOPIdleFile(t, root)
	e.WorkspaceCheckpointTransport = func(_ context.Context, _ domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		switch req.Operation {
		case domain.RunnerWorkspaceOperationCheckpointStatus:
			return domain.RunnerWorkspaceResponse{Status: 200}, nil
		case domain.RunnerWorkspaceOperationCheckpointExport:
			return exportResp, nil
		default:
			return domain.RunnerWorkspaceResponse{Status: 200}, nil
		}
	}
	return e, s, run, root
}

func TestUncheckpointableCancelledSOPQueuesRunnerCleanupAndReleasesSlot(t *testing.T) {
	t.Parallel()
	e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-cancel-409", "cancelled", 2*time.Minute, domain.RunnerWorkspaceResponse{
		Status: 409,
		Error:  "workspace checkpoint exceeds size limit; keep original workspace",
	})
	now := time.Now().UTC()
	e.cleanupWorkspace(run, now)

	got, ok := s.RunState(run.ID)
	if !ok || got.WorkspaceCleanedAt.IsZero() {
		t.Fatalf("cancelled oversized run was not marked cleaned: %+v", got)
	}
	if got.AdmissionState != "released" {
		t.Fatalf("cancelled oversized run kept admission slot: %q", got.AdmissionState)
	}
	task, exists := s.RunnerTask("rt-cleanup-" + run.ID)
	if !exists || task.Action != domain.RunnerTaskActionCleanupRun || task.Status != domain.RunnerTaskQueued {
		t.Fatalf("runner cleanup_run was not queued: exists=%v task=%+v", exists, task)
	}
	meta, ok := s.WorkspaceCheckpoint(run.ID)
	if !ok || meta.Error == "" || meta.SaveRetryAt != nil || meta.SaveFailures != 0 || meta.LeaseToken != "" {
		t.Fatalf("unexpected checkpoint state after skip: %+v", meta)
	}

	// Idempotent reconciliation must not reset or fail once cleaned.
	e.reconcileTerminalWorkspaceCleanup()
	got2, _ := s.RunState(run.ID)
	if got2.WorkspaceCleanedAt.IsZero() || got2.AdmissionState != "released" {
		t.Fatalf("subsequent sweep regressed cleaned state: %+v", got2)
	}
}

func TestUncheckpointableFailedSOPSkipsAfterIdleTimeoutButRetriesTransientErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id          string
		name        string
		resp        domain.RunnerWorkspaceResponse
		expectClean bool
	}{
		{
			id:          "run-failed-expanded",
			name:        "expanded size limit",
			resp:        domain.RunnerWorkspaceResponse{Status: 409, Error: "workspace checkpoint exceeds expanded size limit"},
			expectClean: true,
		},
		{
			id:          "run-failed-files",
			name:        "file count limit",
			resp:        domain.RunnerWorkspaceResponse{Status: 409, Error: "workspace checkpoint exceeds file count limit"},
			expectClean: true,
		},
		{
			id:          "run-failed-worktree",
			name:        "external worktree",
			resp:        domain.RunnerWorkspaceResponse{Status: 409, Error: "external Git worktree metadata cannot be checkpointed: repo/.git"},
			expectClean: true,
		},
		{
			id:          "run-failed-500",
			name:        "transient 500 preserves workspace",
			resp:        domain.RunnerWorkspaceResponse{Status: 500, Error: "temporary io failure"},
			expectClean: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s, run, _ := newRunnerUncheckpointableFixture(t, tc.id, "failed", 30*time.Minute, tc.resp)
			now := time.Now().UTC()

			// Before idle timeout: must never reclaim.
			e.cleanupWorkspace(run, now)
			got, _ := s.RunState(run.ID)
			if !got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "held" {
				t.Fatalf("reclaimed failed run before idle timeout: %+v", got)
			}

			// Past idle timeout: permanent 409 cleans & releases, transient error backs off.
			e.cleanupWorkspace(run, now.Add(time.Hour))
			got, _ = s.RunState(run.ID)
			task, exists := s.RunnerTask("rt-cleanup-" + run.ID)
			if tc.expectClean {
				if got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "released" {
					t.Fatalf("expected failed uncheckpointable run to reclaim after idle timeout: cleaned=%v admission=%q", got.WorkspaceCleanedAt, got.AdmissionState)
				}
				if !exists || task.Action != domain.RunnerTaskActionCleanupRun {
					t.Fatalf("runner cleanup task missing: exists=%v task=%+v", exists, task)
				}
			} else {
				if !got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "held" || exists {
					t.Fatalf("transient failure must preserve workspace and slot: cleaned=%v admission=%q task=%+v", got.WorkspaceCleanedAt, got.AdmissionState, task)
				}
				meta, _ := s.WorkspaceCheckpoint(run.ID)
				if meta.SaveRetryAt == nil || meta.SaveFailures == 0 {
					t.Fatalf("transient failure did not schedule backoff: %+v", meta)
				}
			}
		})
	}
}

func TestUncheckpointableSucceededSOPPoliciesAndBackoffRecovery(t *testing.T) {
	t.Parallel()

	t.Run("oversized succeeded cleans immediately", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-succ-size", "succeeded", time.Minute, domain.RunnerWorkspaceResponse{
			Status: 409,
			Error:  "workspace checkpoint exceeds size limit; keep original workspace",
		})
		e.cleanupWorkspace(run, time.Now().UTC())
		got, _ := s.RunState(run.ID)
		task, exists := s.RunnerTask("rt-cleanup-" + run.ID)
		if got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "released" || !exists || task.Action != domain.RunnerTaskActionCleanupRun {
			t.Fatalf("oversized succeeded run did not clean: cleaned=%v admission=%q task=%+v", got.WorkspaceCleanedAt, got.AdmissionState, task)
		}
	})

	t.Run("external worktree honors grace window then bypasses stuck backoff", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-succ-wt", "succeeded", time.Minute, domain.RunnerWorkspaceResponse{
			Status: 409,
			Error:  "external Git worktree metadata cannot be checkpointed: carbon/.git",
		})
		now := time.Now().UTC()
		// First failure preserves workspace and enters backoff.
		e.cleanupWorkspace(run, now)
		got, _ := s.RunState(run.ID)
		meta, _ := s.WorkspaceCheckpoint(run.ID)
		if !got.WorkspaceCleanedAt.IsZero() || meta.SaveFailures != 1 || meta.SaveRetryAt == nil {
			t.Fatalf("expected initial grace backoff on external worktree: cleaned=%v meta=%+v", got.WorkspaceCleanedAt, meta)
		}

		// Simulate an existing run stuck at max retries with a future SaveRetryAt.
		future := now.Add(6 * time.Hour)
		if err := s.DB.Model(&repo.WorkspaceCheckpoint{}).Where("run_id = ?", run.ID).Updates(map[string]any{
			"save_failures": 12,
			"save_retry_at": future,
		}).Error; err != nil {
			t.Fatal(err)
		}
		e.cleanupWorkspace(run, now.Add(time.Minute))
		got, _ = s.RunState(run.ID)
		task, exists := s.RunnerTask("rt-cleanup-" + run.ID)
		if got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "released" || !exists || task.Action != domain.RunnerTaskActionCleanupRun {
			t.Fatalf("stuck succeeded external worktree run was not recovered: cleaned=%v admission=%q task=%+v", got.WorkspaceCleanedAt, got.AdmissionState, task)
		}
	})
}

func TestUncheckpointableGuardsPreserveWaitingWorkspaceFollowUpAndHold(t *testing.T) {
	t.Parallel()
	oversized := domain.RunnerWorkspaceResponse{
		Status: 409,
		Error:  "workspace checkpoint exceeds size limit; keep original workspace",
	}

	t.Run("waiting SOP run is never skipped", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-waiting-409", "waiting", 3*time.Hour, oversized)
		e.cleanupWorkspace(run, time.Now().UTC())
		got, _ := s.RunState(run.ID)
		if !got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "held" {
			t.Fatalf("waiting run must not skip checkpoint cleanup: %+v", got)
		}
	})

	t.Run("conversation workspace is never skipped", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-conv-409", "succeeded", 3*time.Hour, oversized)
		run.Kind = domain.RunKindWorkspace
		if err := s.PutRun(run); err != nil {
			t.Fatal(err)
		}
		e.cleanupWorkspace(run, time.Now().UTC())
		got, _ := s.RunState(run.ID)
		if !got.WorkspaceCleanedAt.IsZero() {
			t.Fatalf("conversation workspace must not skip checkpoint cleanup: %+v", got)
		}
	})

	t.Run("follow-up workspace is never skipped", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-followup-409", "succeeded", 3*time.Hour, oversized)
		now := time.Now().UTC()
		tok, err := s.BeginWorkspaceUse(run.ID, now.Add(-2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.MarkWorkspaceFollowUp(run.ID, tok, now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishWorkspaceUse(run.ID, tok, now.Add(-2*time.Hour), nil, ""); err != nil {
			t.Fatal(err)
		}
		e.cleanupWorkspace(run, now)
		got, _ := s.RunState(run.ID)
		if !got.WorkspaceCleanedAt.IsZero() {
			t.Fatalf("follow-up workspace must not skip checkpoint cleanup: %+v", got)
		}
	})

	t.Run("preview cleanup hold is respected", func(t *testing.T) {
		t.Parallel()
		e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-hold-409", "succeeded", 3*time.Hour, oversized)
		now := time.Now().UTC()
		if err := s.SetRunWorkspaceCleanupHold(run.ID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		run, _ = s.RunState(run.ID)
		e.cleanupWorkspace(run, now)
		got, _ := s.RunState(run.ID)
		if !got.WorkspaceCleanedAt.IsZero() {
			t.Fatalf("preview cleanup hold was bypassed on 409: %+v", got)
		}
		if _, err := os.Stat(e.RunWorkspace(run.ID)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	})
}

func TestMissingRunnerRootReclaimsTerminalCancelledAndSucceededSOP(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"cancelled", "succeeded"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			e, s, run, _ := newRunnerUncheckpointableFixture(t, "run-missing-root-"+status, status, 2*time.Minute, domain.RunnerWorkspaceResponse{})
			e.WorkspaceCheckpointTransport = func(_ context.Context, _ domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
				switch req.Operation {
				case domain.RunnerWorkspaceOperationCheckpointExport, domain.RunnerWorkspaceOperationCheckpointStatus:
					return domain.RunnerWorkspaceResponse{Status: 404, Code: domain.WorkspaceErrorMissing, Error: "lstat workspace: no such file or directory"}, nil
				default:
					return domain.RunnerWorkspaceResponse{Status: 200}, nil
				}
			}
			e.cleanupWorkspace(run, time.Now().UTC())
			got, _ := s.RunState(run.ID)
			task, exists := s.RunnerTask("rt-cleanup-" + run.ID)
			if got.WorkspaceCleanedAt.IsZero() || got.AdmissionState != "released" || !exists || task.Action != domain.RunnerTaskActionCleanupRun {
				t.Fatalf("%s missing-root run did not reclaim: cleaned=%v admission=%q task=%+v", status, got.WorkspaceCleanedAt, got.AdmissionState, task)
			}
		})
	}
}
