package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"

	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

const delegationBindingsSchema = `
CREATE TABLE IF NOT EXISTS personal_delegation_bindings (
 run_id INTEGER NOT NULL REFERENCES personal_runs(id),
 batch_number INTEGER NOT NULL CHECK(batch_number>0),
 job_key TEXT NOT NULL,
 spec_digest BLOB NOT NULL,
 definition TEXT NOT NULL,
 PRIMARY KEY(run_id,batch_number,job_key,spec_digest)
);
`

// A recovered attempt can reconstruct execution state. Replaying a dispatch with
// the same instructions must still use the role definitions originally selected.
func (s *Store) BindDelegationJobs(ctx context.Context, run personal.Run, ordinal int, jobs []subagent.Job) ([]subagent.Job, error) {
	if ordinal < 1 || len(jobs) == 0 {
		return nil, errors.New("personal: a batch and its jobs are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_runs r JOIN personal_tasks t ON t.id=r.task_id
 WHERE r.id=? AND r.task_id=? AND r.revision=? AND t.revision=r.revision AND r.status='running' AND t.status='running')`, run.ID, run.TaskID, run.Revision).Scan(&active)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, errors.New("personal: cannot bind jobs to an inactive task run")
	}
	bound := append([]subagent.Job(nil), jobs...)
	for i, job := range jobs {
		def := job.Frozen
		if def == nil {
			return nil, errors.New("personal: cannot bind an unresolved role")
		}
		job.Frozen = nil
		raw, err := json.Marshal(job)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(raw)
		role, err := json.Marshal(def)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO personal_delegation_bindings(run_id,batch_number,job_key,spec_digest,definition) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, run.ID, ordinal, job.Key, digest[:], string(role))
		if err != nil {
			return nil, err
		}
		var saved string
		err = tx.QueryRowContext(ctx, `SELECT definition FROM personal_delegation_bindings WHERE run_id=? AND batch_number=? AND job_key=? AND spec_digest=?`, run.ID, ordinal, job.Key, digest[:]).Scan(&saved)
		if err != nil {
			return nil, err
		}
		var original subagent.Definition
		if err = json.Unmarshal([]byte(saved), &original); err != nil {
			return nil, err
		}
		bound[i].Frozen = &original
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return bound, nil
}

// TaskRequestJobs returns an existing dispatch before attempting to resolve role
// names again. A replay may arrive after an administrator has removed a role.
func (s *Store) TaskRequestJobs(ctx context.Context, eventID int64, key, operation string) ([]subagent.Job, error) {
	var input string
	err := s.db.QueryRowContext(ctx, `SELECT r.input FROM personal_requests q JOIN personal_runs r ON r.id=q.run_id
 WHERE q.event_id=? AND q.request_key=? AND q.operation=? AND r.event_id=q.event_id`, eventID, key, operation).Scan(&input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	frozen, err := personal.DecodeTaskInput(input)
	return frozen.Jobs, err
}
