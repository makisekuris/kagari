package subagent_test

import (
	"context"
	"testing"
	"time"

	"kagari/internal/personal/subagent"
)

type siblingPreviewRunner struct{}

func (siblingPreviewRunner) Execute(ctx context.Context, in subagent.Invocation) (subagent.Outcome, error) {
	if in.Job.Key == "running" {
		<-ctx.Done()
		return subagent.Outcome{}, ctx.Err()
	}
	return subagent.Outcome{Body: "可回读的原文"}, nil
}

func TestPreviewFindsUnreviewedResultOutsideWaitedBatch(t *testing.T) {
	manager, err := subagent.NewManager(subagent.ManagerConfig{Definitions: []subagent.Definition{{Name: "general", Executor: "general"}}, Runner: siblingPreviewRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	session, err := manager.NewSession(ctx, subagent.SessionConfig{RunID: 1, TaskID: 1, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	dispatch := func(key string) string {
		t.Helper()
		id, err := session.DelegateBatch(ctx, []subagent.Job{{Key: key, Definition: "general", Goal: "核查原文", Acceptance: "逐字核对"}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := dispatch("ready")
	if _, err = session.Wait(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := dispatch("running")
	if err = session.RequestPreview(subagent.PreviewRequest{ID: "1"}); err != nil {
		t.Fatal(err)
	}
	preview, err := session.Wait(ctx, second)
	if err != nil || preview.PreviewRequest == nil || preview.BatchComplete || len(preview.OtherReady) != 1 || preview.OtherReady[0].BatchID != first {
		t.Fatalf("cross-batch preview: %+v, %v", preview, err)
	}
}
