package sandbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const SupervisorCommand = "_boxlite-supervisor"

// Supervise runs the local BoxLite service while its parent holds stdin open.
// The kernel closes the pipe even on SIGKILL. BoxLite 0.15 handles SIGINT for
// graceful shutdown and takes an exclusive lock on its runtime home.
func Supervise(args []string) int {
	if len(args) != 3 || !filepath.IsAbs(args[0]) || !filepath.IsAbs(args[1]) {
		return 2
	}
	grace, err := time.ParseDuration(args[2])
	if err != nil || grace <= 0 || os.Getenv("BOXLITE_SERVE_API_KEY") == "" {
		return 2
	}
	cmd := exec.Command(args[0], "--home", args[1], "serve", "--host", "127.0.0.1", "--port", "0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lost := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(lost) }()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-lost:
		_ = cmd.Process.Signal(os.Interrupt)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case err = <-done:
		case <-timer.C:
			_ = cmd.Process.Kill()
			err = <-done
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func hostEnv(opts Options) []string {
	return []string{"HOME=" + opts.Home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "RUST_LOG=off"}
}

// A new Kagari process may own the store lock while the previous supervisor
// is still unwinding BoxLite. Wait for its runtime lock before starting serve.
func waitHome(ctx context.Context, home string) error {
	f, err := os.OpenFile(filepath.Join(home, ".lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("BoxLite home is in use: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func startServer(ctx context.Context, opts Options) (*localServer, error) {
	if err := waitHome(ctx, opts.Home); err != nil {
		return nil, err
	}
	version := exec.CommandContext(ctx, opts.Binary, "--version")
	version.Env = hostEnv(opts)
	got, err := version.Output()
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("BoxLite unavailable: %w", err)
	}
	if strings.TrimSpace(string(got)) != "boxlite 0.15.0" {
		return nil, fmt.Errorf("expected BoxLite 0.15.0, got %q", strings.TrimSpace(string(got)))
	}
	executable := opts.SupervisorBinary
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	lease, hold, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	s := &localServer{token: rand.Text(), lease: hold, done: make(chan struct{}), client: &http.Client{
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	cmd := exec.Command(executable, SupervisorCommand, opts.Binary, opts.Home, opts.CleanupTimeout.String())
	cmd.Env = append(hostEnv(opts), "BOXLITE_SERVE_API_KEY="+s.token)
	cmd.Stdin = lease
	stderr, err := cmd.StderrPipe()
	if err != nil {
		hold.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		hold.Close()
		stderr.Close()
		return nil, err
	}
	ready := make(chan string, 1)
	go func() {
		output := bufio.NewScanner(stderr)
		var diagnostic string
		for output.Scan() {
			line := output.Text()
			const prefix = "BoxLite REST API server listening on http://"
			if addr, ok := strings.CutPrefix(line, prefix); ok {
				host, port, err := net.SplitHostPort(addr)
				n, portErr := strconv.Atoi(port)
				if err == nil && host == "127.0.0.1" && portErr == nil && n > 0 && n <= 65535 {
					select {
					case ready <- "http://" + addr:
					default:
					}
				}
			}
			diagnostic += line + "\n"
			if len(diagnostic) > 2048 {
				diagnostic = diagnostic[len(diagnostic)-2048:]
			}
		}
		_, _ = io.Copy(io.Discard, stderr)
		s.waitErr = cmd.Wait()
		if s.waitErr != nil && diagnostic != "" {
			s.waitErr = fmt.Errorf("%w: %s", s.waitErr, strings.TrimSpace(diagnostic))
		}
		close(s.done)
	}()
	select {
	case s.url = <-ready:
		return s, nil
	case <-s.done:
		hold.Close()
		return nil, fmt.Errorf("BoxLite server did not start: %w", s.stoppedError())
	case <-ctx.Done():
		hold.Close()
		return nil, ctx.Err()
	}
}

func (s *localServer) stoppedError() error {
	if s.waitErr != nil {
		return s.waitErr
	}
	return errors.New("local BoxLite server exited")
}

func (s *localServer) stop(ctx context.Context) error {
	s.closeLease.Do(func() { s.lease.Close(); s.client.CloseIdleConnections() })
	select {
	case <-s.done:
		return s.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
