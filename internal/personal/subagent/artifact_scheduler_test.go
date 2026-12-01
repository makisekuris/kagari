package subagent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kagari/internal/personal/sandboxartifact"
)

type artifactPipelineRunner struct {
	started   chan Invocation
	published chan sandboxartifact.Ref
	aRelease  chan struct{}
	bRelease  chan struct{}
	cRelease  chan struct{}
	active    atomic.Int32
	maximum   atomic.Int32
}

func newArtifactPipelineRunner() *artifactPipelineRunner {
	return &artifactPipelineRunner{
		started:   make(chan Invocation, 8),
		published: make(chan sandboxartifact.Ref, 1),
		aRelease:  make(chan struct{}),
		bRelease:  make(chan struct{}),
		cRelease:  make(chan struct{}),
	}
}

func (r *artifactPipelineRunner) Execute(ctx context.Context, invocation Invocation) (Outcome, error) {
	active := r.active.Add(1)
	for previous := r.maximum.Load(); active > previous; previous = r.maximum.Load() {
		if r.maximum.CompareAndSwap(previous, active) {
			break
		}
	}
	defer r.active.Add(-1)
	r.started <- invocation
	switch invocation.Job.Key {
	case "A":
		ref := artifactFor(invocation, "source.csv")
		if err := invocation.CandidateReady(ctx, ref); err != nil {
			return Outcome{}, err
		}
		r.published <- ref
		select {
		case <-r.aRelease:
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
		return Outcome{Summary: "source exported", Body: "source result", Artifacts: []sandboxartifact.Ref{ref}}, nil
	case "B", "C":
		if len(invocation.Inputs) != 1 || invocation.Inputs[0].Artifact == nil {
			return Outcome{}, errors.New("artifact input was not bound")
		}
		gate := r.bRelease
		if invocation.Job.Key == "C" {
			gate = r.cRelease
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
		return Outcome{
			Summary:   invocation.Job.Key + " analyzed the file",
			Body:      invocation.Job.Key + " result",
			Artifacts: []sandboxartifact.Ref{artifactFor(invocation, invocation.Job.Key+"-result.json")},
		}, nil
	default:
		return Outcome{}, errors.New("unexpected job")
	}
}

func artifactFor(invocation Invocation, name string) sandboxartifact.Ref {
	return sandboxartifact.Ref{
		ID:     "artifact-" + invocation.Job.Key,
		SHA256: strings.Repeat("a", 64),
		Name:   name,
		Size:   int64(len(name)),
		Producer: sandboxartifact.Job{
			Image: invocation.Definition.Image, TaskID: invocation.TaskID, RunID: invocation.RunID,
			Revision: invocation.Revision, Batch: invocation.BatchID, Key: invocation.Job.Key, Attempt: invocation.Attempt,
		},
	}
}

func TestArtifactInputReleasesExactCandidateAndKeepsRunSlotLimit(t *testing.T) {
	runner := newArtifactPipelineRunner()
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	manager := newTestManager(t, runner, definition)
	session := newTestSession(t, manager, 1, SessionConfig{CommitPreview: func(context.Context, PreviewCommit) error { return nil }})

	b := testJob("B")
	b.Definition = "sandbox"
	b.Inputs = []Input{{Kind: InputArtifact, ID: "A", Name: "source.csv"}}
	c := testJob("C")
	c.Definition = "sandbox"
	c.Inputs = []Input{{Kind: InputArtifact, ID: "A", Name: "source.csv"}}
	a := testJob("A")
	a.Definition = "sandbox"
	batchID := mustDelegate(t, session, b, c, a)

	aInvocation := awaitInvocation(t, runner.started)
	if aInvocation.Job.Key != "A" || aInvocation.Attempt == "" || aInvocation.CandidateReady == nil {
		t.Fatalf("producer invocation lacks its attempt callback: %+v", aInvocation)
	}
	ref := awaitArtifact(t, runner.published)
	bInvocation := awaitInvocation(t, runner.started)
	if bInvocation.Job.Key != "B" || bInvocation.Inputs[0].Artifact == nil || *bInvocation.Inputs[0].Artifact != ref {
		t.Fatalf("B did not receive A's exact first candidate: %+v", bInvocation)
	}
	if bInvocation.Attempt == "" || bInvocation.Attempt == aInvocation.Attempt {
		t.Fatalf("jobs did not receive distinct attempts: A=%q B=%q", aInvocation.Attempt, bInvocation.Attempt)
	}
	select {
	case invocation := <-runner.started:
		t.Fatalf("C started before A returned while A and B occupied the run slots: %s", invocation.Job.Key)
	case <-time.After(30 * time.Millisecond):
	}

	close(runner.aRelease)
	cInvocation := awaitInvocation(t, runner.started)
	if cInvocation.Job.Key != "C" || cInvocation.Inputs[0].Artifact == nil || *cInvocation.Inputs[0].Artifact != ref {
		t.Fatalf("C did not receive A's exact first candidate: %+v", cInvocation)
	}
	if got := runner.maximum.Load(); got != DefaultRunConcurrency {
		t.Fatalf("B and C did not overlap within the existing run cap: maximum active=%d", got)
	}

	close(runner.bRelease)
	awaitCondition(t, func() bool { return archiveJob(t, session.Archive(), batchID, "B").State == JobSucceeded }, "B did not finish while C remained active")
	bArchive := archiveJob(t, session.Archive(), batchID, "B")
	if len(bArchive.Outcome.Artifacts) != 1 {
		t.Fatalf("B's successful artifact was not exposed: %+v", bArchive)
	}
	bResult := bArchive.Result
	if bResult == nil {
		t.Fatal("B has no result reference")
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("B", ReviewAccept)}); !errors.Is(err, ErrReviewConflict) {
		t.Fatalf("B was accepted before A's artifact was reviewed: %v", err)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("B", ReviewAccept), reviewAction("A", ReviewAccept)}); err != nil {
		t.Fatalf("producer and consumer could not be reviewed in dependency order: %v", err)
	}
	aArchive := archiveJob(t, session.Archive(), batchID, "A")
	bArchive = archiveJob(t, session.Archive(), batchID, "B")
	if aArchive.Review == nil || !hasArtifact(aArchive.Review.Artifacts, ref) || bArchive.Review == nil || !hasArtifact(bArchive.Review.Artifacts, bArchive.Outcome.Artifacts[0]) {
		t.Fatalf("accepted review records did not preserve their exact artifact refs: A=%+v B=%+v", aArchive.Review, bArchive.Review)
	}

	if err := session.RequestPreview(PreviewRequest{ID: "artifact-preview"}); err != nil {
		t.Fatal(err)
	}
	consumerArtifact := bArchive.Outcome.Artifacts[0]
	wrong := PreviewCommit{RequestID: "artifact-preview", Text: "source file", Results: []ResultRef{*bResult}, ArtifactIDs: []string{ref.ID}}
	if err := session.CommitPreview(context.Background(), wrong); !errors.Is(err, ErrResultNotFound) {
		t.Fatalf("preview accepted an artifact outside the selected result set: %v", err)
	}
	commit := PreviewCommit{RequestID: "artifact-preview", Text: "reviewed output", Results: []ResultRef{*bResult}, ArtifactIDs: []string{consumerArtifact.ID}}
	if err := session.CommitPreview(context.Background(), commit); err != nil {
		t.Fatalf("early preview did not resolve the selected reviewed artifact: %v", err)
	}
	close(runner.cRelease)
	awaitCondition(t, func() bool { return archiveJob(t, session.Archive(), batchID, "C").State == JobSucceeded }, "C did not finish")
	completed := waitBatch(t, session, batchID)
	if len(snapshotJob(t, completed.Snapshot, "B").Artifacts) != 1 {
		t.Fatalf("successful artifact was omitted from JobSnapshot: %+v", completed.Snapshot)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("C", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}

	archive := session.Archive()
	historical, err := manager.NewSession(context.Background(), SessionConfig{
		RunID: 1, TaskID: 77, Revision: 3, HistoricalArchives: []Archive{archive},
		CommitPreview: func(context.Context, PreviewCommit) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer historical.Close()
	if err := historical.RequestPreview(PreviewRequest{ID: "historical-artifact-preview"}); err != nil {
		t.Fatal(err)
	}
	if err := historical.CommitPreview(context.Background(), PreviewCommit{
		RequestID: "historical-artifact-preview", Text: "replayed reviewed output",
		Results: []ResultRef{*bResult}, ArtifactIDs: []string{consumerArtifact.ID},
	}); err != nil {
		t.Fatalf("historical artifact review chain did not replay: %v", err)
	}
}

func awaitArtifact(t *testing.T, refs <-chan sandboxartifact.Ref) sandboxartifact.Ref {
	t.Helper()
	select {
	case ref := <-refs:
		return ref
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for candidate artifact")
		return sandboxartifact.Ref{}
	}
}

func TestArtifactInputFailureCannotBeAccepted(t *testing.T) {
	started := make(chan Invocation, 2)
	dependentStarted := make(chan struct{})
	var runner runnerFunc = func(ctx context.Context, invocation Invocation) (Outcome, error) {
		started <- invocation
		if invocation.Job.Key == "A" {
			ref := artifactFor(invocation, "source.csv")
			if err := invocation.CandidateReady(ctx, ref); err != nil {
				return Outcome{}, err
			}
			<-dependentStarted
			return Outcome{Summary: "exported then failed", Body: "partial"}, errors.New("producer failed after export")
		}
		if invocation.Inputs[0].Artifact == nil {
			return Outcome{}, errors.New("missing candidate")
		}
		close(dependentStarted)
		return Outcome{Summary: "completed", Body: "dependent result"}, nil
	}
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	manager := newTestManager(t, runner, definition)
	session := newTestSession(t, manager, 1, SessionConfig{})
	a := testJob("A")
	a.Definition = "sandbox"
	b := testJob("B")
	b.Definition = "sandbox"
	b.Inputs = []Input{{Kind: InputArtifact, ID: "A", Name: "source.csv"}}
	batchID := mustDelegate(t, session, b, a)
	_ = awaitInvocation(t, started)
	_ = awaitInvocation(t, started)
	result := waitBatch(t, session, batchID)
	assertEq(t, snapshotJob(t, result.Snapshot, "A").State, JobFailed)
	assertEq(t, snapshotJob(t, result.Snapshot, "B").State, JobSucceeded)
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("A", ReviewDiscard)}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("B", ReviewAccept)}); !errors.Is(err, ErrReviewConflict) {
		t.Fatalf("dependent result was accepted after producer failure: %v", err)
	}
}

func TestArtifactConsumerWaitingForProcessSlotRechecksFailedProducer(t *testing.T) {
	started := make(chan string, 2)
	runner := runnerFunc(func(ctx context.Context, invocation Invocation) (Outcome, error) {
		started <- invocation.Job.Key
		if invocation.Job.Key == "A" {
			if err := invocation.CandidateReady(ctx, artifactFor(invocation, "source.csv")); err != nil {
				return Outcome{}, err
			}
			return Outcome{Summary: "exported then failed", Body: "partial"}, errors.New("producer failed")
		}
		return Outcome{Summary: "must not start", Body: "dependent result"}, nil
	})
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	manager, err := NewManager(ManagerConfig{Runner: runner, ProcessConcurrency: 1, Definitions: []Definition{definition}})
	if err != nil {
		t.Fatal(err)
	}
	session := newTestSession(t, manager, 1, SessionConfig{})
	a := testJob("A")
	a.Definition = "sandbox"
	b := testJob("B")
	b.Definition = "sandbox"
	b.Inputs = []Input{{Kind: InputArtifact, ID: "A", Name: "source.csv"}}
	batchID := mustDelegate(t, session, b, a)
	assertEq(t, awaitString(t, started), "A")
	result := waitBatch(t, session, batchID)
	assertEq(t, snapshotJob(t, result.Snapshot, "A").State, JobFailed)
	assertEq(t, snapshotJob(t, result.Snapshot, "B").State, JobBlocked)
	select {
	case key := <-started:
		t.Fatalf("waiting consumer reached the runner after its producer failed: %s", key)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestArtifactConsumerCancellationCannotBeReviewed(t *testing.T) {
	started := make(chan Invocation, 2)
	runner := runnerFunc(func(ctx context.Context, invocation Invocation) (Outcome, error) {
		started <- invocation
		if invocation.Job.Key == "A" {
			if err := invocation.CandidateReady(ctx, artifactFor(invocation, "source.csv")); err != nil {
				return Outcome{}, err
			}
		}
		<-ctx.Done()
		return Outcome{ModelCalls: 1}, ctx.Err()
	})
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	manager := newTestManager(t, runner, definition)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, err := manager.NewSession(parent, SessionConfig{RunID: 1, TaskID: 77, Revision: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	a := testJob("A")
	a.Definition = "sandbox"
	b := testJob("B")
	b.Definition = "sandbox"
	b.Inputs = []Input{{Kind: InputArtifact, ID: "A", Name: "source.csv"}}
	batchID := mustDelegate(t, session, b, a)
	_ = awaitInvocation(t, started)
	_ = awaitInvocation(t, started)
	cancel()
	session.Close()
	archive := session.Archive()
	assertEq(t, archiveJob(t, archive, batchID, "A").State, JobCancelled)
	assertEq(t, archiveJob(t, archive, batchID, "B").State, JobCancelled)
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("A", ReviewAccept), reviewAction("B", ReviewAccept)}); err == nil {
		t.Fatal("cancelled artifact chain was accepted")
	}
}

func TestArtifactReworkReviewRetainsTheSupersededVersion(t *testing.T) {
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		return Outcome{Summary: "generated", Artifacts: []sandboxartifact.Ref{artifactFor(invocation, "output.bin")}}, nil
	})
	manager := newTestManager(t, runner, definition)
	var persisted [][]ReviewRecord
	session := newTestSession(t, manager, 1, SessionConfig{PersistReviews: func(_ context.Context, records []ReviewRecord) error {
		persisted = append(persisted, cloneReviews(records))
		return nil
	}})
	job := testJob("producer")
	job.Definition = "sandbox"
	batchID := mustDelegate(t, session, job)
	result := waitBatch(t, session, batchID)
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("producer", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("producer", ReviewRework)}); err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 2 || len(persisted[1]) != 1 || !persisted[1][0].Supersedes || len(persisted[1][0].Artifacts) != 1 || persisted[1][0].Artifacts[0] != result.Snapshot.Jobs[0].Artifacts[0] {
		t.Fatalf("rework review did not carry its superseded artifact ref: %+v", persisted)
	}
}

func TestArtifactInputMustNameSameBatchProducerAndParticipatesInCycleCheck(t *testing.T) {
	definition := testDefinition("sandbox", "general", "model-a")
	definition.Image = "box-v1"
	missing := testJob("consumer")
	missing.Definition = "sandbox"
	missing.Inputs = []Input{{Kind: InputArtifact, ID: "previous-batch-key", Name: "source.csv"}}
	if _, err := FreezeJobs([]Definition{definition}, []Job{missing}); err == nil {
		t.Fatal("artifact input accepted a producer outside the batch")
	}

	first := testJob("first")
	first.Definition = "sandbox"
	first.Inputs = []Input{{Kind: InputArtifact, ID: "second", Name: "output.bin"}}
	second := testJob("second")
	second.Definition = "sandbox"
	second.Inputs = []Input{{Kind: InputArtifact, ID: "first", Name: "output.bin"}}
	if _, err := FreezeJobs([]Definition{definition}, []Job{first, second}); err == nil {
		t.Fatal("artifact edges were omitted from dependency cycle validation")
	}

	producer := testJob("producer")
	producer.Definition = "sandbox"
	consumer := testJob("consumer")
	consumer.Definition = "sandbox"
	consumer.Inputs = []Input{
		{Kind: InputArtifact, ID: "producer", Name: "output.bin"},
		{Kind: InputArtifact, ID: "producer", Name: "output.bin"},
	}
	if _, err := FreezeJobs([]Definition{definition}, []Job{producer, consumer}); err == nil {
		t.Fatal("duplicate bindings for one producer filename were accepted")
	}
}
