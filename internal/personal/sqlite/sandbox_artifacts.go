package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"

	"github.com/google/uuid"
	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
)

var _ sandboxartifact.Repository = (*Store)(nil)

// Job identities include the batch, job key and execution attempt, in addition
// to their owning task, run and revision. Candidate IDs never enter the channel
// attachment table. Only the parent can promote accepted bytes to an attachment.
const sandboxArtifactSchema = `
CREATE TABLE IF NOT EXISTS personal_sandbox_artifacts (
  id TEXT PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES personal_runs(id),
  producer TEXT NOT NULL CHECK(json_valid(producer)), name TEXT NOT NULL, mime TEXT NOT NULL,
  sha256 TEXT NOT NULL, size INTEGER NOT NULL CHECK(size>=0),
  inputs_key TEXT NOT NULL, review TEXT NOT NULL DEFAULT 'pending' CHECK(review IN ('pending','accepted','rejected')),
  content BLOB NOT NULL CHECK(length(content)=size),
  UNIQUE(producer,name,mime,sha256,inputs_key)
);
CREATE TABLE IF NOT EXISTS personal_sandbox_bindings (
  consumer TEXT NOT NULL CHECK(json_valid(consumer)), input_id TEXT NOT NULL REFERENCES personal_sandbox_artifacts(id),
  bound_review TEXT NOT NULL, used_review TEXT, PRIMARY KEY(consumer,input_id)
);
CREATE INDEX IF NOT EXISTS personal_sandbox_consumers ON personal_sandbox_bindings(input_id,consumer);
CREATE TABLE IF NOT EXISTS personal_sandbox_dependencies (
  output_id TEXT NOT NULL REFERENCES personal_sandbox_artifacts(id),
  input_id TEXT NOT NULL REFERENCES personal_sandbox_artifacts(id), used_review TEXT NOT NULL,
  PRIMARY KEY(output_id,input_id)
);
CREATE INDEX IF NOT EXISTS personal_sandbox_dependents ON personal_sandbox_dependencies(input_id,output_id);
`

func artifactJobKey(job sandboxartifact.Job) (string, error) {
	if err := job.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(job)
	return string(raw), err
}

func artifactRun(job sandboxartifact.Job) personal.Run {
	return personal.Run{ID: job.RunID, TaskID: job.TaskID, Revision: job.Revision}
}

func checkArtifactRun(ctx context.Context, tx *sql.Tx, parent personal.Run) error {
	current, err := activeRunTx(ctx, tx, parent.ID)
	if err != nil {
		return err
	}
	if current.TaskID != parent.TaskID || current.Revision != parent.Revision {
		return errors.New("sandbox artifact belongs to another task or revision")
	}
	return nil
}

func artifactDigest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (s *Store) SaveCandidate(ctx context.Context, producer sandboxartifact.Job, name, mediaType string, source io.Reader) (sandboxartifact.Ref, error) {
	key, err := artifactJobKey(producer)
	if err != nil {
		return sandboxartifact.Ref{}, err
	}
	if source == nil || name == "" || personal.SafeAttachmentName(name) != name || strings.ContainsAny(name, "/\\") {
		return sandboxartifact.Ref{}, errors.New("sandbox candidate requires a filename and readable bytes")
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType != "" {
		mediaType, _, err = mime.ParseMediaType(mediaType)
		if err != nil {
			return sandboxartifact.Ref{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return sandboxartifact.Ref{}, err
	}
	data, err := io.ReadAll(io.LimitReader(source, channel.MaxFileBytes+1))
	if err != nil {
		return sandboxartifact.Ref{}, err
	}
	if int64(len(data)) > channel.MaxFileBytes {
		return sandboxartifact.Ref{}, fmt.Errorf("sandbox candidate exceeds %d bytes", channel.MaxFileBytes)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sandboxartifact.Ref{}, err
	}
	defer tx.Rollback()
	if err := checkArtifactRun(ctx, tx, artifactRun(producer)); err != nil {
		return sandboxartifact.Ref{}, err
	}
	// The immutable version includes the exact input IDs this attempt actually
	// opened before publication. Later allocations cannot rewrite its provenance.
	var inputsKey string
	if err := tx.QueryRowContext(ctx, `SELECT json_group_array(input_id) FROM
		(SELECT input_id FROM personal_sandbox_bindings WHERE consumer=? AND used_review IS NOT NULL ORDER BY input_id)`, key).Scan(&inputsKey); err != nil {
		return sandboxartifact.Ref{}, err
	}
	ref := sandboxartifact.Ref{SHA256: artifactDigest(data), Name: name, MIME: mediaType, Size: int64(len(data)), Producer: producer}
	err = tx.QueryRowContext(ctx, `SELECT id FROM personal_sandbox_artifacts WHERE producer=? AND name=? AND mime=? AND sha256=? AND inputs_key=?`,
		key, name, mediaType, ref.SHA256, inputsKey).Scan(&ref.ID)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return sandboxartifact.Ref{}, err
		}
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return sandboxartifact.Ref{}, err
	}
	ref.ID = "artifact_" + uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_sandbox_artifacts(id,run_id,producer,name,mime,sha256,size,inputs_key,content)
		VALUES(?,?,?,?,?,?,?,?,?)`, ref.ID, producer.RunID, key, name, mediaType, ref.SHA256, ref.Size, inputsKey, data); err != nil {
		return sandboxartifact.Ref{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_sandbox_dependencies(output_id,input_id,used_review)
		SELECT ?,input_id,used_review FROM personal_sandbox_bindings WHERE consumer=? AND used_review IS NOT NULL`, ref.ID, key); err != nil {
		return sandboxartifact.Ref{}, err
	}
	if err := tx.Commit(); err != nil {
		return sandboxartifact.Ref{}, err
	}
	return ref, nil
}

// checkedArtifact authenticates the complete public reference, including its
// producer. A foreign-run ID yields no metadata or bytes.
func checkedArtifact(ctx context.Context, tx *sql.Tx, parent personal.Run, ref sandboxartifact.Ref) (sandboxartifact.Review, error) {
	if ref.Producer.TaskID != parent.TaskID || ref.Producer.RunID != parent.ID || ref.Producer.Revision != parent.Revision {
		return "", errors.New("sandbox artifact is outside this task run and revision")
	}
	key, err := artifactJobKey(ref.Producer)
	if err != nil {
		return "", err
	}
	var review sandboxartifact.Review
	err = tx.QueryRowContext(ctx, `SELECT review FROM personal_sandbox_artifacts
		WHERE id=? AND run_id=? AND producer=? AND name=? AND mime=? AND sha256=? AND size=?`,
		ref.ID, parent.ID, key, ref.Name, ref.MIME, ref.SHA256, ref.Size).Scan(&review)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("sandbox artifact reference does not match its stored version")
	}
	return review, err
}

func readArtifactBytes(ctx context.Context, tx *sql.Tx, ref sandboxartifact.Ref) (io.ReadCloser, error) {
	var data []byte
	if err := tx.QueryRowContext(ctx, `SELECT content FROM personal_sandbox_artifacts WHERE id=? AND length(content)=? AND size<=?`,
		ref.ID, ref.Size, channel.MaxFileBytes).Scan(&data); err != nil {
		return nil, err
	}
	if artifactDigest(data) != ref.SHA256 {
		return nil, errors.New("stored sandbox artifact has the wrong SHA-256")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
