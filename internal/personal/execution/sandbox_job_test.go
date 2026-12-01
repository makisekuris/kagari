package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"

	"kagari/internal/channel"
	"kagari/internal/factdir"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/sandbox"
)

func invokeJobTool(t *testing.T, ctx context.Context, tools []tool.BaseTool, name string, args any) sandboxReply {
	t.Helper()
	text := invokeTaskProcessingTool(t, ctx, tools, name, args)
	var reply sandboxReply
	if err := json.Unmarshal([]byte(text), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestSandboxJobsShareOnlyTheirAssignedArtifactVersion(t *testing.T) {
	ctx := t.Context()
	store := testkit.Store(t, ":memory:", time.Minute)
	raw := []byte{0, 128, 254, 255}
	source, err := store.SaveAttachment(ctx, "source.bin", "", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	run := testkit.CreateRunningTask(t, store, "handoff", personal.TaskInput{Goal: "Process a file and run two checks on the selected result.", Attachments: []channel.Attachment{source}})
	a := sandboxartifact.Job{Image: "fixture-image", TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision, Batch: "batch-1", Key: "A", Attempt: "first"}
	changedEnv := a
	changedEnv.Image = "reconfigured-image"
	_, err = RunSandboxJob(ctx, &sandboxFixture{}, store, store, SandboxJobSpec{Job: changedEnv}, func(context.Context, []tool.BaseTool) error {
		t.Fatal("mismatched environment reached runner")
		return nil
	})
	if err == nil {
		t.Fatal("mismatched job environment permitted")
	}
	producer := &sandboxFixture{}
	producer.run = func(_ context.Context, _ []string, _ string) (sandbox.Result, error) {
		if !bytes.Equal(producer.files["original"], raw) {
			return sandbox.Result{}, errors.New("wrong original")
		}
		producer.files["derived"] = []byte{0, 3, 210}
		return sandbox.Result{}, nil
	}
	notifications := 0
	assign := func(ctx context.Context, ref sandboxartifact.Ref) error {
		if producer.closes != 0 {
			return errors.New("producer box closed before its candidate was available")
		}
		for _, key := range []string{"B", "C"} {
			consumer := a
			consumer.Key = key
			if err := store.BindInput(ctx, consumer, ref); err != nil {
				return err
			}
		}
		notifications++
		return nil
	}
	first, err := RunSandboxJob(ctx, producer, store, store, SandboxJobSpec{Job: a, AttachmentIDs: []string{source.ID}, CandidateReady: assign}, func(ctx context.Context, tools []tool.BaseTool) error {
		var names []string
		for _, candidate := range tools {
			info, err := candidate.Info(ctx)
			if err != nil {
				return err
			}
			names = append(names, info.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"export_artifact", "import_artifact", "import_attachment", "run_command", "write_sandbox_file"}) {
			return fmt.Errorf("job tool access=%v", names)
		}
		for _, op := range []struct {
			name string
			args any
		}{
			{"import_attachment", map[string]string{"id": source.ID, "path": "original"}},
			{"run_command", map[string]any{"argv": []string{"transform"}}},
			{"export_artifact", map[string]string{"path": "derived", "name": "report.bin"}},
			{"export_artifact", map[string]string{"path": "derived", "name": "report.bin"}},
		} {
			r := invokeJobTool(t, ctx, tools, op.name, op.args)
			if r.Error != "" {
				return errors.New(r.Error)
			}
			if op.name == "export_artifact" && (r.Artifact == nil || r.Artifact.Producer != a || r.Attachment != nil) {
				return errors.New("handoff tool did not return a candidate with its producer")
			}
		}
		return nil
	})
	if err != nil || len(first) != 1 || notifications != 1 || producer.closes != 1 || first[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte{0, 3, 210})) {
		t.Fatalf("producer=%+v notifications=%d closes=%d err=%v", first, notifications, producer.closes, err)
	}
	ref := first[0]
	t.Run("consumers", func(t *testing.T) {
		for _, key := range []string{"B", "C"} {
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				consumer := a
				consumer.Key = key
				guest := &sandboxFixture{}
				guest.run = func(_ context.Context, _ []string, _ string) (sandbox.Result, error) {
					if !bytes.Equal(guest.files["work.bin"], []byte{0, 3, 210}) || string(guest.files["check.py"]) != key || guest.files["original"] != nil {
						return sandbox.Result{}, errors.New("job did not receive only its version and its own script")
					}
					return sandbox.Result{}, nil
				}
				refs, err := RunSandboxJob(ctx, guest, store, store, SandboxJobSpec{Job: consumer, Inputs: []sandboxartifact.Ref{ref}}, func(ctx context.Context, tools []tool.BaseTool) error {
					if r := invokeJobTool(t, ctx, tools, "import_attachment", map[string]string{"id": source.ID, "path": "original"}); r.Error == "" {
						return errors.New("original attachment authority crossed the handoff")
					}
					if r := invokeJobTool(t, ctx, tools, "import_artifact", map[string]string{"id": ref.ID, "sha256": strings.Repeat("0", 64), "path": "work.bin"}); r.Error == "" {
						return errors.New("wrong input version imported")
					}
					if r := invokeJobTool(t, ctx, tools, "import_artifact", map[string]string{"id": ref.ID, "sha256": ref.SHA256, "path": "work.bin"}); r.Error != "" {
						return errors.New(r.Error)
					}
					if r := invokeJobTool(t, ctx, tools, "write_sandbox_file", map[string]string{"path": "check.py", "content": key}); r.Error != "" {
						return errors.New(r.Error)
					}
					if r := invokeJobTool(t, ctx, tools, "run_command", map[string]any{"argv": []string{"check"}}); r.Error != "" {
						return errors.New(r.Error)
					}
					if r := invokeJobTool(t, ctx, tools, "export_artifact", map[string]string{"path": "check.py", "name": "check.txt"}); r.Error != "" {
						return errors.New(r.Error)
					}
					return nil
				})
				if err != nil || len(refs) != 1 || refs[0].Producer != consumer || refs[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(key))) || len(guest.owners) != 1 || guest.closes != 1 {
					t.Fatalf("consumer=%+v closes=%d err=%v", refs, guest.closes, err)
				}
				var owner sandboxartifact.Job
				if err := json.Unmarshal([]byte(guest.owners[0]), &owner); err != nil || owner != consumer {
					t.Fatalf("box owner=%+v err=%v", owner, err)
				}
			})
		}
	})
	files, err := store.Attachments(ctx)
	if err != nil || len(files) != 1 || files[0].ID != source.ID {
		t.Fatalf("candidate leaked into channel attachments=%+v err=%v", files, err)
	}
	unbound := a
	unbound.Key = "D"
	_, err = RunSandboxJob(ctx, &sandboxFixture{}, store, store, SandboxJobSpec{Job: unbound, Inputs: []sandboxartifact.Ref{ref}}, func(ctx context.Context, tools []tool.BaseTool) error {
		if r := invokeJobTool(t, ctx, tools, "import_artifact", map[string]string{"id": ref.ID, "sha256": ref.SHA256, "path": "work.bin"}); r.Error == "" {
			return errors.New("unbound artifact imported")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	foreign := ref
	foreign.Producer.Revision++
	started := false
	_, err = RunSandboxJob(ctx, &sandboxFixture{}, store, store, SandboxJobSpec{Job: unbound, Inputs: []sandboxartifact.Ref{foreign}}, func(context.Context, []tool.BaseTool) error { started = true; return nil })
	if err == nil || started {
		t.Fatalf("job with a foreign revision started=%v, err=%v", started, err)
	}
}

func TestFactStageRequiresFrozenRootAndRetainsWritebackReceipts(t *testing.T) {
	ctx := t.Context()
	store := testkit.Store(t, ":memory:", time.Minute)
	facts, err := store.OpenFactDirectory(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer facts.Close()
	other, err := store.OpenFactDirectory(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	scope := factdir.Scope{Create: []string{"saved.txt"}}
	run := testkit.CreateRunningTask(t, store, "receipt", personal.TaskInput{Goal: "Check the saved file", FactRootID: facts.Identity(), FactScope: &scope})
	for _, options := range []SandboxOptions{{}, {Backend: &sandboxFixture{}}, {Backend: &sandboxFixture{}, Facts: other}} {
		f := &testkit.ResponsesFixture{T: t}
		if _, err := TaskExecutorWithSandbox(testkit.ReadingEngine(f, nil), store, t.TempDir(), options)(ctx, run, nil); err == nil || len(f.Requests) != 0 {
			t.Fatalf("unavailable authorized root reached model, requests=%d err=%v", len(f.Requests), err)
		}
	}
	receipt, err := facts.Apply(ctx, scope, factdir.Change{ID: "saved-before-recovery", Run: factdir.Run{TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision}, Edits: []factdir.Edit{{Path: "saved.txt", Data: []byte("saved"), Artifact: "candidate1"}}})
	if err != nil {
		t.Fatal(err)
	}
	f := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{testkit.ResponseText("The completed writeback is recorded.")}}
	guest := &sandboxFixture{}
	result, err := TaskExecutorWithSandbox(testkit.ReadingEngine(f, nil), store, t.TempDir(), SandboxOptions{Backend: guest, Facts: facts})(ctx, run, nil)
	if err != nil || len(guest.owners) != 0 || len(result.FactChanges) != 1 || result.FactChanges[0].ID != receipt.ID || result.FactChanges[0].Status != factdir.Completed {
		t.Fatalf("read-only stage after recovery: result=%+v boxes=%v err=%v", result, guest.owners, err)
	}
}
