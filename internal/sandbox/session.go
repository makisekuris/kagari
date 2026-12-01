package sandbox

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed guest.py
var guestProgram string

type boxSession struct {
	server      *localServer
	opts        Options
	target      string
	interpreter string
	lifetime    context.Context
	end         context.CancelFunc
	slot        chan struct{}
	closeMu     sync.Mutex
	removed     bool
}

func (s *boxSession) Close(parent context.Context) error {
	s.end()
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.removed {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, s.opts.CleanupTimeout)
	defer cancel()
	if err := s.server.remove(ctx, s.target); err != nil {
		return fmt.Errorf("remove sandbox: %w", err)
	}
	s.removed = true
	return nil
}

func (s *boxSession) operation(parent context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, s.opts.CommandTimeout)
	defer cancel()
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.lifetime.Err() != nil {
		return errors.New("sandbox session closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := fn(ctx)
	if s.lifetime.Err() != nil && ctx.Err() == nil {
		return errors.New("sandbox session closed")
	}
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), s.Close(context.WithoutCancel(ctx)))
	}
	return err
}

type cappedOutput struct {
	buf       bytes.Buffer
	capacity  int
	truncated bool
}

func (w *cappedOutput) Write(data []byte) (int, error) {
	n := min(len(data), w.capacity-w.buf.Len())
	_, _ = w.buf.Write(data[:n])
	w.truncated = w.truncated || n < len(data)
	return len(data), nil
}

func (s *boxSession) helper(ctx context.Context, op string, request any) ([]byte, error) {
	args := []string{"--home", s.opts.Home, "--url", s.server.url, "--path-prefix", "", "exec"}
	var stdin *bytes.Reader
	if request != nil {
		data, err := json.Marshal(request)
		if err != nil {
			return nil, err
		}
		stdin = bytes.NewReader(append(data, '\n'))
		args = append(args, "-i")
	}
	args = append(args, "--user", "0:0", "--workdir", "/", s.target, "--", s.interpreter, "-I", "-S", "-c", guestProgram, op)
	cmd := exec.CommandContext(ctx, s.opts.Binary, args...)
	cmd.Env = append(hostEnv(s.opts), "BOXLITE_API_KEY="+s.server.token)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout := &cappedOutput{capacity: 2*base64.StdEncoding.EncodedLen(s.opts.OutputBytes) + 1024}
	stderr := &cappedOutput{capacity: 2048}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("BoxLite %s: %w: %s", op, err, strings.TrimSpace(stderr.buf.String()))
	}
	if stdout.truncated {
		return nil, errors.New("invalid oversized sandbox control response")
	}
	if !json.Valid(stdout.buf.Bytes()) {
		return nil, errors.New("incomplete sandbox control response")
	}
	return stdout.buf.Bytes(), nil
}

func (s *boxSession) Run(parent context.Context, argv []string, cwd string) (Result, error) {
	if len(argv) == 0 || argv[0] == "" {
		return Result{}, errors.New("command argv must contain an executable")
	}
	for _, arg := range argv {
		if !utf8.ValidString(arg) || strings.IndexByte(arg, 0) >= 0 {
			return Result{}, errors.New("command arguments must be valid text without NUL bytes")
		}
	}
	if cwd == "" {
		cwd = "."
	}
	if err := ValidatePath(cwd, true); err != nil {
		return Result{}, err
	}
	var result Result
	err := s.operation(parent, func(ctx context.Context) error {
		data, err := s.helper(ctx, "run", map[string]any{"argv": argv, "cwd": cwd, "processes": s.opts.MaxProcesses, "output": s.opts.OutputBytes})
		if err != nil {
			return err
		}
		var reply struct {
			Code        *int   `json:"exit_code"`
			Stdout      []byte `json:"stdout"`
			Stderr      []byte `json:"stderr"`
			StdoutBytes int64  `json:"stdout_bytes"`
			StderrBytes int64  `json:"stderr_bytes"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return err
		}
		if reply.Code == nil || reply.StdoutBytes < 0 || reply.StderrBytes < 0 ||
			int64(len(reply.Stdout)) != min(reply.StdoutBytes, int64(s.opts.OutputBytes)) || int64(len(reply.Stderr)) != min(reply.StderrBytes, int64(s.opts.OutputBytes)) {
			return errors.New("invalid sandbox command result")
		}
		result = Result{ExitCode: *reply.Code, Stdout: string(reply.Stdout), Stderr: string(reply.Stderr), StdoutBytes: reply.StdoutBytes, StderrBytes: reply.StderrBytes,
			StdoutTruncated: int64(len(reply.Stdout)) < reply.StdoutBytes, StderrTruncated: int64(len(reply.Stderr)) < reply.StderrBytes}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}
