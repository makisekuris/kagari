package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
)

const fileDeliverySchema = `
CREATE TABLE IF NOT EXISTS personal_file_delivery_plans (
	task_id INTEGER NOT NULL REFERENCES personal_tasks(id),
	revision INTEGER NOT NULL CHECK(revision>0),
	source_run_id INTEGER NOT NULL REFERENCES personal_runs(id),
	event_id INTEGER NOT NULL REFERENCES personal_events(id),
	plan_json TEXT NOT NULL CHECK(json_valid(plan_json)),
	shared_artifact_id TEXT REFERENCES personal_sandbox_artifacts(id),
	created_at TEXT NOT NULL,
	PRIMARY KEY(task_id,revision)
);
CREATE TABLE IF NOT EXISTS personal_file_delivery_items (
	task_id INTEGER NOT NULL,
	revision INTEGER NOT NULL CHECK(revision>0),
	ordinal INTEGER NOT NULL CHECK(ordinal>=0),
	job TEXT NOT NULL,
	name TEXT NOT NULL,
	artifact_id TEXT REFERENCES personal_sandbox_artifacts(id),
	attachment_id TEXT REFERENCES personal_attachments(id),
	delivery_id INTEGER REFERENCES personal_delivery_intents(id),
	outbox_id INTEGER REFERENCES personal_outbox(id),
	status TEXT NOT NULL CHECK(status IN ('waiting','queued','sent','failed','uncertain')),
	detail TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(task_id,revision,ordinal),
	UNIQUE(task_id,revision,job,name),
	FOREIGN KEY(task_id,revision) REFERENCES personal_file_delivery_plans(task_id,revision)
);
CREATE INDEX IF NOT EXISTS personal_file_delivery_ready
	ON personal_file_delivery_items(task_id,revision,status,ordinal);
CREATE INDEX IF NOT EXISTS personal_file_delivery_outbox
	ON personal_file_delivery_items(outbox_id) WHERE outbox_id IS NOT NULL;
`

type fileDeliveryPlanRow struct {
	taskID      int64
	revision    int64
	sourceRunID int64
	eventID     int64
	planJSON    string
	plan        personal.FileDeliveryPlan
	sharedID    string
}

// FileOutputsReviewed checks the versions pinned by the review transaction.
// A later run of the same revision cannot use an earlier run's outputs to exit.
func (s *Store) FileOutputsReviewed(ctx context.Context, run personal.Run, expected int) (bool, error) {
	var ready bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM personal_file_delivery_plans p
		JOIN personal_file_delivery_items i USING(task_id,revision)
		JOIN personal_sandbox_artifacts a ON a.id=i.artifact_id
		WHERE p.task_id=? AND p.revision=? AND p.source_run_id=? AND a.review='accepted'
		  AND NOT EXISTS (SELECT 1 FROM personal_delegation_preview_requests r
		                  WHERE r.run_id=p.source_run_id AND r.status='pending')
		GROUP BY p.task_id,p.revision HAVING COUNT(*)=?)`, run.TaskID, run.Revision, run.ID, expected).Scan(&ready)
	return ready, err
}

func decodeTaskFileDelivery(raw string) (personal.TaskInput, error) {
	input, err := personal.DecodeTaskInput(raw)
	if err != nil {
		return personal.TaskInput{}, err
	}
	if input.FileDelivery != nil {
		if err := input.FileDelivery.Validate(); err != nil {
			return personal.TaskInput{}, err
		}
	}
	return input, nil
}

func fileDeliveryPlanJSON(plan personal.FileDeliveryPlan) (string, error) {
	raw, err := json.Marshal(plan)
	return string(raw), err
}

// ensureFileDeliveryPlanTx persists the review-selected artifact IDs. It does
// not import files or create delivery intents; ClaimDelivery does that later in
// its own transaction, after the review transaction has committed.
func (s *Store) ensureFileDeliveryPlanTx(ctx context.Context, tx *sql.Tx, runID int64) error {
	var taskID, revision, sourceEventID int64
	var rawInput string
	if err := tx.QueryRowContext(ctx, `SELECT task_id,revision,event_id,input FROM personal_runs WHERE id=? AND kind='task'`, runID).
		Scan(&taskID, &revision, &sourceEventID, &rawInput); err != nil {
		return err
	}
	input, err := decodeTaskFileDelivery(rawInput)
	if err != nil {
		return err
	}
	if input.FileDelivery == nil {
		return nil
	}
	plan := *input.FileDelivery
	planJSON, err := fileDeliveryPlanJSON(plan)
	if err != nil {
		return err
	}
	var saved fileDeliveryPlanRow
	saved.taskID, saved.revision = taskID, revision
	err = tx.QueryRowContext(ctx, `SELECT source_run_id,event_id,plan_json,COALESCE(shared_artifact_id,'')
		FROM personal_file_delivery_plans WHERE task_id=? AND revision=?`, taskID, revision).
		Scan(&saved.sourceRunID, &saved.eventID, &saved.planJSON, &saved.sharedID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		var scheduleID int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(schedule_id,0) FROM personal_events WHERE id=?`, sourceEventID).Scan(&scheduleID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO personal_events(kind,text,task_id,schedule_id,status,created_at)
			VALUES('task','planned file delivery',?,?, 'completed',?)`, taskID, nullableID(scheduleID), timestamp(time.Now()))
		if err != nil {
			return err
		}
		deliveryEventID, err := result.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO personal_file_delivery_plans(task_id,revision,source_run_id,event_id,plan_json,created_at)
			VALUES(?,?,?,?,?,?)`, taskID, revision, runID, deliveryEventID, planJSON, timestamp(time.Now())); err != nil {
			return err
		}
		saved.sourceRunID, saved.eventID, saved.planJSON, saved.plan = runID, deliveryEventID, planJSON, plan
		for ordinal, file := range plan.Files {
			if _, err := tx.ExecContext(ctx, `INSERT INTO personal_file_delivery_items(task_id,revision,ordinal,job,name,status)
				VALUES(?,?,?,?,?,'waiting')`, taskID, revision, ordinal, file.Job, file.Name); err != nil {
				return err
			}
		}
	} else {
		if saved.planJSON != planJSON {
			return errors.New("personal: file delivery plan changed during the same task revision")
		}
		if err := json.Unmarshal([]byte(saved.planJSON), &saved.plan); err != nil {
			return err
		}
	}
	if saved.sourceRunID != runID {
		// A same-revision continuation may keep driving the callback, but cannot
		// replace artifact bytes from the plan's fixed producer run.
		return nil
	}
	if plan.SharedInput != nil {
		if saved.sharedID != "" {
			var review sandboxartifact.Review
			if err := tx.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts WHERE id=?`, saved.sharedID).Scan(&review); err != nil {
				return err
			}
			if review != sandboxartifact.Accepted {
				attempted, err := fileDeliveryHasOutboxTx(ctx, tx, taskID, revision)
				if err != nil {
					return err
				}
				if attempted {
					return s.failUnsentFileDeliveryItemsTx(ctx, tx, taskID, revision, "shared artifact review was revoked after delivery preparation")
				}
				if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET artifact_id=NULL,status='waiting',detail=''
					WHERE task_id=? AND revision=? AND status IN ('waiting','failed')`, taskID, revision); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_plans SET shared_artifact_id=NULL WHERE task_id=? AND revision=?`, taskID, revision); err != nil {
					return err
				}
				saved.sharedID = ""
			}
		}
		if saved.sharedID == "" {
			sharedRef, found, err := findAcceptedFileOutputTx(ctx, tx, runID, *plan.SharedInput)
			if err != nil {
				return err
			}
			if !found {
				return nil
			}
			if sharedRef.Producer.TaskID != taskID || sharedRef.Producer.Revision != revision {
				return errors.New("personal: shared file artifact is outside its task revision")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_plans SET shared_artifact_id=?
				WHERE task_id=? AND revision=? AND shared_artifact_id IS NULL`, sharedRef.ID, taskID, revision); err != nil {
				return err
			}
			saved.sharedID = sharedRef.ID
		}
		if _, err := loadAcceptedFileOutputByIDTx(ctx, tx, saved.sharedID, runID, *plan.SharedInput); err != nil {
			return err
		}
		if err := checkArtifactLineage(ctx, tx, saved.sharedID, "", true); err != nil {
			return err
		}
	}
	for ordinal, file := range plan.Files {
		var item fileDeliveryItem
		if err := tx.QueryRowContext(ctx, `SELECT ordinal,COALESCE(artifact_id,''),COALESCE(attachment_id,''),
			COALESCE(delivery_id,0),COALESCE(outbox_id,0),status,job,name FROM personal_file_delivery_items
			WHERE task_id=? AND revision=? AND ordinal=?`, taskID, revision, ordinal).
			Scan(&item.ordinal, &item.artifactID, &item.attachmentID, &item.deliveryID, &item.outboxID, &item.status, &item.job, &item.name); err != nil {
			return err
		}
		if item.artifactID != "" {
			canRetry, err := s.invalidateFileItemIfReviewWasRevokedTx(ctx, tx, taskID, revision, item)
			if err != nil {
				return err
			}
			if !canRetry {
				continue
			}
		}
		ref, found, err := findAcceptedFileOutputTx(ctx, tx, runID, file)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if ref.Producer.TaskID != taskID || ref.Producer.Revision != revision {
			return errors.New("personal: delivery file artifact is outside its task revision")
		}
		if plan.SharedInput != nil {
			if saved.sharedID == "" {
				continue
			}
			var direct bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_sandbox_dependencies WHERE output_id=? AND input_id=?)`, ref.ID, saved.sharedID).Scan(&direct); err != nil {
				return err
			}
			if !direct {
				return fmt.Errorf("personal: delivery artifact %q from job %q did not consume the pinned shared artifact", file.Name, file.Job)
			}
		}
		if err := checkArtifactLineage(ctx, tx, ref.ID, "", true); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET artifact_id=?
			WHERE task_id=? AND revision=? AND ordinal=? AND artifact_id IS NULL`, ref.ID, taskID, revision, ordinal); err != nil {
			return err
		}
	}
	return nil
}

func findAcceptedFileOutputTx(ctx context.Context, tx *sql.Tx, runID int64, output personal.FileOutput) (sandboxartifact.Ref, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,producer,name,mime,sha256,size FROM personal_sandbox_artifacts
		WHERE run_id=? AND json_extract(producer,'$.key')=? AND name=? AND review='accepted' ORDER BY id`, runID, output.Job, output.Name)
	if err != nil {
		return sandboxartifact.Ref{}, false, err
	}
	defer rows.Close()
	var matches []sandboxartifact.Ref
	for rows.Next() {
		var ref sandboxartifact.Ref
		var producer string
		if err := rows.Scan(&ref.ID, &producer, &ref.Name, &ref.MIME, &ref.SHA256, &ref.Size); err != nil {
			return sandboxartifact.Ref{}, false, err
		}
		if err := json.Unmarshal([]byte(producer), &ref.Producer); err != nil {
			return sandboxartifact.Ref{}, false, fmt.Errorf("personal: decode sandbox artifact producer: %w", err)
		}
		matches = append(matches, ref)
	}
	if err := rows.Err(); err != nil {
		return sandboxartifact.Ref{}, false, err
	}
	if err := rows.Close(); err != nil {
		return sandboxartifact.Ref{}, false, err
	}
	if len(matches) > 1 {
		return sandboxartifact.Ref{}, false, fmt.Errorf("personal: file delivery output %q from job %q has multiple accepted artifact versions", output.Name, output.Job)
	}
	if len(matches) == 0 {
		return sandboxartifact.Ref{}, false, nil
	}
	return matches[0], true, nil
}

func loadAcceptedFileOutputByIDTx(ctx context.Context, tx *sql.Tx, id string, runID int64, output personal.FileOutput) (sandboxartifact.Ref, error) {
	var ref sandboxartifact.Ref
	var producer string
	var review sandboxartifact.Review
	if err := tx.QueryRowContext(ctx, `SELECT id,producer,name,mime,sha256,size,review FROM personal_sandbox_artifacts WHERE id=?`, id).
		Scan(&ref.ID, &producer, &ref.Name, &ref.MIME, &ref.SHA256, &ref.Size, &review); err != nil {
		return sandboxartifact.Ref{}, err
	}
	if err := json.Unmarshal([]byte(producer), &ref.Producer); err != nil {
		return sandboxartifact.Ref{}, err
	}
	if review != sandboxartifact.Accepted || ref.Producer.RunID != runID || ref.Producer.Key != output.Job || ref.Name != output.Name {
		return sandboxartifact.Ref{}, errors.New("personal: pinned shared artifact no longer matches its accepted producer")
	}
	return ref, nil
}

func (s *Store) invalidateFileItemIfReviewWasRevokedTx(ctx context.Context, tx *sql.Tx, taskID, revision int64, item fileDeliveryItem) (bool, error) {
	var accepted int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_sandbox_artifacts WHERE id=? AND review='accepted')`, item.artifactID).Scan(&accepted); err != nil {
		return false, err
	}
	if accepted != 0 {
		return false, nil
	}
	if item.outboxID == 0 && (item.status == "waiting" || item.status == "failed") {
		_, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET artifact_id=NULL,status='waiting',detail=''
			WHERE task_id=? AND revision=? AND ordinal=? AND outbox_id IS NULL`, taskID, revision, item.ordinal)
		return err == nil, err
	}
	if item.status == "sent" || item.status == "failed" || item.status == "uncertain" {
		return false, nil
	}
	if item.deliveryID > 0 {
		if err := suppressDeliveryTx(ctx, tx, item.deliveryID, "file_delivery_artifact_review_revoked"); err != nil {
			return false, err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET status='failed',detail='artifact review was revoked before delivery'
		WHERE task_id=? AND revision=? AND ordinal=? AND status IN ('waiting','queued')`, taskID, revision, item.ordinal)
	return false, err
}

func fileDeliveryHasOutboxTx(ctx context.Context, tx *sql.Tx, taskID, revision int64) (bool, error) {
	var attempted bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_file_delivery_items WHERE task_id=? AND revision=? AND outbox_id IS NOT NULL)`, taskID, revision).Scan(&attempted)
	return attempted, err
}

func (s *Store) failUnsentFileDeliveryItemsTx(ctx context.Context, tx *sql.Tx, taskID, revision int64, reason string) error {
	rows, err := tx.QueryContext(ctx, `SELECT delivery_id FROM personal_file_delivery_items WHERE task_id=? AND revision=? AND status='queued' AND delivery_id IS NOT NULL`, taskID, revision)
	if err != nil {
		return err
	}
	var deliveryIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		deliveryIDs = append(deliveryIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range deliveryIDs {
		if err := suppressDeliveryTx(ctx, tx, id, "file_delivery_review_revoked"); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE personal_file_delivery_items SET status='failed',detail=?
		WHERE task_id=? AND revision=? AND status IN ('waiting','queued')`, reason, taskID, revision)
	return err
}
