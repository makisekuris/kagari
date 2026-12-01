package subagent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"kagari/internal/textpage"
)

func TestBoundResultHandoffPagingAndHistoricalRestore(t *testing.T) {
	longText := "第一行\n" + strings.Repeat("汉", 9_000)
	var seenInputs []Invocation
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		if invocation.Job.Key == "extract" {
			return Outcome{Summary: "extracted complete source", Body: longText, Evidence: []Evidence{{Kind: InputMaterial, ID: "memo-1", Version: "v1", Start: 1, End: 4}}, ModelCalls: 2}, nil
		}
		if len(invocation.Inputs) != 1 || invocation.Inputs[0].Result == nil {
			return Outcome{}, ErrUnknownReference
		}
		if invocation.Inputs[0].Body != longText {
			return Outcome{}, errors.New("runner did not receive the complete upstream body")
		}
		if invocation.Job.Key == "compare" {
			if invocation.Inputs[0].Result.JobKey != "extract" || len(invocation.Neighbors) != 1 || invocation.Neighbors[0].Key != "extract" {
				return Outcome{}, errors.New("general runner did not receive its bound upstream and direct neighbor")
			}
			seenInputs = append(seenInputs, invocation)
		}
		return Outcome{Summary: "comparison", Body: "compared all source lines", ModelCalls: 1}, nil
	})
	manager := newTestManager(t, runner,
		testDefinition("general", "general", "text-v1"),
		testDefinition("vision", "vision", "vision-v1"),
	)
	var ordinals []int
	session := newTestSession(t, manager, 1, SessionConfig{BindJobs: func(_ context.Context, ordinal int, jobs []Job) ([]Job, error) {
		ordinals = append(ordinals, ordinal)
		return jobs, nil
	}})

	compare := testJob("compare")
	compare.Inputs = []Input{{Kind: InputResult, ID: "extract"}}
	extract := testJob("extract")
	extract.Inputs = []Input{{Kind: InputMaterial, ID: "memo-1"}}
	batchID := mustDelegate(t, session, compare, extract)
	result := waitBatch(t, session, batchID)
	compareRef := snapshotJob(t, result.Snapshot, "compare").Result
	extractRef := snapshotJob(t, result.Snapshot, "extract").Result
	if compareRef == nil || extractRef == nil {
		t.Fatal("completed jobs did not bind result refs")
	}
	if len(seenInputs) != 1 || seenInputs[0].Inputs[0].Result == nil {
		t.Fatalf("handoff invocation was not recorded: %+v", seenInputs)
	}

	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("compare", ReviewAccept)}); err == nil {
		t.Fatal("accepted dependent before its upstream was reviewed")
	} else if !errors.Is(err, ErrReviewConflict) {
		t.Fatalf("wrong review error: %v", err)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("extract", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Review(context.Background(), batchID, []ReviewDecision{reviewAction("compare", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}

	first, err := session.ReadResult(context.Background(), *extractRef, textpage.Request{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if first.Body.Text != "第一行" {
		t.Fatalf("unexpected first result page %q", first.Body.Text)
	}
	if first.Body.NextOffset == nil {
		t.Fatal("long result did not expose a next offset")
	}
	second, err := session.ReadResult(context.Background(), *extractRef, textpage.Request{Offset: *first.Body.NextOffset, Limit: 4, Version: first.Body.Version})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(second.Body.Text, "\n汉") {
		t.Fatalf("page offset did not use Unicode code points: %q", second.Body.Text)
	}
	if err := session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}

	archive := session.Archive()
	archivedCompare := archiveJob(t, archive, batchID, "compare")
	if len(archivedCompare.Inputs) != 1 || archivedCompare.Inputs[0].Result == nil || archivedCompare.Inputs[0].Body != longText {
		t.Fatal("archive did not preserve the exact resolved handoff body and ref")
	}
	if archivedCompare.Outcome == nil || archivedCompare.Outcome.ModelCalls != 1 || archivedCompare.StartedAt.IsZero() || archivedCompare.FinishedAt.IsZero() {
		t.Fatalf("archive omitted call count or execution times: %+v", archivedCompare)
	}
	assertEq(t, len(ordinals), 1)
	assertEq(t, ordinals[0], 1)

	secondRun := newTestSession(t, manager, 2, SessionConfig{HistoricalArchives: []Archive{archive}, BindJobs: func(_ context.Context, ordinal int, jobs []Job) ([]Job, error) {
		ordinals = append(ordinals, ordinal)
		return jobs, nil
	}})
	fromOld := testJob("follow-up")
	fromOld.Inputs = []Input{{Kind: InputResult, ID: extractRef.ID}}
	secondBatch := mustDelegate(t, secondRun, fromOld)
	secondResult := waitBatch(t, secondRun, secondBatch)
	if snapshotJob(t, secondResult.Snapshot, "follow-up").Result == nil {
		t.Fatal("follow-up did not finish from its archived input")
	}
	if got := ordinals[1]; got != 2 {
		t.Fatalf("restored batch ordinal = %d, want 2", got)
	}
	if _, err := secondRun.Review(context.Background(), secondBatch, []ReviewDecision{reviewAction("follow-up", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	if err := secondRun.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
	if len(secondRun.Archive().Batches) != 2 {
		t.Fatalf("archive did not retain previous batch: %+v", secondRun.Archive().Batches)
	}
}

func TestVisionInvocationDoesNotReceiveNeighbors(t *testing.T) {
	seen := make(chan Invocation, 1)
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		if invocation.Job.Key == "vision-check" {
			seen <- invocation
		}
		return Outcome{Summary: "done", Body: "done"}, nil
	})
	manager := newTestManager(t, runner, testDefinition("general", "general", "text-v1"), testDefinition("vision", "vision", "vision-v1"))
	session := newTestSession(t, manager, 1, SessionConfig{})
	vision := testJob("vision-check")
	vision.Definition = "vision"
	vision.DependsOn = []string{"text-check"}
	batch := mustDelegate(t, session, vision, testJob("text-check"))
	_ = waitBatch(t, session, batch)
	invocation := awaitInvocation(t, seen)
	if len(invocation.Neighbors) != 0 {
		t.Fatalf("vision invocation received job neighbors: %+v", invocation.Neighbors)
	}
}

func TestReworkInvalidatesDataDescendantsAndKeepsIndependentResult(t *testing.T) {
	runner := runnerFunc(func(_ context.Context, invocation Invocation) (Outcome, error) {
		return Outcome{Summary: invocation.Job.Key + " summary", Body: invocation.Job.Key + " full output", ModelCalls: 1}, nil
	})
	manager := newTestManager(t, runner, testDefinition("general", "general", "text-v1"))
	session := newTestSession(t, manager, 1, SessionConfig{})
	dependent := testJob("dependent")
	dependent.Inputs = []Input{{Kind: InputResult, ID: "source"}}
	batchID := mustDelegate(t, session, dependent, testJob("source"), testJob("independent"))
	_ = waitBatch(t, session, batchID)
	_, err := session.Review(context.Background(), batchID, []ReviewDecision{
		reviewAction("source", ReviewAccept),
		reviewAction("dependent", ReviewAccept),
		reviewAction("independent", ReviewAccept),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = session.Review(context.Background(), batchID, []ReviewDecision{{JobKey: "source", Action: ReviewRework, Checked: "source coverage was incomplete", RetryInstruction: "read the missing source section"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = session.Review(context.Background(), batchID, []ReviewDecision{{JobKey: "dependent", Action: ReviewRework, Checked: "uses the corrected source", RetryInstruction: "redo against corrected source"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(session.CommittedSummary().Results); got != 1 {
		t.Fatalf("invalidated data-dependent result remained committed: %d results", got)
	}
	if session.CommittedSummary().Results[0].JobKey != "independent" {
		t.Fatal("independent result did not survive upstream correction")
	}
	if err := session.ValidateCompletion(); err == nil {
		t.Fatal("unresolved rework passed completion validation")
	}

	sourceRetry := testJob("source-retry")
	sourceRetry.Replaces = &JobOrigin{BatchID: batchID, JobKey: "source"}
	dependentRetry := testJob("dependent-retry")
	dependentRetry.Replaces = &JobOrigin{BatchID: batchID, JobKey: "dependent"}
	dependentRetry.Inputs = []Input{{Kind: InputResult, ID: sourceRetry.Key}}
	retryBatch := mustDelegate(t, session, dependentRetry, sourceRetry)
	_ = waitBatch(t, session, retryBatch)
	_, err = session.Review(context.Background(), retryBatch, []ReviewDecision{
		reviewAction("source-retry", ReviewAccept),
		reviewAction("dependent-retry", ReviewAccept),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
	archive := session.Archive()
	invalidated := archiveJob(t, archive, batchID, "dependent")
	if invalidated.ResultValid || len(invalidated.InvalidatedBy) != 1 || len(invalidated.ReviewHistory) != 2 {
		t.Fatalf("archive did not retain the superseded downstream decision: %+v", invalidated)
	}
}
