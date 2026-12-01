package factdir

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

func (s *Service) preflight(ctx context.Context, result *Result, inputs []Snapshot) error {
	for _, input := range inputs {
		if input.Dir != "" {
			current, err := s.snapshot(ctx, input.Dir, input.Pattern)
			if errors.Is(err, fs.ErrNotExist) || changedPath(err) {
				result.InputConflicts = append(result.InputConflicts, input.Dir)
				continue
			}
			if err != nil {
				return err
			}
			for name, old := range input.Files {
				if current.Files[name] != old {
					result.InputConflicts = append(result.InputConflicts, name)
				}
			}
			for name := range current.Files {
				if _, found := input.Files[name]; !found {
					result.InputConflicts = append(result.InputConflicts, name)
				}
			}
			continue
		}
		for name, old := range input.Files {
			file, err := s.observe(ctx, name, nil)
			if err != nil && !changedPath(err) {
				return err
			}
			if err != nil || file.version != old {
				result.InputConflicts = append(result.InputConflicts, name)
			}
		}
	}
	result.InputConflicts = sortedUnique(result.InputConflicts)
	for _, edit := range result.Edits {
		file, err := s.observe(ctx, edit.Path, nil)
		if err != nil && !changedPath(err) {
			return err
		}
		if err != nil || file.version != edit.Expected {
			result.Conflicts = append(result.Conflicts, edit.Path)
		} else {
			result.Pending = append(result.Pending, edit.Path)
		}
	}
	return nil
}

func changedPath(err error) bool {
	return errors.Is(err, errFileType) || errors.Is(err, errRootChanged) || errors.Is(err, errHardLink)
}

func (s *Service) classify(ctx context.Context, result *Result) error {
	seen := make(map[string]bool, len(result.Applied)+len(result.PreviouslyApplied))
	for _, name := range result.Applied {
		seen[name] = true
	}
	for _, name := range result.PreviouslyApplied {
		seen[name] = true
	}
	result.Applied, result.Pending, result.Conflicts = nil, nil, nil
	result.PreviouslyApplied = nil
	for _, edit := range result.Edits {
		file, err := s.observe(ctx, edit.Path, nil)
		if err != nil && !changedPath(err) {
			return err
		}
		if seen[edit.Path] && (err != nil || file.version != edit.Target) {
			result.PreviouslyApplied = append(result.PreviouslyApplied, edit.Path)
		}
		switch {
		case err != nil:
			result.Conflicts = append(result.Conflicts, edit.Path)
		case file.version == edit.Target:
			result.Applied = append(result.Applied, edit.Path)
		case file.version == edit.Expected:
			result.Pending = append(result.Pending, edit.Path)
		default:
			result.Conflicts = append(result.Conflicts, edit.Path)
		}
	}
	return nil
}

// A process can die between rename and directory sync, or while writing its
// temporary file. Sync an observed target and remove only its journaled temp.
func (s *Service) recoverParent(ctx context.Context, id string, edit EditRecord, atTarget bool) error {
	if edit.Target == "" && !atTarget {
		return nil
	}
	dir, err := s.directory(path.Dir(edit.Path), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if edit.Target == "" {
		return dir.Sync()
	}
	var temp string
	if err := s.db.QueryRowContext(ctx, `SELECT temp FROM fact_candidates WHERE root_identity=? AND id=? AND path=?`, s.identity, id, edit.Path).Scan(&temp); err != nil {
		return err
	}
	if path.Base(temp) != temp || !strings.HasPrefix(temp, ".kagari-fact-") {
		return fmt.Errorf("invalid stored temporary name for %q", edit.Path)
	}
	var info unix.Stat_t
	fd := int(dir.Fd())
	err = unix.Fstatat(fd, temp, &info, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, fs.ErrNotExist) {
		if atTarget {
			return dir.Sync()
		}
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return errFileType
	}
	if info.Nlink != 1 {
		// linkat creates exactly two names during a create. A link to another
		// inode or with another alias does not belong to that publication.
		var target unix.Stat_t
		if edit.Expected != "" || info.Nlink != 2 {
			return errHardLink
		}
		err := unix.Fstatat(fd, path.Base(edit.Path), &target, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, fs.ErrNotExist) {
			return errHardLink
		}
		if err != nil {
			return err
		}
		if target.Dev != info.Dev || target.Ino != info.Ino {
			return errHardLink
		}
	}
	if err := s.checkParent(edit.Path, dir); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd, temp, 0); err != nil {
		return err
	}
	return dir.Sync()
}

func markConflict(result *Result, name string) {
	result.Applied = slices.DeleteFunc(result.Applied, func(p string) bool { return p == name })
	result.Pending = slices.DeleteFunc(result.Pending, func(p string) bool { return p == name })
	if !slices.Contains(result.Conflicts, name) {
		result.Conflicts = append(result.Conflicts, name)
	}
}

func (s *Service) recordConflict(ctx context.Context, result Result) (Result, error) {
	result.Status = Conflict
	if err := s.save(ctx, result); err != nil {
		return result, err
	}
	return result, ErrConflict
}

func (s *Service) finish(ctx context.Context, entry journalEntry, recovering bool) (Result, error) {
	result := entry.result
	if entry.identity != s.identity {
		result.PreviouslyApplied = append(result.PreviouslyApplied, result.Applied...)
		result.Applied, result.Pending, result.Conflicts = nil, nil, nil
		for _, edit := range result.Edits {
			result.Conflicts = append(result.Conflicts, edit.Path)
		}
		return s.recordConflict(ctx, result)
	}
	if err := s.classify(ctx, &result); err != nil {
		return result, err
	}
	if recovering {
		var tempConflicts []string
		for _, edit := range result.Edits {
			if err := s.recoverParent(ctx, result.ID, edit, slices.Contains(result.Applied, edit.Path)); err != nil {
				if !changedPath(err) && !errors.Is(err, ErrConflict) {
					return result, err
				}
				tempConflicts = append(tempConflicts, edit.Path)
			}
		}
		// A crash between linkat and unlinkat during creation leaves both names
		// on the new inode. Classify the target after its own temporary link is gone.
		if err := s.classify(ctx, &result); err != nil {
			return result, err
		}
		for _, name := range tempConflicts {
			markConflict(&result, name)
		}
	}
	if len(result.Conflicts) != 0 {
		return s.recordConflict(ctx, result)
	}
	for _, edit := range result.Edits {
		if slices.Contains(result.Applied, edit.Path) {
			continue
		}
		var temp string
		var data []byte
		if edit.Target != "" {
			err := s.db.QueryRowContext(ctx, `SELECT temp,content FROM fact_candidates WHERE root_identity=? AND id=? AND path=?`, s.identity, result.ID, edit.Path).Scan(&temp, &data)
			if err != nil {
				return result, err
			}
		}
		if err := s.publish(ctx, edit, temp, data); err != nil {
			if !errors.Is(err, ErrConflict) && !changedPath(err) && !errors.Is(err, fs.ErrNotExist) {
				return result, err
			}
			if err := s.classify(ctx, &result); err != nil {
				return result, err
			}
			if !slices.Contains(result.Applied, edit.Path) {
				markConflict(&result, edit.Path)
			}
			if len(result.Conflicts) != 0 {
				return s.recordConflict(ctx, result)
			}
			continue
		}
		if s.afterPublish != nil {
			if err := s.afterPublish(edit.Path); err != nil {
				return result, err
			}
		}
		result.Applied = append(result.Applied, edit.Path)
		result.PreviouslyApplied = slices.DeleteFunc(result.PreviouslyApplied, func(p string) bool { return p == edit.Path })
		result.Pending = slices.DeleteFunc(result.Pending, func(p string) bool { return p == edit.Path })
		if err := s.save(ctx, result); err != nil {
			return result, err
		}
	}
	if err := s.classify(ctx, &result); err != nil {
		return result, err
	}
	// Each item had reached its target. An editor may have saved an older
	// version again before this final verification.
	result.Conflicts = append(result.Conflicts, result.Pending...)
	result.Pending = nil
	if len(result.Conflicts) != 0 {
		return s.recordConflict(ctx, result)
	}
	result.Status = Completed
	return result, s.save(ctx, result)
}
