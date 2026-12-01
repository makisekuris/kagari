package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
)

const artifactLineage = `WITH RECURSIVE lineage(id) AS (
	VALUES(?) UNION SELECT d.input_id FROM personal_sandbox_dependencies d JOIN lineage l ON l.id=d.output_id
)`

// Consumers may compute with pending inputs. Promotion requires every version
// in the frozen dependency graph to have passed its parent's review.
func checkArtifactLineage(ctx context.Context, tx *sql.Tx, id, consumer string, promotion bool) error {
	var rejected, pending, cycle bool
	err := tx.QueryRowContext(ctx, artifactLineage+`
		SELECT MAX(a.review='rejected'),MAX(a.review='pending'),MAX(a.producer=?)
		FROM lineage JOIN personal_sandbox_artifacts a ON a.id=lineage.id`, id, consumer).
		Scan(&rejected, &pending, &cycle)
	if err != nil {
		return err
	}
	switch {
	case cycle:
		return errors.New("job cannot consume a candidate derived from its own attempt")
	case rejected:
		return errors.New("sandbox artifact or one of its input versions was rejected")
	case promotion && pending:
		return errors.New("sandbox artifact and its input versions require acceptance before delivery")
	}
	return nil
}

// BindInput is a parent-scheduler operation. An assignment grants only this
// immutable version to this execution attempt.
func (s *Store) BindInput(ctx context.Context, consumer sandboxartifact.Job, ref sandboxartifact.Ref) error {
	key, err := artifactJobKey(consumer)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	parent := artifactRun(consumer)
	if err := checkArtifactRun(ctx, tx, parent); err != nil {
		return err
	}
	review, err := checkedArtifact(ctx, tx, parent, ref)
	if err != nil {
		return err
	}
	if err := checkArtifactLineage(ctx, tx, ref.ID, key, false); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_sandbox_bindings(consumer,input_id,bound_review)
		VALUES(?,?,?) ON CONFLICT(consumer,input_id) DO NOTHING`, key, ref.ID, review); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) OpenAssigned(ctx context.Context, consumer sandboxartifact.Job, ref sandboxartifact.Ref) (io.ReadCloser, error) {
	key, err := artifactJobKey(consumer)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	parent := artifactRun(consumer)
	if err := checkArtifactRun(ctx, tx, parent); err != nil {
		return nil, err
	}
	var assigned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_sandbox_bindings WHERE consumer=? AND input_id=?)`, key, ref.ID).Scan(&assigned); err != nil {
		return nil, err
	}
	if !assigned {
		return nil, errors.New("sandbox artifact was not assigned to this job attempt")
	}
	review, err := checkedArtifact(ctx, tx, parent, ref)
	if err != nil {
		return nil, err
	}
	if err := checkArtifactLineage(ctx, tx, ref.ID, key, false); err != nil {
		return nil, err
	}
	data, err := readArtifactBytes(ctx, tx, ref)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personal_sandbox_bindings SET used_review=COALESCE(used_review,?) WHERE consumer=? AND input_id=?`, review, key, ref.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Store) ReviewCandidate(ctx context.Context, parent personal.Run, ref sandboxartifact.Ref, decision sandboxartifact.Review) error {
	if decision != sandboxartifact.Accepted && decision != sandboxartifact.Rejected {
		return errors.New("sandbox candidate review must accept or reject a version")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkArtifactRun(ctx, tx, parent); err != nil {
		return err
	}
	current, err := checkedArtifact(ctx, tx, parent, ref)
	if err != nil {
		return err
	}
	if current != sandboxartifact.Pending && !(current == sandboxartifact.Accepted && decision == sandboxartifact.Rejected) {
		return errors.New("sandbox artifact review cannot restore an invalidated version")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personal_sandbox_artifacts SET review=? WHERE id=? AND review=?`, decision, ref.ID, current); err != nil {
		return err
	}
	if decision == sandboxartifact.Rejected {
		if err := rejectArtifactDescendantsTx(ctx, tx, ref.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func rejectArtifactDescendantsTx(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `WITH RECURSIVE derived(id) AS (
		VALUES(?) UNION SELECT d.output_id FROM personal_sandbox_dependencies d JOIN derived v ON d.input_id=v.id
	) UPDATE personal_sandbox_artifacts SET review='rejected' WHERE id IN (SELECT id FROM derived)`, id)
	return err
}

// PersistDelegationReviews commits review decisions to candidate versions in
// one SQLite transaction. A rework or discard rejects the superseded bytes;
// only a new candidate version can later be accepted.
func (s *Store) PersistDelegationReviews(ctx context.Context, records []subagent.ReviewRecord) error {
	if len(records) == 0 {
		return errors.New("personal: delegation review records are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	seen := make(map[string]bool)
	for _, record := range records {
		if record.RunID <= 0 || record.TaskID <= 0 || record.Revision <= 0 || record.BatchID == "" || record.JobKey == "" {
			return errors.New("personal: delegation review record has incomplete run identity")
		}
		parent := personal.Run{ID: record.RunID, TaskID: record.TaskID, Revision: record.Revision}
		if err := checkArtifactRun(ctx, tx, parent); err != nil {
			return err
		}
		// Older runs and direct artifact reviews can predate a durable dispatch.
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE personal_delegation_jobs SET reviews=json_insert(reviews,'$[#]',json(?)) WHERE run_id=? AND batch_id=? AND job_key=?`, string(raw), record.RunID, record.BatchID, record.JobKey); err != nil {
			return err
		}
		var review sandboxartifact.Review
		switch record.Decision.Action {
		case subagent.ReviewAccept:
			review = sandboxartifact.Accepted
		case subagent.ReviewRework, subagent.ReviewDiscard:
			review = sandboxartifact.Rejected
		default:
			return fmt.Errorf("personal: unknown delegation review action %q", record.Decision.Action)
		}
		for _, ref := range record.Artifacts {
			if ref.Producer.Batch != record.BatchID || ref.Producer.Key != record.JobKey {
				return errors.New("personal: review artifact does not belong to its reviewed result")
			}
			if seen[ref.ID] {
				return errors.New("personal: delegation review contains a duplicate artifact version")
			}
			seen[ref.ID] = true
			current, err := checkedArtifact(ctx, tx, parent, ref)
			if err != nil {
				return err
			}
			if review == sandboxartifact.Accepted {
				if record.Supersedes || (current != sandboxartifact.Pending && current != sandboxartifact.Accepted) {
					return errors.New("personal: reviewed artifact version cannot be restored")
				}
			} else if record.Supersedes {
				if current != sandboxartifact.Accepted && current != sandboxartifact.Rejected {
					return errors.New("personal: only an accepted or already invalidated version can be superseded")
				}
			} else if current != sandboxartifact.Pending && current != sandboxartifact.Rejected {
				return errors.New("personal: only a pending or already rejected version can be rejected")
			}
			result, err := tx.ExecContext(ctx, `UPDATE personal_sandbox_artifacts SET review=? WHERE id=? AND review=?`, review, ref.ID, current)
			if err != nil {
				return err
			}
			if changed, err := result.RowsAffected(); err != nil {
				return err
			} else if changed != 1 {
				return errors.New("personal: artifact review changed concurrently")
			}
			if review == sandboxartifact.Accepted {
				if err := checkArtifactLineage(ctx, tx, ref.ID, "", true); err != nil {
					return err
				}
			} else if err := rejectArtifactDescendantsTx(ctx, tx, ref.ID); err != nil {
				return err
			}
		}
	}
	seenRuns := make(map[int64]bool, len(records))
	for _, record := range records {
		if seenRuns[record.RunID] {
			continue
		}
		seenRuns[record.RunID] = true
		if err := s.ensureFileDeliveryPlanTx(ctx, tx, record.RunID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) OpenAccepted(ctx context.Context, parent personal.Run, ref sandboxartifact.Ref) (io.ReadCloser, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkArtifactRun(ctx, tx, parent); err != nil {
		return nil, err
	}
	if _, err := checkedArtifact(ctx, tx, parent, ref); err != nil {
		return nil, err
	}
	if err := checkArtifactLineage(ctx, tx, ref.ID, "", true); err != nil {
		return nil, err
	}
	data, err := readArtifactBytes(ctx, tx, ref)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return data, nil
}

// AffectedJobs includes attempts that actually opened a version or one of
// its derived outputs, including attempts that have not published anything.
func (s *Store) AffectedJobs(ctx context.Context, parent personal.Run, ref sandboxartifact.Ref) ([]sandboxartifact.Job, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := checkedArtifact(ctx, tx, parent, ref); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE derived(id) AS (
		VALUES(?) UNION SELECT d.output_id FROM personal_sandbox_dependencies d JOIN derived v ON v.id=d.input_id
	) SELECT DISTINCT b.consumer FROM personal_sandbox_bindings b JOIN derived v ON v.id=b.input_id
	WHERE b.used_review IS NOT NULL ORDER BY b.consumer`, ref.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []sandboxartifact.Job{}
	for rows.Next() {
		var raw string
		var job sandboxartifact.Job
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// SandboxHandoffs is available to read-only inspection of historical runs.
// It projects the immutable reference and review receipts without reading bytes.
func (s *Store) SandboxHandoffs(ctx context.Context, runID int64) ([]sandboxartifact.Handoff, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='personal_sandbox_bindings')`).Scan(&exists); err != nil {
		return nil, err
	}
	records := []sandboxartifact.Handoff{}
	if !exists {
		return records, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT b.consumer,a.id,a.sha256,a.name,a.mime,a.size,a.producer,b.bound_review,COALESCE(b.used_review,'')
		FROM personal_sandbox_bindings b JOIN personal_sandbox_artifacts a ON a.id=b.input_id
		WHERE a.run_id=? ORDER BY b.rowid`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var record sandboxartifact.Handoff
		var consumer, producer string
		ref := &record.Input
		if err := rows.Scan(&consumer, &ref.ID, &ref.SHA256, &ref.Name, &ref.MIME, &ref.Size, &producer, &record.BoundReview, &record.UsedReview); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(consumer), &record.Consumer); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(producer), &ref.Producer); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}
