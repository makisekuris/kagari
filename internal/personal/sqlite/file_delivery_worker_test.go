package sqlite

import (
	"database/sql"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
)

func reviewedFileCandidate(t *testing.T, store *Store, run personal.Run, shared sandboxartifact.Ref, key, name, body string) sandboxartifact.Ref {
	return reviewedFileCandidateAttempt(t, store, run, shared, key, "first", name, body)
}

func reviewedFileCandidateAttempt(t *testing.T, store *Store, run personal.Run, shared sandboxartifact.Ref, key, attempt, name, body string) sandboxartifact.Ref {
	t.Helper()
	job := sandboxartifact.Job{Image: "sha256:image", TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision,
		Batch: "batch", Key: key, Attempt: attempt}
	if err := store.BindInput(t.Context(), job, shared); err != nil {
		t.Fatal(err)
	}
	opened, err := store.OpenAssigned(t.Context(), job, shared)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, opened); err != nil {
		t.Fatal(err)
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	ref, err := store.SaveCandidate(t.Context(), job, name, "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestFileDeliveryWaitsForPriorReceiptAndRecoversPendingRetry(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "file-delivery.sqlite")
	store := testStore(t, path, time.Hour)
	source, err := store.SaveAttachment(ctx, "source.csv", "text/csv", strings.NewReader("source"))
	if err != nil {
		t.Fatal(err)
	}
	event := openUserEvent(t, store, 99101, 99101, "Prepare the related files")
	plan := sharedFileDeliveryPlan()
	task, run, err := store.CreateTask(ctx, event.ID, "planned-files", "Deliverables", personal.TaskInput{
		Goal: "Prepare and deliver two related files", Attachments: []channel.Attachment{source},
		Jobs: fileDeliveryJobs(source.ID), FileDelivery: plan,
	})
	if err != nil {
		t.Fatal(err)
	}
	finishEvent(t, store, event, personal.TurnOutput{Silent: true}, nil)
	claimed, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimed == nil || claimed.ID != run.ID {
		t.Fatalf("ClaimRun()=(%+v,%v), want %d", claimed, err, run.ID)
	}
	shared := savePreviewCandidate(t, store, run, "batch", "shared", "first", "normalized.csv", "normalized input")
	persistArtifactReview(t, store, run, shared, subagent.ReviewAccept, false)
	second := reviewedFileCandidate(t, store, run, shared, "workbook", "details.xlsx", "workbook bytes")
	first := reviewedFileCandidate(t, store, run, shared, "report", "summary.pdf", "report bytes")

	// The second file is ready first, but no artifact or outbox item is created
	// until the declared first file is both ready and then successfully sent.
	persistArtifactReview(t, store, run, second, subagent.ReviewAccept, false)
	if next, err := store.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("ClaimDelivery with only file 2 ready=(%+v,%v), want no file", next, err)
	}
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 1, second.ID, "waiting", "", 0)
	persistArtifactReview(t, store, run, first, subagent.ReviewAccept, false)
	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "Both files were reviewed."}, ""); err != nil {
		t.Fatal(err)
	}
	if callback, err := store.ClaimEvent(ctx); err != nil || callback != nil {
		t.Fatalf("callback before first file send=(%+v,%v), want held", callback, err)
	}
	firstOutbox, err := store.ClaimDelivery(ctx)
	if err != nil || firstOutbox == nil || firstOutbox.AttachmentID == "" {
		t.Fatalf("first file ClaimDelivery()=(%+v,%v)", firstOutbox, err)
	}
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 0, first.ID, "queued", firstOutbox.AttachmentID, firstOutbox.ID)
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 1, second.ID, "waiting", "", 0)
	if callback, err := store.ClaimEvent(ctx); err != nil || callback != nil {
		t.Fatalf("callback while first file is in flight=(%+v,%v), want held", callback, err)
	}
	receipt1 := channel.Receipt{Channel: "telegram", Account: "owner", Conversation: "chat", MessageID: "first-message"}
	if err := store.UpdateDelivery(ctx, firstOutbox.ID, "sent", receipt1, "", time.Time{}); err != nil {
		t.Fatal(err)
	}

	secondOutbox, err := store.ClaimDelivery(ctx)
	if err != nil || secondOutbox == nil || secondOutbox.AttachmentID == "" || secondOutbox.ID == firstOutbox.ID {
		t.Fatalf("second file ClaimDelivery()=(%+v,%v)", secondOutbox, err)
	}
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 1, second.ID, "queued", secondOutbox.AttachmentID, secondOutbox.ID)
	if err := store.UpdateDelivery(ctx, secondOutbox.ID, "pending", channel.Receipt{}, "temporary network error", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = testStore(t, path, time.Hour)
	if err := store.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	retry, err := store.ClaimDelivery(ctx)
	if err != nil || retry == nil || retry.ID != secondOutbox.ID || retry.AttachmentID != secondOutbox.AttachmentID || retry.Attempts != 2 {
		t.Fatalf("recovered retry=(%+v,%v), want same outbox/attachment at attempt 2", retry, err)
	}
	var outboxCount, plannedAttachments int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_outbox o JOIN personal_file_delivery_items i ON i.outbox_id=o.id WHERE i.task_id=? AND i.revision=?`, task.ID, task.Revision).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_file_delivery_items WHERE task_id=? AND revision=? AND attachment_id IS NOT NULL`, task.ID, task.Revision).Scan(&plannedAttachments); err != nil {
		t.Fatal(err)
	}
	if outboxCount != 2 || plannedAttachments != 2 {
		t.Fatalf("after retry file outbox count=%d attachments=%d, want 2 and 2", outboxCount, plannedAttachments)
	}
	if err := store.UpdateDelivery(ctx, retry.ID, "sent", channel.Receipt{Channel: "telegram", Account: "owner", Conversation: "chat", MessageID: "second-message"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	callback, err := store.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.RunID != run.ID {
		t.Fatalf("callback after both receipts=(%+v,%v)", callback, err)
	}
	if _, err := store.SettleTask(ctx, callback.ID, task.ID, task.Revision, testTaskSettlement(personal.TaskCompleted, "Files delivered")); err != nil {
		t.Fatal(err)
	}
}

func TestFileDeliveryReworkKeepsPinnedVersionUntilUnsentPlanCanRebind(t *testing.T) {
	ctx := t.Context()
	store := testStore(t, filepath.Join(t.TempDir(), "file-delivery-rework.sqlite"), time.Hour)
	source, err := store.SaveAttachment(ctx, "source.csv", "text/csv", strings.NewReader("source"))
	if err != nil {
		t.Fatal(err)
	}
	event := openUserEvent(t, store, 99102, 99102, "Prepare the related files")
	task, run, err := store.CreateTask(ctx, event.ID, "planned-files", "Deliverables", personal.TaskInput{
		Goal: "Prepare and deliver two related files", Attachments: []channel.Attachment{source},
		Jobs: fileDeliveryJobs(source.ID), FileDelivery: sharedFileDeliveryPlan(),
	})
	if err != nil {
		t.Fatal(err)
	}
	finishEvent(t, store, event, personal.TurnOutput{Silent: true}, nil)
	if _, err := store.ClaimRun(ctx, personal.RunTask); err != nil {
		t.Fatal(err)
	}
	oldShared := savePreviewCandidate(t, store, run, "batch", "shared", "first", "normalized.csv", "old shared bytes")
	persistArtifactReview(t, store, run, oldShared, subagent.ReviewAccept, false)
	oldOutput := reviewedFileCandidate(t, store, run, oldShared, "report", "summary.pdf", "stale output")
	persistArtifactReview(t, store, run, oldOutput, subagent.ReviewAccept, false)
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 0, oldOutput.ID, "waiting", "", 0)

	// Rejecting the pinned shared version commits its review. Since no outbox
	// row exists yet, the plan may bind a replacement under the same identity.
	persistArtifactReview(t, store, run, oldShared, subagent.ReviewRework, true)
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 0, "", "waiting", "", 0)
	newShared := savePreviewCandidate(t, store, run, "batch", "shared", "corrected", "normalized.csv", "corrected shared bytes")
	persistArtifactReview(t, store, run, newShared, subagent.ReviewAccept, false)
	newOutput := reviewedFileCandidateAttempt(t, store, run, newShared, "report", "corrected", "summary.pdf", "corrected output")
	persistArtifactReview(t, store, run, newOutput, subagent.ReviewAccept, false)
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 0, newOutput.ID, "waiting", "", 0)

	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "Corrected output ready."}, ""); err != nil {
		t.Fatal(err)
	}
	file, err := store.ClaimDelivery(ctx)
	if err != nil || file == nil || file.AttachmentID == "" {
		t.Fatalf("ClaimDelivery()=(%+v,%v), want corrected output", file, err)
	}
	reader, err := store.OpenAttachment(ctx, file.AttachmentID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(body) != "corrected output" {
		t.Fatalf("published rework bytes=%q error=%v", body, err)
	}
	if err := store.UpdateDelivery(ctx, file.ID, "uncertain", channel.Receipt{}, "remote outcome unknown", time.Now()); err != nil {
		t.Fatal(err)
	}
	if next, err := store.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("uncertain planned file retried=(%+v,%v), want no delivery", next, err)
	}
	callback, err := store.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.RunID != run.ID {
		t.Fatalf("callback after uncertain file=(%+v,%v)", callback, err)
	}
	if _, err := store.SettleTask(ctx, callback.ID, task.ID, task.Revision, testTaskSettlement(personal.TaskCompleted, "must not count uncertain")); err == nil {
		t.Fatal("uncertain file delivery was accepted as a successful receipt")
	}

	other := openUserEvent(t, store, 99103, 99103, "unrelated response")
	finishEvent(t, store, other, personal.TurnOutput{Text: "unrelated"}, []string{"unrelated"})
	unrelated, err := store.ClaimDelivery(ctx)
	if err != nil || unrelated == nil || unrelated.EventID != other.ID || unrelated.Text != "unrelated" {
		t.Fatalf("unrelated outbox blocked by terminal file=(%+v,%v)", unrelated, err)
	}
}

func TestRecoverMarksPlannedFileOutcomeUncertainAndDoesNotAdvance(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "file-delivery-uncertain.sqlite")
	store := testStore(t, path, time.Hour)
	event := openUserEvent(t, store, 99104, 99104, "Send the report")
	task := createReportFileTask(t, store, event.ID)
	finishEvent(t, store, event, personal.TurnOutput{Silent: true}, nil)
	run, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("ClaimRun()=(%+v,%v)", run, err)
	}
	ref := savePreviewCandidate(t, store, *run, "batch", "report", "first", "report.csv", "report bytes")
	persistArtifactReview(t, store, *run, ref, subagent.ReviewAccept, false)
	if err := store.FinishStage(ctx, run.ID, personal.StageResult{Summary: "Report ready."}, ""); err != nil {
		t.Fatal(err)
	}
	inflight, err := store.ClaimDelivery(ctx)
	if err != nil || inflight == nil || inflight.AttachmentID == "" {
		t.Fatalf("ClaimDelivery()=(%+v,%v)", inflight, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = testStore(t, path, time.Hour)
	if err := store.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	assertFileDeliveryItem(t, store, task.ID, task.Revision, 0, ref.ID, "uncertain", inflight.AttachmentID, inflight.ID)
	if next, err := store.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("uncertain send retried=(%+v,%v), want no duplicate", next, err)
	}
}

func assertFileDeliveryItem(t *testing.T, store *Store, taskID, revision int64, ordinal int, artifactID, status, attachmentID string, outboxID int64) {
	t.Helper()
	var gotArtifact, gotAttachment, gotStatus string
	var gotOutbox sql.NullInt64
	if err := store.db.QueryRowContext(t.Context(), `SELECT COALESCE(artifact_id,''),COALESCE(attachment_id,''),status,outbox_id
		FROM personal_file_delivery_items WHERE task_id=? AND revision=? AND ordinal=?`, taskID, revision, ordinal).
		Scan(&gotArtifact, &gotAttachment, &gotStatus, &gotOutbox); err != nil {
		t.Fatal(err)
	}
	if gotArtifact != artifactID || gotAttachment != attachmentID || gotStatus != status || gotOutbox.Int64 != outboxID {
		t.Fatalf("file item %d=(artifact %q attachment %q status %q outbox %d), want %q %q %q %d",
			ordinal, gotArtifact, gotAttachment, gotStatus, gotOutbox.Int64, artifactID, attachmentID, status, outboxID)
	}
}
