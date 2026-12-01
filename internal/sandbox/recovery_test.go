package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCancelledTransferPropagatesItsErrorToAttachmentReader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	defer r.Close()
	stop := interruptStream(ctx, w)
	defer stop()
	cancel()
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("attachment reader received %v", err)
	}
}

func TestBoxLiteCrashRecovery(t *testing.T) {
	image := os.Getenv("KAGARI_TEST_BOXLITE_IMAGE")
	if image == "" {
		t.Skip("set KAGARI_TEST_BOXLITE_IMAGE to a pinned Python image")
	}
	home := os.Getenv("KAGARI_TEST_BOXLITE_HOME")
	if home == "" {
		home = filepath.Join(t.TempDir(), "boxlite")
	}
	opts := Options{Binary: os.Getenv("KAGARI_TEST_BOXLITE_BINARY"), SupervisorBinary: os.Getenv("KAGARI_TEST_KAGARI_BINARY"), Home: home,
		Owner: "crash-recovery-test", Image: image, CommandTimeout: 90 * time.Second}
	if record := os.Getenv("KAGARI_TEST_ORPHAN_RECORD"); record != "" {
		b, err := NewBoxLite(opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		owned, err := b.Open(t.Context(), "interrupted")
		if err != nil {
			t.Fatal(err)
		}
		opts.Owner = "other-store-test"
		peer, err := NewBoxLite(opts)
		if err != nil {
			t.Fatal(err)
		}
		// Represent an unrelated owner on the same BoxLite runtime.
		peer.server = b.server
		if err := peer.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		survivor, err := peer.Open(t.Context(), "unrelated")
		if err != nil {
			t.Fatal(err)
		}
		r, err := survivor.Run(t.Context(), []string{"python3", "-c", `import subprocess
p=subprocess.Popen(['sleep','300'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
open('survivor.pid','w').write(str(p.pid))
open('boot','w').write(open('/proc/sys/kernel/random/boot_id').read())`}, ".")
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("could not start survivor: %+v %v", r, err)
		}
		if err := os.WriteFile(record, []byte(strings.Join([]string{owned.(*boxSession).target, survivor.(*boxSession).target, survivor.(*boxSession).interpreter}, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		t.Fatal("SIGKILL failed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "fixture-ids")
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBoxLiteCrashRecovery$")
	cmd.Env = append(os.Environ(), "KAGARI_TEST_BOXLITE_HOME="+home, "KAGARI_TEST_ORPHAN_RECORD="+record)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child did not crash as expected: %v %s", err, output)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(string(data), "\n")
	if len(fields) != 3 {
		t.Fatal("missing fixture IDs")
	}
	owned, survivor, interpreter := fields[0], fields[1], fields[2]
	b, err := NewBoxLite(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), opts.CommandTimeout)
	defer cancel()
	start := time.Now()
	s, err := b.runtime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := b.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	defer func() {
		for _, id := range []string{owned, survivor} {
			if err := s.remove(ctx, id); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, id := range []string{owned, survivor} {
		var b boxInfo
		if err := s.json(ctx, http.MethodGet, "/v1/boxes/"+id, nil, &b); err != nil || b.ID != id {
			t.Fatalf("crash fixture %s: %v", id, err)
		}
	}
	if err := b.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]int{owned: http.StatusNotFound, survivor: http.StatusOK} {
		resp, err := s.request(ctx, http.MethodGet, "/v1/boxes/"+id, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("after recovery %s: HTTP %d, want %d", id, resp.StatusCode, status)
		}
	}
	life, end := context.WithCancel(context.Background())
	defer end()
	peer := &boxSession{server: s, opts: b.opts, target: survivor, interpreter: interpreter, lifetime: life, end: end, slot: make(chan struct{}, 1)}
	r, err := peer.Run(ctx, []string{"python3", "-c", `import os
assert open('boot').read()==open('/proc/sys/kernel/random/boot_id').read()
pid=int(open('survivor.pid').read()); os.kill(pid,0)
assert open('/proc/%d/cmdline'%pid,'rb').read().startswith(b'sleep\x00')`}, ".")
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("unrelated guest or process exited: %+v %v", r, err)
	}
	t.Logf("after SIGKILL the replacement recovered its own box and confirmed the unrelated guest's original process still running in %s", time.Since(start))
}
