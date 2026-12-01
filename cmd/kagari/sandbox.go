package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"kagari/internal/config"
	"kagari/internal/personal/execution"
	"kagari/internal/personal/sqlite"
	"kagari/internal/sandbox"
)

// resolvePath resolves symlinks in existing parents as well as the leaf.
// BoxLite, logs and attachment directories may not exist on the first start.
func resolvePath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(abs)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) || abs == filepath.Dir(abs) {
			return "", err
		}
		suffix = append(suffix, filepath.Base(abs))
		abs = filepath.Dir(abs)
	}
}

// Compare existing filesystem identities as well as pathnames. This includes
// alternate spellings on case-insensitive volumes and not-yet-created leaves.
func pathContains(ancestor, child string) (bool, error) {
	relative, err := filepath.Rel(ancestor, child)
	if err != nil {
		return false, err
	}
	if filepath.IsLocal(relative) {
		return true, nil
	}
	info, err := os.Stat(ancestor)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for {
		found, err := os.Stat(child)
		if err == nil && os.SameFile(info, found) {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(child)
		if parent == child {
			return false, nil
		}
		child = parent
	}
}

func separateFactRoot(root string, privatePaths ...string) error {
	fact, err := resolvePath(root)
	if err != nil {
		return err
	}
	for _, p := range privatePaths {
		if p == "" {
			continue
		}
		other, err := resolvePath(p)
		if err != nil {
			return err
		}
		contains, err := pathContains(fact, other)
		if err != nil {
			return err
		}
		inside, err := pathContains(other, fact)
		if err != nil {
			return err
		}
		if contains || inside {
			return fmt.Errorf("fact root overlaps private service path %s", p)
		}
	}
	return nil
}

func openTaskSandbox(ctx context.Context, cfg config.Config, store *sqlite.Store, owner, logs string) (execution.SandboxOptions, func() error, error) {
	var options execution.SandboxOptions
	s := cfg.Sandbox
	if cfg.Storage.Path == ":memory:" || strings.HasPrefix(cfg.Storage.Path, "file:") {
		return options, nil, errors.New("sandbox requires storage.path to name a database file")
	}
	home, err := filepath.Abs(cfg.Storage.Path + ".sandboxes")
	if err != nil {
		return options, nil, err
	}
	if s.FactRoot != "" {
		kagari, err := os.Executable()
		if err != nil {
			return options, nil, err
		}
		binary, err := exec.LookPath(s.Binary)
		if err != nil {
			return options, nil, err
		}
		binary, err = filepath.EvalSymlinks(binary)
		if err != nil {
			return options, nil, err
		}
		err = separateFactRoot(s.FactRoot, home, logs, kagari, binary, filepath.Join(filepath.Dir(binary), "boxlite-runtime"), cfg.ProfilePath, cfg.Storage.Path, cfg.Storage.Path+".workspaces", cfg.Storage.Path+".channels",
			filepath.Join(filepath.Dir(cfg.Storage.Path), "attachments-"+owner), ".env", cfg.ConfigFile)
		if err != nil {
			return options, nil, err
		}
		options.Facts, err = store.OpenFactDirectory(ctx, s.FactRoot)
		if err != nil {
			return options, nil, err
		}
	}
	backend, err := sandbox.NewBoxLite(sandbox.Options{Binary: s.Binary, Home: home, Owner: owner, Image: s.Image, CPUs: s.CPUs, MemoryMiB: s.MemoryMiB, DiskGB: s.DiskGB, MaxProcesses: s.MaxProcesses, OutputBytes: s.OutputBytes, CommandTimeout: s.CommandTimeout, CleanupTimeout: s.CleanupTimeout})
	close := func() error {
		var err error
		if backend != nil {
			stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.CleanupTimeout)
			defer cancel()
			err = backend.Shutdown(stop)
		}
		if options.Facts != nil {
			err = errors.Join(err, options.Facts.Close())
		}
		return err
	}
	if err == nil {
		err = backend.Recover(ctx)
	}
	if err != nil {
		return options, nil, errors.Join(err, close())
	}
	options.Backend = backend
	return options, close, nil
}
