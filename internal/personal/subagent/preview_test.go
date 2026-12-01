package subagent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type stagedRunner struct {
	started chan Invocation
	gates   map[string]chan struct{}
	fail    map[string]bool
}

func newStagedRunner(keys ...string) *stagedRunner {
	runner := &stagedRunner{started: make(chan Invocation, len(keys)+4), gates: map[string]chan struct{}{}, fail: map[string]bool{}}
	for _, key := range keys {
		runner.gates[key] = make(chan struct{})
	}
	return runner
}

func (r *stagedRunner) Execute(ctx context.Context, invocation Invocation) (Outcome, error) {
	r.started <- invocation
	if gate := r.gates[invocation.Job.Key]; gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return Outcome{ModelCalls: 1}, ctx.Err()
		}
	}
	if r.fail[invocation.Job.Key] {
		return Outcome{ModelCalls: 1}, errors.New("controlled failure")
	}
	return Outcome{Summary: invocation.Job.Key + " complete", Body: "result:" + invocation.Job.Key, ModelCalls: 1}, nil
}

func (r *stagedRunner) release(key string) {
	close(r.gates[key])
}

type previewStore struct {
	mu          sync.Mutex
	request     *PreviewRequest
	seen        bool
	emptyChecks int
	seenCalls   int
	commits     []PreviewCommit
}

func (p *previewStore) Requests(_ context.Context, _ int64) ([]PreviewRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.request == nil || p.seen {
		return nil, nil
	}
	return []PreviewRequest{*p.request}, nil
}

func (p *previewStore) MarkEmpty(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.request == nil || p.request.ID != id {
		return ErrPreviewNotFound
	}
	p.emptyChecks++
	p.request.CheckedEmpty = true
	return nil
}

func (p *previewStore) MarkSeen(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.request == nil || p.request.ID != id {
		return ErrPreviewNotFound
	}
	p.seen = true
	p.seenCalls++
	return nil
}

func (p *previewStore) Commit(_ context.Context, commit PreviewCommit) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.commits = append(p.commits, clonePreviewCommit(commit))
	return nil
}

func (p *previewStore) put(request PreviewRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.request = &request
}

func (p *previewStore) counts() (empty, seen, commits int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.emptyChecks, p.seenCalls, len(p.commits)
}

func TestPreviewWaitRetainsRequestAcrossEmptyCheckAndReviewsPartialBatch(t *testing.T) {
	runner := newStagedRunner("failed-first", "available", "still-running")
	runner.fail["failed-first"] = true
	manager := newTestManager(t, runner, testDefinition("general", "general", "text-v1"))
	store := &previewStore{}
	session := newTestSession(t, manager, 1, SessionConfig{
		PreviewPollInterval: 5 * time.Millisecond,
		PreviewRequests:     store.Requests,
		MarkPreviewSeen:     store.MarkSeen,
		MarkPreviewEmpty:    store.MarkEmpty,
		CommitPreview:       store.Commit,
	})
	batchID := mustDelegate(t, session, testJob("failed-first"), testJob("available"), testJob("still-running"))
	_ = awaitInvocation(t, runner.started)
	_ = awaitInvocation(t, runner.started)

	waited := make(chan struct {
		result WaitResult
		err    error
	}, 1)
	go func() {
		result, err := session.Wait(context.Background(), batchID)
		waited <- struct {
			result WaitResult
			err    error
		}{result, err}
	}()
	runner.release("failed-first")
	awaitCondition(t, func() bool {
		return archiveJob(t, session.Archive(), batchID, "failed-first").State == JobFailed
	}, "first failure did not finish")
	_ = awaitInvocation(t, runner.started) // the third job takes the freed run slot
	store.put(PreviewRequest{ID: "view-1", Text: "先把做完的发我"})
	awaitCondition(t, func() bool {
		empty, _, _ := store.counts()
		return empty == 1
	}, "empty preview candidate was not recorded once")
	select {
	case result := <-waited:
		t.Fatalf("wait consumed a preview request before a result was reviewable: %+v", result)
	case <-time.After(30 * time.Millisecond):
	}

	runner.release("available")
	var partial WaitResult
	select {
	case result := <-waited:
		if result.err != nil {
			t.Fatal(result.err)
		}
		partial = result.result
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not wake when the first reviewable result returned")
	}
	if partial.PreviewRequest == nil || partial.PreviewRequest.ID != "view-1" || partial.PreviewEmpty {
		t.Fatalf("unexpected partial preview response: %+v", partial)
	}
	assertEq(t, snapshotJob(t, partial.Snapshot, "still-running").State, JobRunning)
	_, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("available", ReviewAccept)})
	if err != nil {
		t.Fatalf("partial review while a sibling runs failed: %v", err)
	}
	if len(session.CommittedSummary().Results) != 1 {
		t.Fatalf("partial review did not commit one result: %+v", session.CommittedSummary())
	}
	ref := *snapshotJob(t, partial.Snapshot, "available").Result
	commit := PreviewCommit{RequestID: "view-1", Text: "已核验一份结果", Results: []ResultRef{ref}, Attachments: []string{"artifact:report-v1"}}
	if err := session.CommitPreview(context.Background(), commit); err != nil {
		t.Fatal(err)
	}
	if err := session.CommitPreview(context.Background(), commit); err != nil {
		t.Fatalf("idempotent preview commit failed: %v", err)
	}
	commit.Text = "different message"
	if err := session.CommitPreview(context.Background(), commit); err == nil {
		t.Fatal("same request accepted different committed content")
	}
	emptyCount, seenCount, commitCount := store.counts()
	assertEq(t, emptyCount, 1)
	assertEq(t, seenCount, 1)
	assertEq(t, commitCount, 1)

	runner.release("still-running")
	final := waitBatch(t, session, batchID)
	assertEq(t, final.Snapshot.Status, BatchCompleted)
	_, err = session.Review(context.Background(), batchID, []ReviewDecision{
		reviewAction("failed-first", ReviewDiscard),
		reviewAction("still-running", ReviewDiscard),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}

	store.mu.Lock()
	if len(store.commits) != 1 || len(store.commits[0].Evidence) != 1 || store.commits[0].Evidence[0].Job.Key != "available" || store.commits[0].Attachments[0] != "artifact:report-v1" {
		store.mu.Unlock()
		t.Fatalf("preview hook did not get its bound accepted result and attachments: %+v", store.commits)
	}
	store.mu.Unlock()
}

func TestCheckedEmptyPreviewFlagSurvivesSessionRestart(t *testing.T) {
	runner := newStagedRunner("first-fails", "later-succeeds")
	runner.fail["first-fails"] = true
	manager := newTestManager(t, runner, testDefinition("general", "general", "text-v1"))
	store := &previewStore{request: &PreviewRequest{ID: "restart-view", RunID: 1, TaskID: 77, Revision: 3, CheckedEmpty: true}}
	session := newTestSession(t, manager, 1, SessionConfig{
		PreviewPollInterval: 5 * time.Millisecond,
		PreviewRequests:     store.Requests,
		MarkPreviewSeen:     store.MarkSeen,
		MarkPreviewEmpty:    store.MarkEmpty,
	})
	batchID := mustDelegate(t, session, testJob("first-fails"), testJob("later-succeeds"))
	_ = awaitInvocation(t, runner.started)
	_ = awaitInvocation(t, runner.started)
	waited := make(chan WaitResult, 1)
	waitErr := make(chan error, 1)
	go func() {
		result, err := session.Wait(context.Background(), batchID)
		if err != nil {
			waitErr <- err
			return
		}
		waited <- result
	}()
	runner.release("first-fails")
	awaitCondition(t, func() bool { return archiveJob(t, session.Archive(), batchID, "first-fails").State == JobFailed }, "first failure did not finish")
	select {
	case result := <-waited:
		t.Fatalf("restored checked-empty request returned without a reviewable result: %+v", result)
	case err := <-waitErr:
		t.Fatal(err)
	case <-time.After(30 * time.Millisecond):
	}
	runner.release("later-succeeds")
	select {
	case result := <-waited:
		if result.PreviewRequest == nil || result.PreviewRequest.ID != "restart-view" || result.PreviewEmpty {
			t.Fatalf("restored request did not wake on later result: %+v", result)
		}
	case err := <-waitErr:
		t.Fatal(err)
	case <-time.After(2 * time.Second):
		t.Fatal("restored request was not delivered on a later result")
	}
	emptyCount, _, _ := store.counts()
	assertEq(t, emptyCount, 0)
}

func TestPlannedDeliveryWaitOffersPartialReviewWithoutFollowup(t *testing.T) {
	runner := newGatedRunner("detail", "summary")
	manager := newTestManager(t, runner, testDefinition("general", "general", "text"))
	session := newTestSession(t, manager, 1, SessionConfig{ReviewAsReady: true})
	batch := mustDelegate(t, session, testJob("detail"), testJob("summary"))
	_ = awaitInvocation(t, runner.started)
	_ = awaitInvocation(t, runner.started)
	runner.release("detail")
	partial := waitBatch(t, session, batch)
	if partial.BatchComplete || partial.PreviewRequest != nil || snapshotJob(t, partial.Snapshot, "summary").State != JobRunning {
		t.Fatalf("expected partial review while summary still runs: %+v", partial)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	repeated, err := session.Wait(ctx, batch)
	if err != nil || repeated.BatchComplete || len(repeated.ReviewRequired) != 1 || repeated.ReviewRequired[0].JobKey != "detail" || repeated.ReviewRequired[0].BatchID != batch {
		t.Fatalf("second wait hid the unreviewed detail: %+v, %v", repeated, err)
	}
	if _, err := session.Review(context.Background(), batch, []ReviewDecision{reviewAction("detail", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	runner.release("summary")
	if !waitBatch(t, session, batch).BatchComplete {
		t.Fatal("last job did not complete the batch")
	}
}
