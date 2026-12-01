package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"kagari/internal/logging"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == SupervisorCommand {
		os.Exit(Supervise(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func TestWorkspaceBoundary(t *testing.T) {
	for _, name := range []string{"", "/host", "../a", "a/../b", "a//b", "a/./b", "a\\b", "a\x00b", "."} {
		if err := ValidatePath(name, false); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{".", "a", "目录/报表.xlsx"} {
		if err := ValidatePath(name, true); err != nil {
			t.Error(err)
		}
	}
}

func TestDownloadRejectsIncompleteOrUnexpectedTar(t *testing.T) {
	payload := []byte{0, 189, 255}
	expected := receipt{Size: int64(len(payload)), Digest: fmt.Sprintf("%x", sha256.Sum256(payload))}
	archive := func(name string) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: expected.Size}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	good := archive("output")
	if err := readExport(bytes.NewReader(good), io.Discard, expected); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{good[:1024], good[:1536], good[:513], archive("../elsewhere")} {
		if err := readExport(bytes.NewReader(bad), io.Discard, expected); err == nil {
			t.Fatal("accepted incomplete or unexpected archive")
		}
	}
}

func TestRecoverRemovesOnlyStoreOwnedBoxesAndCloseIsIdempotent(t *testing.T) {
	b := &BoxLite{prefix: "kagari-this-store-", opts: Options{CommandTimeout: time.Second, CleanupTimeout: time.Second}}
	var removed []string
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private" {
			t.Error("missing local service token")
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"boxes": []boxInfo{{ID: "a", Name: b.prefix + "012345abcdef-3f655aae-7c65-4c94-91cd-bab2e0f0d28c"}, {ID: "similar", Name: b.prefix + "manual"}, {ID: "b", Name: "kagari-other-store-run"}}})
		case http.MethodDelete:
			if r.URL.Query().Get("force") != "true" {
				t.Error("missing force")
			}
			removed = append(removed, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer h.Close()
	b.server = &localServer{url: h.URL, token: "private", client: h.Client(), done: make(chan struct{})}
	if err := b.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, end := context.WithCancel(context.Background())
	s := &boxSession{opts: b.opts, target: "job", server: b.server, lifetime: ctx, end: end}
	for range 2 {
		if err := s.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(removed, ","); got != "/v1/boxes/a,/v1/boxes/job" {
		t.Fatalf("removed %q", got)
	}
}

func TestCreateConflictIsAuditedWithoutRemovingTheExistingBox(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	ctx := logging.WithLogger(t.Context(), zap.New(core))
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/boxes" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"message":"private diagnostic"}}`)
	}))
	defer h.Close()
	img := "example/image@sha256:" + strings.Repeat("a", 64)
	b := &BoxLite{opts: Options{Image: img, CommandTimeout: time.Second, CleanupTimeout: time.Second}, server: &localServer{
		url: h.URL, client: h.Client(), done: make(chan struct{}),
	}}
	if _, err := b.Open(ctx, "private job"); err == nil {
		t.Fatal("accepted conflicting create")
	}
	entries := logs.FilterMessage("sandbox.open").All()
	if len(entries) != 1 {
		t.Fatalf("unexpected entries: %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if len(fields) != 3 || fields["image"] != img || fields["status"] != "failed" || fields["elapsed_ms"] == nil {
		t.Fatalf("unexpected audit: %v", fields)
	}
}

func TestSupervisorStartupFailureReachesCaller(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "boxlite")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'boxlite 0.15.0'; exit 0; fi\necho 'fixture startup failure' >&2\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	b, err := NewBoxLite(Options{Binary: binary, Home: filepath.Join(dir, "runtime"), Owner: "test", Image: "example@sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Recover(t.Context()); err == nil || !strings.Contains(err.Error(), "fixture startup failure") {
		t.Fatalf("lost startup error: %v", err)
	}
	if err := b.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestBoxLiteLocal(t *testing.T) {
	t.Setenv("KAGARI_TEST_PRIVATE_MARKER", "host-only-canary")
	image := os.Getenv("KAGARI_TEST_BOXLITE_IMAGE")
	if image == "" {
		t.Skip("set KAGARI_TEST_BOXLITE_IMAGE to a pinned Python image")
	}
	home := os.Getenv("KAGARI_TEST_BOXLITE_HOME")
	if home == "" {
		home = filepath.Join(t.TempDir(), "boxlite")
	}
	options := Options{Binary: os.Getenv("KAGARI_TEST_BOXLITE_BINARY"), SupervisorBinary: os.Getenv("KAGARI_TEST_KAGARI_BINARY"),
		Home: home, Owner: "backend-live-test", Image: image, CPUs: 1, MemoryMiB: 256, DiskGB: 1, MaxProcesses: 16, OutputBytes: 128,
		CommandTimeout: 90 * time.Second, CleanupTimeout: 15 * time.Second}
	b, err := NewBoxLite(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	start := time.Now()
	if err := b.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Logf("runtime ready in %s", time.Since(start))
	var a, other Session
	t.Cleanup(func() {
		for _, s := range []Session{a, other} {
			if s != nil {
				if err := s.Close(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}
	})
	type opened struct {
		job     string
		session Session
		err     error
	}
	ready := make(chan opened, 2)
	start = time.Now()
	for _, job := range []string{"job-a", "job-b"} {
		go func() { guest, err := b.Open(t.Context(), job); ready <- opened{job, guest, err} }()
	}
	for range 2 {
		got := <-ready
		err = errors.Join(err, got.err)
		if got.job == "job-a" {
			a = got.session
		} else {
			other = got.session
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("two boxes opened concurrently in %s", time.Since(start))
	run := func(s Session, code string, args ...string) Result {
		t.Helper()
		r, err := s.Run(t.Context(), append([]string{"python3", "-c", code}, args...), ".")
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("guest: %v %+v", err, r)
		}
		return r
	}
	secret := filepath.Join(t.TempDir(), "host-only")
	if err := os.WriteFile(secret, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, s := range []Session{a, other} {
		marker := fmt.Sprintf("box-%d", i)
		if err := s.Put(t.Context(), "marker", strings.NewReader(marker)); err != nil {
			t.Fatal(err)
		}
		check := run(s, `import os, socket, sys
assert os.getuid() == 65534 and not os.path.exists(sys.argv[1])
assert 'KAGARI_TEST_PRIVATE_MARKER' not in os.environ and 'BOXLITE_API_KEY' not in os.environ
interfaces = {name for _, name in socket.if_nameindex()}
assert 'eth0' not in interfaces and 'lo' in interfaces, interfaces
s=socket.socket(); s.settimeout(1); assert s.connect_ex(('192.0.2.1',443)) != 0
print(open('marker').read())`, secret)
		if strings.TrimSpace(check.Stdout) != marker {
			t.Fatalf("cross-box marker %q", check.Stdout)
		}
		// Leave a verified descendant holding the same port in both VMs.
		run(s, `import subprocess,sys,time,os
p=subprocess.Popen([sys.executable,'-c',"""import socket,time,os
s=socket.socket(); s.bind(('127.0.0.1',31241)); s.listen()
open('ready','w').close()
while True:
 c,_=s.accept(); c.sendall(open('marker','rb').read()); c.close()
"""],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
for i in range(100):
 if os.path.exists('ready'): break
 if p.poll() is not None: raise RuntimeError('listener exited')
 time.sleep(.01)
assert os.path.exists('ready')`)
	}
	probe := `import socket; print(socket.create_connection(('127.0.0.1',31241)).recv(20).decode())`
	for i, s := range []Session{a, other} {
		if got := strings.TrimSpace(run(s, probe).Stdout); got != fmt.Sprintf("box-%d", i) {
			t.Fatal(got)
		}
	}
	blob := bytes.Repeat([]byte{0, 255, 128, 1, 2, 3, 4, 5}, 160_000)
	start = time.Now()
	if err := a.Put(t.Context(), "nested/binary", bytes.NewReader(blob)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := a.Get(t.Context(), "nested/binary", &out); err != nil || !bytes.Equal(out.Bytes(), blob) {
		t.Fatalf("binary round trip %v (%d)", err, out.Len())
	}
	t.Logf("%d-byte binary upload and export %s", len(blob), time.Since(start))
	run(a, `open('oversized','wb').truncate(20_000_001)`)
	out.Reset()
	if err := a.Get(t.Context(), "oversized", &out); err == nil || out.Len() != 0 {
		t.Fatalf("oversized export %v %d", err, out.Len())
	}
	r, err := a.Run(t.Context(), []string{"python3", "-c", "import sys;sys.stdout.write('a'*100000);sys.stderr.write('b'*90000);sys.exit(7)"}, "nested")
	if err != nil || r.ExitCode != 7 || r.StdoutBytes != 100000 || r.StderrBytes != 90000 || len(r.Stdout) != options.OutputBytes || len(r.Stderr) != options.OutputBytes || !r.StdoutTruncated || !r.StderrTruncated {
		t.Fatalf("bounded command %v %+v", err, r)
	}
	run(a, `import os; os.symlink('/etc/passwd','link'); os.mkfifo('fifo'); os.symlink('/tmp','outside')`)
	for _, path := range []string{"link", "fifo", "outside/file"} {
		out.Reset()
		if err := a.Get(t.Context(), path, &out); err == nil || out.Len() != 0 {
			t.Fatalf("%s export %v %d", path, err, out.Len())
		}
		if err := a.Put(t.Context(), path, strings.NewReader("reject")); err == nil {
			t.Fatalf("accepted write %s", path)
		}
	}
	limits := run(a, `import os,resource
fs=os.statvfs('.')
print(os.cpu_count(),open('/proc/meminfo').readline().strip(),fs.f_frsize*fs.f_blocks,resource.getrlimit(resource.RLIMIT_NPROC))
assert os.cpu_count()==1
assert int(open('/proc/meminfo').readline().split()[1])<=256*1024
assert resource.getrlimit(resource.RLIMIT_NPROC)==(16,16)`)
	t.Logf("vCPUs, guest memory, filesystem bytes, and process limits: %s", strings.TrimSpace(limits.Stdout))
	t.Logf("limit outcomes: %s", strings.TrimSpace(run(a, `import errno,os,subprocess,sys
children=[]
try:
 for i in range(25): children.append(subprocess.Popen(['sleep','30']))
except BlockingIOError as e:
 assert e.errno==errno.EAGAIN
 print('fork EAGAIN at',len(children))
else: raise AssertionError('process limit')
finally:
 for p in children: p.kill()
 for p in children: p.wait()
with open('extent','wb') as f:
 fs=os.fstatvfs(f.fileno())
 try: os.posix_fallocate(f.fileno(),0,fs.f_frsize*(fs.f_blocks+1))
 except OSError as e: assert e.errno==errno.ENOSPC; print('fallocate ENOSPC')
 else: raise AssertionError('disk limit')
p=subprocess.run([sys.executable,'-c',"""import sys
print('allocating',flush=True)
try: bytearray(420*1024*1024)
except MemoryError: sys.exit(42)"""],capture_output=True)
assert p.stdout==b'allocating\n' and p.returncode in (-9,42),(p.returncode,p.stderr)
print('memory child exit',p.returncode)`).Stdout))
	cancelCtx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
	start = time.Now()
	_, err = a.Run(cancelCtx, []string{"sleep", "30"}, ".")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	t.Logf("timed-out box with background listener removed in %s", time.Since(start))
	if got := strings.TrimSpace(run(other, probe).Stdout); got != "box-1" {
		t.Fatal(got)
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	var inventory struct {
		Boxes []boxInfo `json:"boxes"`
	}
	if err := b.server.json(t.Context(), http.MethodGet, "/v1/boxes", nil, &inventory); err != nil {
		t.Fatal(err)
	}
	for _, box := range inventory.Boxes {
		if strings.HasPrefix(box.Name, b.prefix) {
			t.Fatalf("retained box %s", box.ID)
		}
	}
	t.Log("no owned instances remain in BoxLite inventory")
}
