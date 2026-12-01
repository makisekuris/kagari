package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/subagent"
)

func TestDelegationBindingsSurviveRecoveryAndConfigChanges(t *testing.T) {
	ctx := context.Background()
	db := testkit.Store(t, filepath.Join(t.TempDir(), "roles.db"), time.Minute)
	event := testkit.OpenUserEvent(t, db, 1, 1, "核对材料")
	bind := func(instruction string) []subagent.Job {
		t.Helper()
		jobs, err := subagent.FreezeJobs([]subagent.Definition{{Name: "checker", Executor: "general", Model: "text", Instruction: instruction}}, []subagent.Job{{Key: "a", Definition: "checker", Goal: "核对数字", Acceptance: "引用原句"}})
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	old, newer := bind("v1: check original"), bind("v2: summarize")
	task, queued, err := db.CreateTask(ctx, event.ID, "dispatch", "核对", personal.TaskInput{Goal: "核对", Jobs: old})
	if err != nil {
		t.Fatal(err)
	}
	_, replayed, err := db.CreateTask(ctx, event.ID, "dispatch", "核对", personal.TaskInput{Goal: "核对", Jobs: newer})
	if err != nil || queued.ID != replayed.ID {
		t.Fatalf("replay: %+v %v", replayed, err)
	}
	frozen, err := personal.DecodeTaskInput(replayed.Input)
	if err != nil || frozen.Jobs[0].Frozen.Version != old[0].Frozen.Version {
		t.Fatalf("wrong replay binding: %+v %v", frozen, err)
	}
	testkit.FinishEvent(t, db, event, personal.TurnOutput{TaskID: task.ID}, nil)
	run, err := db.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("claim: %v, %v", run, err)
	}
	if _, err = db.BindDelegationJobs(ctx, *run, 2, old); err != nil {
		t.Fatal(err)
	}
	if _, err = db.AccountRun(ctx, run.ID, time.Second); err != nil {
		t.Fatal(err)
	}
	if err = db.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	recovered, err := db.ClaimRun(ctx, personal.RunTask)
	if err != nil || recovered.ID != run.ID {
		t.Fatalf("reclaim: %+v, %v", recovered, err)
	}
	sibling := newer[0]
	sibling.Key = "new-branch"
	got, err := db.BindDelegationJobs(ctx, *recovered, 2, append(newer, sibling))
	if err != nil || len(got) != 2 || got[0].Frozen.Version != old[0].Frozen.Version || got[1].Frozen.Version != newer[0].Frozen.Version {
		t.Fatalf("rebound to wrong version: %+v, %v", got, err)
	}
	newer[0].Goal = "核对不同字段"
	got, err = db.BindDelegationJobs(ctx, *recovered, 2, newer)
	if err != nil || got[0].Frozen.Version != newer[0].Frozen.Version {
		t.Fatalf("new dispatch failed: %+v, %v", got, err)
	}
	saved, err := db.Task(ctx, task.ID)
	if err != nil || saved.UsedMS < 1000 {
		t.Fatalf("lost task budget charge: %+v %v", saved, err)
	}
}
