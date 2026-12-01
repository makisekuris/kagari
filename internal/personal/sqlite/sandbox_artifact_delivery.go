package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
)

func preparePreviewAttachmentDir(ctx context.Context, store *Store) (string, error) {
	return store.prepareAttachmentDir(ctx)
}

func stagePreviewArtifact(ctx context.Context, dir string, tx *sql.Tx, parent personal.Run, ref sandboxartifact.Ref) (stagedAttachment, error) {
	if ref.Name == "" || personal.SafeAttachmentName(ref.Name) != ref.Name || strings.ContainsAny(ref.Name, "/\\") {
		return stagedAttachment{}, errors.New("personal: sandbox artifact has an invalid attachment name")
	}
	review, err := checkedArtifact(ctx, tx, parent, ref)
	if err != nil {
		return stagedAttachment{}, err
	}
	if review != sandboxartifact.Accepted {
		return stagedAttachment{}, errors.New("personal: sandbox artifact must be accepted before delivery")
	}
	if err := checkArtifactLineage(ctx, tx, ref.ID, "", true); err != nil {
		return stagedAttachment{}, err
	}
	reader, err := readArtifactBytes(ctx, tx, ref)
	if err != nil {
		return stagedAttachment{}, err
	}
	defer reader.Close()
	return stageAttachmentFile(dir, ref.Name, ref.MIME, reader)
}

func publishPreviewAttachments(files []stagedAttachment) error {
	for _, file := range files {
		if err := publishStagedAttachment(file); err != nil {
			return err
		}
	}
	return nil
}

func cleanupPreviewAttachments(files []stagedAttachment) {
	for _, file := range files {
		cleanupStagedAttachment(file)
	}
}

func insertPreviewArtifactAttachmentsTx(ctx context.Context, tx *sql.Tx, requestID int64, attachments []stagedAttachment, refs []sandboxartifact.Ref) error {
	if len(attachments) != len(refs) {
		return errors.New("personal: preview attachment and artifact count differs")
	}
	for i, staged := range attachments {
		if err := insertAttachmentMetadata(ctx, tx, staged); err != nil {
			return err
		}
		raw, err := json.Marshal(refs[i])
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO personal_delegation_preview_artifacts(request_id,artifact_id,attachment_id,ref_json)
			VALUES(?,?,?,?)`, requestID, refs[i].ID, staged.attachment.ID, string(raw)); err != nil {
			return err
		}
	}
	return nil
}
