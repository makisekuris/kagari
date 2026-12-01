package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"kagari/internal/personal"
	"kagari/internal/textpage"
)

const delegationPreviewSnapshotListColumns = `p.id,p.event_id,p.task_id,p.revision,p.run_id,p.delivery_id,p.created_at`

func authorizeDelegationPreviewReadTx(ctx context.Context, tx *sql.Tx, scope personal.ReadScope, snapshot personal.DelegationPreviewSnapshot) error {
	if (scope.EventID > 0) == (scope.RunID > 0) {
		return errors.New("personal: exactly one preview read scope is required")
	}
	if scope.RunID > 0 {
		reader, err := activeRunTx(ctx, tx, scope.RunID)
		if err != nil {
			return err
		}
		if reader.TaskID != snapshot.TaskID || reader.Revision < snapshot.Revision {
			return errors.New("personal: preview is outside the active Task scope")
		}
		return nil
	}
	var kind personal.EventKind
	var status personal.EventStatus
	var taskID, runID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT kind,status,task_id,run_id FROM personal_events WHERE id=?`, scope.EventID).
		Scan(&kind, &status, &taskID, &runID); err != nil {
		return err
	}
	if status != personal.EventRunning {
		return errors.New("personal: preview read requires an active event")
	}
	if kind == personal.EventTask {
		if !taskID.Valid || !runID.Valid || taskID.Int64 != snapshot.TaskID {
			return errors.New("personal: preview is outside the task callback scope")
		}
		state, identity, err := taskCallbackStateTx(ctx, tx, scope.EventID)
		if err != nil {
			return err
		}
		if state == personal.TaskCallbackStale || identity.taskID != snapshot.TaskID || identity.revision < snapshot.Revision {
			return errors.New("personal: preview is outside the task callback revision")
		}
		return nil
	}
	if kind != personal.EventUser {
		return errors.New("personal: preview read requires a user event or task callback")
	}
	var channel, account, sender string
	if err := tx.QueryRowContext(ctx, `SELECT channel,account,sender FROM personal_events WHERE id=?`, scope.EventID).
		Scan(&channel, &account, &sender); err != nil {
		return err
	}
	var sourceKind personal.EventKind
	var sourceChannel, sourceAccount, sourceSender string
	if err := tx.QueryRowContext(ctx, `SELECT kind,channel,account,sender FROM personal_events WHERE id=?`, snapshot.EventID).
		Scan(&sourceKind, &sourceChannel, &sourceAccount, &sourceSender); err != nil {
		return err
	}
	if sourceKind != personal.EventUser || channel != sourceChannel || account != sourceAccount || sender != sourceSender {
		return errors.New("personal: preview belongs to a different user event scope")
	}
	return nil
}

func (s *Store) ReadDelegationPreview(ctx context.Context, scope personal.ReadScope, id int64, page textpage.Request) (personal.DelegationPreviewPage, error) {
	if id <= 0 {
		return personal.DelegationPreviewPage{}, errors.New("personal: preview snapshot ID must be positive")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	defer tx.Rollback()
	snapshot, err := scanDelegationPreviewSnapshot(tx.QueryRowContext(ctx, `SELECT `+delegationPreviewSnapshotColumns+
		` FROM personal_delegation_preview_snapshots WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return personal.DelegationPreviewPage{}, personal.ErrRecordNotFound
	}
	if err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	if err := authorizeDelegationPreviewReadTx(ctx, tx, scope, snapshot); err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	var evidence string
	if err := tx.QueryRowContext(ctx, `SELECT evidence_json FROM personal_delegation_preview_snapshots WHERE id=?`, id).Scan(&evidence); err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	pageValue, err := textpage.Read(evidence, page, false)
	if err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return personal.DelegationPreviewPage{}, err
	}
	return personal.DelegationPreviewPage{Snapshot: snapshot, Page: pageValue}, nil
}

func (s *Store) ListDelegationPreviews(ctx context.Context, scope personal.ReadScope, query personal.DelegationPreviewQuery) (personal.DelegationPreviewList, error) {
	if query.TaskID <= 0 || query.BeforeID < 0 {
		return personal.DelegationPreviewList{}, errors.New("personal: preview list requires a positive task ID and nonnegative cursor")
	}
	limit, err := textpage.ValidateList("before_id", query.Limit)
	if err != nil {
		return personal.DelegationPreviewList{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return personal.DelegationPreviewList{}, err
	}
	defer tx.Rollback()
	userScope := scope.EventID > 0 && scope.RunID == 0
	var eventIdentity struct{ channel, account, sender string }
	var readerRevision int64
	if userScope {
		var kind personal.EventKind
		var status personal.EventStatus
		var taskID, runID sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT kind,status,task_id,run_id FROM personal_events WHERE id=?`, scope.EventID).
			Scan(&kind, &status, &taskID, &runID); err != nil {
			return personal.DelegationPreviewList{}, err
		}
		if status != personal.EventRunning {
			return personal.DelegationPreviewList{}, errors.New("personal: preview list requires an active event")
		}
		if kind == personal.EventTask {
			if !taskID.Valid || !runID.Valid || taskID.Int64 != query.TaskID {
				return personal.DelegationPreviewList{}, errors.New("personal: preview list is outside the task callback scope")
			}
			state, identity, err := taskCallbackStateTx(ctx, tx, scope.EventID)
			if err != nil {
				return personal.DelegationPreviewList{}, err
			}
			if state == personal.TaskCallbackStale || identity.taskID != query.TaskID {
				return personal.DelegationPreviewList{}, errors.New("personal: preview list is outside the task callback scope")
			}
			readerRevision = identity.revision
			userScope = false
		} else if kind == personal.EventUser {
			if err := tx.QueryRowContext(ctx, `SELECT channel,account,sender FROM personal_events WHERE id=?`, scope.EventID).
				Scan(&eventIdentity.channel, &eventIdentity.account, &eventIdentity.sender); err != nil {
				return personal.DelegationPreviewList{}, err
			}
		} else {
			return personal.DelegationPreviewList{}, errors.New("personal: preview list requires a user event or task callback")
		}
	} else if scope.RunID > 0 && scope.EventID == 0 {
		reader, err := activeRunTx(ctx, tx, scope.RunID)
		if err != nil {
			return personal.DelegationPreviewList{}, err
		}
		if reader.TaskID != query.TaskID {
			return personal.DelegationPreviewList{}, errors.New("personal: preview list is outside the active Task scope")
		}
		readerRevision = reader.Revision
	} else {
		return personal.DelegationPreviewList{}, errors.New("personal: exactly one preview list scope is required")
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+delegationPreviewSnapshotListColumns+
		` FROM personal_delegation_preview_snapshots p JOIN personal_events e ON e.id=p.event_id
		WHERE p.task_id=? AND (?=0 OR p.id<?) AND (?=1 OR p.revision<=?)
		AND (?=0 OR (e.channel=? AND e.account=? AND e.sender=?))
		ORDER BY p.id DESC LIMIT ?`, query.TaskID, query.BeforeID, query.BeforeID,
		previewBoolInt(userScope), readerRevision, previewBoolInt(!userScope), eventIdentity.channel, eventIdentity.account, eventIdentity.sender, limit+1)
	if err != nil {
		return personal.DelegationPreviewList{}, err
	}
	items := make([]personal.DelegationPreviewSnapshot, 0, limit+1)
	for rows.Next() {
		item, err := scanDelegationPreviewSnapshot(rows)
		if err != nil {
			rows.Close()
			return personal.DelegationPreviewList{}, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return personal.DelegationPreviewList{}, err
	}
	if err := rows.Close(); err != nil {
		return personal.DelegationPreviewList{}, err
	}
	result := personal.DelegationPreviewList{Items: items}
	if len(items) > limit {
		result.HasMore = true
		items = items[:limit]
		result.Items = items
		result.NextBeforeID = items[len(items)-1].ID
	}
	if err := tx.Commit(); err != nil {
		return personal.DelegationPreviewList{}, err
	}
	return result, nil
}

func previewBoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
