package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"kagari/internal/factdir"
)

func (s *Store) OpenFactDirectory(ctx context.Context, root string) (*factdir.Service, error) {
	return factdir.Open(ctx, root, s.db.DB, func(ctx context.Context, tx *sql.Tx, run factdir.Run) error {
		var active int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM personal_runs r JOIN personal_tasks t ON t.id=r.task_id
           WHERE r.id=? AND r.task_id=? AND r.revision=? AND r.kind='task' AND r.status='running'
           AND t.revision=r.revision AND t.status='running'`, run.RunID, run.TaskID, run.Revision).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task %d revision %d run %d is no longer active", run.TaskID, run.Revision, run.RunID)
		}
		return err
	})
}
