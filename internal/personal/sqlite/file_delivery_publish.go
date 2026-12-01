package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
)

type fileDeliveryItem struct {
	ordinal      int
	artifactID   string
	attachmentID string
	deliveryID   int64
	outboxID     int64
	status       string
	detail       string
	job          string
	name         string
}

func scanFileDeliveryItem(row scanner) (fileDeliveryItem, error) {
	var item fileDeliveryItem
	err := row.Scan(&item.ordinal, &item.artifactID, &item.attachmentID, &item.deliveryID,
		&item.outboxID, &item.status, &item.detail, &item.job, &item.name)
	return item, err
}

const eligibleFileDeliveryFilter = `i.status='waiting' AND i.artifact_id IS NOT NULL
	AND t.revision=i.revision AND t.status NOT IN ('cancelled','waiting_budget','completed','failed')
	AND COALESCE((SELECT action FROM personal_delivery_controls c WHERE c.target_task_id=i.task_id
		AND c.action IN ('stop','resume') ORDER BY c.id DESC LIMIT 1),'')<>'stop'
	AND NOT EXISTS (
		WITH RECURSIVE lineage(id) AS (
			VALUES(i.artifact_id) UNION SELECT d.input_id FROM personal_sandbox_dependencies d JOIN lineage l ON d.output_id=l.id
		)
		SELECT 1 FROM lineage JOIN personal_sandbox_artifacts a ON a.id=lineage.id WHERE a.review<>'accepted'
	)
	AND NOT EXISTS (SELECT 1 FROM personal_file_delivery_items active
		WHERE active.task_id=i.task_id AND active.revision=i.revision AND active.status='queued')
	AND NOT EXISTS (SELECT 1 FROM personal_file_delivery_items prior
		LEFT JOIN personal_outbox o ON o.id=prior.outbox_id
		WHERE prior.task_id=i.task_id AND prior.revision=i.revision AND prior.ordinal<i.ordinal
		AND (prior.status<>'sent' OR o.status<>'sent' OR o.attempts<=0 OR o.receipt_channel='' OR
			o.receipt_account='' OR o.receipt_conversation='' OR
			(o.receipt_channel='telegram' AND o.receipt_message_id='')))`

func fileDeliveryImportNeeded(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var needed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM personal_file_delivery_plans p
		JOIN personal_file_delivery_items i ON i.task_id=p.task_id AND i.revision=p.revision
		JOIN personal_tasks t ON t.id=p.task_id
		WHERE `+eligibleFileDeliveryFilter+`
	)`).Scan(&needed)
	return needed, err
}

func (s *Store) materializeNextFileDeliveryTx(ctx context.Context, tx *sql.Tx, dir string) (*stagedAttachment, error) {
	var plan fileDeliveryPlanRow
	var item fileDeliveryItem
	err := tx.QueryRowContext(ctx, `SELECT p.task_id,p.revision,p.source_run_id,p.event_id,p.plan_json,
		COALESCE(p.shared_artifact_id,''),i.ordinal,COALESCE(i.artifact_id,''),COALESCE(i.attachment_id,''),
		COALESCE(i.delivery_id,0),COALESCE(i.outbox_id,0),i.status,i.detail,i.job,i.name
		FROM personal_file_delivery_plans p
		JOIN personal_file_delivery_items i ON i.task_id=p.task_id AND i.revision=p.revision
		JOIN personal_tasks t ON t.id=p.task_id
		WHERE `+eligibleFileDeliveryFilter+`
		ORDER BY p.created_at,p.task_id,p.revision,i.ordinal LIMIT 1`).
		Scan(&plan.taskID, &plan.revision, &plan.sourceRunID, &plan.eventID, &plan.planJSON, &plan.sharedID,
			&item.ordinal, &item.artifactID, &item.attachmentID, &item.deliveryID, &item.outboxID, &item.status, &item.detail, &item.job, &item.name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(plan.planJSON), &plan.plan); err != nil {
		return nil, err
	}
	if item.ordinal < 0 || item.ordinal >= len(plan.plan.Files) ||
		plan.plan.Files[item.ordinal] != (personal.FileOutput{Job: item.job, Name: item.name}) {
		return nil, errors.New("personal: stored file delivery order differs from the frozen plan")
	}
	items, err := loadFileDeliveryItemsTx(ctx, tx, plan.taskID, plan.revision)
	if err != nil {
		return nil, err
	}
	if len(items) != len(plan.plan.Files) {
		return nil, errors.New("personal: stored file delivery plan has a different number of items")
	}
	for i := 0; i < item.ordinal; i++ {
		if items[i].ordinal != i || items[i].job != plan.plan.Files[i].Job || items[i].name != plan.plan.Files[i].Name || items[i].status != "sent" {
			return nil, errors.New("personal: an earlier planned file has not been sent")
		}
		if err := requireFileDeliveryItemReceiptTx(ctx, tx, plan, items[i]); err != nil {
			// A revoked earlier artifact or incomplete remote receipt freezes only
			// this plan. Other tasks remain claimable by the shared outbox worker.
			return nil, nil
		}
	}
	return s.materializeFileDeliveryItemTx(ctx, tx, plan, item, dir)
}

func loadFileDeliveryItemsTx(ctx context.Context, tx *sql.Tx, taskID, revision int64) ([]fileDeliveryItem, error) {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,COALESCE(artifact_id,''),COALESCE(attachment_id,''),
		COALESCE(delivery_id,0),COALESCE(outbox_id,0),status,detail,job,name
		FROM personal_file_delivery_items WHERE task_id=? AND revision=? ORDER BY ordinal`, taskID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []fileDeliveryItem
	for rows.Next() {
		item, err := scanFileDeliveryItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) materializeFileDeliveryItemTx(ctx context.Context, tx *sql.Tx, plan fileDeliveryPlanRow, item fileDeliveryItem, dir string) (*stagedAttachment, error) {
	stopped, err := taskDeliveryStoppedTx(ctx, tx, plan.taskID)
	if err != nil {
		return nil, err
	}
	if stopped {
		return nil, nil
	}
	var ref sandboxartifact.Ref
	var producer string
	if err := tx.QueryRowContext(ctx, `SELECT id,producer,name,mime,sha256,size FROM personal_sandbox_artifacts WHERE id=?`, item.artifactID).
		Scan(&ref.ID, &producer, &ref.Name, &ref.MIME, &ref.SHA256, &ref.Size); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(producer), &ref.Producer); err != nil {
		return nil, err
	}
	if ref.Producer.RunID != plan.sourceRunID || ref.Producer.TaskID != plan.taskID || ref.Producer.Revision != plan.revision || ref.Producer.Key != item.job || ref.Name != item.name {
		return nil, errors.New("personal: selected file artifact is outside its frozen task, revision, run or job")
	}
	parent := personal.Run{ID: plan.sourceRunID, TaskID: plan.taskID, Revision: plan.revision}
	staged, err := stagePreviewArtifact(ctx, dir, tx, parent, ref)
	if err != nil {
		return nil, err
	}
	if err := publishStagedAttachment(staged); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if err := insertAttachmentMetadata(ctx, tx, staged); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	intent, err := insertDeliveryIntentTx(ctx, tx, deliveryIntentInsert{
		eventID: plan.eventID,
		purpose: personal.DeliveryResult,
		draft:   personal.DeliveryDraft{Attachments: []string{staged.attachment.ID}},
		scopes:  []personal.DeliveryScope{{TaskID: plan.taskID, Revision: plan.revision, RunID: plan.sourceRunID}},
	}, time.Now().UTC())
	if err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if err := refreshDeliveryIntentValidityTx(ctx, tx, intent.ID); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	intent.State, err = scanIntentStateTx(ctx, tx, intent.ID)
	if err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if intent.State == personal.DeliveryIntentSuppressed {
		return nil, errors.New("personal: file delivery was suppressed during materialization")
	}
	var scheduleID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(schedule_id,0) FROM personal_events WHERE id=?`, plan.eventID).Scan(&scheduleID); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if _, err := appendDeliveryPartsTx(ctx, tx, plan.eventID, intent.ID, "", []channel.Attachment{staged.attachment}, nil, scheduleID, 0); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if err := updateDeliveryIntentRenderedTx(ctx, tx, intent.ID, "planned file delivery"); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	var outboxID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM personal_outbox WHERE delivery_id=? ORDER BY delivery_part DESC LIMIT 1`, intent.ID).Scan(&outboxID); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET attachment_id=?,delivery_id=?,outbox_id=?,status='queued'
		WHERE task_id=? AND revision=? AND ordinal=? AND status='waiting' AND artifact_id=?`,
		staged.attachment.ID, intent.ID, outboxID, plan.taskID, plan.revision, item.ordinal, item.artifactID); err != nil {
		cleanupStagedAttachment(staged)
		return nil, err
	}
	return &staged, nil
}

func requireFileDeliveryItemReceiptTx(ctx context.Context, tx *sql.Tx, plan fileDeliveryPlanRow, item fileDeliveryItem) error {
	if item.artifactID == "" || item.attachmentID == "" || item.deliveryID <= 0 || item.outboxID <= 0 {
		return fmt.Errorf("personal: file delivery item %d has no persisted delivery identity", item.ordinal)
	}
	var outboxStatus, receiptChannel, receiptAccount, receiptConversation, receiptMessageID, attachmentID string
	var deliveryID int64
	var attempts int
	if err := tx.QueryRowContext(ctx, `SELECT status,receipt_channel,receipt_account,receipt_conversation,receipt_message_id,
		COALESCE(attachment_id,''),delivery_id,attempts FROM personal_outbox WHERE id=?`, item.outboxID).
		Scan(&outboxStatus, &receiptChannel, &receiptAccount, &receiptConversation, &receiptMessageID, &attachmentID, &deliveryID, &attempts); err != nil {
		return err
	}
	if outboxStatus != "sent" || attempts <= 0 || receiptChannel == "" || receiptAccount == "" || receiptConversation == "" ||
		(receiptChannel == "telegram" && receiptMessageID == "") || attachmentID != item.attachmentID || deliveryID != item.deliveryID {
		return fmt.Errorf("personal: file delivery item %d has no complete successful outbox receipt", item.ordinal)
	}
	var scoped bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_delivery_scopes WHERE delivery_id=? AND task_id=? AND revision=? AND run_id=?)`,
		item.deliveryID, plan.taskID, plan.revision, plan.sourceRunID).Scan(&scoped); err != nil {
		return err
	}
	if !scoped {
		return fmt.Errorf("personal: file delivery item %d is outside its task revision scope", item.ordinal)
	}
	var review sandboxartifact.Review
	if err := tx.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts WHERE id=?`, item.artifactID).Scan(&review); err != nil {
		return err
	}
	if review != sandboxartifact.Accepted {
		return fmt.Errorf("personal: file delivery item %d no longer has parent acceptance", item.ordinal)
	}
	if err := checkArtifactLineage(ctx, tx, item.artifactID, "", true); err != nil {
		return err
	}
	if plan.plan.SharedInput != nil {
		var direct bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_sandbox_dependencies WHERE output_id=? AND input_id=?)`, item.artifactID, plan.sharedID).Scan(&direct); err != nil {
			return err
		}
		if !direct {
			return errors.New("personal: delivered artifact does not share the pinned input version")
		}
	}
	return nil
}

// requireFileDeliveryReceiptsTx verifies the linked outbox rows instead of
// trusting the mutable convenience status on each plan item.
func requireFileDeliveryReceiptsTx(ctx context.Context, tx *sql.Tx, task personal.Task) error {
	var rawInput string
	if err := tx.QueryRowContext(ctx, `SELECT input FROM personal_runs WHERE task_id=? AND revision=? AND kind='task' ORDER BY id LIMIT 1`, task.ID, task.Revision).Scan(&rawInput); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	input, err := decodeTaskFileDelivery(rawInput)
	if err != nil {
		return err
	}
	if input.FileDelivery == nil {
		return nil
	}
	planJSON, err := fileDeliveryPlanJSON(*input.FileDelivery)
	if err != nil {
		return err
	}
	var saved fileDeliveryPlanRow
	saved.taskID, saved.revision = task.ID, task.Revision
	if err := tx.QueryRowContext(ctx, `SELECT source_run_id,event_id,plan_json,COALESCE(shared_artifact_id,'')
		FROM personal_file_delivery_plans WHERE task_id=? AND revision=?`, task.ID, task.Revision).
		Scan(&saved.sourceRunID, &saved.eventID, &saved.planJSON, &saved.sharedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("personal: planned file delivery has not been persisted")
		}
		return err
	}
	if saved.planJSON != planJSON {
		return errors.New("personal: persisted file delivery plan differs from the frozen task input")
	}
	saved.plan = *input.FileDelivery
	if saved.sourceRunID <= 0 {
		return errors.New("personal: planned file delivery has no fixed producer run")
	}
	if saved.plan.SharedInput != nil {
		if saved.sharedID == "" {
			return errors.New("personal: shared file delivery input has not been accepted")
		}
		if _, err := loadAcceptedFileOutputByIDTx(ctx, tx, saved.sharedID, saved.sourceRunID, *saved.plan.SharedInput); err != nil {
			return err
		}
		if err := checkArtifactLineage(ctx, tx, saved.sharedID, "", true); err != nil {
			return err
		}
	}
	items, err := loadFileDeliveryItemsTx(ctx, tx, task.ID, task.Revision)
	if err != nil {
		return err
	}
	if len(items) != len(saved.plan.Files) {
		return errors.New("personal: planned file delivery items are incomplete")
	}
	for i, item := range items {
		want := saved.plan.Files[i]
		if item.ordinal != i || item.job != want.Job || item.name != want.Name || item.status != "sent" {
			return fmt.Errorf("personal: planned file %d has not been successfully delivered", i+1)
		}
		if err := requireFileDeliveryItemReceiptTx(ctx, tx, saved, item); err != nil {
			return err
		}
		var producer string
		if err := tx.QueryRowContext(ctx, `SELECT producer FROM personal_sandbox_artifacts WHERE id=?`, item.artifactID).Scan(&producer); err != nil {
			return err
		}
		var job sandboxartifact.Job
		if err := json.Unmarshal([]byte(producer), &job); err != nil {
			return err
		}
		if job.RunID != saved.sourceRunID || job.TaskID != task.ID || job.Revision != task.Revision || job.Key != want.Job {
			return errors.New("personal: delivered artifact does not match its frozen producer source")
		}
	}
	return nil
}

func (s *Store) markFileDeliveryOutboxTx(ctx context.Context, tx *sql.Tx, outboxID int64, status string, detail string) error {
	var taskID, revision int64
	var ordinal int
	if err := tx.QueryRowContext(ctx, `SELECT task_id,revision,ordinal FROM personal_file_delivery_items WHERE outbox_id=?`, outboxID).
		Scan(&taskID, &revision, &ordinal); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	itemStatus := ""
	switch status {
	case "sent":
		itemStatus = "sent"
	case "failed":
		itemStatus = "failed"
	case "uncertain":
		itemStatus = "uncertain"
	case "pending":
		itemStatus = "queued"
	case "suppressed":
		itemStatus = "failed"
	default:
		return fmt.Errorf("personal: unexpected file delivery outbox status %q", status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET status=?,detail=? WHERE task_id=? AND revision=? AND ordinal=?`,
		itemStatus, detail, taskID, revision, ordinal); err != nil {
		return err
	}
	return nil
}
