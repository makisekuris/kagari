package assistant

import (
	"context"
	"testing"
	"time"

	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/subagent"
)

func TestContinueTaskReplaysFrozenJobsWhenRoleIsRemoved(t *testing.T) {
	ctx := context.Background()
	store := testkit.Store(t, ":memory:", time.Minute)
	run := testkit.CreateRunningTask(t, store, "first", personal.TaskInput{Goal: "核对条款"})
	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "下一阶段核查引用"}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := store.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask {
		t.Fatalf("callback = %+v, %v", callback, err)
	}
	d := &Delegations{Store: store, Definitions: []subagent.Definition{{Name: "checker", Executor: "general", Model: "text", Instruction: "核对原文"}}}
	p := &personalTools{delegations: d, store: store, event: *callback, taskIDs: map[int64]struct{}{run.TaskID: {}}}
	tools, err := p.taskTools()
	if err != nil {
		t.Fatal(err)
	}
	args := continueTaskArgs{TaskID: run.TaskID, ExpectedRevision: run.Revision, Step: "核查引用", Jobs: []subagent.JobSpec{{Key: "cite", Definition: "checker", Goal: "核查引用", Acceptance: "可回读"}}}
	first := invokeActionTool(t, tools, "continue_task", args)
	if !first.OK || first.Run == nil {
		t.Fatalf("queue continuation: %+v", first)
	}
	d.Definitions = nil
	replay := invokeActionTool(t, tools, "continue_task", args)
	if !replay.OK || replay.Run == nil || replay.Run.ID != first.Run.ID {
		t.Fatalf("replay: %+v", replay)
	}
	saved, err := store.Run(ctx, replay.Run.ID)
	if err != nil || saved == nil {
		t.Fatalf("saved run: %v, %v", saved, err)
	}
	frozen, err := personal.DecodeTaskInput(saved.Input)
	if err != nil || len(frozen.Jobs) != 1 || frozen.Jobs[0].Frozen == nil || frozen.Jobs[0].Frozen.Instruction != "核对原文" {
		t.Fatalf("frozen continuation: %+v, %v", frozen, err)
	}
}
