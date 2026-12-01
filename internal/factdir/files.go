package factdir

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"kagari/internal/channel"

	"golang.org/x/sys/unix"
)

var errFileType = errors.New("symbolic link or unexpected file type in fact path")
var errRootChanged = errors.New("configured fact directory was moved or replaced")
var errHardLink = errors.New("fact file has multiple hard links")

const MaxReadBytes = channel.MaxFileBytes
const MaxChangeBytes = channel.MaxFileBytes

// openAt receives exactly one component. Directory descriptors pin each parent
// and O_NOFOLLOW also rejects links pointing elsewhere within the same root.
func openAt(dir *os.File, base string, flags int, mode uint32) (*os.File, error) {
	if base != "." && !validPath(base, false) || strings.ContainsRune(base, '/') {
		return nil, fmt.Errorf("invalid fact path component %q", base)
	}
	fd, err := unix.Openat(int(dir.Fd()), base, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			err = errFileType
		}
		return nil, &fs.PathError{Op: "openat", Path: path.Join(dir.Name(), base), Err: err}
	}
	return os.NewFile(uintptr(fd), path.Join(dir.Name(), base)), nil
}

func (s *Service) directory(name string, create bool) (*os.File, error) {
	if !validPath(name, true) {
		return nil, fmt.Errorf("invalid fact directory path %q", name)
	}
	if err := s.checkRoot(); err != nil {
		return nil, err
	}
	dir, err := openAt(s.root, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil || name == "." {
		return dir, err
	}
	for component := range strings.SplitSeq(name, "/") {
		next, err := openAt(dir, component, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if create && errors.Is(err, fs.ErrNotExist) {
			err = unix.Mkdirat(int(dir.Fd()), component, 0700)
			if err == nil || errors.Is(err, fs.ErrExist) {
				if err = dir.Sync(); err == nil {
					next, err = openAt(dir, component, unix.O_RDONLY|unix.O_DIRECTORY, 0)
				}
			}
		}
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func (s *Service) checkRoot() error {
	current, err := os.Stat(s.name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(current, s.rootInfo) {
		return errRootChanged
	}
	return err
}

// Re-resolve the named parent after staging bytes. An editor may have moved
// it while the temporary file was being written to its open directory handle.
func (s *Service) checkParent(name string, dir *os.File) error {
	current, err := s.directory(path.Dir(name), false)
	if err != nil {
		return err
	}
	defer current.Close()
	before, err := dir.Stat()
	if err != nil {
		return err
	}
	after, err := current.Stat()
	if err == nil && !os.SameFile(before, after) {
		return ErrConflict
	}
	return err
}

type observed struct {
	version string
	mode    fs.FileMode
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func observeAt(ctx context.Context, dir *os.File, base string, dst io.Writer) (observed, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), base, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, fs.ErrNotExist) {
		return observed{}, nil
	}
	if err != nil {
		return observed{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return observed{}, fmt.Errorf("%s: %w", base, errFileType)
	}
	if stat.Nlink != 1 {
		return observed{}, fmt.Errorf("%s: %w", base, errHardLink)
	}
	file, err := openAt(dir, base, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return observed{}, nil
	}
	if err != nil {
		return observed{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return observed{}, err
	}
	if !info.Mode().IsRegular() {
		return observed{}, fmt.Errorf("%s: %w", base, errFileType)
	}
	if info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return observed{}, fmt.Errorf("%s: %w", base, errHardLink)
	}
	var source io.Reader = file
	hash := sha256.New()
	var w io.Writer = hash
	if dst != nil {
		if info.Size() > MaxReadBytes {
			return observed{}, fmt.Errorf("fact file exceeds %d bytes", MaxReadBytes)
		}
		source = io.LimitReader(file, MaxReadBytes+1)
		w = io.MultiWriter(hash, dst)
	}
	n, err := io.Copy(w, contextReader{ctx, source})
	if err != nil {
		return observed{}, err
	}
	if dst != nil && n > MaxReadBytes {
		return observed{}, fmt.Errorf("fact file exceeds %d bytes", MaxReadBytes)
	}
	info, err = file.Stat()
	if err != nil {
		return observed{}, err
	}
	if info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return observed{}, fmt.Errorf("%s: %w", base, errHardLink)
	}
	return observed{version: hex.EncodeToString(hash.Sum(nil)), mode: info.Mode().Perm()}, nil
}

func (s *Service) observe(ctx context.Context, name string, dst io.Writer) (observed, error) {
	if err := ctx.Err(); err != nil {
		return observed{}, err
	}
	dir, err := s.directory(path.Dir(name), false)
	if errors.Is(err, fs.ErrNotExist) {
		return observed{}, nil
	}
	if err != nil {
		return observed{}, err
	}
	defer dir.Close()
	return observeAt(ctx, dir, path.Base(name), dst)
}

func (s *Service) Read(ctx context.Context, scope Scope, name string) ([]byte, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !allows(scope.Read, name, false) {
		return nil, "", fmt.Errorf("read of %q is outside the granted scope", name)
	}
	var data bytes.Buffer
	file, err := s.observe(ctx, name, &data)
	if err == nil && file.version == "" {
		err = &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	if err != nil {
		return nil, "", err
	}
	return data.Bytes(), file.version, nil
}

// Version also permits inspecting the precondition of an authorized write
// target. It returns an empty digest when the path does not exist.
func (s *Service) Version(ctx context.Context, scope Scope, name string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !allows(scope.Read, name, false) && !allows(scope.Create, name, false) && !allows(scope.Replace, name, false) && !allows(scope.Delete, name, false) {
		return "", fmt.Errorf("version of %q is outside the granted scope", name)
	}
	file, err := s.observe(ctx, name, nil)
	return file.version, err
}

func (s *Service) Snapshot(ctx context.Context, scope Scope, dir, pattern string) (Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !allows(scope.Read, dir, true) || !validPattern(pattern) {
		return Snapshot{}, errors.New("invalid or unauthorized fact input directory or pattern")
	}
	return s.snapshot(ctx, dir, pattern)
}

func (s *Service) snapshot(ctx context.Context, name, pattern string) (Snapshot, error) {
	dir, err := s.directory(name, false)
	if err != nil {
		return Snapshot{}, err
	}
	defer dir.Close()
	result := Snapshot{Dir: name, Pattern: pattern, Files: make(map[string]string)}
	return result, walk(ctx, dir, name, &result)
}

func walk(ctx context.Context, dir *os.File, prefix string, snap *Snapshot) error {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := path.Join(prefix, entry.Name())
		if entry.IsDir() {
			child, err := openAt(dir, entry.Name(), unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				return err
			}
			err = walk(ctx, child, name, snap)
			child.Close()
			if err != nil {
				return err
			}
		} else if match, _ := path.Match(snap.Pattern, entry.Name()); match && entry.Type().IsRegular() {
			file, err := observeAt(ctx, dir, entry.Name(), nil)
			if err != nil {
				return fmt.Errorf("snapshot %q: %w", name, err)
			}
			if file.version != "" {
				snap.Files[name] = file.version
			}
		}
	}
	return ctx.Err()
}

// publish writes into the destination directory so replacement is atomic on
// that filesystem. The random temporary name was reserved in the SQLite plan.
func (s *Service) publish(ctx context.Context, edit EditRecord, temp string, data []byte) error {
	dir, err := s.directory(path.Dir(edit.Path), edit.Expected == "" && edit.Target != "")
	if err != nil {
		return err
	}
	defer dir.Close()
	base := path.Base(edit.Path)
	observed, err := observeAt(ctx, dir, base, nil)
	if err != nil {
		return err
	}
	if observed.version == edit.Target {
		return nil
	}
	if observed.version != edit.Expected {
		return ErrConflict
	}
	fd := int(dir.Fd())
	if edit.Target == "" {
		if err := s.checkParent(edit.Path, dir); err != nil {
			return err
		}
		if err := unix.Unlinkat(fd, base, 0); err != nil {
			return err
		}
		return dir.Sync()
	}
	if version(data) != edit.Target {
		return fmt.Errorf("journaled candidate for %q has the wrong digest", edit.Path)
	}
	f, err := openAt(dir, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return err
	}
	tempExists := true
	defer func() {
		if tempExists {
			unix.Unlinkat(fd, temp, 0)
		}
	}()
	_, err = f.Write(data)
	if err == nil && edit.Expected != "" {
		err = f.Chmod(observed.mode)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := s.checkParent(edit.Path, dir); err != nil {
		return err
	}
	observed, err = observeAt(ctx, dir, base, nil)
	if err != nil {
		return err
	}
	if observed.version == edit.Target {
		return nil
	}
	if observed.version != edit.Expected {
		return ErrConflict
	}
	if edit.Expected == "" {
		// linkat fails atomically if an editor created the file after the check.
		err = unix.Linkat(fd, temp, fd, base, 0)
		if errors.Is(err, fs.ErrExist) {
			return ErrConflict
		}
		if err == nil {
			err = unix.Unlinkat(fd, temp, 0)
		}
	} else {
		err = unix.Renameat(fd, temp, fd, base)
	}
	if err != nil {
		return err
	}
	tempExists = false
	return dir.Sync()
}
