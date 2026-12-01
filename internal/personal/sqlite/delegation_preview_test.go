package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/textpage"
)

func previewFixture(t *testing.T, s *Store) (personal.Run, personal.Event, personal.DelegationPreviewRequest) {
	t.Helper()
	ctx := context.Background()
	run := createRunningTask(t, s, "preview-fixture", personal.TaskInput{Goal: "Compare the materials", Context: "Check four branches while one continues"})
	seq := runningTaskEventSequence.Add(1)
	event := openUserEvent(t, s, 2_000_000+seq, 2_000_000+seq, "把已核验的部分先发我")
	request, created, err := s.RequestDelegationPreview(ctx, event.ID, run.TaskID, run.Revision, run.ID)
	if err != nil || !created || request.Status != personal.DelegationPreviewPending {
		t.Fatalf("RequestDelegationPreview()=(%+v,%v,%v)", request, created, err)
	}
	return run, event, request
}

func TestDelegationPreviewPersistsEvidenceAndDeliveryWhileRunContinues(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.sqlite")
	s := testStore(t, path, time.Hour)
	run, event, request := previewFixture(t, s)

	replayed, created, err := s.RequestDelegationPreview(ctx, event.ID, run.TaskID, run.Revision, run.ID)
	if err != nil || created || replayed.ID != request.ID {
		t.Fatalf("duplicate request=(%+v,%v,%v), want original request %d", replayed, created, err, request.ID)
	}
	deferred, err := s.CanDeferReply(ctx, event.ID)
	if err != nil || !deferred {
		t.Fatalf("CanDeferReply()=(%v,%v), want registered preview to let the user turn finish", deferred, err)
	}
	pending, err := s.PendingDelegationPreviews(ctx, run.TaskID, run.Revision, run.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != request.ID {
		t.Fatalf("PendingDelegationPreviews()=(%+v,%v)", pending, err)
	}
	if first, err := s.CheckEmptyDelegationPreview(ctx, request.ID); err != nil || !first {
		t.Fatalf("first empty check=(%v,%v), want candidate", first, err)
	}
	if first, err := s.CheckEmptyDelegationPreview(ctx, request.ID); err != nil || first {
		t.Fatalf("repeated empty check=(%v,%v), want already checked", first, err)
	}

	// The user event can complete before the background Run has a result.
	finishEvent(t, s, event, personal.TurnOutput{Text: "收到，核验出可交付的部分后我会补发。"}, nil)
	var eventStatus personal.EventStatus
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM personal_events WHERE id=?`, event.ID).Scan(&eventStatus); err != nil || eventStatus != personal.EventCompleted {
		t.Fatalf("request event status=(%q,%v), want completed", eventStatus, err)
	}
	active, err := s.Run(ctx, run.ID)
	if err != nil || active == nil || active.Status != personal.RunRunning {
		t.Fatalf("run before preview commit=(%+v,%v), want running", active, err)
	}

	evidenceText := `{"results":[{"key":"A","accepted":true,"evidence":"` + strings.Repeat("原文依据", 80) + `"}]}`
	evidence := json.RawMessage(evidenceText)
	reply := personal.DeliveryDraft{Text: "四项已核验并交付，另有一项仍在运行。", Attachments: []string{}}
	chunks, err := channel.PrepareText(reply.Text)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.CommitDelegationPreview(ctx, personal.DelegationPreviewCommit{
		RequestID: request.ID, TaskID: run.TaskID, Revision: run.Revision, RunID: run.ID,
		Evidence: evidence, Reply: reply, Chunks: chunks,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Once committed, retries return the saved snapshot and cannot add another
	// snapshot or delivery, even if the retry payload has since changed.
	retry, err := s.CommitDelegationPreview(ctx, personal.DelegationPreviewCommit{RequestID: request.ID, TaskID: run.TaskID, Revision: run.Revision, RunID: run.ID})
	if err != nil || retry.ID != snapshot.ID || retry.DeliveryID != snapshot.DeliveryID {
		t.Fatalf("commit retry=(%+v,%v), want snapshot %d and delivery %d", retry, err, snapshot.ID, snapshot.DeliveryID)
	}
	active, err = s.Run(ctx, run.ID)
	if err != nil || active == nil || active.Status != personal.RunRunning {
		t.Fatalf("run after preview commit=(%+v,%v), want original run still running", active, err)
	}
	var boundRunID int64
	if err := s.db.QueryRowContext(ctx, `SELECT run_id FROM personal_delivery_scopes WHERE delivery_id=?`, snapshot.DeliveryID).Scan(&boundRunID); err != nil || boundRunID != run.ID {
		t.Fatalf("preview delivery run scope=%d error=%v, want %d", boundRunID, err, run.ID)
	}
	var snapshots, intents int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_delegation_preview_snapshots WHERE request_id=?`, request.ID).Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_delivery_intents WHERE event_id=? AND purpose='result'`, event.ID).Scan(&intents); err != nil {
		t.Fatal(err)
	}
	if snapshots != 1 || intents != 2 { // original acknowledgment plus one preview notice
		t.Fatalf("snapshot count=%d result-intent count=%d, want 1 and 2", snapshots, intents)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE personal_delegation_preview_snapshots SET evidence_json='{}' WHERE id=?`, snapshot.ID); err == nil {
		t.Fatal("committed preview evidence accepted an update")
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ack, err := s.ClaimDelivery(ctx)
	if err != nil || ack == nil || ack.EventID != event.ID || !strings.Contains(ack.Text, "收到") {
		t.Fatalf("recovered acknowledgment=(%+v,%v)", ack, err)
	}
	if err := s.UpdateDelivery(ctx, ack.ID, "sent", channel.Receipt{MessageID: "ack"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	delivery, err := s.ClaimDelivery(ctx)
	if err != nil || delivery == nil || delivery.EventID != event.ID || delivery.DeliveryID != snapshot.DeliveryID || delivery.Text != reply.Text {
		t.Fatalf("recovered preview delivery=(%+v,%v), want saved delivery %d", delivery, err, snapshot.DeliveryID)
	}
	if err := s.UpdateDelivery(ctx, delivery.ID, "sent", channel.Receipt{MessageID: "preview"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}

	// A later user turn can discover the saved snapshot by Task ID and continue
	// reading its immutable JSON through versioned rune pages.
	seq := runningTaskEventSequence.Add(1)
	readerEvent := openUserEvent(t, s, 3_000_000+seq, 3_000_000+seq, "读取刚才的提前结果")
	listed, err := s.ListDelegationPreviews(ctx, personal.ReadScope{EventID: readerEvent.ID}, personal.DelegationPreviewQuery{TaskID: run.TaskID, Limit: 5})
	if err != nil || len(listed.Items) != 1 || listed.Items[0].ID != snapshot.ID {
		t.Fatalf("ListDelegationPreviews()=(%+v,%v), want snapshot %d", listed, err, snapshot.ID)
	}
	first, err := s.ReadDelegationPreview(ctx, personal.ReadScope{EventID: readerEvent.ID}, snapshot.ID, textpage.Request{Limit: 50})
	if err != nil || first.Snapshot.ID != snapshot.ID || !first.Page.HasMore {
		t.Fatalf("first preview page=(%+v,%v), want snapshot %d with more text", first, err, snapshot.ID)
	}
	next, err := s.ReadDelegationPreview(ctx, personal.ReadScope{EventID: readerEvent.ID}, snapshot.ID, textpage.Request{
		Offset: first.Page.End, Limit: 30, Version: first.Page.Version,
	})
	if err != nil || next.Page.Offset != first.Page.End || !strings.Contains(first.Page.Text+next.Page.Text, "原文依据") {
		t.Fatalf("second preview page=(%+v,%v), want saved evidence", next, err)
	}
	finishEvent(t, s, readerEvent, personal.TurnOutput{Text: "已读取。"}, nil)

	// The normal task callback can also inspect the same Task's prior snapshot.
	if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "All five branches were reviewed."}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := s.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask || callback.TaskID != run.TaskID {
		t.Fatalf("task callback=(%+v,%v), want Task %d callback", callback, err, run.TaskID)
	}
	callbackPage, err := s.ReadDelegationPreview(ctx, personal.ReadScope{EventID: callback.ID}, snapshot.ID, textpage.Request{Limit: 20})
	if err != nil || callbackPage.Snapshot.ID != snapshot.ID {
		t.Fatalf("callback preview read=(%+v,%v), want snapshot %d", callbackPage, err, snapshot.ID)
	}
}

func TestDelegationPreviewRequestSurvivesSameRunRecoveryAndExpiresAtFinish(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.sqlite")
	s := testStore(t, path, time.Hour)
	run, _, request := previewFixture(t, s)
	if first, err := s.CheckEmptyDelegationPreview(ctx, request.ID); err != nil || !first {
		t.Fatalf("first empty check=(%v,%v)", first, err)
	}
	if err := s.Close(); err != nil {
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
	var status personal.DelegationPreviewRequestStatus
	var checked int
	if err := reopened.db.QueryRowContext(ctx, `SELECT status,checked_empty FROM personal_delegation_preview_requests WHERE id=?`, request.ID).
		Scan(&status, &checked); err != nil || status != personal.DelegationPreviewPending || checked != 1 {
		t.Fatalf("recovered preview request=(%q,%d,%v), want pending checked candidate", status, checked, err)
	}
	reclaimed, err := reopened.ClaimRun(ctx, personal.RunTask)
	if err != nil || reclaimed == nil || reclaimed.ID != run.ID {
		t.Fatalf("reclaimed Run=(%+v,%v), want same Run %d", reclaimed, err, run.ID)
	}
	pending, err := reopened.PendingDelegationPreviews(ctx, run.TaskID, run.Revision, run.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != request.ID || !pending[0].CheckedEmpty {
		t.Fatalf("reclaimed Run preview requests=(%+v,%v), want persisted candidate", pending, err)
	}
	if first, err := reopened.CheckEmptyDelegationPreview(ctx, request.ID); err != nil || first {
		t.Fatalf("second empty check after recovery=(%v,%v), want already checked", first, err)
	}

	if err := reopened.FinishStage(ctx, run.ID, personal.StageResult{Summary: "Stage finished without a preview."}, ""); err != nil {
		t.Fatal(err)
	}
	if err := reopened.db.QueryRowContext(ctx, `SELECT status FROM personal_delegation_preview_requests WHERE id=?`, request.ID).Scan(&status); err != nil || status != personal.DelegationPreviewInvalid {
		t.Fatalf("terminal preview request status=(%q,%v), want invalid", status, err)
	}
	if _, err := reopened.CommitDelegationPreview(ctx, personal.DelegationPreviewCommit{RequestID: request.ID, TaskID: run.TaskID, Revision: run.Revision, RunID: run.ID}); !errors.Is(err, personal.ErrDelegationPreviewInactive) {
		t.Fatalf("commit after Run ended returned %v, want inactive-run error", err)
	}
}

func TestDelegationPreviewCommitRejectsAnotherRun(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Hour)
	first := createRunningTask(t, s, "preview-first", personal.TaskInput{Goal: "First task"})
	second := createRunningTask(t, s, "preview-second", personal.TaskInput{Goal: "Second task"})
	seq := runningTaskEventSequence.Add(1)
	event := openUserEvent(t, s, 5_000_000+seq, 5_000_000+seq, "先交付第一项")
	request, _, err := s.RequestDelegationPreview(ctx, event.ID, first.TaskID, first.Revision, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitDelegationPreview(ctx, personal.DelegationPreviewCommit{
		RequestID: request.ID, TaskID: second.TaskID, Revision: second.Revision, RunID: second.ID,
		Evidence: json.RawMessage(`{"result":"wrong run"}`), Reply: personal.DeliveryDraft{Text: "wrong run"}, Chunks: []string{"wrong run"},
	}); !errors.Is(err, personal.ErrDelegationPreviewInactive) {
		t.Fatalf("cross-Run commit returned %v, want inactive-run error", err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_delegation_preview_snapshots`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cross-Run commit wrote %d snapshots (%v), want none", count, err)
	}
}

func TestPendingDelegationPreviewCarriesBoundedRequestText(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Hour)
	run := createRunningTask(t, s, "preview-text", personal.TaskInput{Goal: "Compare materials"})
	text := strings.Repeat("请先看", 800)
	seq := runningTaskEventSequence.Add(1)
	event := openUserEvent(t, s, 5_000_000+seq, 5_000_000+seq, text)
	request, _, err := s.RequestDelegationPreview(ctx, event.ID, run.TaskID, run.Revision, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingDelegationPreviews(ctx, run.TaskID, run.Revision, run.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != request.ID {
		t.Fatalf("PendingDelegationPreviews()=(%+v,%v)", pending, err)
	}
	if !pending[0].TextTruncated || utf8.RuneCountInString(pending[0].Text) != maxDelegationPreviewRequestTextRunes {
		t.Fatalf("pending request text is %d runes, truncated=%v; want bounded %d-rune excerpt", utf8.RuneCountInString(pending[0].Text), pending[0].TextTruncated, maxDelegationPreviewRequestTextRunes)
	}
	var original string
	if err := s.db.QueryRowContext(ctx, `SELECT text FROM personal_events WHERE id=?`, event.ID).Scan(&original); err != nil || original != text {
		t.Fatalf("source event text changed=(%d runes,%v), want original %d runes", utf8.RuneCountInString(original), err, utf8.RuneCountInString(text))
	}
}
