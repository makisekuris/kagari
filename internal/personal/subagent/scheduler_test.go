package subagent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReverseOrderedDAGBlocksToFixedPoint(t *testing.T) {
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		if invocation.Job.Key == "root" {
			return Outcome{ModelCalls: 1}, errors.New("source failed")
		}
		return Outcome{Summary: "ok", Body: "ok"}, nil
	})
	manager := newTestManager(t, runner, testDefinition("general", "general", "model-a"))
	session := newTestSession(t, manager, 1, SessionConfig{})

	leaf := testJob("leaf")
	leaf.DependsOn = []string{"middle"}
	middle := testJob("middle")
	middle.DependsOn = []string{"root"}
	root := testJob("root")
	batchID := mustDelegate(t, session, leaf, middle, root)
	result := waitBatch(t, session, batchID)
	assertEq(t, snapshotJob(t, result.Snapshot, "root").State, JobFailed)
	assertEq(t, snapshotJob(t, result.Snapshot, "middle").State, JobBlocked)
	assertEq(t, snapshotJob(t, result.Snapshot, "leaf").State, JobBlocked)

	_, err := session.Review(context.Background(), batchID, []ReviewDecision{
		reviewAction("leaf", ReviewDiscard),
		reviewAction("middle", ReviewDiscard),
		reviewAction("root", ReviewDiscard),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
}

func TestWaitingSlotDoesNotSatisfyDAGDependency(t *testing.T) {
	runner := newGatedRunner("occupier", "prerequisite", "dependent")
	manager, err := NewManager(ManagerConfig{
		Definitions:        []Definition{testDefinition("general", "general", "model-a")},
		Runner:             runner,
		ProcessConcurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := newTestSession(t, manager, 1, SessionConfig{})
	second := newTestSession(t, manager, 2, SessionConfig{})
	occupierBatch := mustDelegate(t, first, testJob("occupier"))
	_ = awaitInvocation(t, runner.started)

	dependent := testJob("dependent")
	dependent.DependsOn = []string{"prerequisite"}
	prerequisite := testJob("prerequisite")
	batchID := mustDelegate(t, second, dependent, prerequisite)
	awaitCondition(t, func() bool {
		archive := second.Archive()
		if len(archive.Batches) == 0 {
			return false
		}
		return archiveJob(t, archive, batchID, "prerequisite").State == JobWaitingSlot
	}, "prerequisite did not wait for the shared process slot")
	assertEq(t, archiveJob(t, second.Archive(), batchID, "dependent").State, JobQueued)

	runner.release("occupier")
	_ = waitBatch(t, first, occupierBatch)
	assertEq(t, awaitInvocation(t, runner.started).Job.Key, "prerequisite")
	runner.release("prerequisite")
	assertEq(t, awaitInvocation(t, runner.started).Job.Key, "dependent")
	runner.release("dependent")
	result := waitBatch(t, second, batchID)
	assertEq(t, result.Snapshot.Status, BatchCompleted)
}

func TestNeedsInputBlocksOnlyItsDataBranch(t *testing.T) {
	started := make(chan string, 3)
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		started <- invocation.Job.Key
		if invocation.Job.Key == "transcript" {
			return Outcome{Summary: "partial", Body: "partial transcript", Gaps: []string{"line 8 is unreadable"}, NeedsInput: true, ModelCalls: 2}, nil
		}
		return Outcome{Summary: "done", Body: invocation.Job.Key + " result", ModelCalls: 1}, nil
	})
	manager := newTestManager(t, runner, testDefinition("general", "general", "model-a"))
	session := newTestSession(t, manager, 1, SessionConfig{})

	dependent := testJob("compare")
	dependent.Inputs = []Input{{Kind: InputResult, ID: "transcript"}}
	unrelated := testJob("other-branch")
	batchID := mustDelegate(t, session, dependent, testJob("transcript"), unrelated)
	result := waitBatch(t, session, batchID)
	assertEq(t, snapshotJob(t, result.Snapshot, "transcript").State, JobNeedsInput)
	assertEq(t, snapshotJob(t, result.Snapshot, "compare").State, JobBlocked)
	assertEq(t, snapshotJob(t, result.Snapshot, "other-branch").State, JobSucceeded)

	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		seen[awaitString(t, started)] = true
	}
	if seen["compare"] {
		t.Fatal("data dependent job started from a needs_input result")
	}
	if !seen["transcript"] || !seen["other-branch"] {
		t.Fatalf("independent jobs did not run: %v", seen)
	}

	_, err := session.Review(context.Background(), batchID, []ReviewDecision{
		reviewAction("transcript", ReviewDiscard),
		reviewAction("compare", ReviewDiscard),
		reviewAction("other-branch", ReviewAccept),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessAndRunConcurrencyCapsAndCloseJoin(t *testing.T) {
	keys := []string{"run-1-a", "run-1-b", "run-2-a", "run-2-b", "run-3-a", "run-3-b"}
	runner := newGatedRunner(keys...)
	manager := newTestManager(t, runner, testDefinition("general", "general", "model-a"))
	sessions := []*Session{
		newTestSession(t, manager, 1, SessionConfig{}),
		newTestSession(t, manager, 2, SessionConfig{}),
		newTestSession(t, manager, 3, SessionConfig{}),
	}
	batchIDs := make([]string, len(sessions))
	for i, session := range sessions {
		batchIDs[i] = mustDelegate(t, session,
			testJob(uniqueKey(int64(i+1), "a")),
			testJob(uniqueKey(int64(i+1), "b")),
		)
	}

	firstFour := make([]Invocation, 4)
	for i := range firstFour {
		firstFour[i] = awaitInvocation(t, runner.started)
	}
	select {
	case invocation := <-runner.started:
		t.Fatalf("fifth process call started before a slot opened: %s", invocation.Job.Key)
	case <-time.After(30 * time.Millisecond):
	}
	assertEq(t, runner.MaxActive(), int32(4))

	runner.release(firstFour[0].Job.Key)
	fifth := awaitInvocation(t, runner.started)
	for _, invocation := range firstFour[1:] {
		runner.release(invocation.Job.Key)
	}
	runner.release(fifth.Job.Key)
	sixth := awaitInvocation(t, runner.started)
	runner.release(sixth.Job.Key)

	for i, session := range sessions {
		_ = waitBatch(t, session, batchIDs[i])
		if got := runner.MaxForRun(int64(i + 1)); got > DefaultRunConcurrency {
			t.Fatalf("run %d exceeded its cap: %d", i+1, got)
		}
		assertEq(t, session.Archive().AttemptCount, 2)
	}
	if got := runner.MaxActive(); got > DefaultProcessSlots {
		t.Fatalf("process slot cap exceeded: %d", got)
	}

	cancelRunner := newGatedRunner("cancel")
	cancelManager := newTestManager(t, cancelRunner, testDefinition("general", "general", "model-a"))
	cancelSession := newTestSession(t, cancelManager, 9, SessionConfig{})
	cancelBatch := mustDelegate(t, cancelSession, testJob("cancel"))
	_ = awaitInvocation(t, cancelRunner.started)
	closed := make(chan struct{})
	go func() {
		cancelSession.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Close did not cancel and join the runner")
	}
	if archive := cancelSession.Archive(); archive.AttemptCount != 1 {
		t.Fatalf("attempt count after started cancellation = %d", archive.AttemptCount)
	}
	_ = cancelBatch
}

func awaitString(t *testing.T, values <-chan string) string {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job key")
		return ""
	}
}
