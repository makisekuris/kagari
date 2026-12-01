package subagent

import (
	"context"
	"sync/atomic"
	"testing"

	"kagari/internal/personal/sandboxartifact"
)

func TestResumeRunsOnlyInterruptedConsumerOfReviewedVersion(t *testing.T) {
	ctx := context.Background()
	var phase atomic.Int32
	started := make(chan Invocation, 8)
	runner := runnerFunc(func(ctx context.Context, in Invocation) (Outcome, error) {
		started <- in
		if in.Job.Key == "summary" && phase.Load() == 0 {
			<-ctx.Done()
			return Outcome{}, ctx.Err()
		}
		ref := artifactFor(in, in.Job.Key+".csv")
		return Outcome{Body: in.Job.Key, Artifacts: []sandboxartifact.Ref{ref}}, nil
	})
	role := testDefinition("general", "general", "endpoint")
	role.Image = "box-v1"
	m := newTestManager(t, runner, role)
	prior := newTestSession(t, m, 1, SessionConfig{ReviewAsReady: true})
	jobs := []Job{testJob("summary"), testJob("detail"), testJob("source")}
	for i := 0; i < 2; i++ {
		jobs[i].Inputs = []Input{{Kind: InputArtifact, ID: "source", Name: "source.csv"}}
	}
	batch := mustDelegate(t, prior, jobs...)
	for i := 0; i < 3; i++ {
		awaitInvocation(t, started)
	}
	for {
		w := waitBatch(t, prior, batch)
		if snapshotJob(t, w.Snapshot, "detail").State == JobSucceeded {
			break
		}
	}
	if _, err := prior.Review(ctx, batch, []ReviewDecision{reviewAction("source", ReviewAccept), reviewAction("detail", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	saved := prior.Archive().Batches
	var original sandboxartifact.Ref
	for i := range saved[0].Jobs {
		j := &saved[0].Jobs[i]
		if j.Job.Key == "summary" {
			*j = JobArchive{Job: j.Job}
			continue
		}
		j.Published = j.Outcome.Artifacts
		if j.Job.Key == "source" {
			original = j.Published[0]
		}
	}
	prior.Close()
	phase.Store(1)
	next := newTestSession(t, m, 1, SessionConfig{})
	if err := next.Resume(ctx, saved); err != nil {
		t.Fatal(err)
	}
	w := waitBatch(t, next, batch)
	retry := awaitInvocation(t, started)
	if retry.Job.Key != "summary" || retry.Inputs[0].Artifact == nil || *retry.Inputs[0].Artifact != original {
		t.Fatalf("unexpected dispatch: %+v", retry)
	}
	select {
	case in := <-started:
		t.Fatalf("duplicate dispatch: %s", in.Job.Key)
	default:
	}
	for _, key := range []string{"source", "detail"} {
		now := snapshotJob(t, w.Snapshot, key)
		if now.Review == nil || now.Review.Decision.Action != ReviewAccept {
			t.Fatalf("%s lost acceptance", key)
		}
	}
	if _, err := next.Review(ctx, batch, []ReviewDecision{reviewAction("summary", ReviewAccept)}); err != nil {
		t.Fatal(err)
	}
	if err := next.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
}
