package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit/previewcrash"
	"kagari/internal/personal/subagent"
)

const (
	attachmentCrashChildEnv   = "KAGARI_ATTACHMENT_CRASH_CHILD"
	attachmentCrashPayloadEnv = "KAGARI_ATTACHMENT_CRASH_PAYLOAD"
)

type attachmentCrashPayload struct {
	DatabasePath string                           `json:"database_path"`
	EventID      int64                            `json:"event_id"`
	Commit       personal.DelegationPreviewCommit `json:"commit"`
}

func TestDelegationPreviewAttachmentCrashHelper(t *testing.T) {
	if os.Getenv(attachmentCrashChildEnv) != "1" {
		return
	}
	var payload attachmentCrashPayload
	if err := json.Unmarshal([]byte(os.Getenv(attachmentCrashPayloadEnv)), &payload); err != nil {
		t.Fatal(err)
	}
	previewcrash.Arm(t, payload.DatabasePath, payload.EventID)
	store, err := NewStore(payload.DatabasePath, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	chunks, err := channel.PrepareText(payload.Commit.Reply.Text)
	if err != nil {
		t.Fatal(err)
	}
	payload.Commit.Chunks = chunks
	if _, err := store.CommitDelegationPreview(t.Context(), payload.Commit); err != nil {
		t.Fatal(err)
	}
	t.Fatal("CommitDelegationPreview returned without reaching the crash barrier")
}

func TestDelegationPreviewAttachmentCrashRecoveryRemovesOrphan(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.sqlite")
	store := testStore(t, path, time.Hour)
	run, event, request := previewFixture(t, store)

	keptBytes := "delivered before the interrupted preview transaction"
	kept, err := store.SaveAttachment(ctx, "already-delivered.txt", "text/plain", strings.NewReader(keptBytes))
	if err != nil {
		t.Fatal(err)
	}
	const acknowledgement = "原附件已交付。"
	finishEvent(t, store, event, personal.TurnOutput{Text: acknowledgement, Attachments: []string{kept.ID}}, nil)
	receipt := channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "preserved-remote-attachment"}
	var keptOutboxID int64
	for part := 0; part < 2; part++ {
		outgoing, err := store.ClaimDelivery(ctx)
		if err != nil || outgoing == nil {
			t.Fatalf("ClaimDelivery()=(%+v,%v), want original text and attachment", outgoing, err)
		}
		if outgoing.AttachmentID == kept.ID {
			if keptOutboxID != 0 {
				t.Fatal("original attachment was claimed more than once")
			}
			keptOutboxID = outgoing.ID
			if err := store.UpdateDelivery(ctx, outgoing.ID, "sent", receipt, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if outgoing.AttachmentID != "" || outgoing.Text != acknowledgement {
			t.Fatalf("unexpected original delivery part: %+v", outgoing)
		}
		if err := store.UpdateDelivery(ctx, outgoing.ID, "sent", channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "preserved-remote-text"}, "", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if keptOutboxID == 0 {
		t.Fatal("original attachment outbox row was not delivered")
	}
	if next, err := store.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("ClaimDelivery() after original delivery=(%+v,%v), want empty outbox", next, err)
	}

	const candidateBytes = "accepted candidate bytes for the interrupted preview"
	ref := savePreviewCandidate(t, store, run, "crash-batch", "crash-job", "crash-attempt", "preview.txt", candidateBytes)
	persistArtifactReview(t, store, run, ref, subagent.ReviewAccept, false)
	attachmentDir, err := store.attachmentDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	payload := attachmentCrashPayload{
		DatabasePath: path,
		EventID:      event.ID,
		Commit:       previewCommitInput(run, request, ref),
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(childCtx, executable, "-test.run=^TestDelegationPreviewAttachmentCrashHelper$")
	command.Env = append(os.Environ(), attachmentCrashChildEnv+"=1", attachmentCrashPayloadEnv+"="+string(payloadBytes))
	output, err := command.CombinedOutput()
	previewcrash.RequireSIGKILL(t, childCtx, err, output)

	// The SQLite trigger fires after the staged file is renamed and its directory
	// synced, but before the INSERT and surrounding preview transaction commit.
	files, err := os.ReadDir(attachmentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files after crash=%+v, want retained and orphan files", files)
	}
	orphanID := ""
	foundKept := false
	for _, file := range files {
		if file.Name() == kept.ID+".bin" {
			foundKept = true
			continue
		}
		if !strings.HasSuffix(file.Name(), ".bin") {
			t.Fatalf("unexpected attachment file after crash: %q", file.Name())
		}
		orphanID = strings.TrimSuffix(file.Name(), ".bin")
	}
	if !foundKept || len(orphanID) != 32 || orphanID == kept.ID {
		t.Fatalf("orphan attachment ID=%q, want a new 32-character ID", orphanID)
	}
	orphanBytes, err := os.ReadFile(filepath.Join(attachmentDir, orphanID+".bin"))
	if err != nil || string(orphanBytes) != candidateBytes {
		t.Fatalf("orphan bytes=%q error=%v", orphanBytes, err)
	}
	recovered, err := NewStore(path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recovered.Close() })
	// NewStore lets SQLite roll back the interrupted journal. Check that only
	// pre-crash rows are visible before the application's Recover runs.
	assertAttachmentCrashDatabaseState(t, recovered.db, request.ID, kept.ID, keptOutboxID, receipt)
	if err := recovered.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(attachmentDir, orphanID+".bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan attachment after Recover: %v, want removed", err)
	}
	assertOnlyKeptAttachmentFile(t, attachmentDir, kept.ID)
	keptReader, err := recovered.OpenAttachment(ctx, kept.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := io.ReadAll(keptReader)
	if closeErr := keptReader.Close(); err == nil {
		err = closeErr
	}
	if err != nil || string(gotBytes) != keptBytes {
		t.Fatalf("retained attachment bytes=%q error=%v", gotBytes, err)
	}
	if err := recovered.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	assertOnlyKeptAttachmentFile(t, attachmentDir, kept.ID)
	assertAttachmentCrashDatabaseState(t, recovered.db, request.ID, kept.ID, keptOutboxID, receipt)
	if next, err := recovered.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("ClaimDelivery after recovery=(%+v,%v), want no duplicate delivery", next, err)
	}
}

func assertOnlyKeptAttachmentFile(t *testing.T, dir, attachmentID string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != attachmentID+".bin" {
		t.Fatalf("attachment directory=(%+v,%v), want only %s.bin", files, err, attachmentID)
	}
}

func assertAttachmentCrashDatabaseState(t *testing.T, db *database, requestID int64, keptAttachmentID string, keptOutboxID int64, receipt channel.Receipt) {
	t.Helper()
	var outboxes, attachments, snapshots, previewArtifacts int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM personal_outbox`).Scan(&outboxes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM personal_attachments`).Scan(&attachments); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM personal_delegation_preview_snapshots`).Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM personal_delegation_preview_artifacts`).Scan(&previewArtifacts); err != nil {
		t.Fatal(err)
	}
	if outboxes != 2 || attachments != 1 || snapshots != 0 || previewArtifacts != 0 {
		t.Fatalf("transaction-visible counts: outboxes=%d attachments=%d snapshots=%d preview-artifacts=%d, want 2, 1, 0, 0", outboxes, attachments, snapshots, previewArtifacts)
	}
	var requestStatus string
	if err := db.QueryRowContext(context.Background(), `SELECT status FROM personal_delegation_preview_requests WHERE id=?`, requestID).Scan(&requestStatus); err != nil || requestStatus != string(personal.DelegationPreviewPending) {
		t.Fatalf("preview request status=(%q,%v), want pending", requestStatus, err)
	}
	var storedAttachmentID, status, receiptChannel, receiptAccount, receiptConversation, receiptMessageID string
	var attempts int
	if err := db.QueryRowContext(context.Background(), `SELECT attachment_id,status,attempts,receipt_channel,receipt_account,receipt_conversation,receipt_message_id
		FROM personal_outbox WHERE id=?`, keptOutboxID).
		Scan(&storedAttachmentID, &status, &attempts, &receiptChannel, &receiptAccount, &receiptConversation, &receiptMessageID); err != nil {
		t.Fatal(err)
	}
	if storedAttachmentID != keptAttachmentID || status != "sent" || attempts != 1 ||
		receiptChannel != receipt.Channel || receiptAccount != receipt.Account ||
		receiptConversation != receipt.Conversation || receiptMessageID != receipt.MessageID {
		t.Fatalf("kept outbox row=(attachment %q status %q attempts %d receipt %+v), want attachment %q sent once with receipt %+v",
			storedAttachmentID, status, attempts,
			channel.Receipt{Channel: receiptChannel, Account: receiptAccount, Conversation: receiptConversation, MessageID: receiptMessageID}, keptAttachmentID, receipt)
	}
}
