package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
)

func savePreviewCandidate(t *testing.T, store *Store, run personal.Run, batch, key, attempt, name, body string) sandboxartifact.Ref {
	t.Helper()
	job := sandboxartifact.Job{
		Image: "sha256:image", TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision,
		Batch: batch, Key: key, Attempt: attempt,
	}
	ref, err := store.SaveCandidate(context.Background(), job, name, "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func persistArtifactReview(t *testing.T, store *Store, run personal.Run, ref sandboxartifact.Ref, action subagent.ReviewAction, supersedes bool) {
	t.Helper()
	err := store.PersistDelegationReviews(context.Background(), []subagent.ReviewRecord{{
		RunID: run.ID, TaskID: run.TaskID, Revision: run.Revision, BatchID: ref.Producer.Batch, JobKey: ref.Producer.Key,
		Artifacts: []sandboxartifact.Ref{ref}, Decision: subagent.ReviewDecision{JobKey: ref.Producer.Key, Action: action, Checked: "candidate bytes and source were checked"},
		Supersedes: supersedes,
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func previewCommitInput(run personal.Run, request personal.DelegationPreviewRequest, refs ...sandboxartifact.Ref) personal.DelegationPreviewCommit {
	text := "已核验的结果已附上。"
	chunks, _ := channel.PrepareText(text)
	return personal.DelegationPreviewCommit{
		RequestID: request.ID, TaskID: run.TaskID, Revision: run.Revision, RunID: run.ID,
		Artifacts: refs, Evidence: json.RawMessage(`{"results":[{"id":"verified"}]}`),
		Reply: personal.DeliveryDraft{Text: text, Attachments: []string{}}, Chunks: chunks,
	}
}

func countPreviewRows(t *testing.T, store *Store, requestID int64) (attachments, snapshots, outbox int) {
	t.Helper()
	ctx := context.Background()
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_delegation_preview_artifacts WHERE request_id=?`, requestID).Scan(&attachments); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_delegation_preview_snapshots WHERE request_id=?`, requestID).Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_outbox o JOIN personal_delivery_intents d ON d.id=o.delivery_id
		JOIN personal_delegation_preview_snapshots p ON p.delivery_id=d.id WHERE p.request_id=?`, requestID).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	return attachments, snapshots, outbox
}

func TestDelegationPreviewArtifactCommitRollsBackFilesAndReplays(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.sqlite")
	store := testStore(t, path, time.Hour)
	run, event, request := previewFixture(t, store)
	ref := savePreviewCandidate(t, store, run, "batch-a", "job-a", "attempt-a", "report.txt", "accepted candidate")
	persistArtifactReview(t, store, run, ref, subagent.ReviewAccept, false)

	// The database authenticates the complete persisted Ref, not caller metadata.
	forged := ref
	forged.Name = "forged.txt"
	if _, err := store.CommitDelegationPreview(ctx, previewCommitInput(run, request, forged)); err == nil {
		t.Fatal("preview accepted artifact metadata that did not match the stored candidate")
	}
	if linked, snapshots, outbox := countPreviewRows(t, store, request.ID); linked != 0 || snapshots != 0 || outbox != 0 {
		t.Fatalf("forged ref left linked=%d snapshots=%d outbox=%d", linked, snapshots, outbox)
	}

	// Force the failure after the staged file was renamed, while all SQL work is
	// still in the preview transaction. Rollback must remove the published file.
	trigger := fmt.Sprintf(`CREATE TRIGGER reject_preview_delivery BEFORE INSERT ON personal_outbox
		WHEN (SELECT event_id FROM personal_delivery_intents WHERE id=NEW.delivery_id)=%d
		BEGIN SELECT RAISE(ABORT,'test preview delivery failure'); END`, event.ID)
	if _, err := store.db.ExecContext(ctx, trigger); err != nil {
		t.Fatal(err)
	}
	input := previewCommitInput(run, request, ref)
	if _, err := store.CommitDelegationPreview(ctx, input); err == nil {
		t.Fatal("preview commit succeeded despite rejected outbox insert")
	}
	if linked, snapshots, outbox := countPreviewRows(t, store, request.ID); linked != 0 || snapshots != 0 || outbox != 0 {
		t.Fatalf("failed commit left linked=%d snapshots=%d outbox=%d", linked, snapshots, outbox)
	}
	attachmentCount, err := store.db.QueryContext(ctx, `SELECT id FROM personal_attachments WHERE name=?`, ref.Name)
	if err != nil {
		t.Fatal(err)
	}
	if attachmentCount.Next() {
		attachmentCount.Close()
		t.Fatal("failed commit left a visible attachment record")
	}
	if err := attachmentCount.Close(); err != nil {
		t.Fatal(err)
	}
	dir, err := store.attachmentDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("failed commit left attachment files: %+v", files)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER reject_preview_delivery`); err != nil {
		t.Fatal(err)
	}

	snapshot, err := store.CommitDelegationPreview(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	var attachmentID string
	if err := store.db.QueryRowContext(ctx, `SELECT attachment_id FROM personal_delegation_preview_artifacts WHERE request_id=? AND artifact_id=?`, request.ID, ref.ID).Scan(&attachmentID); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	retry, err := reopened.CommitDelegationPreview(ctx, input)
	if err != nil || retry.ID != snapshot.ID || retry.DeliveryID != snapshot.DeliveryID {
		t.Fatalf("preview retry after reopen=(%+v,%v), want original snapshot and delivery", retry, err)
	}
	file, err := reopened.OpenAttachment(ctx, attachmentID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil || string(got) != "accepted candidate" {
		t.Fatalf("reopened attachment bytes=%q error=%v", got, err)
	}
	if linked, snapshots, outbox := countPreviewRows(t, reopened, request.ID); linked != 1 || snapshots != 1 || outbox != 2 {
		t.Fatalf("successful replay totals linked=%d snapshots=%d outbox=%d, want 1, 1, 2", linked, snapshots, outbox)
	}
}

func TestDelegationPreviewRejectsArtifactWithInvalidatedUpstream(t *testing.T) {
	ctx := context.Background()
	store := testStore(t, ":memory:", time.Hour)
	run, _, request := previewFixture(t, store)
	upstream := savePreviewCandidate(t, store, run, "batch-a", "job-a", "attempt-a", "source.txt", "source")
	persistArtifactReview(t, store, run, upstream, subagent.ReviewAccept, false)

	consumer := sandboxartifact.Job{
		Image: "sha256:image", TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision,
		Batch: "batch-b", Key: "job-b", Attempt: "attempt-b",
	}
	if err := store.BindInput(ctx, consumer, upstream); err != nil {
		t.Fatal(err)
	}
	opened, err := store.OpenAssigned(ctx, consumer, upstream)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, opened); err != nil {
		t.Fatal(err)
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	child, err := store.SaveCandidate(ctx, consumer, "derived.txt", "text/plain", strings.NewReader("derived"))
	if err != nil {
		t.Fatal(err)
	}
	persistArtifactReview(t, store, run, child, subagent.ReviewAccept, false)

	// A later rework invalidates the previously accepted input version. The
	// derived candidate remains stored but can no longer be promoted.
	persistArtifactReview(t, store, run, upstream, subagent.ReviewRework, true)
	var review string
	if err := store.db.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts WHERE id=?`, upstream.ID).Scan(&review); err != nil || review != string(sandboxartifact.Rejected) {
		t.Fatalf("reworked upstream review=(%q,%v), want rejected", review, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts WHERE id=?`, child.ID).Scan(&review); err != nil || review != string(sandboxartifact.Rejected) {
		t.Fatalf("invalidated child review=(%q,%v), want rejected", review, err)
	}
	persistArtifactReview(t, store, run, child, subagent.ReviewRework, true)
	if _, err := store.CommitDelegationPreview(ctx, previewCommitInput(run, request, child)); err == nil {
		t.Fatal("preview promoted an accepted child whose upstream version was invalidated")
	}
	foreignRun := createRunningTask(t, store, "foreign artifact task", personal.TaskInput{Goal: "Check a foreign candidate"})
	foreign := savePreviewCandidate(t, store, foreignRun, "batch-x", "job-x", "attempt-x", "foreign.txt", "foreign")
	persistArtifactReview(t, store, foreignRun, foreign, subagent.ReviewAccept, false)
	if _, err := store.CommitDelegationPreview(ctx, previewCommitInput(run, request, foreign)); err == nil {
		t.Fatal("preview promoted an accepted artifact from another task run")
	}
	if linked, snapshots, outbox := countPreviewRows(t, store, request.ID); linked != 0 || snapshots != 0 || outbox != 0 {
		t.Fatalf("invalidated lineage left linked=%d snapshots=%d outbox=%d", linked, snapshots, outbox)
	}
	files, err := os.ReadDir(filepath.Join(store.db.attachmentDir, "attachments-"+mustIdentity(t, store)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("invalidated lineage left attachment files: %+v", files)
	}
}

func TestPersistDelegationReviewsRollsBackEveryCandidateState(t *testing.T) {
	ctx := context.Background()
	store := testStore(t, ":memory:", time.Hour)
	run, _, _ := previewFixture(t, store)
	first := savePreviewCandidate(t, store, run, "batch-a", "job-a", "attempt-a", "first.txt", "first")
	second := savePreviewCandidate(t, store, run, "batch-a", "job-b", "attempt-b", "second.txt", "second")
	forged := second
	forged.SHA256 = strings.Repeat("0", len(second.SHA256))
	decision := func(ref sandboxartifact.Ref) subagent.ReviewRecord {
		return subagent.ReviewRecord{
			RunID: run.ID, TaskID: run.TaskID, Revision: run.Revision, BatchID: ref.Producer.Batch, JobKey: ref.Producer.Key,
			Artifacts: []sandboxartifact.Ref{ref}, Decision: subagent.ReviewDecision{JobKey: ref.Producer.Key, Action: subagent.ReviewAccept, Checked: "reviewed"},
		}
	}
	if err := store.PersistDelegationReviews(ctx, []subagent.ReviewRecord{decision(first), decision(forged)}); err == nil {
		t.Fatal("review transaction accepted a forged candidate Ref")
	}
	for _, ref := range []sandboxartifact.Ref{first, second} {
		var review string
		if err := store.db.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts WHERE id=?`, ref.ID).Scan(&review); err != nil || review != string(sandboxartifact.Pending) {
			t.Fatalf("candidate %s state=(%q,%v), want pending after rollback", ref.ID, review, err)
		}
	}
}

func mustIdentity(t *testing.T, store *Store) string {
	t.Helper()
	id, err := store.Identity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return id
}
