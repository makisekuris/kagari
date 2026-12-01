package sqlite

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
)

var publishedAttachmentName = regexp.MustCompile(`^[0-9a-f]{32}\.bin$`)

// Runtime holds the instance lock and has not started any attachment writers.
// At this point a published file without a committed row belongs to an
// interrupted write, even if it was published immediately before restart.
func (s *Store) recoverOrphanedAttachments(ctx context.Context) error {
	if s.db.attachmentDir == "" {
		return nil
	}
	id, err := s.Identity(ctx)
	if err != nil || id == "" {
		return err
	}
	path, err := storeAttachmentDir(s.db.attachmentDir, id)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("attachment directory must be a real directory")
	}

	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return errors.New("attachment directory changed during startup recovery")
	}

	registered, err := s.registeredAttachmentIDs(ctx)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	removed := false
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || !publishedAttachmentName.MatchString(name) || registered[strings.TrimSuffix(name, ".bin")] {
			continue
		}
		if err := root.Remove(name); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		removed = true
	}
	if removed {
		return dir.Sync()
	}
	return nil
}

func (s *Store) registeredAttachmentIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM personal_attachments`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}
