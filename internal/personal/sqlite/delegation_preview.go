package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"kagari/internal/personal"
	"kagari/internal/personal/internal/textclip"
)

var _ personal.DelegationPreviewRepository = (*Store)(nil)

const maxDelegationPreviewBytes = 40 << 20
const maxDelegationPreviewRunes = 10 << 20
const maxDelegationPreviewRequestTextRunes = 2_000

func scanDelegationPreviewRequest(row scanner) (personal.DelegationPreviewRequest, error) {
	return scanDelegationPreviewRequestRow(row, false)
}

func scanDelegationPreviewRequestWithText(row scanner) (personal.DelegationPreviewRequest, error) {
	return scanDelegationPreviewRequestRow(row, true)
}

func scanDelegationPreviewRequestRow(row scanner, withText bool) (personal.DelegationPreviewRequest, error) {
	var request personal.DelegationPreviewRequest
	var checked int
	var created string
	values := []any{&request.ID, &request.EventID, &request.TaskID, &request.Revision, &request.RunID, &request.Status, &checked, &created}
	var originalText string
	if withText {
		values = append(values, &originalText)
	}
	if err := row.Scan(values...); err != nil {
		return request, err
	}
	request.CheckedEmpty = checked != 0
	if withText {
		request.TextTruncated = utf8.RuneCountInString(originalText) > maxDelegationPreviewRequestTextRunes
		request.Text = textclip.Limit(originalText, maxDelegationPreviewRequestTextRunes)
	}
	var err error
	request.CreatedAt, err = parseTimestamp(created)
	return request, err
}

const delegationPreviewRequestColumns = `id,event_id,task_id,revision,run_id,status,checked_empty,created_at`
const delegationPreviewRequestListColumns = `p.id,p.event_id,p.task_id,p.revision,p.run_id,p.status,p.checked_empty,p.created_at`

func scanDelegationPreviewSnapshot(row scanner) (personal.DelegationPreviewSnapshot, error) {
	var snapshot personal.DelegationPreviewSnapshot
	var created string
	if err := row.Scan(&snapshot.ID, &snapshot.EventID, &snapshot.TaskID, &snapshot.Revision,
		&snapshot.RunID, &snapshot.DeliveryID, &created); err != nil {
		return snapshot, err
	}
	var err error
	snapshot.CreatedAt, err = parseTimestamp(created)
	return snapshot, err
}

const delegationPreviewSnapshotColumns = `id,event_id,task_id,revision,run_id,delivery_id,created_at`

func activeDelegationPreviewRunTx(ctx context.Context, tx *sql.Tx, taskID, revision, runID int64) error {
	var runTaskID sql.NullInt64
	var runRevision int64
	var kind personal.RunKind
	var runStatus personal.RunStatus
	var taskRevision int64
	var taskStatus personal.TaskStatus
	err := tx.QueryRowContext(ctx, `SELECT r.task_id,r.revision,r.kind,r.status,t.revision,t.status
		FROM personal_runs r JOIN personal_tasks t ON t.id=r.task_id WHERE r.id=?`, runID).
		Scan(&runTaskID, &runRevision, &kind, &runStatus, &taskRevision, &taskStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return personal.ErrRecordNotFound
	}
	if err != nil {
		return err
	}
	if !runTaskID.Valid || runTaskID.Int64 != taskID || runRevision != revision || taskRevision != revision ||
		kind != personal.RunTask || runStatus != personal.RunRunning || taskStatus != personal.TaskRunning {
		return personal.ErrDelegationPreviewInactive
	}
	return nil
}

func (s *Store) RequestDelegationPreview(ctx context.Context, eventID, taskID, revision, runID int64) (personal.DelegationPreviewRequest, bool, error) {
	if eventID <= 0 || taskID <= 0 || revision <= 0 || runID <= 0 {
		return personal.DelegationPreviewRequest{}, false, errors.New("personal: preview request requires positive event, task, revision and run IDs")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return personal.DelegationPreviewRequest{}, false, err
	}
	defer tx.Rollback()
	request, err := scanDelegationPreviewRequest(tx.QueryRowContext(ctx, `SELECT `+delegationPreviewRequestColumns+
		` FROM personal_delegation_preview_requests WHERE event_id=? AND task_id=? AND revision=? AND run_id=?`, eventID, taskID, revision, runID))
	if err == nil {
		if err := tx.Commit(); err != nil {
			return personal.DelegationPreviewRequest{}, false, err
		}
		return request, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return personal.DelegationPreviewRequest{}, false, err
	}
	var kind personal.EventKind
	var eventStatus personal.EventStatus
	if err := tx.QueryRowContext(ctx, `SELECT kind,status FROM personal_events WHERE id=?`, eventID).Scan(&kind, &eventStatus); err != nil {
		return personal.DelegationPreviewRequest{}, false, recordNotFound(err)
	}
	if kind != personal.EventUser || eventStatus != personal.EventRunning {
		return personal.DelegationPreviewRequest{}, false, errors.New("personal: preview request requires a running user event")
	}
	if err := activeDelegationPreviewRunTx(ctx, tx, taskID, revision, runID); err != nil {
		return personal.DelegationPreviewRequest{}, false, err
	}
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, `INSERT INTO personal_delegation_preview_requests(event_id,task_id,revision,run_id,status,checked_empty,created_at)
		VALUES(?,?,?,?,'pending',0,?)`, eventID, taskID, revision, runID, timestamp(now))
	if err != nil {
		return personal.DelegationPreviewRequest{}, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return personal.DelegationPreviewRequest{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return personal.DelegationPreviewRequest{}, false, err
	}
	return personal.DelegationPreviewRequest{
		ID: id, EventID: eventID, TaskID: taskID, Revision: revision, RunID: runID,
		Status: personal.DelegationPreviewPending, CreatedAt: now,
	}, true, nil
}

func (s *Store) PendingDelegationPreviews(ctx context.Context, taskID, revision, runID int64) ([]personal.DelegationPreviewRequest, error) {
	if taskID <= 0 || revision <= 0 || runID <= 0 {
		return nil, errors.New("personal: pending preview lookup requires positive task, revision and run IDs")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := activeDelegationPreviewRunTx(ctx, tx, taskID, revision, runID); err != nil {
		if errors.Is(err, personal.ErrDelegationPreviewInactive) {
			// Recovery temporarily moves the same Run back to queued. Keep its
			// requests durable; the execution hook will see them after reclaim.
			var status personal.RunStatus
			var taskStatus personal.TaskStatus
			var storedTask, storedRevision int64
			queryErr := tx.QueryRowContext(ctx, `SELECT r.status,t.status,r.task_id,r.revision FROM personal_runs r
				JOIN personal_tasks t ON t.id=r.task_id WHERE r.id=?`, runID).
				Scan(&status, &taskStatus, &storedTask, &storedRevision)
			if queryErr != nil {
				return nil, recordNotFound(queryErr)
			}
			if storedTask != taskID || storedRevision != revision || (status != personal.RunQueued && taskStatus != personal.TaskQueued) {
				if _, queryErr = tx.ExecContext(ctx, `UPDATE personal_delegation_preview_requests SET status='invalid'
					WHERE task_id=? AND revision=? AND run_id=? AND status='pending'`, taskID, revision, runID); queryErr != nil {
					return nil, queryErr
				}
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return []personal.DelegationPreviewRequest{}, nil
		}
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+delegationPreviewRequestListColumns+`,e.text
		FROM personal_delegation_preview_requests p JOIN personal_events e ON e.id=p.event_id
		WHERE p.task_id=? AND p.revision=? AND p.run_id=? AND p.status='pending' ORDER BY p.id`, taskID, revision, runID)
	if err != nil {
		return nil, err
	}
	requests := []personal.DelegationPreviewRequest{}
	for rows.Next() {
		request, err := scanDelegationPreviewRequestWithText(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		requests = append(requests, request)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return requests, nil
}

func (s *Store) CheckEmptyDelegationPreview(ctx context.Context, requestID int64) (bool, error) {
	if requestID <= 0 {
		return false, errors.New("personal: preview request ID must be positive")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	request, err := scanDelegationPreviewRequest(tx.QueryRowContext(ctx, `SELECT `+delegationPreviewRequestColumns+
		` FROM personal_delegation_preview_requests WHERE id=?`, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, personal.ErrRecordNotFound
	}
	if err != nil {
		return false, err
	}
	if request.Status != personal.DelegationPreviewPending {
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}
	if err := activeDelegationPreviewRunTx(ctx, tx, request.TaskID, request.Revision, request.RunID); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE personal_delegation_preview_requests SET checked_empty=1
		WHERE id=? AND status='pending' AND checked_empty=0`, requestID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed == 1, nil
}

func (s *Store) CommitDelegationPreview(ctx context.Context, input personal.DelegationPreviewCommit) (personal.DelegationPreviewSnapshot, error) {
	if input.RequestID <= 0 || input.TaskID <= 0 || input.Revision <= 0 || input.RunID <= 0 {
		return personal.DelegationPreviewSnapshot{}, errors.New("personal: preview commit requires positive request, task, revision and run IDs")
	}
	var attachmentDir string
	if len(input.Artifacts) > 0 {
		var err error
		attachmentDir, err = preparePreviewAttachmentDir(ctx, s)
		if err != nil {
			return personal.DelegationPreviewSnapshot{}, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	defer tx.Rollback()
	var staged []stagedAttachment
	committed := false
	defer func() {
		if !committed {
			cleanupPreviewAttachments(staged)
		}
	}()
	request, err := scanDelegationPreviewRequest(tx.QueryRowContext(ctx, `SELECT `+delegationPreviewRequestColumns+
		` FROM personal_delegation_preview_requests WHERE id=?`, input.RequestID))
	if errors.Is(err, sql.ErrNoRows) {
		return personal.DelegationPreviewSnapshot{}, personal.ErrRecordNotFound
	}
	if err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	if request.TaskID != input.TaskID || request.Revision != input.Revision || request.RunID != input.RunID {
		return personal.DelegationPreviewSnapshot{}, personal.ErrDelegationPreviewInactive
	}
	if request.Status == personal.DelegationPreviewCommitted {
		snapshot, err := scanDelegationPreviewSnapshot(tx.QueryRowContext(ctx, `SELECT `+delegationPreviewSnapshotColumns+
			` FROM personal_delegation_preview_snapshots WHERE request_id=?`, request.ID))
		if err != nil {
			return personal.DelegationPreviewSnapshot{}, err
		}
		if err := tx.Commit(); err != nil {
			return personal.DelegationPreviewSnapshot{}, err
		}
		return snapshot, nil
	}
	if request.Status != personal.DelegationPreviewPending {
		return personal.DelegationPreviewSnapshot{}, personal.ErrDelegationPreviewInactive
	}
	if err := activeDelegationPreviewRunTx(ctx, tx, request.TaskID, request.Revision, request.RunID); err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	if len(input.Evidence) == 0 || len(input.Evidence) > maxDelegationPreviewBytes || !utf8.Valid(input.Evidence) || !json.Valid(input.Evidence) || utf8.RuneCount(input.Evidence) > maxDelegationPreviewRunes {
		return personal.DelegationPreviewSnapshot{}, errors.New("personal: preview evidence must be valid JSON within storage limits")
	}
	input.Reply.Attachments = append([]string{}, input.Reply.Attachments...)
	if len(input.Artifacts) > 0 {
		seen := make(map[string]bool, len(input.Artifacts))
		for _, ref := range input.Artifacts {
			if ref.ID == "" || seen[ref.ID] {
				return personal.DelegationPreviewSnapshot{}, errors.New("personal: preview artifacts must have unique immutable IDs")
			}
			seen[ref.ID] = true
			file, err := stagePreviewArtifact(ctx, attachmentDir, tx, personal.Run{ID: request.RunID, TaskID: request.TaskID, Revision: request.Revision}, ref)
			if err != nil {
				return personal.DelegationPreviewSnapshot{}, err
			}
			staged = append(staged, file)
			input.Reply.Attachments = append(input.Reply.Attachments, file.attachment.ID)
		}
		if err := insertPreviewArtifactAttachmentsTx(ctx, tx, request.ID, staged, input.Artifacts); err != nil {
			return personal.DelegationPreviewSnapshot{}, err
		}
		if err := publishPreviewAttachments(staged); err != nil {
			return personal.DelegationPreviewSnapshot{}, err
		}
	}
	intent, err := s.appendPreviewIntentTx(ctx, tx, request, input.Reply, input.Chunks)
	if err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, `INSERT INTO personal_delegation_preview_snapshots
		(request_id,event_id,task_id,revision,run_id,delivery_id,evidence_json,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		request.ID, request.EventID, request.TaskID, request.Revision, request.RunID, intent.ID, string(input.Evidence), timestamp(now))
	if err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	snapshotID, err := result.LastInsertId()
	if err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personal_delegation_preview_requests SET status='committed' WHERE id=? AND status='pending'`, request.ID); err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return personal.DelegationPreviewSnapshot{}, err
	}
	committed = true
	return personal.DelegationPreviewSnapshot{
		ID: snapshotID, EventID: request.EventID, TaskID: request.TaskID, Revision: request.Revision,
		RunID: request.RunID, DeliveryID: intent.ID, CreatedAt: now,
	}, nil
}

func (s *Store) RetireDelegationPreviews(ctx context.Context, taskID, revision, runID int64) error {
	if taskID <= 0 || revision <= 0 || runID <= 0 {
		return errors.New("personal: retiring preview requests requires positive task, revision and run IDs")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE personal_delegation_preview_requests SET status='invalid'
		WHERE task_id=? AND revision=? AND run_id=? AND status='pending'`, taskID, revision, runID)
	return err
}

// appendPreviewIntentTx uses the existing result-delivery policy while binding
// the notification to the exact Task revision and producing Run.
func (s *Store) appendPreviewIntentTx(ctx context.Context, tx *sql.Tx, request personal.DelegationPreviewRequest, draft personal.DeliveryDraft, chunks []string) (personal.DeliveryIntent, error) {
	if err := validateDeliveryDraft(draft); err != nil {
		return personal.DeliveryIntent{}, err
	}
	if err := validatePreparedText("delegation preview", draft.Text, chunks); err != nil {
		return personal.DeliveryIntent{}, err
	}
	attachments, err := s.validateOrdinaryAttachmentsTx(ctx, tx, draft.Attachments)
	if err != nil {
		return personal.DeliveryIntent{}, err
	}
	intent, err := insertDeliveryIntentTx(ctx, tx, deliveryIntentInsert{
		eventID: request.EventID, purpose: personal.DeliveryResult, draft: draft,
		scopes: []personal.DeliveryScope{{TaskID: request.TaskID, Revision: request.Revision, RunID: request.RunID}},
	}, time.Now().UTC())
	if err != nil {
		return personal.DeliveryIntent{}, err
	}
	if err := refreshDeliveryIntentValidityTx(ctx, tx, intent.ID); err != nil {
		return personal.DeliveryIntent{}, err
	}
	intent.State, err = scanIntentStateTx(ctx, tx, intent.ID)
	if err != nil {
		return personal.DeliveryIntent{}, err
	}
	if intent.State == personal.DeliveryIntentSuppressed {
		if err := insertSuppressedDraftHistoryTx(ctx, tx, request.EventID, intent); err != nil {
			return personal.DeliveryIntent{}, err
		}
		return intent, nil
	}
	if _, err := appendDeliveryPartsTx(ctx, tx, request.EventID, intent.ID, draft.Text, attachments, chunks, 0, 0); err != nil {
		return personal.DeliveryIntent{}, err
	}
	if err := updateDeliveryIntentRenderedTx(ctx, tx, intent.ID, ""); err != nil {
		return personal.DeliveryIntent{}, err
	}
	return intent, nil
}
