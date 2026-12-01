package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

func TestSettlementRequiresReceiptsForRequestedFiles(t *testing.T) {
	store := testStore(t, filepath.Join(t.TempDir(), "files.sqlite"), time.Minute)
	ctx := t.Context()
	user := openUserEvent(t, store, 1, 1, "send the checked report")
	task := createReportFileTask(t, store, user.ID)
	finishEvent(t, store, user, personal.TurnOutput{}, nil)
	run, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("claim run: %v %v", run, err)
	}
	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "created report.csv"}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := store.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.RunID != run.ID {
		t.Fatalf("callback for missing output: %v %v", callback, err)
	}
	settlement := testTaskSettlement(personal.TaskCompleted, "done")
	if _, err := store.SettleTask(ctx, callback.ID, task.ID, task.Revision, settlement); err == nil {
		t.Fatal("completed file task without a channel receipt")
	}
	stored, err := store.Task(ctx, task.ID)
	if err != nil || stored.Status != personal.TaskAwaitingReview {
		t.Fatalf("after failed settlement: %+v %v", stored, err)
	}
	intents, err := store.EventDeliveries(ctx, callback.ID)
	if err != nil || len(intents) != 0 {
		t.Fatalf("failed settlement published a result: %+v %v", intents, err)
	}
	copy, err := store.SaveAttachment(ctx, "report.csv", "text/csv", strings.NewReader("copy"))
	if err != nil {
		t.Fatal(err)
	}
	settlement.Delivery.Attachments = []string{copy.ID}
	if _, err := store.SettleTask(ctx, callback.ID, task.ID, task.Revision, settlement); err == nil || !strings.Contains(err.Error(), "omit it") {
		t.Fatalf("new attachment ID bypassed the plan: %v", err)
	}
}

func createReportFileTask(t *testing.T, store *Store, eventID int64) personal.Task {
	t.Helper()
	ctx := t.Context()
	jobs, err := subagent.FreezeJobs([]subagent.Definition{{Name: "sandbox", Executor: "sandbox", Image: "image"}}, []subagent.Job{
		{Key: "report", Definition: "sandbox", Goal: "generate report", Acceptance: "check totals"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := &personal.FileDeliveryPlan{Files: []personal.FileOutput{{Job: "report", Name: "report.csv"}}}
	task, _, err := store.CreateTask(ctx, eventID, "report", "report", personal.TaskInput{Goal: "send the checked report", Jobs: jobs, FileDelivery: plan})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestFileSettlementCallbackFollowsReceipt(t *testing.T) {
	store := testStore(t, filepath.Join(t.TempDir(), "files.sqlite"), time.Minute)
	ctx := t.Context()
	user := openUserEvent(t, store, 1, 1, "send the report")
	task := createReportFileTask(t, store, user.ID)
	finishEvent(t, store, user, personal.TurnOutput{}, nil)
	run, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("claim run: %+v %v", run, err)
	}
	checkReviewed := func(r personal.Run, count int, want bool) {
		t.Helper()
		got, err := store.FileOutputsReviewed(ctx, r, count)
		if err != nil || got != want {
			t.Fatalf("FileOutputsReviewed(run=%d, count=%d) = %t, %v; want %t", r.ID, count, got, err, want)
		}
	}
	checkReviewed(*run, 1, false)
	file := savePreviewCandidate(t, store, *run, "batch", "report", "one", "report.csv", "checked")
	persistArtifactReview(t, store, *run, file, subagent.ReviewAccept, false)
	checkReviewed(*run, 1, true)
	checkReviewed(*run, 2, false)
	otherRun := *run
	otherRun.ID++
	checkReviewed(otherRun, 1, false)
	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "checked output"}, ""); err != nil {
		t.Fatal(err)
	}
	if cb, err := store.ClaimEvent(ctx); err != nil || cb != nil {
		t.Fatalf("callback raced send: %+v %v", cb, err)
	}
	sending, err := store.ClaimDelivery(ctx)
	if err != nil || sending == nil || sending.AttachmentID == "" {
		t.Fatalf("expected the checked file: %+v %v", sending, err)
	}
	if cb, err := store.ClaimEvent(ctx); err != nil || cb != nil {
		t.Fatalf("callback raced in-flight delivery: %+v %v", cb, err)
	}
	receipt := channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "42"}
	if err := store.UpdateDelivery(ctx, sending.ID, "sent", receipt, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	cb, err := store.ClaimEvent(ctx)
	if err != nil || cb == nil || cb.RunID != run.ID {
		t.Fatalf("missing callback after receipt: %+v %v", cb, err)
	}
	files, err := store.PlannedFileStatuses(ctx, task.ID, task.Revision)
	if err != nil || len(files) != 1 || files[0].Name != "report.csv" || files[0].Status != "sent" || files[0].ReceiptMessageID != "42" {
		t.Fatalf("callback delivery evidence: %+v %v", files, err)
	}
	if _, err := store.SettleTask(ctx, cb.ID, task.ID, task.Revision, testTaskSettlement(personal.TaskCompleted, "checked and sent")); err != nil {
		t.Fatal(err)
	}
	if extra, err := store.ClaimDelivery(ctx); err != nil || extra != nil {
		t.Fatalf("file queued again at settlement: %+v %v", extra, err)
	}
}
