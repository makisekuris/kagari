package subagent

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type runnerFunc func(context.Context, Invocation) (Outcome, error)

func (f runnerFunc) Execute(ctx context.Context, invocation Invocation) (Outcome, error) {
	return f(ctx, invocation)
}

type gatedRunner struct {
	started chan Invocation
	gates   map[string]chan struct{}
	mu      sync.Mutex
	active  atomic.Int32
	maximum atomic.Int32
	perRun  map[int64]int
	maxRun  map[int64]int
}

func newGatedRunner(keys ...string) *gatedRunner {
	runner := &gatedRunner{
		started: make(chan Invocation, len(keys)+8),
		gates:   make(map[string]chan struct{}, len(keys)),
		perRun:  make(map[int64]int),
		maxRun:  make(map[int64]int),
	}
	for _, key := range keys {
		runner.gates[key] = make(chan struct{})
	}
	return runner
}

func (r *gatedRunner) Execute(ctx context.Context, invocation Invocation) (Outcome, error) {
	active := r.active.Add(1)
	for previous := r.maximum.Load(); active > previous; previous = r.maximum.Load() {
		if r.maximum.CompareAndSwap(previous, active) {
			break
		}
	}
	r.mu.Lock()
	r.perRun[invocation.RunID]++
	if r.perRun[invocation.RunID] > r.maxRun[invocation.RunID] {
		r.maxRun[invocation.RunID] = r.perRun[invocation.RunID]
	}
	gate := r.gates[invocation.Job.Key]
	r.mu.Unlock()
	defer func() {
		r.active.Add(-1)
		r.mu.Lock()
		r.perRun[invocation.RunID]--
		r.mu.Unlock()
	}()

	r.started <- invocation
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return Outcome{ModelCalls: 1}, ctx.Err()
		}
	}
	return Outcome{Summary: invocation.Job.Key + " complete", Body: "body:" + invocation.Job.Key, ModelCalls: 1}, nil
}

func (r *gatedRunner) release(key string) {
	r.mu.Lock()
	gate := r.gates[key]
	r.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}
}

func (r *gatedRunner) MaxActive() int32 {
	return r.maximum.Load()
}

func (r *gatedRunner) MaxForRun(runID int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxRun[runID]
}

func testDefinition(name, executor, modelName string) Definition {
	return Definition{Name: name, Executor: executor, Instruction: "test role", Model: "alias-" + modelName, ModelName: modelName, ModelIdentity: "identity-" + modelName, Tools: []string{"read"}, Output: "full text"}
}

func newTestManager(t *testing.T, runner Runner, definitions ...Definition) *Manager {
	t.Helper()
	manager, err := NewManager(ManagerConfig{Definitions: definitions, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func newTestSession(t *testing.T, manager *Manager, runID int64, config SessionConfig) *Session {
	t.Helper()
	config.RunID = runID
	if config.TaskID == 0 {
		config.TaskID = 77
	}
	if config.Revision == 0 {
		config.Revision = 3
	}
	session, err := manager.NewSession(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

func testJob(key string) Job {
	return Job{Key: key, Definition: "general", Goal: "complete " + key, Acceptance: "check " + key}
}

func mustDelegate(t *testing.T, session *Session, jobs ...Job) string {
	t.Helper()
	id, err := session.DelegateBatch(context.Background(), jobs)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func waitBatch(t *testing.T, session *Session, batchID string) WaitResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := session.Wait(ctx, batchID)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func reviewAction(key string, action ReviewAction) ReviewDecision {
	decision := ReviewDecision{JobKey: key, Action: action, Checked: "checked against source"}
	if action == ReviewDiscard {
		decision.Basis = "another verified result covers this internal branch"
	}
	if action == ReviewRework {
		decision.RetryInstruction = "recheck the missing section"
	}
	return decision
}

func snapshotJob(t *testing.T, snapshot BatchSnapshot, key string) JobSnapshot {
	t.Helper()
	for _, job := range snapshot.Jobs {
		if job.Key == key {
			return job
		}
	}
	t.Fatalf("job %q missing from snapshot: %+v", key, snapshot.Jobs)
	return JobSnapshot{}
}

func archiveJob(t *testing.T, archive Archive, batchID, key string) JobArchive {
	t.Helper()
	for _, batch := range archive.Batches {
		if batch.ID != batchID {
			continue
		}
		for _, job := range batch.Jobs {
			if job.Job.Key == key {
				return job
			}
		}
	}
	t.Fatalf("job %s/%s missing from archive", batchID, key)
	return JobArchive{}
}

func awaitInvocation(t *testing.T, started <-chan Invocation) Invocation {
	t.Helper()
	select {
	case invocation := <-started:
		return invocation
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runner invocation")
		return Invocation{}
	}
}

func awaitCondition(t *testing.T, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(message)
}

func assertEq[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func uniqueKey(runID int64, base string) string {
	return fmt.Sprintf("run-%d-%s", runID, base)
}
