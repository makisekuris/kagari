package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"golang.org/x/sync/errgroup"

	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/sandbox"
)

// Job callbacks run in separate goroutines; propagate failures to errgroup so
// an upstream failure also releases consumers waiting at the handoff barrier.
func callLiveJobTool(ctx context.Context, tools []tool.BaseTool, name string, args any) error {
	request, err := json.Marshal(args)
	if err != nil {
		return err
	}
	for _, candidate := range tools {
		info, err := candidate.Info(ctx)
		if err != nil {
			return err
		}
		if info.Name != name {
			continue
		}
		output, err := candidate.(tool.InvokableTool).InvokableRun(ctx, string(request))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		var reply sandboxReply
		if err := json.Unmarshal([]byte(output), &reply); err != nil {
			return err
		}
		if reply.Error != "" {
			return fmt.Errorf("%s: %s", name, reply.Error)
		}
		if name == "run_command" && (reply.Result == nil || reply.ExitCode != 0) {
			return fmt.Errorf("guest command failed: %+v", reply.Result)
		}
		return nil
	}
	return fmt.Errorf("job tool %q missing", name)
}

func TestBoxLiteJobHandoff(t *testing.T) {
	image := os.Getenv("KAGARI_TEST_BOXLITE_IMAGE")
	if image == "" {
		t.Skip("set KAGARI_TEST_BOXLITE_IMAGE to a pinned Python image")
	}
	supervisor := os.Getenv("KAGARI_TEST_KAGARI_BINARY")
	if supervisor == "" {
		t.Fatal("KAGARI_TEST_KAGARI_BINARY must name the built kagari executable")
	}
	home := os.Getenv("KAGARI_TEST_BOXLITE_HOME")
	if home == "" {
		home = filepath.Join(t.TempDir(), "boxlite")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	backend, err := sandbox.NewBoxLite(sandbox.Options{Binary: os.Getenv("KAGARI_TEST_BOXLITE_BINARY"),
		SupervisorBinary: supervisor, Owner: "job-handoff-live-test", Home: home, Image: image, CPUs: 1,
		MemoryMiB: 256, DiskGB: 1, CommandTimeout: 90 * time.Second, CleanupTimeout: 15 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := backend.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := backend.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	store := testkit.Store(t, filepath.Join(t.TempDir(), "handoff.sqlite"), 3*time.Minute)
	run := testkit.CreateRunningTask(t, store, "live-handoff", personal.TaskInput{Goal: "Produce one input and independently report two results."})
	job := func(key string) sandboxartifact.Job {
		return sandboxartifact.Job{Image: backend.ImageReference(), TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision, Batch: "batch", Key: key, Attempt: "first"}
	}
	producer := job("A")
	consumers := []sandboxartifact.Job{job("B"), job("C")}
	var source sandboxartifact.Ref
	results := make([]sandboxartifact.Ref, len(consumers))
	published := make(chan struct{})
	staged := make(chan struct{}, len(consumers))
	executeBranches := make(chan struct{})
	finished := make(chan struct{}, len(consumers))
	wait := func(ctx context.Context, ch <-chan struct{}) error {
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	group, jobsCtx := errgroup.WithContext(ctx)
	const input = "one immutable input"
	producerScript := fmt.Sprintf("from pathlib import Path\nPath('input.txt').write_text(%q)\nPath('producer-only').touch()", input)
	runScript := map[string]any{"argv": []string{"python3", "check.py"}}
	group.Go(func() error {
		spec := SandboxJobSpec{Job: producer, CandidateReady: func(ctx context.Context, ref sandboxartifact.Ref) error {
			for _, consumer := range consumers {
				if err := store.BindInput(ctx, consumer, ref); err != nil {
					return err
				}
			}
			source = ref
			close(published)
			return nil
		}}
		refs, err := RunSandboxJob(jobsCtx, backend, store, store, spec, func(ctx context.Context, tools []tool.BaseTool) error {
			if err := callLiveJobTool(ctx, tools, "write_sandbox_file", map[string]string{"path": "check.py", "content": producerScript}); err != nil {
				return err
			}
			if err := callLiveJobTool(ctx, tools, "run_command", runScript); err != nil {
				return err
			}
			if err := callLiveJobTool(ctx, tools, "export_artifact", map[string]string{"path": "input.txt"}); err != nil {
				return err
			}
			// Both consumers must have imported this version and installed two
			// different files at check.py before either is allowed to execute it.
			for range consumers {
				if err := wait(ctx, staged); err != nil {
					return err
				}
			}
			close(executeBranches)
			for range consumers {
				if err := wait(ctx, finished); err != nil {
					return err
				}
			}
			return callLiveJobTool(ctx, tools, "run_command", map[string]any{"argv": []string{"python3", "-c",
				"import sys; from pathlib import Path; assert Path('producer-only').exists() and not Path('result.txt').exists(); assert Path('check.py').read_text() == sys.argv[1]", producerScript}})
		})
		if err != nil {
			return fmt.Errorf("producer: %w", err)
		}
		if len(refs) != 1 || refs[0] != source {
			return errors.New("producer did not return its announced reference")
		}
		return nil
	})
	for i, consumer := range consumers {
		group.Go(func() error {
			if err := wait(jobsCtx, published); err != nil {
				return err
			}
			spec := SandboxJobSpec{Job: consumer, Inputs: []sandboxartifact.Ref{source}}
			refs, err := RunSandboxJob(jobsCtx, backend, store, store, spec, func(ctx context.Context, tools []tool.BaseTool) error {
				if err := callLiveJobTool(ctx, tools, "import_artifact", artifactInputArgs{ID: source.ID, SHA256: source.SHA256, Path: "input.txt"}); err != nil {
					return err
				}
				script := fmt.Sprintf("from pathlib import Path\nassert not Path('producer-only').exists()\nPath('result.txt').write_text(%q + Path('input.txt').read_text())", consumer.Key+": ")
				if err := callLiveJobTool(ctx, tools, "write_sandbox_file", map[string]string{"path": "check.py", "content": script}); err != nil {
					return err
				}
				staged <- struct{}{}
				if err := wait(ctx, executeBranches); err != nil {
					return err
				}
				if err := callLiveJobTool(ctx, tools, "run_command", runScript); err != nil {
					return err
				}
				return callLiveJobTool(ctx, tools, "export_artifact", map[string]string{"path": "result.txt"})
			})
			if err != nil {
				return fmt.Errorf("consumer %s: %w", consumer.Key, err)
			}
			want := fmt.Sprintf("%x", sha256.Sum256([]byte(consumer.Key+": "+input)))
			if len(refs) != 1 || refs[0].Producer != consumer || refs[0].SHA256 != want {
				return fmt.Errorf("consumer %s returned %+v; want digest %s", consumer.Key, refs, want)
			}
			results[i] = refs[0]
			finished <- struct{}{}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if source.Producer != producer || source.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(input))) || results[0].ID == results[1].ID {
		t.Fatalf("incorrect versions: source=%+v results=%+v", source, results)
	}
	receipts, err := store.SandboxHandoffs(ctx, run.ID)
	if err != nil || len(receipts) != len(consumers) {
		t.Fatalf("handoff receipts: %+v, %v", receipts, err)
	}
	for i, r := range receipts {
		if r.Consumer != consumers[i] || r.Input != source || r.BoundReview != sandboxartifact.Pending || r.UsedReview != sandboxartifact.Pending {
			t.Fatalf("wrong version or review at consumption: %+v", r)
		}
	}
	affected, err := store.AffectedJobs(ctx, run, source)
	if err != nil || !slices.Equal(affected, consumers) {
		t.Fatalf("actual consumers: %+v, %v", affected, err)
	}
	if err := store.ReviewCandidate(ctx, run, results[0], sandboxartifact.Accepted); err != nil {
		t.Fatal(err)
	}
	if r, err := store.OpenAccepted(ctx, run, results[0]); err == nil {
		r.Close()
		t.Fatal("released B before its input was accepted")
	}
	if err := store.ReviewCandidate(ctx, run, source, sandboxartifact.Accepted); err != nil {
		t.Fatal(err)
	}
	if err := store.ReviewCandidate(ctx, run, results[1], sandboxartifact.Rejected); err != nil {
		t.Fatal(err)
	}
	if r, err := store.OpenAccepted(ctx, run, results[1]); err == nil {
		r.Close()
		t.Fatal("released rejected C")
	}
	r, err := store.OpenAccepted(ctx, run, results[0])
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err = errors.Join(err, r.Close()); err != nil || string(data) != "B: "+input {
		t.Fatalf("accepted bytes %q, %v", data, err)
	}
	t.Log("B and C used the same pending A version in separate live Boxes; A continued after both exports, and review released only B")
}
