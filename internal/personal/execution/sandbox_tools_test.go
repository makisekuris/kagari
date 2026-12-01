package execution

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"kagari/internal/channel"
	"kagari/internal/logging"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sqlite"
	"kagari/internal/sandbox"
)

func TestSandboxToolsRejectUnassignedAttachmentAndInvalidPathsBeforeOpening(t *testing.T) {
	store, run := createRunningTask(t, personal.TaskInput{Goal: "Check selected files only."})
	foreign, err := store.SaveAttachment(t.Context(), "unassigned.bin", "", strings.NewReader("private"))
	if err != nil {
		t.Fatal(err)
	}
	guest := &sandboxFixture{}
	fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
		testkit.ResponseTool("import_attachment", map[string]string{"id": foreign.ID, "path": "other.bin"}, "foreign"),
		testkit.ResponseTool("export_attachment", map[string]string{"path": "../notes.txt"}, "escape"),
		testkit.ResponseTool("run_command", map[string]any{"argv": []string{"python3"}, "cwd": "/tmp"}, "cwd"),
		testkit.ResponseText("No files were selected."),
	}}
	result, err := TaskExecutorWithSandbox(testkit.ReadingEngine(fixture, nil), store, t.TempDir(), SandboxOptions{Backend: guest})(t.Context(), run, nil)
	if err != nil || len(result.Attachments) != 0 || len(guest.owners) != 0 || guest.closes != 0 || len(fixture.Requests) != 4 {
		t.Fatalf("result=%+v opens=%v closes=%d requests=%d err=%v", result, guest.owners, guest.closes, len(fixture.Requests), err)
	}
	if reply := sandboxToolOutput(t, fixture.Requests[1], "foreign"); !strings.Contains(reply.Error, "not part") {
		t.Fatalf("foreign attachment reply=%+v", reply)
	}
	for i, call := range []string{"escape", "cwd"} {
		if reply := sandboxToolOutput(t, fixture.Requests[i+2], call); reply.Error == "" {
			t.Fatalf("invalid %s succeeded", call)
		}
	}
}

func TestSandboxCommandReturnsBoundedDiagnosticsAndLogsByteCounts(t *testing.T) {
	store, run := createRunningTask(t, personal.TaskInput{Goal: "Diagnose a failed program."})
	out := strings.Repeat("readable λ\n", 5500)
	stderr := strings.Repeat("diagnostic β\n", 4500)
	guest := &sandboxFixture{run: func(context.Context, []string, string) (sandbox.Result, error) {
		return sandbox.Result{ExitCode: 7, Stdout: out, Stderr: stderr, StdoutBytes: int64(len(out)) + 55, StderrBytes: int64(len(stderr)), StdoutTruncated: true}, nil
	}}
	fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
		testkit.ResponseTool("run_command", map[string]any{"argv": []string{"private-program", "sensitive argument"}}, "command"),
		testkit.ResponseText("The program exited with status 7."),
	}}
	core, logs := observer.New(zap.InfoLevel)
	ctx := logging.WithLogger(t.Context(), zap.New(core))
	_, err := TaskExecutorWithSandbox(testkit.ReadingEngine(fixture, nil), store, t.TempDir(), SandboxOptions{Backend: guest})(ctx, run, nil)
	if err != nil || len(fixture.Requests) != 2 {
		t.Fatalf("model requests=%d err=%v", len(fixture.Requests), err)
	}
	reply := sandboxToolOutput(t, fixture.Requests[1], "command")
	if reply.Result == nil {
		t.Fatalf("missing command result: %s", reply.Error)
	}
	if reply.ExitCode != 7 || !reply.StdoutTruncated || !reply.StderrTruncated ||
		reply.Stdout == "" || reply.Stderr == "" || !strings.HasPrefix(out, reply.Stdout) || !strings.HasPrefix(stderr, reply.Stderr) ||
		len(reply.Stdout)+len(reply.Stderr) > 32<<10 {
		t.Fatalf("output code or streams were lost: stdout=%d stderr=%d err=%q", len(reply.Stdout), len(reply.Stderr), reply.Error)
	}
	events := logs.FilterMessage("sandbox.command").All()
	if len(events) != 1 {
		t.Fatalf("command audits=%d", len(events))
	}
	fields := events[0].ContextMap()
	if fields["status"] != "exited" || fields["exit_code"] != int64(7) || fields["stdout_bytes"] != int64(len(out))+55 || fields["stderr_bytes"] != int64(len(stderr)) ||
		fields["stdout_collected_bytes"] != int64(len(out)) || fields["stderr_collected_bytes"] != int64(len(stderr)) || fields["stdout_truncated"] != true || fields["stderr_truncated"] != false {
		t.Fatalf("audit metadata=%+v", fields)
	}
}

func TestSandboxExportErrorsDoNotSavePartialAttachment(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		name := "interrupted"
		if oversized {
			name = "oversize"
		}
		t.Run(name, func(t *testing.T) {
			store, run := createRunningTask(t, personal.TaskInput{Goal: "Export the selected file."})
			guest := &sandboxFixture{get: func(_ context.Context, _ string, w io.Writer) error {
				if oversized {
					_, err := io.Copy(w, bytes.NewReader(make([]byte, channel.MaxFileBytes+1)))
					return err
				}
				if _, err := w.Write([]byte("partial")); err != nil {
					return err
				}
				return errors.New("interrupted guest export")
			}}
			fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
				testkit.ResponseTool("export_attachment", map[string]string{"path": "result.bin"}, "export"),
				testkit.ResponseText("The requested file could not be saved."),
			}}
			result, err := TaskExecutorWithSandbox(testkit.ReadingEngine(fixture, nil), store, t.TempDir(), SandboxOptions{Backend: guest})(t.Context(), run, nil)
			if err != nil || len(fixture.Requests) != 2 || len(result.Attachments) != 0 || guest.closes != 1 {
				t.Fatalf("result=%+v calls=%d closes=%d err=%v", result, len(fixture.Requests), guest.closes, err)
			}
			if reply := sandboxToolOutput(t, fixture.Requests[1], "export"); reply.Error == "" || reply.Attachment != nil {
				t.Fatalf("failed export=%+v", reply)
			}
			if files, err := store.Attachments(t.Context()); err != nil || len(files) != 0 {
				t.Fatalf("stored partial export=%+v err=%v", files, err)
			}
		})
	}
}

type cancelAfterExportStore struct {
	*sqlite.Store
	afterSave func(context.Context) error
}

func (s *cancelAfterExportStore) SaveAttachment(ctx context.Context, name, mediaType string, r io.Reader) (channel.Attachment, error) {
	file, err := s.Store.SaveAttachment(ctx, name, mediaType, r)
	if err != nil {
		return file, err
	}
	return file, s.afterSave(ctx)
}

func TestSandboxDropsExportsAfterCancellationOrRevision(t *testing.T) {
	for _, phase := range []string{"while_opening", "while_exporting", "after_attachment_save"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			store, run := createRunningTask(t, personal.TaskInput{Goal: "Prepare a candidate file."})
			var repo SandboxRepository = store
			stopEvent := testkit.OpenUserEvent(t, store, 2, 2, "Change task scope")
			stop := func(ctx context.Context) error {
				if phase == "while_exporting" {
					_, _, err := store.ReviseTask(ctx, stopEvent.ID, "new-scope", run.TaskID, run.Revision, personal.TaskInput{Goal: "Use revised scope."})
					return err
				}
				_, err := store.CancelTask(ctx, stopEvent.ID, run.TaskID, run.Revision)
				return err
			}
			gets := 0
			guest := &sandboxFixture{get: func(ctx context.Context, _ string, w io.Writer) error {
				gets++
				if _, err := w.Write([]byte{0, 1, 255}); err != nil {
					return err
				}
				if phase == "while_exporting" {
					return stop(ctx)
				}
				return nil
			}}
			if phase == "while_opening" {
				guest.onOpen = stop
			}
			if phase == "after_attachment_save" {
				repo = &cancelAfterExportStore{Store: store, afterSave: stop}
			}
			fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
				testkit.ResponseTool("export_attachment", map[string]string{"path": "late.bin"}, "export"),
			}}
			result, err := TaskExecutorWithSandbox(testkit.ReadingEngine(fixture, nil), repo, t.TempDir(), SandboxOptions{Backend: guest})(ctx, run, nil)
			if err == nil || len(fixture.Requests) != 1 || len(result.Attachments) != 0 || guest.closes != 1 || (phase == "while_opening" && gets != 0) {
				t.Fatalf("stale stage result=%+v calls=%d gets=%d closes=%d err=%v", result, len(fixture.Requests), gets, guest.closes, err)
			}
			files, err := store.Attachments(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				if !file.Deleted {
					t.Fatalf("revoked file remains available: %+v", file)
				}
			}
		})
	}
}

func TestSandboxCancellationReachesRunningCommandAndCleanup(t *testing.T) {
	store, run := createRunningTask(t, personal.TaskInput{Goal: "Run a job."})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	guest := &sandboxFixture{run: func(ctx context.Context, _ []string, _ string) (sandbox.Result, error) {
		cancel()
		<-ctx.Done()
		close(done)
		return sandbox.Result{}, ctx.Err()
	}}
	fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
		testkit.ResponseTool("run_command", map[string]any{"argv": []string{"wait"}}, "run"),
	}}
	stage, err := TaskExecutorWithSandbox(testkit.ReadingEngine(fixture, nil), store, t.TempDir(), SandboxOptions{Backend: guest})(ctx, run, nil)
	select {
	case <-done:
	default:
		t.Fatal("command did not receive parent cancellation")
	}
	if err == nil || guest.closes != 1 || len(stage.Attachments) != 0 {
		t.Fatalf("stage=%+v closes=%d err=%v", stage, guest.closes, err)
	}
}
