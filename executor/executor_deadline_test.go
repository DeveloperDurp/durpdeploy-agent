//go:build linux

package executor

import (
	"context"
	"testing"
	"time"
)

func TestExecutor_KillsCapturedProcessGroup_when_attempt_cancelled(
	t *testing.T,
) {
	// Given
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	executor := newExecutorForTest(t)
	executor.hostSupervisor = "" // Exercise the embedding fallback without re-exec.
	graceStarted := make(chan struct{})
	releaseGrace := make(chan struct{})
	killCalled := make(chan int, 1)
	var tracked int
	executor.deadlineGrace = func() {
		close(graceStarted)
		select {
		case <-releaseGrace:
		case <-t.Context().Done():
		}
	}
	executor.killGroup = func(pgid int) { killCalled <- pgid }
	job := NewJob(JobConfig{Name: "cancel", ScriptBody: "exec sleep 30"})
	executeDone := make(chan error, 1)
	go func() {
		executeDone <- executor.Execute(ctx, job, NewCallbacks(CallbacksConfig{
			TrackProcessGroup: func(pgid int) {
				tracked = pgid
				cancel()
			},
		}))
	}()

	// When
	select {
	case <-graceStarted:
		close(releaseGrace)
	case err := <-executeDone:
		t.Fatalf("execution returned before deadline cleanup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("deadline cleanup did not start")
	}

	// Then
	select {
	case err := <-executeDone:
		if err == nil {
			t.Fatal("execute succeeded after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution did not finish after deadline cleanup")
	}
	select {
	case pgid := <-killCalled:
		if tracked <= 0 || pgid != tracked {
			t.Fatalf("killed process group = %d, tracked = %d", pgid, tracked)
		}
	default:
		t.Fatal("deadline cleanup did not kill the captured process group")
	}
}
