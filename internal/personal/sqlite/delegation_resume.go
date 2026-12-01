package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

// One row per job preserves the batch identity and dispatch order. Finishing a
// job and reviewing its result are separate durability boundaries.
const delegationResumeSchema = `
CREATE TABLE IF NOT EXISTS personal_delegation_jobs (
 run_id INTEGER NOT NULL REFERENCES personal_runs(id),
 ordinal INTEGER NOT NULL, batch_id TEXT NOT NULL, position INTEGER NOT NULL,
 job_key TEXT NOT NULL, job TEXT NOT NULL, finished TEXT, reviews TEXT NOT NULL DEFAULT '[]',
 PRIMARY KEY(run_id,batch_id,job_key), UNIQUE(run_id,ordinal,position)
);`

func (s *Store) SaveDelegationBatch(ctx context.Context, run personal.Run, batchID string, ordinal int, jobs []subagent.Job) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkArtifactRun(ctx, tx, run); err != nil {
		return err
	}
	for i, job := range jobs {
		raw, err := json.Marshal(job)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO personal_delegation_jobs(run_id,ordinal,batch_id,position,job_key,job) VALUES(?,?,?,?,?,?)`, run.ID, ordinal, batchID, i, job.Key, string(raw)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SaveDelegationOutcome(ctx context.Context, run personal.Run, batchID string, job subagent.JobArchive) error {
	raw, err := json.Marshal(job)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkArtifactRun(ctx, tx, run); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE personal_delegation_jobs SET finished=? WHERE run_id=? AND batch_id=? AND job_key=? AND reviews='[]'`, string(raw), run.ID, batchID, job.Job.Key)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("personal: no unreviewed dispatch for %s/%s", batchID, job.Job.Key)
	}
	return tx.Commit()
}

func (s *Store) DelegationBatches(ctx context.Context, run personal.Run) ([]subagent.BatchArchive, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.ordinal,j.batch_id,j.job,j.finished,j.reviews FROM personal_delegation_jobs j
 JOIN personal_runs r ON r.id=j.run_id WHERE r.id=? AND r.task_id=? AND r.revision=? ORDER BY j.ordinal,j.position`, run.ID, run.TaskID, run.Revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batches []subagent.BatchArchive
	for rows.Next() {
		var ordinal int
		var id, spec, reviews string
		var finished sql.NullString
		if err := rows.Scan(&ordinal, &id, &spec, &finished, &reviews); err != nil {
			return nil, err
		}
		if len(batches) == 0 || batches[len(batches)-1].ID != id {
			batches = append(batches, subagent.BatchArchive{ID: id, Ordinal: ordinal})
		}
		var j subagent.JobArchive
		if finished.Valid {
			if err := json.Unmarshal([]byte(finished.String), &j); err != nil {
				return nil, err
			}
		} else if err := json.Unmarshal([]byte(spec), &j.Job); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(reviews), &j.ReviewHistory); err != nil {
			return nil, err
		}
		if n := len(j.ReviewHistory); n > 0 {
			j.Review = &j.ReviewHistory[n-1]
		}
		b := &batches[len(batches)-1]
		b.Jobs = append(b.Jobs, j)
	}
	return batches, rows.Err()
}
