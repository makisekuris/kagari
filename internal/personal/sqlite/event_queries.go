package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"kagari/internal/channel"
	"kagari/internal/personal"
)

// Event queries claim work and decode the event/history records consumed by runtimes.
func (s *Store) ClaimEvent(ctx context.Context) (*personal.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id int64
	// Give ready files time to reach the channel before asking the model to settle.
	// Missing outputs and terminal delivery failures still need callback review.
	err = tx.QueryRowContext(ctx, `SELECT e.id FROM personal_events e
		WHERE e.status='queued' AND NOT EXISTS (
			SELECT 1 FROM personal_file_delivery_items i
			JOIN personal_runs r ON r.id=e.run_id AND r.task_id=i.task_id AND r.revision=i.revision
			JOIN personal_tasks t ON t.id=i.task_id AND t.revision=i.revision
			LEFT JOIN personal_outbox o ON o.id=i.outbox_id
			WHERE e.kind='task' AND r.status='completed' AND t.status='awaiting_review'
			AND ((`+eligibleFileDeliveryFilter+`) OR (i.status='queued' AND o.status IN ('pending','sending')))
		) ORDER BY e.id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE personal_events SET status='running' WHERE id=? AND status='queued'`, id)
	if err != nil {
		return nil, err
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("personal: event claim lost")
	}
	event, err := scanEvent(tx.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM personal_events WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	if err := s.refreshAttachments(ctx, tx, event.Attachments); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return event, nil
}

// PlannedFileStatuses gives the callback the actual channel state for this revision.
func (s *Store) PlannedFileStatuses(ctx context.Context, taskID, revision int64) ([]personal.PlannedFileStatus, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.name,COALESCE(o.status,i.status),COALESCE(o.receipt_message_id,'')
		FROM personal_file_delivery_items i LEFT JOIN personal_outbox o ON o.id=i.outbox_id
		WHERE i.task_id=? AND i.revision=? ORDER BY i.ordinal`, taskID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []personal.PlannedFileStatus
	for rows.Next() {
		var file personal.PlannedFileStatus
		if err := rows.Scan(&file.Name, &file.Status, &file.ReceiptMessageID); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

type scanner interface{ Scan(...any) error }

func scanEvent(row scanner) (*personal.Event, error) {
	var event personal.Event
	var taskID, runID, scheduleID, replyOutboxID sql.NullInt64
	var attachments, created string
	if err := row.Scan(&event.ID, &event.Kind, &event.Text, &taskID, &runID, &event.Channel, &event.Account, &event.Sender,
		&event.MessageID, &event.ReplyToID, &attachments, &event.Interrupted, &created, &scheduleID, &replyOutboxID); err != nil {
		return nil, err
	}
	event.TaskID, event.RunID = taskID.Int64, runID.Int64
	event.ScheduleID, event.ReplyOutboxID = scheduleID.Int64, replyOutboxID.Int64
	if err := json.Unmarshal([]byte(attachments), &event.Attachments); err != nil {
		return nil, fmt.Errorf("personal: decode event attachments: %w", err)
	}
	if event.Attachments == nil {
		event.Attachments = []channel.Attachment{}
	}
	var err error
	event.CreatedAt, err = parseTimestamp(created)
	return &event, err
}

const eventColumns = `id,kind,text,task_id,run_id,channel,account,sender,message_id,reply_to_id,attachments,interrupted,created_at,schedule_id,reply_outbox_id`

func (s *Store) History(ctx context.Context, eventID int64, limit int) ([]personal.Message, error) {
	if eventID <= 0 || limit <= 0 {
		return []personal.Message{}, nil
	}
	if limit > 1000 {
		limit = 1000
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT h.id,h.event_id,h.delivery_id,h.role,h.text,e.task_id,e.channel,e.account,e.sender,e.message_id,e.reply_to_id,h.attachments,h.schedule_id
		FROM personal_history h JOIN personal_events e ON e.id=h.event_id
		WHERE h.event_id<? ORDER BY h.event_id DESC,h.id DESC LIMIT ?`, eventID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make([]personal.Message, 0, limit)
	messageDeliveryIDs := make([]int64, 0, limit)
	for rows.Next() {
		var m personal.Message
		var taskID, deliveryID, scheduleID sql.NullInt64
		var attachments string
		if err := rows.Scan(&m.HistoryID, &m.EventID, &deliveryID, &m.Role, &m.Text, &taskID, &m.Channel, &m.Account, &m.Sender, &m.MessageID, &m.ReplyToID, &attachments, &scheduleID); err != nil {
			return nil, err
		}
		m.TaskID, m.ScheduleID = taskID.Int64, scheduleID.Int64
		if deliveryID.Valid {
			messageDeliveryIDs = append(messageDeliveryIDs, deliveryID.Int64)
		} else {
			messageDeliveryIDs = append(messageDeliveryIDs, 0)
		}
		if m.Role == "assistant" {
			m.MessageID, m.ReplyToID = "", ""
		}
		if err := json.Unmarshal([]byte(attachments), &m.Attachments); err != nil {
			return nil, fmt.Errorf("personal: decode history attachments: %w", err)
		}
		if m.Attachments == nil {
			m.Attachments = []channel.Attachment{}
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	deliveryIDs := uniqueIDs(messageDeliveryIDs)
	if len(deliveryIDs) > 0 {
		intents, err := loadDeliverySnapshotsTx(ctx, tx, `SELECT `+deliveryIntentColumns+` FROM personal_delivery_intents
			WHERE id IN (`+inspectionIDs(deliveryIDs)+`) ORDER BY id`)
		if err != nil {
			return nil, err
		}
		byID := make(map[int64]*personal.DeliveryIntent, len(intents))
		for i := range intents {
			byID[intents[i].ID] = &intents[i]
		}
		for i := range messages {
			deliveryID := messageDeliveryIDs[i]
			if deliveryID == 0 {
				continue
			}
			intent, ok := byID[deliveryID]
			if !ok {
				return nil, fmt.Errorf("personal: history %d references missing delivery %d", messages[i].HistoryID, deliveryID)
			}
			messages[i].Delivery = intent
			messages[i].TaskID = uniqueDeliveryTaskID(intent.Scopes)
		}
	}
	for i := range messages {
		if err := s.refreshAttachments(ctx, tx, messages[i].Attachments); err != nil {
			return nil, err
		}
	}
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return messages, nil
}
