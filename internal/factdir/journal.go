package factdir

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

type Service struct {
	mu       sync.RWMutex
	root     *os.File
	rootInfo os.FileInfo
	name     string
	identity string
	db       *sql.DB
	guard    func(context.Context, *sql.Tx, Run) error

	// Fault injection after the directory entry is durable, before its receipt.
	afterPublish func(string) error
}

const schema = `
CREATE TABLE IF NOT EXISTS fact_changes (
  root TEXT NOT NULL, id TEXT NOT NULL, root_identity TEXT NOT NULL,
  task_id INTEGER NOT NULL, run_id INTEGER NOT NULL, revision INTEGER NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('applying','completed','conflict')),
  inputs BLOB NOT NULL, result BLOB NOT NULL, PRIMARY KEY (root_identity,id)
);
CREATE INDEX IF NOT EXISTS fact_change_runs ON fact_changes (task_id,run_id,revision,root);
CREATE TABLE IF NOT EXISTS fact_candidates (
  root_identity TEXT NOT NULL, id TEXT NOT NULL, path TEXT NOT NULL, temp TEXT NOT NULL, content BLOB NOT NULL,
  PRIMARY KEY (root_identity,id,path), FOREIGN KEY (root_identity,id) REFERENCES fact_changes(root_identity,id)
);`

// Open acquires exclusive service ownership of the configured directory and
// reconciles interrupted groups. The caller owns db and its application-level
// instance lock. guard must check the active run, revision and cancellation in
// the supplied transaction on the same database used to cancel tasks.
func Open(ctx context.Context, rootPath string, db *sql.DB, guard func(context.Context, *sql.Tx, Run) error) (*Service, error) {
	if rootPath == "" || db == nil || guard == nil {
		return nil, errors.New("fact directory requires a root, journal database and transactional run guard")
	}
	name, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, err
	}
	anchor, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	root, err := anchor.Open(".")
	anchor.Close()
	if err != nil {
		return nil, err
	}
	s := &Service{name: name, root: root, db: db, guard: guard}
	if err := unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		root.Close()
		return nil, fmt.Errorf("claim fact directory: %w", err)
	}
	info, err := root.Stat()
	if err == nil {
		s.rootInfo = info
		stat := info.Sys().(*syscall.Stat_t)
		s.identity = fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
		_, err = db.ExecContext(ctx, schema)
	}
	if err == nil {
		err = s.recover(ctx)
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return s, nil
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.root.Close()
}

// Identity binds a task revision's grant to the opened physical root.
func (s *Service) Identity() string {
	return s.identity
}

type journalEntry struct {
	result   Result
	inputs   []byte
	identity string
}

func (s *Service) load(ctx context.Context, identity, id string) (journalEntry, error) {
	var entry journalEntry
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT result,inputs,root_identity FROM fact_changes WHERE root_identity=? AND id=?`, identity, id).
		Scan(&raw, &entry.inputs, &entry.identity)
	if err != nil {
		return entry, err
	}
	err = json.Unmarshal(raw, &entry.result)
	return entry, err
}

// Results returns receipts even after cancellation, a revision change or a restart.
func (s *Service) Results(ctx context.Context, run Run) ([]Result, error) {
	return resultsForRun(ctx, s.db, run, s.name, s.identity)
}

// ResultsForRun reads the original receipts across configured roots. Inspection
// of a database from before fact directories were enabled returns no receipts.
func ResultsForRun(ctx context.Context, db *sql.DB, run Run) ([]Result, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='fact_changes')`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return []Result{}, nil
	}
	return resultsForRun(ctx, db, run, "", "")
}

func resultsForRun(ctx context.Context, db *sql.DB, run Run, root, identity string) ([]Result, error) {
	query := `SELECT result FROM fact_changes WHERE task_id=? AND run_id=? AND revision=?`
	args := []any{run.TaskID, run.RunID, run.Revision}
	if root != "" {
		query += ` AND (root=? OR root_identity=?)`
		args = append(args, root, identity)
	}
	rows, err := db.QueryContext(ctx, query+` ORDER BY rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := []Result{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var result Result
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, rows.Err()
}

func (s *Service) recover(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT root_identity,id FROM fact_changes WHERE (root=? OR root_identity=?) AND status=? ORDER BY rowid`, s.name, s.identity, Applying)
	if err != nil {
		return err
	}
	type pending struct{ identity, id string }
	var ids []pending
	for rows.Next() {
		var id pending
		if err := rows.Scan(&id.identity, &id.id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close() // The personal store supplies a single connection.
	if err != nil {
		return err
	}
	for _, id := range ids {
		entry, err := s.load(ctx, id.identity, id.id)
		if err != nil {
			return err
		}
		if _, err := s.finish(context.WithoutCancel(ctx), entry, true); err != nil && !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return nil
}

// Input checks are a set. Page order, empty selections, and duplicate checks
// do not give a retried proposal a different identity.
func frozenInputs(snapshots []Snapshot) ([]byte, error) {
	items := make([]json.RawMessage, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if len(snapshot.Files) == 0 {
			if snapshot.Dir == "" {
				continue
			}
			snapshot.Files = map[string]string{}
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	slices.SortFunc(items, func(a, b json.RawMessage) int { return bytes.Compare(a, b) })
	items = slices.CompactFunc(items, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) })
	return json.Marshal(items)
}

// Apply first checks all read and write preconditions. Its first committed
// transaction saves the accepted bytes and the run guard's decision before any
// directory mutation. A committed group finishes independently of caller
// cancellation. Reusing an ID is allowed only for the same run and proposal.
func (s *Service) Apply(ctx context.Context, scope Scope, change Change) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if _, err := s.root.Stat(); err != nil {
		return Result{}, err
	}
	p, err := prepare(scope, change)
	if err != nil {
		return Result{}, err
	}
	if err := s.recover(ctx); err != nil {
		return Result{}, err
	}
	if err := s.checkRoot(); err != nil {
		return Result{}, err
	}
	inputs, err := frozenInputs(p.Inputs)
	if err != nil {
		return Result{}, err
	}
	entry, err := s.load(ctx, s.identity, change.ID)
	if err == nil {
		if entry.result.Run != change.Run || !slices.Equal(p.Edits, entry.result.Edits) || !bytes.Equal(inputs, entry.inputs) {
			return Result{}, fmt.Errorf("fact change ID %q already identifies another proposal", change.ID)
		}
		if entry.result.Status == Conflict {
			return entry.result, ErrConflict
		}
		return entry.result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	result := Result{ID: change.ID, Root: s.identity, Run: change.Run, Status: Applying, Edits: p.Edits}
	if err := s.preflight(ctx, &result, p.Inputs); err != nil {
		return Result{}, err
	}
	if len(result.Conflicts)+len(result.InputConflicts) != 0 {
		result.Status = Conflict
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO fact_changes(root,id,root_identity,task_id,run_id,revision,status,inputs,result) VALUES(?,?,?,?,?,?,?,?,?)`,
		s.name, result.ID, s.identity, change.Run.TaskID, change.Run.RunID, change.Run.Revision, result.Status, inputs, raw)
	if err != nil {
		return Result{}, err
	}
	// The insert has acquired SQLite's writer lock. Cancellation transactions
	// can only commit before this guard reads or after the full group is durable.
	if err := s.guard(ctx, tx, change.Run); err != nil {
		return Result{}, err
	}
	for _, edit := range change.Edits {
		if edit.Delete {
			continue
		}
		data := edit.Data
		if data == nil {
			data = []byte{}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO fact_candidates(root_identity,id,path,temp,content) VALUES(?,?,?,?,?)`,
			s.identity, change.ID, edit.Path, ".kagari-fact-"+uuid.NewString(), data); err != nil {
			return Result{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	if result.Status == Conflict {
		return result, ErrConflict
	}
	return s.finish(context.WithoutCancel(ctx), journalEntry{result: result, identity: s.identity}, false)
}

func (s *Service) save(ctx context.Context, result Result) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE fact_changes SET status=?,result=? WHERE root_identity=? AND id=?`, result.Status, raw, result.Root, result.ID); err != nil {
		return err
	}
	if result.Status == Completed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM fact_candidates WHERE root_identity=? AND id=?`, result.Root, result.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
