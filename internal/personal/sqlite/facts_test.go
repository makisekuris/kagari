package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"kagari/internal/factdir"
	"kagari/internal/personal"
)

func TestFactScopeFrozenForRevisionAndApplicationGuard(t *testing.T) {
	ctx := context.Background()
	store := testStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	seq := int64(100)
	event := acceptanceOpenEvent(t, store, &seq, "Update index")
	scope := &factdir.Scope{Read: []string{"notes/"}, Create: []string{"index.md"}}
	task, _, err := store.CreateTask(ctx, event.ID, "index", "index", personal.TaskInput{Goal: "Update index", FactScope: scope, FactRootID: "test-root"})
	if err != nil {
		t.Fatal(err)
	}
	finishEvent(t, store, event, personal.TurnOutput{}, nil)
	claimed, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	run := factdir.Run{TaskID: task.ID, RunID: claimed.ID, Revision: task.Revision}
	facts, err := store.OpenFactDirectory(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer facts.Close()
	change := factdir.Change{ID: "group-1", Run: run, Edits: []factdir.Edit{{Path: "index.md", Data: []byte("index"), Artifact: "v1"}}}
	if _, err = facts.Apply(ctx, *scope, change); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishStage(ctx, claimed.ID, personal.StageResult{Summary: "review"}, ""); err != nil {
		t.Fatal(err)
	}
	stale := factdir.Change{ID: "group-2", Run: run, Edits: []factdir.Edit{{Path: "other.md", Data: []byte("late"), Artifact: "v2"}}}
	if _, err := facts.Apply(ctx, factdir.Scope{Create: []string{"other.md"}}, stale); err == nil {
		t.Fatal("inactive run wrote a new group")
	}
	cb, err := store.ClaimEvent(ctx)
	if err != nil || cb == nil {
		t.Fatalf("claim callback: %v %v", cb, err)
	}
	_, continued, err := store.ContinueTask(ctx, cb.ID, "next", task.ID, task.Revision, "Review index", false)
	if err != nil {
		t.Fatal(err)
	}
	if input := decodeAcceptanceTaskInput(t, continued.Input); !reflect.DeepEqual(input.FactScope, scope) || input.FactRootID != "test-root" {
		t.Fatalf("continued scope: %+v", input.FactScope)
	}
	finishEvent(t, store, *cb, personal.TurnOutput{}, nil)
	update := acceptanceOpenEvent(t, store, &seq, "Only summarise")
	_, revised, err := store.ReviseTask(ctx, update.ID, "revise", task.ID, task.Revision, personal.TaskInput{Goal: "Summarise only"})
	if err != nil {
		t.Fatal(err)
	}
	if input := decodeAcceptanceTaskInput(t, revised.Input); input.FactScope != nil {
		t.Fatal("old file authority survived a revision")
	}
	history, err := store.ExportRuns(ctx, task.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range history {
		if r.ID == run.RunID && len(r.FactChanges) == 1 && r.FactChanges[0].Status == factdir.Completed {
			return
		}
	}
	t.Fatal("completed writeback unavailable in run history")
}
