package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"kagari/internal/logging"
)

type Options struct {
	Binary, Home, Owner, Image     string
	SupervisorBinary               string // defaults to the running Kagari executable
	CPUs, MemoryMiB, DiskGB        int
	MaxProcesses, OutputBytes      int
	CommandTimeout, CleanupTimeout time.Duration
}

type BoxLite struct {
	opts   Options
	prefix string
	mu     sync.Mutex
	server *localServer
	closed bool
}

var pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:[0-9a-f]{64}$`)

// IsPinnedImage reports whether a reference names an immutable BoxLite image.
func IsPinnedImage(ref string) bool { return pinnedImage.MatchString(ref) }

func NewBoxLite(opts Options) (*BoxLite, error) {
	if opts.Binary == "" {
		opts.Binary = "boxlite"
	}
	binary, err := exec.LookPath(opts.Binary)
	if err != nil {
		return nil, fmt.Errorf("BoxLite executable unavailable: %w", err)
	}
	opts.Binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(opts.Home) || strings.TrimSpace(opts.Owner) == "" {
		return nil, errors.New("BoxLite needs an absolute private home and a store owner")
	}
	if !IsPinnedImage(opts.Image) {
		return nil, errors.New("BoxLite image must be pinned to a sha256 digest")
	}
	if opts.CPUs == 0 {
		opts.CPUs = 1
	}
	if opts.MemoryMiB == 0 {
		opts.MemoryMiB = 256
	}
	if opts.DiskGB == 0 {
		opts.DiskGB = 2
	}
	if opts.MaxProcesses == 0 {
		opts.MaxProcesses = 64
	}
	if opts.OutputBytes == 0 {
		opts.OutputBytes = 8192
	}
	if opts.CommandTimeout == 0 {
		opts.CommandTimeout = time.Minute
	}
	if opts.CleanupTimeout == 0 {
		opts.CleanupTimeout = 15 * time.Second
	}
	if opts.CPUs < 1 || opts.CPUs > 16 || opts.MemoryMiB < 1 || opts.DiskGB < 1 || opts.MaxProcesses < 2 ||
		opts.OutputBytes < 1 || opts.OutputBytes > 64*1024 || opts.CommandTimeout < 0 || opts.CleanupTimeout < 0 {
		return nil, errors.New("invalid BoxLite resource limits (CPUs 1–16, at least 2 processes, output 1–65536 bytes per stream)")
	}
	if err := os.MkdirAll(opts.Home, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(opts.Home)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("BoxLite home must be a private directory (0700)")
	}
	owner := sha256.Sum256([]byte(opts.Owner))
	return &BoxLite{opts: opts, prefix: fmt.Sprintf("kagari-%x-", owner[:8])}, nil
}

func (b *BoxLite) ImageReference() string { return b.opts.Image }

type boxInfo struct {
	ID      string `json:"box_id"`
	Name    string `json:"name"`
	Network struct {
		Outbound struct {
			Mode string `json:"mode"`
		} `json:"outbound"`
		Inbound struct {
			Mode string `json:"mode"`
		} `json:"inbound"`
	} `json:"network"`
}

func (b *BoxLite) runtime(ctx context.Context) (*localServer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("BoxLite backend closed")
	}
	if b.server != nil {
		select {
		case <-b.server.done:
			return nil, fmt.Errorf("BoxLite server stopped: %w", b.server.stoppedError())
		default:
			return b.server, nil
		}
	}
	s, err := startServer(ctx, b.opts)
	if err != nil {
		return nil, err
	}
	b.server = s
	return s, nil
}

// Recover runs under the store's instance lock before any jobs are admitted.
func (b *BoxLite) Recover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, b.opts.CommandTimeout)
	defer cancel()
	server, err := b.runtime(ctx)
	if err != nil {
		return err
	}
	ids, err := b.recoveryIDs(ctx, server)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := server.remove(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// The pinned local serve API returns a single {"boxes":[...]} inventory with
// no pagination. Decode each item as it arrives, retaining only our IDs.
func (b *BoxLite) recoveryIDs(ctx context.Context, s *localServer) ([]string, error) {
	resp, err := s.request(ctx, http.MethodGet, "/v1/boxes", "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	dec := json.NewDecoder(resp.Body)
	for _, want := range []any{json.Delim('{'), "boxes", json.Delim('[')} {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if token != want {
			return nil, errors.New("invalid BoxLite inventory")
		}
	}
	var ids []string
	for dec.More() {
		var box boxInfo
		if err := dec.Decode(&box); err != nil {
			return nil, err
		}
		suffix, ours := strings.CutPrefix(box.Name, b.prefix)
		if !ours {
			continue
		}
		hash, attempt, ok := strings.Cut(suffix, "-")
		if !ok || len(hash) != 12 || len(attempt) != 36 {
			continue
		}
		id, err := uuid.Parse(attempt)
		_, hashErr := hex.DecodeString(hash)
		if hashErr == nil && id.Version() == 4 && err == nil && id.String() == attempt && box.ID != "" {
			ids = append(ids, box.ID)
		}
	}
	for _, want := range []json.Delim{']', '}'} {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if token != want {
			return nil, errors.New("incomplete BoxLite inventory")
		}
	}
	return ids, nil
}

func (b *BoxLite) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	server := b.server
	b.mu.Unlock()
	if server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, b.opts.CleanupTimeout)
	defer cancel()
	return server.stop(ctx)
}

func (b *BoxLite) Open(ctx context.Context, job string) (session Session, openErr error) {
	started := time.Now()
	defer func() {
		status := "ready"
		switch {
		case errors.Is(openErr, context.Canceled):
			status = "canceled"
		case errors.Is(openErr, context.DeadlineExceeded):
			status = "timeout"
		case openErr != nil:
			status = "failed"
		}
		logging.FromContext(ctx).Info("sandbox.open", zap.String("image", b.opts.Image), zap.Int64("elapsed_ms", time.Since(started).Milliseconds()), zap.String("status", status))
	}()
	if strings.TrimSpace(job) == "" {
		return nil, errors.New("sandbox job identity is required")
	}
	ctx, cancel := context.WithTimeout(ctx, b.opts.CommandTimeout)
	defer cancel()
	server, err := b.runtime(ctx)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(job))
	name := fmt.Sprintf("%s%x-%s", b.prefix, hash[:6], uuid.NewString())
	spec := map[string]any{
		"name": name, "image": b.opts.Image, "cpus": b.opts.CPUs, "memory_mib": b.opts.MemoryMiB, "disk_size_gb": b.opts.DiskGB,
		"network":     map[string]any{"inbound": map[string]string{"mode": "disabled"}, "outbound": map[string]string{"mode": "disabled"}},
		"advanced":    map[string]any{"capabilities": map[string][]string{"drop": {"ALL"}, "add": {"CHOWN", "SETUID", "SETGID"}}},
		"working_dir": "/", "user": "0:0", "entrypoint": []string{"python3"}, "cmd": []string{"-I", "-S", "-c", "import signal; signal.pause()"}, "detach": true,
	}
	lifetime, end := context.WithCancel(context.Background())
	s := &boxSession{server: server, opts: b.opts, target: name, interpreter: "python3", lifetime: lifetime, end: end, slot: make(chan struct{}, 1)}
	var info boxInfo
	if err := ctx.Err(); err != nil {
		end()
		return nil, err
	}
	// Registration is local and precedes boot. Let it acknowledge its ID
	// even if the caller cancels, so cleanup cannot race an in-flight create.
	registration, finishRegistration := context.WithTimeout(context.WithoutCancel(ctx), b.opts.CleanupTimeout)
	err = server.json(registration, http.MethodPost, "/v1/boxes", spec, &info)
	finishRegistration()
	var rejection *apiError
	if errors.As(err, &rejection) && rejection.status >= 400 && rejection.status < 500 {
		end()
		return nil, errors.Join(err, ctx.Err())
	}
	if err == nil {
		if info.ID == "" || info.Name != name || info.Network.Outbound.Mode != "disabled" || info.Network.Inbound.Mode != "disabled" {
			err = errors.New("BoxLite did not confirm this private box and its disabled network policy")
		} else {
			s.target = info.ID
			err = ctx.Err()
			if err == nil {
				err = server.json(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(s.target)+"/start", nil, nil)
			}
			if err == nil {
				var data []byte
				data, err = s.helper(ctx, "init", map[string]int{"cpus": b.opts.CPUs, "memory": b.opts.MemoryMiB, "disk": b.opts.DiskGB})
				if err == nil {
					var init struct {
						Interpreter string `json:"interpreter"`
					}
					err = json.Unmarshal(data, &init)
					if !path.IsAbs(init.Interpreter) {
						err = errors.New("sandbox did not confirm an absolute guest interpreter")
					}
					s.interpreter = init.Interpreter
				}
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, s.Close(context.WithoutCancel(ctx)))
	}
	return s, nil
}

type localServer struct {
	url, token string
	client     *http.Client
	lease      *os.File
	done       chan struct{}
	waitErr    error // published by closing done
	closeLease sync.Once
}

func (s *localServer) request(ctx context.Context, method, endpoint, contentType string, data io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url+endpoint, data)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return s.client.Do(req)
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return fmt.Sprintf("BoxLite HTTP %d: %s", e.status, e.message) }

func responseError(resp *http.Response) error {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&envelope)
	return &apiError{status: resp.StatusCode, message: envelope.Error.Message}
}

func (s *localServer) json(ctx context.Context, method, endpoint string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	resp, err := s.request(ctx, method, endpoint, "application/json", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responseError(resp)
	}
	if output != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(output)
	}
	return nil
}

func (s *localServer) remove(ctx context.Context, target string) error {
	resp, err := s.request(ctx, http.MethodDelete, "/v1/boxes/"+url.PathEscape(target)+"?force=true", "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return responseError(resp)
}
